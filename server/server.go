package server

import (
	"fmt"
	"net"
	"sync"

	"github.com/moov-io/iso8583"
	connection "github.com/moov-io/iso8583-connection"
)

// ConnectHandler is a function that will be called when new connection is
// established. Note, that this function will be called in a separate goroutine
// and the conn type is net.Conn, not *connection.Connection
type ConnectHandler func(conn net.Conn)

// ErrorHandler is a function that will be called when error occurs during
// connection handling. Note, that this function may be called from different
// goroutines, so it must be thread-safe
type ErrorHandler func(err error)

// ServerConnectionFactoryFunc is a function that creates new connection from
// net.Conn. This function is used to create new connection with custom options
// (e.g. custom message length reader/writer)
type ServerConnectionFactoryFunc func(conn net.Conn) (*connection.Connection, error)

var defaultServerConnectionFactory = func(spec *iso8583.MessageSpec, mlReader connection.MessageLengthReader, mlWriter connection.MessageLengthWriter, options ...connection.Option) (ServerConnectionFactoryFunc, error) {
	if spec == nil {
		return nil, fmt.Errorf("spec is required")
	}

	if mlReader == nil {
		return nil, fmt.Errorf("message length reader is required")
	}

	if mlWriter == nil {
		return nil, fmt.Errorf("message length writer is required")
	}

	return func(conn net.Conn) (*connection.Connection, error) {
		c, err := connection.NewFrom(conn, spec, mlReader, mlWriter, options...)
		if err != nil {
			return nil, fmt.Errorf("creating connection: %w", err)
		}

		return c, nil
	}, nil
}

// Server is a simple iso8583 server implementation currently used to test
// iso8583-client and most probably to be used for iso8583-test-harness. It is
// meant for tests and simulators, not for production traffic.
//
// Create a server with New, set optional behavior with SetOptions and
// AddConnectionHandler, then call Start. Call Close to stop it.
type Server struct {
	connectionOpts []connection.Option
	ln             net.Listener

	// Addr is the address of the listener. It is set when Start returns, so
	// use it to find the port when you start the server with port 0.
	Addr string
	wg   sync.WaitGroup

	closeCh chan bool

	// spec that will be used to unpack received messages
	spec *iso8583.MessageSpec

	// readMessageLength is the function that reads message length header
	// from the connection, decodes and returns message length
	readMessageLength connection.MessageLengthReader

	// writeMessageLength is the function that encodes message length and
	// writes message length header into the connection
	writeMessageLength connection.MessageLengthWriter

	mu              sync.Mutex
	connectHandlers []ConnectHandler
	errorHandlers   []ErrorHandler
	isClosed        bool

	// connectionFactory is a function that creates new connection
	connectionFactory ServerConnectionFactoryFunc
}

// New creates a Server. The spec unpacks the messages that the server receives.
// The mlReader and mlWriter read and write the message length header. The
// server does not listen until you call Start.
//
// The connectionOpts apply to each connection that the server accepts. Use them
// to set the behavior of the server for each connection:
//
//   - connection.InboundMessageHandler receives each message from the peer. Call
//     c.Reply in it to send a response. If it is not set, the server drops
//     the messages it receives.
//   - connection.ReadTimeout and connection.ReadTimeoutHandler find idle
//     connections. The ReadTimeoutHandler is called each time ReadTimeout
//     passes with no message. To close idle connections, call c.Close in it.
//   - connection.ErrorHandler receives the errors of each connection. When the
//     peer closes the connection, the error wraps io.EOF, if your message
//     length reader returns or wraps the read error with %w. Use errors.Is(err,
//     io.EOF) to ignore it.
//
// The server errors, such as an error from the connection factory, go to the
// handlers set with WithErrorHandler.
func New(spec *iso8583.MessageSpec, mlReader connection.MessageLengthReader, mlWriter connection.MessageLengthWriter, connectionOpts ...connection.Option) *Server {
	return &Server{
		connectionOpts:     connectionOpts,
		closeCh:            make(chan bool),
		spec:               spec,
		readMessageLength:  mlReader,
		writeMessageLength: mlWriter,
	}
}

