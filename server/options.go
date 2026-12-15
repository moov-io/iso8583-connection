package server

// WithConnectionFactory is a functional option that allows to set custom
// connection factory function. This function is used to create new connection
// with custom options (e.g. custom message length reader/writer)
func WithConnectionFactory(f ServerConnectionFactoryFunc) func(*Server) error {
	return func(s *Server) error {
		s.connectionFactory = f

		return nil
	}
}

// WithErrorHandler adds a handler that is called with the errors of the server,
// for example an error from the connection factory or from the listener. It
// can be called from different goroutines, so it must be safe for concurrent
// use. You can add more than one handler. The handlers run one after the other
// in the goroutine that found the error, so do not block in them and do not
// call Close from them.
//
// The errors of a connection, such as a read error, do not go to this handler.
// They go to the connection.ErrorHandler option that you give to New.
func WithErrorHandler(f ErrorHandler) func(*Server) error {
	return func(s *Server) error {
		s.errorHandlers = append(s.errorHandlers, f)

		return nil
	}
}
