package connection

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/moov-io/iso8583"
	iso8583Errors "github.com/moov-io/iso8583/errors"
	"github.com/moov-io/iso8583/utils"
)

var (
	ErrConnectionClosed   = errors.New("connection closed")
	ErrSendTimeout        = errors.New("message send timeout")
	ErrDuplicateRequestID = errors.New("duplicate request ID")
)

// RejectedMessageError is returned to the `Send` method caller when message is rejected.
type RejectedMessageError struct {
	Err error
}

func (e *RejectedMessageError) Error() string {
	return fmt.Sprintf("message rejected: %s", e.Err.Error())
}

func (e *RejectedMessageError) Unwrap() error {
	return e.Err
}

// MessageLengthReader reads message header from the r and returns message length
type MessageLengthReader func(r io.Reader) (int, error)

// MessageLengthWriter writes message header with encoded length into w
type MessageLengthWriter func(w io.Writer, length int) (int, error)

// ConnectionStatus
type Status string

const (
	// StatusOnline means connection is online
	StatusOnline Status = "online"

	// StatusOffline means connection is offline
	StatusOffline Status = "offline"

	// StatusUnknown means connection status is unknown (not set)
	StatusUnknown Status = ""
)

// directWrite is used to write data directly to the connection
type directWrite struct {
	data  []byte
	errCh chan error
}

// Connection represents an ISO 8583 Connection. Connection may be used
// by multiple goroutines simultaneously.
type Connection struct {
	addr          string
	Opts          Options
	conn          io.ReadWriteCloser
	requestsCh    chan *request
	readActivity  chan struct{}
	directWriteCh chan directWrite
	failed        chan struct{}
	done          chan struct{}

	// spec that will be used to unpack received messages
	spec *iso8583.MessageSpec

	// readMessageLength is the function that reads message length header
	// from the connection, decodes and returns message length
	readMessageLength MessageLengthReader

	// writeMessageLength is the function that encodes message length and
	// writes message length header into the connection
	writeMessageLength MessageLengthWriter

	// Wait for Send and Reply calls to finish before closing the transport.
	wg sync.WaitGroup

	// Serialize failure, request completion and changes to the fields below.
	// No network I/O or application callbacks run under this lock.
	mutex sync.Mutex
	// A nil entry reserves an unresolved ID without retaining the message.
	respMap map[string]*request

	// graceful close has been initiated; prevents repeated OnClose calls
	closeInitiated bool

	// connection is shutting down; new Send and Reply calls return ErrConnectionClosed
	closing bool

	// connection status
	status Status
}

var _ io.Writer = (*Connection)(nil)

// New creates and configures Connection. To establish network connection, call `Connect()`.
func New(
	addr string,
	spec *iso8583.MessageSpec,
	mlReader MessageLengthReader,
	mlWriter MessageLengthWriter,
	options ...Option,
) (*Connection, error) {
	opts := GetDefaultOptions()
	for _, opt := range options {
		if err := opt(&opts); err != nil {
			return nil, fmt.Errorf("setting client option: %v %w", opt, err)
		}
	}

	return &Connection{
		addr:               addr,
		Opts:               opts,
		requestsCh:         make(chan *request),
		readActivity:       make(chan struct{}),
		directWriteCh:      make(chan directWrite),
		failed:             make(chan struct{}),
		done:               make(chan struct{}),
		respMap:            make(map[string]*request),
		spec:               spec,
		readMessageLength:  mlReader,
		writeMessageLength: mlWriter,
	}, nil
}

// NewFrom accepts conn (net.Conn, or any io.ReadWriteCloser) which will be
// used as a transport for the returned Connection. Returned Connection is
// ready to be used for message sending and receiving
func NewFrom(
	conn io.ReadWriteCloser,
	spec *iso8583.MessageSpec,
	mlReader MessageLengthReader,
	mlWriter MessageLengthWriter,
	options ...Option,
) (*Connection, error) {
	c, err := New("", spec, mlReader, mlWriter, options...)
	if err != nil {
		return nil, fmt.Errorf("creating client: %w", err)
	}

	c.conn = conn

	c.run()
	return c, nil
}