// SetOptions sets the server options, for example WithConnectionFactory and
// WithErrorHandler. Call it before Start.
func (s *Server) SetOptions(opts ...func(*Server) error) error {
	for _, opt := range opts {
		if err := opt(s); err != nil {
			return fmt.Errorf("setting server options: %w", err)
		}
	}

	return nil
}

// AddConnectionHandler adds a handler that is called for each new connection.
// The handler gets the raw net.Conn, not a *connection.Connection, and runs in
// its own goroutine. The server still reads from the connection, so the
// handler must not read from it.
func (s *Server) AddConnectionHandler(h ConnectHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connectHandlers = append(s.connectHandlers, h)
}

func (s *Server) Start(addr string) error {
	// create connection factory
	if s.connectionFactory == nil {
		connFactory, err := defaultServerConnectionFactory(s.spec, s.readMessageLength, s.writeMessageLength, s.connectionOpts...)
		if err != nil {
			return fmt.Errorf("creating default server connection factory: %w", err)
		}

		s.connectionFactory = connFactory
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	// Store address and listener information for later
	s.Addr = ln.Addr().String()
	s.ln = ln

	s.wg.Add(1)
	go func() {
		defer func() {
			s.wg.Done()
		}()

		for {
			conn, err := ln.Accept()
			if err != nil {
				// did we close the server?
				select {
				case <-s.closeCh:
					return
				default:
					// TODO: better handle errors
					s.handleError(err)
					return
				}
			}

			// check if server was closed
			select {
			case <-s.closeCh:
				return
			default:
				// continue handling the connection
			}

			s.wg.Add(1)
			go func() {
				// notify all handlers about new connection
				s.mu.Lock()
				if s.connectHandlers != nil && len(s.connectHandlers) > 0 {
					for _, h := range s.connectHandlers {
						go h(conn)
					}
				}
				s.mu.Unlock()

				err := s.handleConnection(conn)
				if err != nil {
					s.handleError(err)
				}
				s.wg.Done()
			}()
		}
	}()

	return nil
}

// Close stops the server. It closes the listener and then closes each open
// connection. It returns after the accept loop and each connection are closed.
//
// Close does not drain. For each connection it waits for the Send and Reply
// calls that are in progress and runs the OnClose option (if set). This can
// block for some time, because OnClose can send a message.
//
// Close does not wait for the handlers that already run, such as
// InboundMessageHandler (each call runs in its own goroutine). It does not
// wait for the connection closed handlers either. They run in their own
// goroutines and can run after Close returns. A handler that calls c.Reply
// after the connection is closed gets connection.ErrConnectionClosed, so the
// peer can miss that reply.
//
// If a connection is already closing (for example, because your code called
// Close on it), Close does not wait for that connection to finish.
//
// Close has no context or timeout. To be sure that all requests have a
// response, stop the peer from sending first, wait until the peer has received
// each response, and then call Close. It is safe
// to call Close more than once. Do not call Close from a handler added with
// WithErrorHandler, because the call does not return.
func (s *Server) Close() {
	s.mu.Lock()
	if s.isClosed {
		s.mu.Unlock()
		return
	}

	close(s.closeCh)

	if s.ln != nil {
		s.ln.Close()
	}

	s.isClosed = true
	s.mu.Unlock()

	s.wg.Wait()
}

func (s *Server) handleConnection(conn net.Conn) error {
	c, err := s.connectionFactory(conn)
	if err != nil {
		return fmt.Errorf("creating connection using factory: %w", err)
	}

	select {
	case <-s.closeCh:
		// if server was closed, close the client
		c.Close()
	case <-c.Done():
		// if client was closed (because of error or some internal action)
		// we just return
	}

	return nil
}

func (s *Server) handleError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, h := range s.errorHandlers {
		h(err)
	}
}
