package server_test

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moov-io/iso8583"
	connection "github.com/moov-io/iso8583-connection"
	"github.com/moov-io/iso8583-connection/server"
	"github.com/moov-io/iso8583/encoding"
	"github.com/moov-io/iso8583/field"
	"github.com/moov-io/iso8583/prefix"
	"github.com/stretchr/testify/require"
)

func TestServer_WithConnectionFactory(t *testing.T) {
	t.Run("validates options for default connection factory", func(t *testing.T) {
		s := server.New(nil, nil, nil)

		// returns error when starting without spec, message reader and writer
		err := s.Start("127.0.0.1:")
		require.Error(t, err)
		require.Contains(t, err.Error(), "spec is required")
	})

	t.Run("uses custom connection factory", func(t *testing.T) {
		s := server.New(nil, nil, nil)

		var isCalled atomic.Bool

		s.SetOptions(server.WithConnectionFactory(func(conn net.Conn) (*connection.Connection, error) {
			isCalled.Store(true)

			return connection.NewFrom(conn, testSpec, LengthHeaderReader, LengthHeaderWriter)
		}))

		err := s.Start("127.0.0.1:")
		require.NoError(t, err)

		// connect to the server
		conn, err := connection.New(s.Addr, testSpec, LengthHeaderReader, LengthHeaderWriter)
		require.NoError(t, err)

		err = conn.Connect()
		require.NoError(t, err)

		conn.Close()

		// test that our custom connection factory was called
		require.Eventually(t, func() bool {
			return isCalled.Load() == true
		}, 100*time.Millisecond, 10*time.Millisecond)

		s.Close()
	})

	t.Run("uses custom error handler", func(t *testing.T) {
		s := server.New(nil, nil, nil)
		defer s.Close()

		var isCalled atomic.Bool
		expectedErr := fmt.Errorf("error from connection factory")
		var gotErr error
		var mu sync.Mutex

		s.SetOptions(
			// let return error from connection factory
			server.WithConnectionFactory(func(conn net.Conn) (*connection.Connection, error) {
				return nil, expectedErr
			}),

			// this should be called with error from connection factory
			server.WithErrorHandler(func(err error) {
				isCalled.Store(true)
				mu.Lock()
				gotErr = err
				mu.Unlock()
			}),
		)

		err := s.Start("127.0.0.1:")
		require.NoError(t, err)

		// connect to the server
		conn, err := connection.New(s.Addr, testSpec, LengthHeaderReader, LengthHeaderWriter)
		require.NoError(t, err)

		err = conn.Connect()
		require.NoError(t, err)

		time.Sleep(50 * time.Millisecond) // give some time for the connection to be established

		err = conn.Close()
		require.NoError(t, err)

		s.Close()

		require.Eventually(t, func() bool {
			return isCalled.Load() == true
		}, 100*time.Millisecond, 10*time.Millisecond)

		require.ErrorIs(t, gotErr, expectedErr)
	})
}

func TestServer_Start(t *testing.T) {
	t.Run("returns error when started twice and closes", func(t *testing.T) {
		s := server.New(testSpec, LengthHeaderReader, LengthHeaderWriter)

		require.NoError(t, s.Start("127.0.0.1:"))
		addr := s.Addr

		err := s.Start("127.0.0.1:")
		require.Error(t, err)
		require.Contains(t, err.Error(), "already started")

		// the address of the first listener is not changed
		require.Equal(t, addr, s.Addr)

		// Close must not hang
		done := make(chan struct{})
		go func() {
			s.Close()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Close did not return")
		}
	})

	t.Run("returns error when started after close", func(t *testing.T) {
		s := server.New(testSpec, LengthHeaderReader, LengthHeaderWriter)
		s.Close()

		err := s.Start("127.0.0.1:")
		require.Error(t, err)
		require.Contains(t, err.Error(), "closed")
	})

	t.Run("only one concurrent start succeeds", func(t *testing.T) {
		s := server.New(testSpec, LengthHeaderReader, LengthHeaderWriter)
		defer s.Close()

		const n = 8
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			go func() { errs <- s.Start("127.0.0.1:") }()
		}

		var failed int
		for i := 0; i < n; i++ {
			if err := <-errs; err != nil {
				require.Contains(t, err.Error(), "already started")
				failed++
			}
		}
		require.Equal(t, n-1, failed)
		require.NotEmpty(t, s.Addr)
	})

	t.Run("error handler can call Start", func(t *testing.T) {
		s := server.New(nil, nil, nil)
		done := make(chan error, 1)

		require.NoError(t, s.SetOptions(
			server.WithConnectionFactory(func(conn net.Conn) (*connection.Connection, error) {
				return nil, fmt.Errorf("factory error")
			}),
			server.WithErrorHandler(func(err error) {
				// must return an error and must not wait for this handler
				done <- s.Start("127.0.0.1:")
			}),
		))
		require.NoError(t, s.Start("127.0.0.1:"))

		defer s.Close()

		conn, err := net.Dial("tcp", s.Addr)
		require.NoError(t, err)
		defer conn.Close()

		select {
		case err := <-done:
			require.Error(t, err)
			require.Contains(t, err.Error(), "already started")
		case <-time.After(2 * time.Second):
			t.Fatal("error handler did not return")
		}
	})

	t.Run("can start again after a failed start", func(t *testing.T) {
		s := server.New(testSpec, LengthHeaderReader, LengthHeaderWriter)
		defer s.Close()

		require.Error(t, s.Start("not-an-address"))
		require.NoError(t, s.Start("127.0.0.1:"))
	})
}