// SetOptions sets connection options
func (c *Connection) SetOptions(options ...Option) error {
	for _, opt := range options {
		if err := opt(&c.Opts); err != nil {
			return fmt.Errorf("setting client option: %v %w", opt, err)
		}
	}

	return nil
}

// Connect establishes the connection to the server using configured Addr
func (c *Connection) Connect() error {
	return c.ConnectCtx(context.Background())
}

// ConnectCtx establishes the connection to the server using configured Addr
func (c *Connection) ConnectCtx(ctx context.Context) error {
	var conn net.Conn
	var err error

	if c.conn != nil {
		return nil
	}

	d := &net.Dialer{Timeout: c.Opts.ConnectTimeout}

	if c.Opts.TLSConfig != nil {
		conn, err = tls.DialWithDialer(d, "tcp", c.addr, c.Opts.TLSConfig)
	} else {
		conn, err = d.Dial("tcp", c.addr)
	}

	if err != nil {
		return fmt.Errorf("connecting to server %s: %w", c.addr, err)
	}

	c.conn = conn

	c.run()

	onConnect := c.Opts.OnConnectCtx
	if onConnect == nil && c.Opts.OnConnect != nil {
		onConnect = func(_ context.Context, c *Connection) error {
			return c.Opts.OnConnect(c)
		}
	}

	if onConnect != nil {
		if err := onConnect(ctx, c); err != nil {
			// we can do the hard close here by calling TriggerFailure
			// If connection is not Online, pool will not return it and
			// no one will be able to use it. The rest of the messages
			// like echo, ping should be safe to terminate
			c.TriggerFailure(fmt.Errorf("on connect callback %s: %w", c.addr, err))

			return fmt.Errorf("on connect callback %s: %w", c.addr, err)
		}
	}

	if c.Opts.ConnectionEstablishedHandler != nil {
		go c.Opts.ConnectionEstablishedHandler(c)
	}

	return nil
}

// Write writes data directly to the connection. It is crucial to note that the
// Write operation is atomic in nature, meaning it completes in a single
// uninterrupted step.
// When writing data, the entire message—including its header and any other
// components—should be written in one go. Splitting a single message into
// multiple Write calls is dangerous, as it could lead to unexpected behavior
// or errors.
func (c *Connection) Write(p []byte) (int, error) {
	dw := directWrite{
		data:  p,
		errCh: make(chan error, 1),
	}

	select {
	case c.directWriteCh <- dw:
		return len(p), <-dw.errCh
	case <-c.done:
		return 0, ErrConnectionClosed
	}
}

// run starts read and write loops in goroutines
func (c *Connection) run() {
	go c.writeLoop()
	go c.readLoop()
	go c.readTimeoutLoop()
}

// handleError is used to track errors that happen during message reading or writing
func (c *Connection) handleError(err error) {
	if c.Opts.ErrorHandler == nil {
		return
	}

	c.mutex.Lock()
	if c.closing {
		c.mutex.Unlock()
		return
	}
	c.mutex.Unlock()

	go c.Opts.ErrorHandler(err)
}

// when connection fails it cleans up all the things
func (c *Connection) handleConnectionError(err error) {
	if err == nil {
		return
	}

	// Wake both queued and in-flight calls, even if graceful shutdown is
	// already waiting for them. Done cannot close until those calls return.
	c.mutex.Lock()
	select {
	case <-c.failed:
	default:
		close(c.failed)
	}
	if c.closing {
		c.mutex.Unlock()
		return
	}

	c.closing = true
	c.mutex.Unlock()

	// first, notify all handlers that connection is closed due to an error
	if len(c.Opts.ConnectionFailedHandlers) > 0 {
		for _, handler := range c.Opts.ConnectionFailedHandlers {
			go handler(c, err)
		}
	}

	c.close()
}

func (c *Connection) close() error {
	// wait for all requests to complete before closing the connection
	c.wg.Wait()

	c.mutex.Lock()
	c.respMap = nil // release IDs for which the peer never replied
	c.mutex.Unlock()
	close(c.done)

	if c.conn != nil {
		c.closeConn()
	}

	if len(c.Opts.ConnectionClosedHandlers) > 0 {
		for _, handler := range c.Opts.ConnectionClosedHandlers {
			go handler(c)
		}
	}

	return nil
}

