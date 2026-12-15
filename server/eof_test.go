package server_test

import (
	"errors"
	"io"
	"testing"
	"time"

	connection "github.com/moov-io/iso8583-connection"
	"github.com/moov-io/iso8583-connection/examples"
	"github.com/moov-io/iso8583-connection/server"
	"github.com/stretchr/testify/require"
)

// A peer that closes its connection is reported as an error. The README says
// to use errors.Is(err, io.EOF) to tell this case from other errors. The test
// uses the length helpers from the README.
func TestServer_PeerCloseIsEOF(t *testing.T) {
	errCh := make(chan error, 10)
	failedCh := make(chan error, 10)

	s := server.New(testSpec, examples.ReadMessageLength, examples.WriteMessageLength,
		connection.ErrorHandler(func(err error) { errCh <- err }),
		connection.WithConnectionFailedHandler(func(c *connection.Connection, err error) { failedCh <- err }),
	)
	defer s.Close()
	require.NoError(t, s.Start("127.0.0.1:"))

	c, err := connection.New(s.Addr, testSpec, examples.ReadMessageLength, examples.WriteMessageLength)
	require.NoError(t, err)
	require.NoError(t, c.Connect())
	require.NoError(t, c.Close())

	for name, ch := range map[string]chan error{"error handler": errCh, "connection failed handler": failedCh} {
		select {
		case err := <-ch:
			require.True(t, errors.Is(err, io.EOF), "%s got: %v", name, err)
		case <-time.After(2 * time.Second):
			t.Fatalf("%s was not called", name)
		}
	}
}