func TestServer_ConnectionAddr(t *testing.T) {
	addrCh := make(chan string, 1)

	s := server.New(testSpec, LengthHeaderReader, LengthHeaderWriter)
	defer s.Close()

	require.NoError(t, s.SetOptions(server.WithConnectionFactory(func(conn net.Conn) (*connection.Connection, error) {
		c, err := connection.NewFrom(conn, testSpec, LengthHeaderReader, LengthHeaderWriter)
		if err == nil {
			addrCh <- c.Addr()
		}
		return c, err
	})))
	require.NoError(t, s.Start("127.0.0.1:"))

	client, err := net.Dial("tcp", s.Addr)
	require.NoError(t, err)
	defer client.Close()

	select {
	case addr := <-addrCh:
		// the server side sees the local address of the client as remote address
		require.NotEmpty(t, addr)
		require.Equal(t, client.LocalAddr().String(), addr)
	case <-time.After(2 * time.Second):
		t.Fatal("connection was not created")
	}
}

func TestServer_NoInboundMessageHandler(t *testing.T) {
	errCh := make(chan error, 10)

	s := server.New(testSpec, LengthHeaderReader, LengthHeaderWriter,
		connection.ErrorHandler(func(err error) {
			errCh <- err
		}),
	)
	defer s.Close()
	require.NoError(t, s.Start("127.0.0.1:"))

	c, err := connection.New(s.Addr, testSpec, LengthHeaderReader, LengthHeaderWriter,
		connection.SendTimeout(200*time.Millisecond),
	)
	require.NoError(t, err)
	require.NoError(t, c.Connect())
	defer c.Close()

	msg := iso8583.NewMessage(testSpec)
	require.NoError(t, msg.Field(0, "0800"))
	require.NoError(t, msg.Field(11, "000001"))

	_, err = c.Send(msg)
	require.ErrorIs(t, err, connection.ErrSendTimeout)

	timeout := time.After(2 * time.Second)
	for {
		select {
		case err := <-errCh:
			if !strings.Contains(err.Error(), "no inbound message handler") {
				continue
			}
			require.ErrorContains(t, err, "0800")
			return
		case <-timeout:
			t.Fatal("error handler was not called")
		}
	}
}

type lengthHeader struct {
	Len uint16
}

func LengthHeaderReader(r io.Reader) (int, error) {
	var header lengthHeader
	err := binary.Read(r, binary.BigEndian, &header)
	if err != nil {
		return 0, fmt.Errorf("failed to read length header: %w", err)
	}

	return int(header.Len), nil
}

func LengthHeaderWriter(w io.Writer, length int) (int, error) {
	err := binary.Write(w, binary.BigEndian, lengthHeader{Len: uint16(length)})
	if err != nil {
		return 0, fmt.Errorf("failed to write length header: %w", err)
	}

	return binary.Size(lengthHeader{}), nil
}

var testSpec *iso8583.MessageSpec = &iso8583.MessageSpec{
	Name: "ISO 8583 test spec",
	Fields: map[int]field.Field{
		0: field.NewString(&field.Spec{
			Length:      4,
			Description: "Message Type Indicator",
			Enc:         encoding.ASCII,
			Pref:        prefix.ASCII.Fixed,
		}),
		1: field.NewBitmap(&field.Spec{
			Length:      8,
			Description: "Bitmap",
			Enc:         encoding.Binary,
			Pref:        prefix.Binary.Fixed,
		}),
		2: field.NewString(&field.Spec{
			Length:      3,
			Description: "Test Case Code",
			Enc:         encoding.ASCII,
			Pref:        prefix.ASCII.Fixed,
		}),
		11: field.NewString(&field.Spec{
			Length:      6,
			Description: "Systems Trace Audit Number (STAN)",
			Enc:         encoding.ASCII,
			Pref:        prefix.ASCII.Fixed,
		}),
	},
}
