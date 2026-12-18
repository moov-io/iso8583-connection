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
	ErrConnectionClosed = errors.New("connection closed")
	ErrSendTimeout      = errors.New("message send timeout")

	// ErrRequestHasResult is returned by RejectMessage when the request is
	// still pending but a result is already waiting for Send, such as a
	// write error or a closed connection. A request that was rejected is no
	// longer pending, so rejecting it again returns the not-found error.
	ErrRequestHasResult = errors.New("request already has a result")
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
	addr           string
	Opts           Options
	conn           io.ReadWriteCloser
	requestsCh     chan request
	readResponseCh chan *iso8583.Message
	directWriteCh  chan directWrite
	done           chan struct{}

	// spec that will be used to unpack received messages
	spec *iso8583.MessageSpec

	// readMessageLength is the function that reads message length header
	// from the connection, decodes and returns message length
	readMessageLength MessageLengthReader

	// writeMessageLength is the function that encodes message length and
	// writes message length header into the connection
	writeMessageLength MessageLengthWriter

	pendingRequestsMu sync.Mutex
	respMap           map[string]response

	// WaitGroup to wait for all Send calls to finish
	wg sync.WaitGroup

	// to protect following: closeInitiated, closing, status
	mutex sync.Mutex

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
		requestsCh:         make(chan request),
		readResponseCh:     make(chan *iso8583.Message),
		directWriteCh:      make(chan directWrite),
		done:               make(chan struct{}),
		respMap:            make(map[string]response),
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
	go c.readResponseLoop()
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
	// lock to check and update `closing`
	c.mutex.Lock()
	if err == nil || c.closing {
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

	c.pendingRequestsMu.Lock()
	for _, resp := range c.respMap {
		deliverErr(resp.errCh, ErrConnectionClosed)
	}
	c.pendingRequestsMu.Unlock()

	// Drain requestsCh in background (will stop when c.done closes - which will happen
	// when no more requests are sent to the connection). All requests will receive
	// ErrConnectionClosed error.
	go func() {
		for {
			select {
			case req := <-c.requestsCh:
				deliverErr(req.errCh, ErrConnectionClosed)
			case <-c.done:
				return
			}
		}
	}()

	// close everything else we close normally
	c.close()
}

func (c *Connection) close() error {
	// wait for all requests to complete before closing the connection
	c.wg.Wait()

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

// CloseCtx waits for pending requests to complete and then closes network
// connection with ISO 8583 server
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

// request represents request to the ISO 8583 server
type request struct {
	// message to send
	message *iso8583.Message

	// ID of the request (based on STAN, RRN, etc.)
	requestID string

	// channel to receive reply from the server
	replyCh chan *iso8583.Message

	// channel to receive error that may happen down the road
	errCh chan error

	// finished is set by Send, under pendingRequestsMu, once it has its
	// result. The write loop adds the request to respMap only while it is
	// not set, so a request is never added after Send has returned.
	finished *bool
}

type response struct {
	// channel to receive reply from the server
	replyCh chan *iso8583.Message

	// channel to receive error that may happen down the road
	errCh chan error
}

// Send sends message and waits for the response. You can pass optional
// parameters to the Send method using functional options pattern. Currently,
// only SendTimeout option is supported. Using it, you can set specific send
// timeout value for the `Send` method call.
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

	req := request{
		message:   message,
		requestID: reqID,
		replyCh:   make(chan *iso8583.Message, 1),
		errCh:     make(chan error, 1),
		finished:  new(bool),
	}

	var resp *iso8583.Message

	c.requestsCh <- req

	sendTimeoutTimer := time.NewTimer(sendTimeout)
	defer sendTimeoutTimer.Stop()

	timedOut := false

	select {
	case resp = <-req.replyCh:
	case err = <-req.errCh:
	case <-sendTimeoutTimer.C:
		err = ErrSendTimeout
		timedOut = true
	}

	// handleResponse delivers replies, and RejectMessage queues rejections,
	// while holding pendingRequestsMu, so once the request is removed under
	// the same lock nothing more can be delivered to it, and whatever was
	// delivered before is in replyCh or errCh. Marking it finished stops the
	// write loop from adding it later.
	c.pendingRequestsMu.Lock()
	*req.finished = true
	delete(c.respMap, req.requestID)
	c.pendingRequestsMu.Unlock()

	// A rejection queued after Send took its result (a timeout, or an error
	// such as a closed connection that freed errCh) is returned instead,
	// as RejectMessage reported it delivered. After a timeout, any other
	// queued error, such as a write error, is returned instead too.
	if err != nil {
		select {
		case queued := <-req.errCh:
			var rejected *RejectedMessageError
			if timedOut || errors.As(queued, &rejected) {
				err = queued
			}
		default:
		}
	}

	// reply can still be received together with SendTimeout or another
	// error. If we have InboundMessageHandler set, then we want reply to be
	// handled by it.
	if err != nil {
		select {
		case reply := <-req.replyCh:
			if c.Opts.InboundMessageHandler != nil {
				go c.Opts.InboundMessageHandler(c, reply)
			}
		default:
		}
	}

	return resp, err
}