func (c *Connection) closeConn() {
	t := time.AfterFunc(500*time.Millisecond, c.forceCloseConn)
	defer t.Stop()
	c.conn.Close()
}

// A tls.Conn.Close can hang for a long time if the peer is unresponsive.
// Try to shut it down more aggressively. This bypasses the TLS protocol
// entirely and forcibly closes the underlying TCP connection. The kernel will
// send a TCP RST, immediately terminating the connection without waiting for
// TLS handshake completion.
// taken from here:
// https://github.com/golang/go/blob/3bea95b2778312dd733c0f13fe9ec20bd2bf2d13/src/net/http/h2_bundle.go#L8424
func (c *Connection) forceCloseConn() {
	tc, ok := c.conn.(*tls.Conn)
	if !ok {
		return
	}
	if nc := tc.NetConn(); nc != nil {
		nc.Close()
	}
}

// Close waits for pending requests to complete and then closes network
// connection with ISO 8583 server
func (c *Connection) Close() error {
	return c.CloseCtx(context.Background())
}

// CloseCtx starts graceful shutdown and passes ctx to OnCloseCtx if set.
// If shutdown has already started, CloseCtx returns nil immediately.
//
// During graceful shutdown, canceling ctx does not interrupt the wait for
// pending Send and Reply calls. CloseCtx may return nil after the deadline.
// If a concurrent connection failure takes over shutdown, canceling ctx can
// interrupt the wait for Done without stopping shutdown. In that case,
// CloseCtx returns an error wrapping ctx.Err().
func (c *Connection) CloseCtx(ctx context.Context) error {
	c.mutex.Lock()
	// if we are closing already, just return
	if c.closeInitiated || c.closing {
		c.mutex.Unlock()
		return nil
	}
	c.closeInitiated = true
	c.mutex.Unlock()

	onClose := c.Opts.OnCloseCtx
	if onClose == nil && c.Opts.OnClose != nil {
		onClose = func(_ context.Context, c *Connection) error {
			return c.Opts.OnClose(c)
		}
	}

	if onClose != nil {
		if err := onClose(ctx, c); err != nil {
			c.handleError(fmt.Errorf("on close callback: %w", err))
		}
	}

	c.mutex.Lock()
	if c.closing {
		// Failure handling owns teardown; wait for pending requests to finish.
		c.mutex.Unlock()
		select {
		case <-c.Done():
			return nil
		case <-ctx.Done():
			return fmt.Errorf("waiting for connection shutdown: %w", ctx.Err())
		}
	}
	c.closing = true
	c.mutex.Unlock()

	return c.close()
}

func (c *Connection) Done() <-chan struct{} {
	return c.done
}

type request struct {
	message   *iso8583.Message
	requestID string
	isReply   bool
	deadline  time.Time
	done      chan struct{}

	// Protected by Connection.mutex until done closes. Only the writer
	// can make a reserved ID eligible to receive a response.
	active bool
	reply  *iso8583.Message
	err    error
}

// The caller may not have processed its timer or the failure signal yet.
// Check both before starting a write or accepting a result.
func (c *Connection) requestError(req *request) error {
	if !time.Now().Before(req.deadline) {
		return ErrSendTimeout
	}
	select {
	case <-c.failed:
		return ErrConnectionClosed
	default:
		return nil
	}
}

// finishLocked publishes exactly one result without waiting for the caller.
// It returns false if the result was too late. The caller must hold c.mutex.
func (c *Connection) finishLocked(req *request, reply *iso8583.Message, err error, byID bool) bool {
	select {
	case <-req.done:
		return false
	default:
	}
	stopErr := c.requestError(req)
	if !req.isReply {
		// Only a matching reply (even a late one) or a successful rejection
		// resolves a started write. A local error cannot rule out a reply.
		resolved := reply != nil || (byID && stopErr == nil)
		if req.active && !resolved {
			c.respMap[req.requestID] = nil
		} else {
			delete(c.respMap, req.requestID)
		}
	}
	defer close(req.done)
	if stopErr != nil {
		req.err = stopErr
		return false
	}
	req.reply, req.err = reply, err
	return true
}

