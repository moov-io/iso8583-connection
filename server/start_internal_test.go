package server

import (
	"errors"
	"net"
	"testing"
	"time"

	connection "github.com/moov-io/iso8583-connection"
	"github.com/stretchr/testify/require"
)

func TestServer_StartAfterListenerFailure(t *testing.T) {
	s := New(nil, nil, nil)
	defer s.Close()

	failed := make(chan struct{})
	require.NoError(t, s.SetOptions(
		WithConnectionFactory(func(net.Conn) (*connection.Connection, error) { return nil, errors.New("not used") }),
		WithErrorHandler(func(err error) { close(failed) }),
	))
	require.NoError(t, s.Start("127.0.0.1:"))

	// break the listener: Accept fails, but the server is not closed
	s.mu.Lock()
	ln := s.ln
	s.mu.Unlock()
	require.NoError(t, ln.Close())

	select {
	case <-failed:
	case <-time.After(2 * time.Second):
		t.Fatal("error handler was not called")
	}

	// the server is not listening, so Start can run again
	require.Eventually(t, func() bool {
		return s.Start("127.0.0.1:") == nil
	}, 2*time.Second, 10*time.Millisecond)
}