func (c *Connection) writeMessage(message *iso8583.Message) error {
	if c.Opts.MessageWriter != nil {
		err := c.Opts.MessageWriter.WriteMessage(c.conn, message)
		if err != nil {
			return fmt.Errorf("writing message: %w", err)
		}

		return nil
	}

	// if no custom message writer is set, use default one

	packed, err := message.Pack()
	if err != nil {
		return fmt.Errorf("packing message: %w", err)
	}

	// create header
	_, err = c.writeMessageLength(c.conn, len(packed))
	if err != nil {
		return fmt.Errorf("writing message length: %w", err)
	}

	_, err = c.conn.Write(packed)
	if err != nil {
		return fmt.Errorf("writing packed message: %w", err)
	}

	return nil
}

// Reply sends the message and does not wait for a reply to be received.
// Any reply received for message send using Reply will be handled with
// unmatchedMessageHandler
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

	req := request{
		message: message,
		errCh:   make(chan error, 1),
	}

	c.requestsCh <- req

	sendTimeoutTimer := time.NewTimer(c.Opts.SendTimeout)
	defer sendTimeoutTimer.Stop()

	var err error

	select {
	case err = <-req.errCh:
	case <-sendTimeoutTimer.C:
		err = ErrSendTimeout
	}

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

func isResponse(message *iso8583.Message) bool {
	if message == nil {
		return false
	}

	mti, _ := message.GetMTI()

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

// writeLoop reads requests from the channel and writes request message into
// the socket connection. It also sends message when idle time passes
func (c *Connection) writeLoop() {
	var err error

	for err == nil {
		idleTimeTimer := time.NewTimer(c.Opts.IdleTime)

		select {
		case req := <-c.requestsCh:
			// if it's a request message, not a response, and Send is still
			// waiting for its result. A request whose Send has already
			// returned is not added, so a reply to it is handled as
			// unmatched.
			if req.replyCh != nil {
				c.pendingRequestsMu.Lock()
				if !*req.finished {
					c.respMap[req.requestID] = response{
						replyCh: req.replyCh,
						errCh:   req.errCh,
					}
				}
				c.pendingRequestsMu.Unlock()
			}

			err = c.writeMessage(req.message)
			if err != nil {
				c.handleError(fmt.Errorf("writing message: %w", err))

				var packErr *iso8583Errors.PackError
				if errors.As(err, &packErr) {
					// let caller know that the message was not sent because of pack error.
					// We don't set all type of errors to errCh as this case is handled
					// by handleConnectionError(err) which sends the same error to all
					// pending requests, including this one
					deliverErr(req.errCh, err)

					err = nil

					// we can continue to write other messages
					continue
				}

				break
			}

			// for replies (requests without replyCh) we just
			// return nil to errCh as caller is waiting for error
			// or send timeout. Regular requests waits for responses
			// to be received to their replyCh channel.
			if req.replyCh == nil {
				deliverErr(req.errCh, nil)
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

// readLoop reads data from the socket (message length header and raw message)
// and runs a goroutine to handle the message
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

		c.readResponseCh <- message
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

func (c *Connection) readResponseLoop() {
	for {
		readTimeoutTimer := time.NewTimer(c.Opts.ReadTimeout)

		select {
		case mess := <-c.readResponseCh:
			go c.handleResponse(mess)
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

// handleResponse sends message to the reply channel that corresponds to the
// message ID (request ID)
func (c *Connection) handleResponse(message *iso8583.Message) {
	if isResponse(message) {
		reqID, err := c.Opts.RequestIDGenerator.GenerateRequestID(message)
		if err != nil {
			c.handleError(fmt.Errorf("creating request ID:  %w", err))
			return
		}

		// send response message to the reply channel. Lookup and delivery
		// happen under the same lock Send uses to remove the request, so
		// the reply is never lost. The request is removed when its reply is
		// delivered, so a second reply with the same ID is handled as
		// unmatched below.
		c.pendingRequestsMu.Lock()
		delivered := false
		if response, found := c.respMap[reqID]; found {
			select {
			case response.replyCh <- message:
				delete(c.respMap, reqID)
				delivered = true
			default:
			}
		}
		c.pendingRequestsMu.Unlock()

		if delivered {
			return
		}

		if c.Opts.InboundMessageHandler != nil {
			go c.Opts.InboundMessageHandler(c, message)
		} else {
			c.handleError(fmt.Errorf("can't find request for ID: %s", reqID))
		}
	} else {
		if c.Opts.InboundMessageHandler != nil {
			go c.Opts.InboundMessageHandler(c, message)
		}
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

// RejectMessage returns RejectedMessageError to the response err channel that
// corresponds to the ID of the rejectedMessage. This method is used to reject
// messages that were sent to the network and response was received, but
// response code indicates that message was rejected. In many cases, such
// rejection happens outside of normal request-response flow, so it is not
// possible to return response to the caller. In such cases,
// RejectedMessageError is returned.  It's up to the implementation to decide
// when to call RejectMessage and when to return RejectedMessageError.
//
// When RejectMessage returns nil, Send returns the RejectedMessageError. It
// returns ErrRequestHasResult when another result is already waiting for
// Send, and an error when no pending request has the message's ID, which
// includes a request that was already rejected or has returned.
//
// RejectMessage finds the request by ID alone. A reply that is handled as
// unmatched, such as a second reply to the same request, reaches
// InboundMessageHandler asynchronously, possibly after a later Send has
// registered the same ID; rejecting that reply would reject the later
// request. Do not reuse a request ID on a connection while replies or
// InboundMessageHandler calls for an earlier request with that ID may still
// arrive, or check that the message belongs to the pending request before
// rejecting it.
func (c *Connection) RejectMessage(rejectedMessage *iso8583.Message, rejectionError error) error {
	reqID, err := c.Opts.RequestIDGenerator.GenerateRequestID(rejectedMessage)
	if err != nil {
		return fmt.Errorf("creating request ID:  %w", err)
	}

	c.pendingRequestsMu.Lock()
	response, found := c.respMap[reqID]
	delivered := found && deliverErr(response.errCh, &RejectedMessageError{Err: rejectionError})
	// Once rejected, the request is removed under the same lock, so a reply
	// that arrives later is handled as unmatched, like any other late reply,
	// and Send can only return the rejection.
	if delivered {
		delete(c.respMap, reqID)
	}
	c.pendingRequestsMu.Unlock()

	if !found {
		return fmt.Errorf("can't find response for ID: %s", reqID)
	}

	if !delivered {
		return fmt.Errorf("rejecting request with ID %s: %w", reqID, ErrRequestHasResult)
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

// deliverErr sends err to the buffered error channel of a request without
// blocking. It returns false if the channel already holds a result.
func deliverErr(errCh chan error, err error) bool {
	select {
	case errCh <- err:
		return true
	default:
		return false
	}
}