func (c *Connection) finish(req *request, err error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.finishLocked(req, nil, err, false)
}

func (c *Connection) finishByID(id string, reply *iso8583.Message, err error) bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	req := c.respMap[id]
	if req == nil {
		// Only a real reply consumes the reservation, not RejectMessage.
		if reply != nil {
			delete(c.respMap, id)
		}
		return false
	}
	if !req.active {
		return false
	}
	return c.finishLocked(req, reply, err, true)
}

func (c *Connection) send(req *request, timeout time.Duration) (*iso8583.Message, error) {
	req.done = make(chan struct{})
	req.deadline = time.Now().Add(timeout)
	if !req.isReply {
		c.mutex.Lock()
		if _, found := c.respMap[req.requestID]; found {
			c.mutex.Unlock()
			return nil, ErrDuplicateRequestID
		}
		c.respMap[req.requestID] = req
		c.mutex.Unlock()
	}

	// The same deadline covers waiting for the writer and for the result.
	timer := time.NewTimer(time.Until(req.deadline))
	defer timer.Stop()
	queue := c.requestsCh
	for {
		select {
		case queue <- req:
			queue = nil // disable the send case after handing off to the writer
			continue
		case <-req.done:
		case <-timer.C:
			c.finish(req, ErrSendTimeout)
		case <-c.failed:
			c.finish(req, ErrConnectionClosed)
		}
		return req.reply, req.err
	}
}

// Send sends message and waits for the response. You can pass optional
// parameters to the Send method using functional options pattern. Currently,
// only SendTimeout option is supported. Using it, you can set specific send
// timeout value for the `Send` method call. Send returns ErrDuplicateRequestID
// without writing if the ID is already pending on this connection. After a
// write starts, a timeout or writer PackError keeps the ID reserved until a
// reply arrives or the connection closes. Queue timeouts and errors from the
// built-in message.Pack do not reserve the ID.
// Example:
//
//	conn.Send(msg, connection.SendTimeout(5 * time.Second))
func (c *Connection) Send(message *iso8583.Message, options ...Option) (*iso8583.Message, error) {
	c.mutex.Lock()
	if c.closing {
		c.mutex.Unlock()
		return nil, ErrConnectionClosed
	}
	// calling wg.Add(1) within mutex guarantees that it does not pass the wg.Wait() call in the Close method
	// otherwise we will have data race issue
	c.wg.Add(1)
	c.mutex.Unlock()
	defer c.wg.Done()

	// use the SendTimeout from the connection options
	sendTimeout := c.Opts.SendTimeout

	// Only if there are any options passed, apply them
	if len(options) > 0 {
		// use send timeout value configured for the connection
		opts := &Options{
			SendTimeout: sendTimeout,
		}

		// apply all options
		for _, opt := range options {
			opt(opts)
		}

		sendTimeout = opts.SendTimeout
	}

	// prepare request
	reqID, err := c.Opts.RequestIDGenerator.GenerateRequestID(message)
	if err != nil {
		return nil, fmt.Errorf("creating request ID: %w", err)
	}

	return c.send(&request{message: message, requestID: reqID}, sendTimeout)
}

func (c *Connection) writeMessage(req *request) error {
	writer := c.Opts.MessageWriter
	var packed []byte
	if writer == nil {
		var err error
		packed, err = req.message.Pack()
		if err != nil {
			return fmt.Errorf("packing message: %w", err)
		}
	}

	// Only the built-in Pack above is known to precede all I/O. A custom
	// writer may return a PackError even after sending the entire frame.
	if !c.startWrite(req) {
		return nil
	}
	if writer != nil {
		if err := writer.WriteMessage(c.conn, req.message); err != nil {
			return fmt.Errorf("writing message: %w", err)
		}
		return nil
	}

	// create header
	_, err := c.writeMessageLength(c.conn, len(packed))
	if err != nil {
		return fmt.Errorf("writing message length: %w", err)
	}

	_, err = c.conn.Write(packed)
	if err != nil {
		return fmt.Errorf("writing packed message: %w", err)
	}

	return nil
}

// Reply waits for the write to finish but does not register a pending request.
func (c *Connection) Reply(message *iso8583.Message) error {
	c.mutex.Lock()
	if c.closing {
		c.mutex.Unlock()
		return ErrConnectionClosed
	}
	// calling wg.Add(1) within mutex guarantees that it does not pass the wg.Wait() call in the Close method
	// otherwise we will have data race issue
	c.wg.Add(1)
	c.mutex.Unlock()
	defer c.wg.Done()

	_, err := c.send(&request{message: message, isReply: true}, c.Opts.SendTimeout)
	return err
}

const (
	// position of the MTI specifies the message function which
	// defines how the message should flow within the system.
	messageFunctionIndex = 2

	// following are responses to our requests
	messageFunctionRequestResponse            = "1"
	messageFunctionAdviceResponse             = "3"
	messageFunctionNotificationAcknowledgment = "5"
	messageFunctionInstructionAcknowledgment  = "7"
)

func (c *Connection) isResponse(message *iso8583.Message) bool {
	var mti string
	var err error
	if c.Opts.MTIPath == "" {
		mti, err = message.GetMTI()
	} else {
		err = message.UnmarshalPath(c.Opts.MTIPath, &mti)
		if err == nil && len(mti) != 4 {
			err = fmt.Errorf("expected a four-digit MTI at %s", c.Opts.MTIPath)
		}
	}
	if err != nil {
		c.handleError(utils.NewSafeError(err, "failed to read message type indicator"))
		return false
	}
	if len(mti) < 4 {
		return false
	}

	messageFunction := string(mti[messageFunctionIndex])

	switch messageFunction {
	case messageFunctionRequestResponse,
		messageFunctionAdviceResponse,
		messageFunctionNotificationAcknowledgment,
		messageFunctionInstructionAcknowledgment:
		return true
	}

	return false
}

// startWrite makes the ID matchable only if the caller is still waiting.
func (c *Connection) startWrite(req *request) bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.requestError(req) != nil {
		return false
	}
	req.active = true
	return true
}

// writeLoop reads requests from the channel and writes request message into
// the socket connection. It also sends message when idle time passes
func (c *Connection) writeLoop() {
	var err error

	for err == nil {
		idleTimeTimer := time.NewTimer(c.Opts.IdleTime)

		select {
		case req := <-c.requestsCh:
			if c.requestError(req) != nil {
				break
			}

			err = c.writeMessage(req)
			if err != nil {
				c.handleError(fmt.Errorf("writing message: %w", err))

				var packErr *iso8583Errors.PackError
				if errors.As(err, &packErr) {
					// A pack error affects only this message, not the connection.
					c.finish(req, err)
					err = nil
				}
			} else if req.isReply {
				c.finish(req, nil)
			}

		case dw := <-c.directWriteCh:
			_, err = c.conn.Write(dw.data)
			if err != nil {
				c.handleError(fmt.Errorf("writing data: %w", err))
				dw.errCh <- err

				// we can't continue to write other messages or data when we failed to write
				// one of them
				break
			}
			dw.errCh <- nil

		case <-idleTimeTimer.C:
			// if no message was sent during idle time, we have to send ping message
			if c.Opts.PingHandler != nil {
				go c.Opts.PingHandler(c)
			}
		case <-c.done:
			idleTimeTimer.Stop()
			return
		}

		idleTimeTimer.Stop()
	}

	c.handleConnectionError(err)
}

// readLoop matches complete messages in wire order before reading the next
// frame or EOF. Application handlers still run asynchronously.
func (c *Connection) readLoop() {
	var outErr error

	r := bufio.NewReader(c.conn)
	for {

		message, err := c.readMessage(r)
		if err != nil {
			c.handleError(utils.NewSafeError(err, "failed to read message from connection"))

			// if err is UnpackError, we can still continue reading
			// from the connection
			var unpackErr *iso8583Errors.UnpackError
			if errors.As(err, &unpackErr) {
				continue
			}

			outErr = err
			break
		}

		// if readMessage returns nil message, it means that
		// it was a ping message or something else, not a regular
		// iso8583 message and we can continue reading
		if message == nil {
			continue
		}

		select {
		case c.readActivity <- struct{}{}:
		case <-c.done:
			// A complete frame is still eligible for InboundMessageHandler.
			c.handleResponse(message)
			return
		}
		c.handleResponse(message)
	}

	c.handleConnectionError(outErr)
}

// readMessage reads message length header and raw message from the connection
// and returns iso8583.Message and error if any
func (c *Connection) readMessage(r io.Reader) (*iso8583.Message, error) {
	if c.Opts.MessageReader != nil {
		return c.Opts.MessageReader.ReadMessage(r)
	}

	// default message reader
	messageLength, err := c.readMessageLength(r)
	if err != nil {
		return nil, fmt.Errorf("failed to read message length: %w", err)
	}

	// read the packed message
	rawMessage := make([]byte, messageLength)
	_, err = io.ReadFull(r, rawMessage)
	if err != nil {
		// The length header already started this frame, even if its entire
		// payload is missing. Reserve EOF for a close between frames.
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("failed to read message from connection: %w", err)
	}

	// unpack the message
	message := iso8583.NewMessage(c.spec)
	err = message.Unpack(rawMessage)
	if err != nil {
		return nil, fmt.Errorf("unpacking message: %w", err)
	}

	return message, nil
}

func (c *Connection) readTimeoutLoop() {
	for {
		readTimeoutTimer := time.NewTimer(c.Opts.ReadTimeout)

		select {
		case <-c.readActivity:
		case <-readTimeoutTimer.C:
			if c.Opts.ReadTimeoutHandler != nil {
				go c.Opts.ReadTimeoutHandler(c)
			}
		case <-c.done:
			readTimeoutTimer.Stop()
			return
		}

		readTimeoutTimer.Stop()
	}
}

// handleResponse matches a reply or dispatches it as an inbound message.
func (c *Connection) handleResponse(message *iso8583.Message) {
	if c.isResponse(message) {
		reqID, err := c.Opts.RequestIDGenerator.GenerateRequestID(message)
		if err != nil {
			c.handleError(fmt.Errorf("creating request ID:  %w", err))
			return
		}

		if c.finishByID(reqID, message, nil) {
			return
		}
		if c.Opts.InboundMessageHandler == nil {
			c.handleError(fmt.Errorf("can't find request for ID: %s", reqID))
			return
		}
	}
	if c.Opts.InboundMessageHandler != nil {
		go c.Opts.InboundMessageHandler(c, message)
	}
}

// SetStatus sets the connection status
func (c *Connection) SetStatus(status Status) {
	c.mutex.Lock()
	c.status = status
	c.mutex.Unlock()
}

// Status returns the connection status
func (c *Connection) Status() Status {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	return c.status
}

// Addr returns the remote address of the connection
func (c *Connection) Addr() string {
	return c.addr
}

// RejectMessage completes the pending Send with a RejectedMessageError.
// It returns an error if the ID has no active request. This method is used to reject
// messages that were sent to the network and response was received, but
// response code indicates that message was rejected. In many cases, such
// rejection happens outside of normal request-response flow, so it is not
// possible to return response to the caller. In such cases,
// RejectedMessageError is returned.  It's up to the implementation to decide
// when to call RejectMessage and when to return RejectedMessageError.
func (c *Connection) RejectMessage(rejectedMessage *iso8583.Message, rejectionError error) error {
	reqID, err := c.Opts.RequestIDGenerator.GenerateRequestID(rejectedMessage)
	if err != nil {
		return fmt.Errorf("creating request ID:  %w", err)
	}

	if !c.finishByID(reqID, nil, &RejectedMessageError{Err: rejectionError}) {
		return fmt.Errorf("can't find response for ID: %s", reqID)
	}

	return nil
}

// TriggerFailure is used to trigger connection failure manually. It will notify
// all ConnectionFailedHandlers and close the connection.
func (c *Connection) TriggerFailure(reason error) {
	c.handleConnectionError(reason)
}

// isAlive checks if the connection is alive. Currently, it is used to
// filter out connections that are closing or closed in the pool.
func (c *Connection) isAlive() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	return !c.closing
}
