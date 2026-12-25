package connection_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/moov-io/iso8583"
	connection "github.com/moov-io/iso8583-connection"
	"github.com/moov-io/iso8583/encoding"
	iso8583Errors "github.com/moov-io/iso8583/errors"
	"github.com/moov-io/iso8583/field"
	"github.com/moov-io/iso8583/prefix"
)

type baseFields struct {
	MTI          *field.String `index:"0"`
	TestCaseCode *field.String `index:"2"`
	STAN         *field.String `index:"11"`
}

var (
	stan   int
	stanMu sync.Mutex
)

func getSTAN() string {
	stanMu.Lock()
	defer stanMu.Unlock()

	stan++

	if stan > 999999 {
		stan = 1
	}

	return fmt.Sprintf("%06d", stan)
}

func TestClient_Connect(t *testing.T) {
	t.Run("unsecure connection", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		// our client can connect to the server
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		require.NoError(t, c.Close())
	})

	t.Run("with TLS", func(t *testing.T) {
		srv := http.Server{
			ReadHeaderTimeout: 1 * time.Second,
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		go func() {
			if err := srv.ServeTLS(ln, "./testdata/server.crt", "./testdata/server.key"); err != nil {
				require.ErrorIs(t, err, http.ErrServerClosed)
			}
		}()
		defer func() {
			// let's give client the chance to close the connection first
			time.Sleep(100 * time.Millisecond)
			srv.Close()
		}()

		c, err := connection.New(
			ln.Addr().String(),
			testSpec,
			readMessageLength,
			writeMessageLength,
			connection.ClientCert("./testdata/client.crt", "./testdata/client.key"),
			connection.RootCAs("./testdata/ca.crt"),
		)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)

		require.NoError(t, c.Close())
	})

	t.Run("Connect times out", func(t *testing.T) {
		// using a non-routable IP address per https://stackoverflow.com/questions/100841/artificially-create-a-connection-timeout-error
		c, err := connection.New("10.0.0.0:50000", testSpec, readMessageLength, writeMessageLength, connection.ConnectTimeout(2*time.Second))
		require.NoError(t, err)

		start := time.Now()
		err = c.Connect()
		end := time.Now()
		delta := end.Sub(start)

		require.Error(t, err)
		// Test against triple the timeout value to be safe, which should also be well under any OS specific socket timeout
		// Realistically, the delta should nearly always be exactly 2 seconds
		require.Less(t, delta, 6*time.Second)
		// Also confirm the timeout did not happen in less than 2 seconds
		require.Less(t, 2*time.Second, delta)

		require.NoError(t, c.Close())
	})

	t.Run("no panic when Close before Connect", func(t *testing.T) {
		// our client can connect to the server
		c, err := connection.New("", testSpec, readMessageLength, writeMessageLength)
		require.NoError(t, err)

		require.NoError(t, c.Close())
	})

	t.Run("OnConnect is called", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		var onConnectCalled int32
		onConnect := func(c *connection.Connection) error {
			// increase the counter
			atomic.AddInt32(&onConnectCalled, 1)
			return nil
		}

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.OnConnect(onConnect))
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// eventually the onConnectCounter should be 1
		require.Eventually(t, func() bool {
			return atomic.LoadInt32(&onConnectCalled) == 1
		}, 100*time.Millisecond, 20*time.Millisecond, "onConnect should be called")
	})

	t.Run("OnConnectCtx is called", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		var onConnectCalled int32
		onConnectCtx := func(ctx context.Context, c *connection.Connection) error {
			// increase the counter
			atomic.AddInt32(&onConnectCalled, 1)
			return nil
		}

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.OnConnectCtx(onConnectCtx))
		require.NoError(t, err)

		err = c.ConnectCtx(context.Background())
		require.NoError(t, err)
		defer c.Close()

		// eventually the onConnectCounter should be 1
		require.Eventually(t, func() bool {
			return atomic.LoadInt32(&onConnectCalled) == 1
		}, 100*time.Millisecond, 20*time.Millisecond, "onConnect should be called")
	})

	t.Run("OnClose is called", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		var onClosedCalled int32
		onClose := func(c *connection.Connection) error {
			// increase the counter
			atomic.AddInt32(&onClosedCalled, 1)
			return nil
		}

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.OnClose(onClose))
		require.NoError(t, err)

		err = c.Close()
		require.NoError(t, err)

		// eventually the onClosedCalled should be 1
		require.Eventually(t, func() bool {
			return atomic.LoadInt32(&onClosedCalled) == 1
		}, 100*time.Millisecond, 20*time.Millisecond, "onClose should be called")
	})

	t.Run("OnCloseCtx is called", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		var onClosedCalled int32
		onCloseCtx := func(ctx context.Context, c *connection.Connection) error {
			// increase the counter
			atomic.AddInt32(&onClosedCalled, 1)
			return nil
		}

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.OnCloseCtx(onCloseCtx))
		require.NoError(t, err)

		err = c.CloseCtx(context.Background())
		require.NoError(t, err)

		// eventually the onClosedCalled should be 1
		require.Eventually(t, func() bool {
			return atomic.LoadInt32(&onClosedCalled) == 1
		}, 100*time.Millisecond, 20*time.Millisecond, "onClose should be called")
	})

	t.Run("when OnCloseCtx returns error, we still close the connection", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		var onClosedCalled int32
		onCloseCtx := func(ctx context.Context, c *connection.Connection) error {
			// increase the counter
			atomic.AddInt32(&onClosedCalled, 1)
			return errors.New("error from on close handler")
		}

		var onErrCalled int32
		errHandler := func(err error) {
			atomic.AddInt32(&onErrCalled, 1)
			require.Contains(t, err.Error(), "error from on close handler")
		}

		c, err := connection.New(
			server.Addr,
			testSpec,
			readMessageLength,
			writeMessageLength,
			connection.ErrorHandler(errHandler),
			connection.OnCloseCtx(onCloseCtx),
		)
		require.NoError(t, err)

		err = c.CloseCtx(context.Background())
		require.NoError(t, err)

		// eventually the onClosedCalled should be 1
		require.Eventually(t, func() bool {
			return atomic.LoadInt32(&onClosedCalled) == 1
		}, 100*time.Millisecond, 20*time.Millisecond, "onClose should be called")
		require.Eventually(t, func() bool {
			return atomic.LoadInt32(&onErrCalled) == 1
		}, time.Second, 20*time.Millisecond, "onClose error should be reported")
	})
}

func TestClient_Close(t *testing.T) {
	requireConnectionClosed := func(t *testing.T, c *connection.Connection) {
		t.Helper()

		select {
		case <-c.Done():
		case <-time.After(time.Second):
			t.Fatal("connection did not close")
		}
	}

	t.Run("OnClose can send on the connection", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		t.Cleanup(server.Close)

		message := iso8583.NewMessage(testSpec)
		require.NoError(t, message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseReply),
			STAN:         field.NewStringValue(getSTAN()),
		}))

		var (
			response *iso8583.Message
			sendErr  error
		)
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength,
			connection.OnCloseCtx(func(_ context.Context, c *connection.Connection) error {
				response, sendErr = c.Send(message)
				return sendErr
			}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, c.Close()) })
		require.NoError(t, c.Connect())

		require.NoError(t, c.Close())
		require.NoError(t, sendErr)
		require.NotNil(t, response)

		mti, err := response.GetMTI()
		require.NoError(t, err)
		require.Equal(t, "0810", mti)

		requireConnectionClosed(t, c)
	})

	t.Run("Close called twice runs OnClose once", func(t *testing.T) {
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		releaseOnClose := sync.OnceFunc(func() { close(release) })

		var calls atomic.Int32
		c, err := connection.New("", testSpec, readMessageLength, writeMessageLength,
			connection.OnClose(func(_ *connection.Connection) error {
				calls.Add(1)
				entered <- struct{}{}
				<-release
				return nil
			}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, c.Close()) })
		t.Cleanup(releaseOnClose)

		results := make(chan error, 2)
		go func() { results <- c.Close() }()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("OnClose was not called")
		}
		go func() { results <- c.Close() }()

		select {
		case err := <-results:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("concurrent Close did not return while OnClose was running")
		}
		require.Equal(t, int32(1), calls.Load())

		// Let the first Close finish after the concurrent call has returned.
		releaseOnClose()
		select {
		case err := <-results:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("Close did not return after OnClose completed")
		}

		requireConnectionClosed(t, c)
		require.NoError(t, c.Close())
		require.Equal(t, int32(1), calls.Load())
	})

	t.Run("OnClose is not called after TriggerFailure", func(t *testing.T) {
		var calls atomic.Int32
		c, err := connection.New("", testSpec, readMessageLength, writeMessageLength,
			connection.OnClose(func(_ *connection.Connection) error {
				calls.Add(1)
				return nil
			}),
		)
		require.NoError(t, err)

		c.TriggerFailure(errors.New("connection failed"))
		require.NoError(t, c.Close())

		requireConnectionClosed(t, c)
		require.Zero(t, calls.Load())
	})

	t.Run("failure during OnClose does not double-close", func(t *testing.T) {
		c, err := connection.New("", testSpec, readMessageLength, writeMessageLength,
			connection.OnCloseCtx(func(_ context.Context, c *connection.Connection) error {
				c.TriggerFailure(errors.New("connection failed during sign-off"))
				return nil
			}),
		)
		require.NoError(t, err)

		require.NoError(t, c.Close())

		requireConnectionClosed(t, c)
		require.NoError(t, c.Close())
	})

	awaitResult := func(t *testing.T, name string, result <-chan error) error {
		t.Helper()
		select {
		case err := <-result:
			return err
		case <-time.After(time.Second):
			t.Fatalf("%s did not finish", name)
			return nil
		}
	}

	// Set up two requests: OnClose sends sign-off, while a separate paused Send
	// keeps failure teardown from closing Done. Return a function to release that Send
	// and a channel carrying the CloseCtx result.
	startCloseDuringFailure := func(t *testing.T, ctx context.Context) (*connection.Connection, func(), <-chan error) {
		t.Helper()

		// Use net.Pipe to read the sign-off without replying, keeping OnClose in Send.
		// NewTestServer would reply automatically and could finish Send before failure.
		transport, peer := net.Pipe()
		t.Cleanup(func() { require.NoError(t, peer.Close()) })

		requestStarted := make(chan struct{})
		requestRelease := make(chan struct{})
		releaseRequest := sync.OnceFunc(func() { close(requestRelease) })
		t.Cleanup(releaseRequest)
		blockRequest := func(_ *connection.Options) error {
			// Send has joined the pending-request wait group before applying options.
			// Pausing here keeps it pending even after failure interrupts sign-off.
			close(requestStarted)
			<-requestRelease
			return nil
		}

		message := iso8583.NewMessage(testSpec)
		require.NoError(t, message.Marshal(baseFields{
			MTI:  field.NewStringValue("0800"),
			STAN: field.NewStringValue(getSTAN()),
		}))
		sendResult := make(chan error, 1)
		c, err := connection.NewFrom(transport, testSpec, readMessageLength, writeMessageLength,
			connection.OnCloseCtx(func(_ context.Context, c *connection.Connection) error {
				_, err := c.Send(message)
				sendResult <- err
				return err
			}),
		)
		require.NoError(t, err)

		// Keep one Send in request preparation so failure teardown cannot finish.
		// Omit STAN so it fails validation after release without another socket write.
		pendingMessage := iso8583.NewMessage(testSpec)
		requestResult := make(chan error, 1)
		go func() {
			_, err := c.Send(pendingMessage, blockRequest)
			requestResult <- err
		}()
		t.Cleanup(func() {
			releaseRequest()
			require.ErrorContains(t, awaitResult(t, "pending request", requestResult), "STAN is missing")
		})
		select {
		case <-requestStarted:
		case <-time.After(time.Second):
			t.Fatal("request preparation did not start")
		}

		closeResult := make(chan error, 1)
		go func() { closeResult <- c.CloseCtx(ctx) }()

		// Read the sign-off on the peer without replying, leaving OnClose in Send.
		require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
		length, err := readMessageLength(peer)
		require.NoError(t, err)
		_, err = io.ReadFull(peer, make([]byte, length))
		require.NoError(t, err)

		// Simulate a network failure on another goroutine while OnClose awaits a reply.
		// Failure handling interrupts sign-off, then waits for the separate paused Send.
		failureFinished := make(chan error, 1)
		go func() {
			c.TriggerFailure(errors.New("connection failed during sign-off"))
			failureFinished <- nil
		}()
		t.Cleanup(func() {
			releaseRequest()
			require.NoError(t, awaitResult(t, "failure teardown", failureFinished))
		})
		// The callback can now return, but failure teardown still cannot close Done.
		require.ErrorIs(t, awaitResult(t, "sign-off", sendResult), connection.ErrConnectionClosed)

		return c, releaseRequest, closeResult
	}

	t.Run("Close waits for Done after concurrent failure during OnClose", func(t *testing.T) {
		c, releaseRequest, closeResult := startCloseDuringFailure(t, t.Context())

		// Failure unblocked sign-off, but the other request still prevents Done closing.
		select {
		case err := <-closeResult:
			require.NoError(t, err)
			t.Fatal("Close returned before Done closed while a request was still pending")
		case <-time.After(100 * time.Millisecond):
		}

		// Once the pending request finishes, failure teardown and Close can complete.
		releaseRequest()
		require.NoError(t, awaitResult(t, "Close", closeResult))
		requireConnectionClosed(t, c)
	})

	t.Run("CloseCtx honors cancellation while waiting for failure teardown", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		c, releaseRequest, closeResult := startCloseDuringFailure(t, ctx)

		// Cancellation ends the caller's wait without waiting for the paused Send.
		cancel()
		require.ErrorIs(t, awaitResult(t, "CloseCtx", closeResult), context.Canceled)

		// Failure handling continues independently and finishes once Send is released.
		releaseRequest()
		requireConnectionClosed(t, c)
	})
}

func TestClient_Write(t *testing.T) {
	server, err := NewTestServer()
	require.NoError(t, err)
	defer server.Close()

	t.Run("write into the connection", func(t *testing.T) {
		var called atomic.Int32
		inboundMessageHandler := func(c *connection.Connection, message *iso8583.Message) {
			called.Add(1)

			mti, err := message.GetMTI()
			require.NoError(t, err)
			require.Equal(t, "0810", mti)
		}

		// we should be able to write any bytes to the server
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.InboundMessageHandler(inboundMessageHandler))
		require.NoError(t, err)
		defer c.Close()

		err = c.Connect()
		require.NoError(t, err)

		// let's create data to write to the server, we will prepare header and
		// packed message

		// network management message
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseReply),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		packed, err := message.Pack()
		require.NoError(t, err)

		// prepare header
		header := &bytes.Buffer{}
		_, err = writeMessageLength(header, len(packed))
		require.NoError(t, err)

		// combine header and message
		data := append(header.Bytes(), packed...)

		// write the data directly to the connection
		n, err := c.Write(data)

		require.NoError(t, err)
		require.Equal(t, len(data), n)

		// we should expect to get reply, but as we are not using Send method,
		// the reply will be handled by InboundMessageHandler
		require.Eventually(t, func() bool {
			return called.Load() == 1
		}, 100*time.Millisecond, 20*time.Millisecond, "inboundMessageHandler should be called")
	})

	t.Run("write into the closed connection ", func(t *testing.T) {
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength)
		require.NoError(t, err)
		defer c.Close()

		err = c.Connect()
		require.NoError(t, err)

		c.Close()

		_, err = c.Write([]byte("hello"))
		require.Error(t, err)
	})
}

func TestClient_Send(t *testing.T) {
	server, err := NewTestServer()
	require.NoError(t, err)
	defer server.Close()

	t.Run("sends messages to server and receives responses", func(t *testing.T) {
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)

		// network management message
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseDelayedResponse),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		// we can send iso message to the server
		response, err := c.Send(message)
		require.NoError(t, err)
		time.Sleep(1 * time.Second)

		mti, err := response.GetMTI()
		require.NoError(t, err)
		require.Equal(t, "0810", mti)

		require.NoError(t, c.Close())
	})

	t.Run("returns PackError when it fails to pack message", func(t *testing.T) {
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength)
		require.NoError(t, err)
		defer c.Close()

		err = c.Connect()
		require.NoError(t, err)

		message := iso8583.NewMessage(testSpec)

		// setting MTI to 1 digit will cause PackError as it should be
		// 4 digits
		message.MTI("1")

		// we should set STAN as we check it before we pack the message
		err = message.Field(11, "123456")
		require.NoError(t, err)

		// when we send the message
		_, err = c.Send(message)

		// then Send should return PackError
		require.Error(t, err)

		var packError *iso8583Errors.PackError
		require.ErrorAs(t, err, &packError)
	})

	t.Run("returns UnpackError with RawMessage when it fails to unpack message", func(t *testing.T) {
		// Given
		// connection with specification different from server
		// field 63 is not defined in the following spec
		var differentSpec *iso8583.MessageSpec = &iso8583.MessageSpec{
			Name: "spec with different fields",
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
		c, err := connection.New(server.Addr, differentSpec, readMessageLength, writeMessageLength)
		require.NoError(t, err)

		var handledError error
		var mu sync.Mutex

		c.SetOptions(
			connection.ErrorHandler(func(err error) {
				mu.Lock()
				defer mu.Unlock()
				handledError = err
			}),
			connection.SendTimeout(100*time.Millisecond),
		)

		// and connection
		err = c.Connect()
		require.NoError(t, err)

		// and message that will trigger response with extra field that differentSpec does not have
		message := iso8583.NewMessage(differentSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseRespondWithExtraField),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		// when we send iso message to the server
		// we do not wait for the response, as message will timeout
		// c.Close() will wait for c.Send to complete
		go func() {
			_, err := c.Send(message)
			require.ErrorIs(t, err, connection.ErrSendTimeout)
		}()

		// then we get ErrUnpack into the error handler
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()

			var unpackErr *iso8583Errors.UnpackError
			if errors.As(handledError, &unpackErr) {
				require.EqualError(t, handledError, "failed to read message from connection")
				require.EqualError(t, unpackErr, "creating field 63: field 63 is not defined in the spec")
				require.NotEmpty(t, unpackErr.RawMessage)
				return true
			}
			return false
		}, 1*time.Second, 100*time.Millisecond, "expect handledError to be set into UnpackError")

		require.NoError(t, c.Close())
	})

	t.Run("it returns ErrConnectionClosed when Close was called", func(t *testing.T) {
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)

		// network management message
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseDelayedResponse),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		require.NoError(t, c.Close())

		_, err = c.Send(message)
		require.Equal(t, connection.ErrConnectionClosed, err)
	})

	t.Run("it returns ErrSendTimeout when response was not received during SendTimeout time", func(t *testing.T) {
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.SendTimeout(100*time.Millisecond))
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// regular network management message
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:  field.NewStringValue("0800"),
			STAN: field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		_, err = c.Send(message)
		require.NoError(t, err)

		// network management message to test timeout
		message = iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseDelayedResponse),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		_, err = c.Send(message)
		require.Equal(t, connection.ErrSendTimeout, err)
	})

	t.Run("it returns RejectedMessageError when message was rejected", func(t *testing.T) {
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// regular network management message
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:  field.NewStringValue("0800"),
			STAN: field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		_, err = c.Send(message)
		require.NoError(t, err)

		// network management message to test timeout
		message = iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseDelayedResponse),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		// we send the message in the background and it will wait for the response
		// until SendTimeout is reached or message is rejected
		var sendErr error
		waitCh := make(chan struct{})
		go func() {
			_, sendErr = c.Send(message)
			close(waitCh)
		}()

		// while we are waiting for the response, we reject the message
		// directly
		// let's wait a bit to make sure that message was sent
		time.Sleep(150 * time.Millisecond)
		err = c.RejectMessage(message, fmt.Errorf("message was rejected"))
		require.NoError(t, err)

		// now we wait for the Send to finish and check the error
		<-waitCh

		// now we can check the error type returned by Send
		var rejectedMessageError *connection.RejectedMessageError
		require.ErrorAs(t, sendErr, &rejectedMessageError)

		// we can also unwrap the error to get the original error
		rejectErr := rejectedMessageError.Unwrap()
		require.EqualError(t, rejectErr, "message was rejected")
	})

	t.Run("it does not return ErrSendTimeout when longer SendTimeout is set for Send", func(t *testing.T) {
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.SendTimeout(600*time.Millisecond))
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// regular network management message
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:  field.NewStringValue("0800"),
			STAN: field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		_, err = c.Send(message)
		require.NoError(t, err)

		// network management message to test timeout
		message = iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseDelayedResponse),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		// connection is configured to use 600ms for SendTimeout, it means that
		// all Send calls will not timeout, as test server is waiting for 500ms
		// before sending response. So, to test SendTimeout for Send method
		// we need to set it to smaller value than 500ms.
		_, err = c.Send(message, connection.SendTimeout(100*time.Millisecond))
		require.Equal(t, connection.ErrSendTimeout, err)
	})

	t.Run("it returns error when message does not have STAN", func(t *testing.T) {
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.SendTimeout(100*time.Millisecond))
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// regular network management message
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI: field.NewStringValue("0800"),
		})
		require.NoError(t, err)

		_, err = c.Send(message)
		require.EqualError(t, err, "creating request ID: STAN is missing")
	})

	t.Run("pending requests should complete after Close was called", func(t *testing.T) {
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		var wg sync.WaitGroup
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(i int) {
				defer func() {
					wg.Done()
				}()

				// network management message
				message := iso8583.NewMessage(testSpec)
				err := message.Marshal(baseFields{
					MTI:          field.NewStringValue("0800"),
					TestCaseCode: field.NewStringValue(TestCaseDelayedResponse),
					STAN:         field.NewStringValue(getSTAN()),
				})
				require.NoError(t, err)

				response, err := c.Send(message)
				require.NoError(t, err)

				mti, err := response.GetMTI()
				require.NoError(t, err)
				require.Equal(t, "0810", mti)
			}(i)
		}

		// let's wait all messages to be sent
		time.Sleep(200 * time.Millisecond)

		// while server is waiting, we will close the connection
		require.NoError(t, c.Close())
		wg.Wait()
	})

	t.Run("responses received asynchronously", func(t *testing.T) {
		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// send first message and tell server to respond in 500ms
		var (
			receivedSTANs []string
			wg            sync.WaitGroup
			mu            sync.Mutex
			stan1         string
			stan2         string
		)

		wg.Add(1)
		go func() {
			defer func() {
				wg.Done()
			}()

			message := iso8583.NewMessage(testSpec)
			err := message.Marshal(baseFields{
				MTI:          field.NewStringValue("0800"),
				TestCaseCode: field.NewStringValue(TestCaseDelayedResponse),
				STAN:         field.NewStringValue(getSTAN()),
			})
			require.NoError(t, err)

			response, err := c.Send(message)
			require.NoError(t, err)

			// put received STAN into slice so we can check the order
			stan1, err = response.GetString(11)
			require.NoError(t, err)
			mu.Lock()
			receivedSTANs = append(receivedSTANs, stan1)
			mu.Unlock()
		}()

		wg.Add(1)
		go func() {
			defer func() {
				wg.Done()
			}()

			// this message will be sent after the first one
			time.Sleep(100 * time.Millisecond)

			message := iso8583.NewMessage(testSpec)
			err := message.Marshal(baseFields{
				MTI:  field.NewStringValue("0800"),
				STAN: field.NewStringValue(getSTAN()),
			})
			require.NoError(t, err)

			response, err := c.Send(message)
			require.NoError(t, err)

			// put received STAN into slice so we can check the order
			stan2, err = response.GetString(11)
			require.NoError(t, err)
			mu.Lock()
			receivedSTANs = append(receivedSTANs, stan2)
			mu.Unlock()
		}()

		// let's wait all messages to be sent
		time.Sleep(200 * time.Millisecond)

		wg.Wait()
		require.NoError(t, c.Close())

		// we expect that response for the second message was received first
		require.Equal(t, receivedSTANs[0], stan2)

		// and that response for the first message was received second
		require.Equal(t, receivedSTANs[1], stan1)
	})

	t.Run("automatically sends ping messages after ping interval", func(t *testing.T) {
		// we create server instance here to isolate pings count
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		pingHandler := func(c *connection.Connection) {
			pingMessage := iso8583.NewMessage(testSpec)
			err := pingMessage.Marshal(baseFields{
				MTI:          field.NewStringValue("0800"),
				TestCaseCode: field.NewStringValue(TestCasePingCounter),
				STAN:         field.NewStringValue(getSTAN()),
			})
			require.NoError(t, err)

			response, err := c.Send(pingMessage)
			// we may get error because test closed server and connection
			// it it's a connection closed error - that's ok. just return
			if err != nil && errors.Is(err, connection.ErrConnectionClosed) {
				return
			}
			require.NoError(t, err)

			mti, err := response.GetMTI()
			require.NoError(t, err)
			require.Equal(t, "0810", mti)
		}

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength,
			connection.IdleTime(50*time.Millisecond),
			connection.PingHandler(pingHandler),
		)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// we expect that ping interval in 50ms has not passed yet
		// and server has not being pinged
		require.Equal(t, 0, server.ReceivedPings())

		time.Sleep(200 * time.Millisecond)

		require.True(t, server.ReceivedPings() > 0)
	})

	t.Run("it handles unrecognized responses", func(t *testing.T) {
		// unmatchedMessageHandler should be called for the second message
		// reply because connection.Send will return ErrSendTimeout and
		// reply will not be handled by the original caller
		unmatchedMessageHandler := func(c *connection.Connection, message *iso8583.Message) {
			mti, err := message.GetMTI()
			require.NoError(t, err)
			require.Equal(t, "0810", mti)

			pan, err := message.GetString(2)
			require.NoError(t, err)
			require.Equal(t, TestCaseDelayedResponse, pan)
		}

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength,
			connection.SendTimeout(100*time.Millisecond),
			connection.InboundMessageHandler(unmatchedMessageHandler),
		)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// network management message to test timeout
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseDelayedResponse),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		_, err = c.Send(message)
		require.Equal(t, connection.ErrSendTimeout, err)

		// let's sleep here to wait for the server response to our message
		// we should not panic :)
		time.Sleep(1 * time.Second)
	})

	// if server sends a message to the client with the STAN that client is
	// waiting for reply with, we should distinguish reply from incoming
	// message
	t.Run("it handles incoming messages with same STANs not as reply but as incoming message", func(t *testing.T) {
		originalSTAN := getSTAN()

		unmatchedMessageHandler := func(c *connection.Connection, message *iso8583.Message) {
			mti, err := message.GetMTI()
			require.NoError(t, err)
			require.Equal(t, "0800", mti)

			receivedSTAN, err := message.GetString(11)
			require.NoError(t, err)
			require.Equal(t, originalSTAN, receivedSTAN)

			message.MTI("0810")
			require.NoError(t, err)
			c.Reply(message)
		}

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength,
			connection.SendTimeout(1*time.Second),
			connection.InboundMessageHandler(unmatchedMessageHandler),
		)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// network management message to test timeout
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseSameSTANRequest),
			STAN:         field.NewStringValue(originalSTAN),
		})
		require.NoError(t, err)

		res, err := c.Send(message)
		require.NoError(t, err)

		mti, err := res.GetMTI()
		require.NoError(t, err)
		require.Equal(t, "0810", mti)
	})

	t.Run("should allow setting a custom connection without overwriting it in connect", func(t *testing.T) {
		closer := &TrackingRWCloser{}

		c, err := connection.NewFrom(closer, testSpec, readMessageLength, writeMessageLength, connection.SendTimeout(100*time.Millisecond))
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		msg := iso8583.NewMessage(testSpec)

		c.Reply(msg)

		require.Equal(t, closer.Used(), true, "client didn't use custom connection")
	})

	// if server closed the connection, we want Send method to receive
	// ErrConnectionClosed and not ErrSendTimeout
	t.Run("pending requests get ErrConnectionClosed if server closed the connection", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.SendTimeout(500*time.Millisecond))
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		done := make(chan bool)

		// send message that will trigger server handler to sleep
		// trigger server to close connection
		go func() {
			// regardless of the test result, we have to finish parent t.Run
			defer func() {
				done <- true
			}()

			message := iso8583.NewMessage(testSpec)
			err := message.Marshal(baseFields{
				MTI:          field.NewStringValue("0800"),
				TestCaseCode: field.NewStringValue(TestCaseDelayedResponse),
				STAN:         field.NewStringValue(getSTAN()),
			})
			require.NoError(t, err)

			_, err = c.Send(message)

			// instead of ErrSendTimeout we want to receive
			// ErrConnectionClosed
			require.Equal(t, connection.ErrConnectionClosed, err)
		}()

		time.Sleep(50 * time.Millisecond)

		// trigger server to close connection
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseCloseConnection),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		// we can get reply or connection can be closed here too
		// but because in test server we have a tiny delay before
		// we close the connection, we are safe here to get no err
		_, err = c.Send(message)
		require.NoError(t, err)

		<-done
	})

	t.Run("it returns ErrConnectionClosed when connection was closed by server", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.SendTimeout(2*time.Second))
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer func() {
			c.Close()
		}()

		// trigger server to close connection
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseCloseConnection),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		_, err = c.Send(message)
		require.NoError(t, err)

		// let's wait for connection to be close
		time.Sleep(100 * time.Millisecond)

		// because connection was closed (by server) we should receive
		// ErrConnectionClosed error
		message = iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseReply),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		_, err = c.Send(message)
		require.Equal(t, connection.ErrConnectionClosed, err)
	})

	t.Run("ReadTimeoutHandler called after ReadTimeout elapses", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		readTimeoutHandler := func(c *connection.Connection) {
			// send a ping message on timeout
			pingMessage := iso8583.NewMessage(testSpec)
			err := pingMessage.Marshal(baseFields{
				MTI:          field.NewStringValue("0800"),
				TestCaseCode: field.NewStringValue(TestCasePingCounter),
				STAN:         field.NewStringValue(getSTAN()),
			})
			require.NoError(t, err)

			response, err := c.Send(pingMessage)
			// we may get error because test closed server and connection
			// it it's a connection closed error - that's ok. just return
			if err != nil && errors.Is(err, connection.ErrConnectionClosed) {
				return
			}
			require.NoError(t, err)

			mti, err := response.GetMTI()
			require.NoError(t, err)
			require.Equal(t, "0810", mti)
		}

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength,
			connection.ReadTimeout(50*time.Millisecond),
			connection.ReadTimeoutHandler(readTimeoutHandler),
		)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// less than 50 ms timeout, should not have any pings
		require.Equal(t, 0, server.ReceivedPings())

		// time elapsed is greater than timeout, expect one ping
		require.Eventually(t, func() bool {
			return server.ReceivedPings() > 0
		}, 200*time.Millisecond, 50*time.Millisecond, "no ping messages were sent after read timeout")
	})
}

func newPipeClient(t *testing.T, spec *iso8583.MessageSpec, opts ...connection.Option) (*connection.Connection, net.Conn) {
	t.Helper()
	transport, peer := net.Pipe()
	c, err := connection.NewFrom(transport, spec, readMessageLength, writeMessageLength, opts...)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, peer.Close())
		require.NoError(t, c.Close())
	})
	require.NoError(t, peer.SetDeadline(time.Now().Add(10*time.Second)))
	return c, peer
}

type sendResult struct {
	reply *iso8583.Message
	err   error
}

// Read the request from the wire so the peer controls when Send can finish.
func sendOverPipe(t *testing.T, c *connection.Connection, peer net.Conn, msg *iso8583.Message) (*iso8583.Message, <-chan sendResult) {
	t.Helper()
	result := make(chan sendResult, 1)
	go func() {
		reply, err := c.Send(msg)
		result <- sendResult{reply, err}
	}()
	wire := &messageIO{Spec: msg.GetSpec()}
	request, err := wire.ReadMessage(peer)
	require.NoError(t, err)
	return request, result
}

type delayedPackFailure struct{}

func (delayedPackFailure) Pack([]byte, *field.Spec) ([]byte, error) {
	time.Sleep(time.Second)
	return nil, errors.New("packing failed")
}

type packErrorAfterWrite struct {
	*messageIO
	release <-chan struct{}
}

func (w *packErrorAfterWrite) WriteMessage(dst io.Writer, msg *iso8583.Message) error {
	if err := w.messageIO.WriteMessage(dst, msg); err != nil {
		return err
	}
	if w.release != nil {
		<-w.release
		w.release = nil
		return &iso8583Errors.PackError{Err: errors.New("failed after writing")}
	}
	return nil
}

type delayedResponseID struct{}

func (delayedResponseID) GenerateRequestID(msg *iso8583.Message) (string, error) {
	mti, err := msg.GetMTI()
	if err != nil {
		return "", err
	}
	if mti == "0810" {
		time.Sleep(200 * time.Millisecond)
	}
	return msg.GetString(11)
}

func TestClient_PendingRequests(t *testing.T) {
	wire := &messageIO{Spec: testSpec}
	message := func(t *testing.T, id string) *iso8583.Message {
		t.Helper()
		msg := iso8583.NewMessage(testSpec)
		msg.MTI("0800")
		require.NoError(t, msg.Field(11, id))
		return msg
	}

	t.Run("a timed out Reply does not stall the next write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, peer := newPipeClient(t, testSpec, connection.SendTimeout(time.Second))
			reply := message(t, "000001")
			reply.MTI("0810")
			require.ErrorIs(t, c.Reply(reply), connection.ErrSendTimeout)

			// Let the write finish only after Reply has stopped waiting.
			_, err := wire.ReadMessage(peer)
			require.NoError(t, err)
			req, result := sendOverPipe(t, c, peer, message(t, "000002"))
			req.MTI("0810")
			require.NoError(t, wire.WriteMessage(peer, req))
			require.NoError(t, (<-result).err)
		})
	})

	t.Run("queued requests cannot match replies and respect timeouts and failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			unmatched := make(chan *iso8583.Message, 1)
			c, peer := newPipeClient(t, testSpec, connection.InboundMessageHandler(func(_ *connection.Connection, msg *iso8583.Message) {
				unmatched <- msg
			}))
			// Keep the writer busy while a second request waits for its turn.
			results := make(chan error, 2)
			first := message(t, "000001")
			go func() { results <- c.Reply(first) }()
			synctest.Wait()
			second := message(t, "000002")
			go func() {
				_, err := c.Send(second)
				results <- err
			}()
			synctest.Wait()

			late := message(t, "000002")
			late.MTI("0810")
			require.NoError(t, wire.WriteMessage(peer, late))
			synctest.Wait()
			require.Len(t, unmatched, 1)
			require.Empty(t, results)
			_, err := c.Send(message(t, "000003"), connection.SendTimeout(time.Second))
			require.ErrorIs(t, err, connection.ErrSendTimeout)

			c.TriggerFailure(io.ErrClosedPipe)
			synctest.Wait()
			require.Len(t, results, 2)
			require.ErrorIs(t, <-results, connection.ErrConnectionClosed)
			require.ErrorIs(t, <-results, connection.ErrConnectionClosed)
		})
	})

	t.Run("duplicate ID is not written or allowed to steal the first reply", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, peer := newPipeClient(t, testSpec, connection.SendTimeout(time.Second))
			req, result := sendOverPipe(t, c, peer, message(t, "000001"))
			_, err := c.Send(message(t, "000001"))
			require.ErrorIs(t, err, connection.ErrDuplicateRequestID)

			req.MTI("0810")
			require.NoError(t, wire.WriteMessage(peer, req))
			first := <-result
			require.NoError(t, first.err)
			require.NotNil(t, first.reply)

			// The next frame must be the new request, not the refused duplicate.
			next := message(t, "000001")
			require.NoError(t, next.Field(2, TestCaseReply))
			req, result = sendOverPipe(t, c, peer, next)
			code, err := req.GetString(2)
			require.NoError(t, err)
			require.Equal(t, TestCaseReply, code)
			req.MTI("0810")
			require.NoError(t, wire.WriteMessage(peer, req))
			require.NoError(t, (<-result).err)
		})
	})

	t.Run("a timed out ID stays reserved until the late reply arrives", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			unmatched := make(chan *iso8583.Message, 1)
			c, peer := newPipeClient(t, testSpec, connection.SendTimeout(time.Second),
				connection.InboundMessageHandler(func(_ *connection.Connection, msg *iso8583.Message) { unmatched <- msg }),
			)
			late, first := sendOverPipe(t, c, peer, message(t, "000001"))
			require.ErrorIs(t, (<-first).err, connection.ErrSendTimeout)
			require.Error(t, c.RejectMessage(late, errors.New("already timed out")))

			// Let a buggy implementation register the second Send before the
			// first reply arrives, without reading another frame from the pipe.
			second := make(chan sendResult, 1)
			retry := message(t, "000001")
			go func() {
				reply, err := c.Send(retry)
				second <- sendResult{reply, err}
			}()
			synctest.Wait()
			late.MTI("0810")
			require.NoError(t, late.Field(2, TestCaseDelayedResponse))
			require.NoError(t, wire.WriteMessage(peer, late))
			synctest.Wait()
			require.Len(t, second, 1)
			got := <-second
			require.ErrorIs(t, got.err, connection.ErrDuplicateRequestID)
			require.Nil(t, got.reply)
			require.Len(t, unmatched, 1)
			code, err := (<-unmatched).GetString(2)
			require.NoError(t, err)
			require.Equal(t, TestCaseDelayedResponse, code)

			// Reuse is safe now. The refused retry must not be on the wire.
			next := message(t, "000001")
			require.NoError(t, next.Field(2, TestCaseReply))
			req, result := sendOverPipe(t, c, peer, next)
			code, err = req.GetString(2)
			require.NoError(t, err)
			require.Equal(t, TestCaseReply, code)
			req.MTI("0810")
			require.NoError(t, wire.WriteMessage(peer, req))
			require.NoError(t, (<-result).err)
		})
	})

	t.Run("a queued timeout releases its ID but a blocked write does not", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, peer := newPipeClient(t, testSpec, connection.SendTimeout(time.Second))
			// With no reader the first write blocks and the second stays queued.
			_, err := c.Send(message(t, "000001"))
			require.ErrorIs(t, err, connection.ErrSendTimeout)
			_, err = c.Send(message(t, "000002"))
			require.ErrorIs(t, err, connection.ErrSendTimeout)
			_, err = c.Send(message(t, "000001"))
			require.ErrorIs(t, err, connection.ErrDuplicateRequestID)

			_, err = wire.ReadMessage(peer)
			require.NoError(t, err)
			req, result := sendOverPipe(t, c, peer, message(t, "000002"))
			req.MTI("0810")
			require.NoError(t, wire.WriteMessage(peer, req))
			require.NoError(t, (<-result).err)
		})
	})

	t.Run("a built-in packing failure after timeout releases the ID", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			errs := make(chan error, 1)
			c, peer := newPipeClient(t, testSpec, connection.ErrorHandler(func(err error) { errs <- err }))
			invalid := message(t, "000001")
			mti := invalid.GetField(0)
			spec := *mti.Spec()
			spec.Packer = delayedPackFailure{}
			mti.SetSpec(&spec)
			_, err := c.Send(invalid, connection.SendTimeout(100*time.Millisecond))
			require.ErrorIs(t, err, connection.ErrSendTimeout)
			time.Sleep(time.Second)
			synctest.Wait()
			require.Len(t, errs, 1)
			var packErr *iso8583Errors.PackError
			require.ErrorAs(t, <-errs, &packErr)

			req, result := sendOverPipe(t, c, peer, message(t, "000001"))
			req.MTI("0810")
			require.NoError(t, wire.WriteMessage(peer, req))
			require.NoError(t, (<-result).err)
		})
	})

	for _, tc := range []struct {
		name         string
		afterTimeout bool
	}{
		{"custom writer reports PackError before timeout", false},
		{"custom writer reports PackError after timeout", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				unmatched := make(chan *iso8583.Message, 1)
				c, peer := newPipeClient(t, testSpec, connection.SendTimeout(time.Second),
					connection.SetMessageWriter(&packErrorAfterWrite{messageIO: wire, release: release}),
					connection.InboundMessageHandler(func(_ *connection.Connection, msg *iso8583.Message) { unmatched <- msg }),
				)
				late, first := sendOverPipe(t, c, peer, message(t, "000001"))
				if !tc.afterTimeout {
					close(release)
				}
				got := <-first
				if tc.afterTimeout {
					close(release)
					require.ErrorIs(t, got.err, connection.ErrSendTimeout)
				} else {
					var packErr *iso8583Errors.PackError
					require.ErrorAs(t, got.err, &packErr)
				}
				synctest.Wait()

				_, err := c.Send(message(t, "000001"))
				require.ErrorIs(t, err, connection.ErrDuplicateRequestID)
				late.MTI("0810")
				require.NoError(t, wire.WriteMessage(peer, late))
				synctest.Wait()
				require.Len(t, unmatched, 1)
				id, err := (<-unmatched).GetString(11)
				require.NoError(t, err)
				require.Equal(t, "000001", id)

				req, result := sendOverPipe(t, c, peer, message(t, "000001"))
				req.MTI("0810")
				require.NoError(t, wire.WriteMessage(peer, req))
				require.NoError(t, (<-result).err)
			})
		})
	}

	t.Run("two replies followed by EOF are each delivered once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			unmatched := make(chan *iso8583.Message, 2)
			c, peer := newPipeClient(t, testSpec, connection.InboundMessageHandler(func(_ *connection.Connection, msg *iso8583.Message) {
				unmatched <- msg
			}))
			req, result := sendOverPipe(t, c, peer, message(t, "000001"))
			req.MTI("0810")
			var frames bytes.Buffer
			require.NoError(t, wire.WriteMessage(&frames, req))
			require.NoError(t, req.Field(2, TestCaseReply))
			require.NoError(t, wire.WriteMessage(&frames, req))
			_, err := peer.Write(frames.Bytes())
			require.NoError(t, err)
			require.NoError(t, peer.Close())
			synctest.Wait()

			require.Len(t, result, 1)
			first := <-result
			require.NoError(t, first.err)
			require.NotNil(t, first.reply)
			require.Nil(t, first.reply.GetField(2))
			require.Len(t, unmatched, 1)
			require.NotNil(t, (<-unmatched).GetField(2))
			select {
			case <-c.Done():
			default:
				t.Fatal("connection did not shut down after EOF")
			}
		})
	})

	t.Run("read timeout resets before matching a response", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			timedOut := make(chan struct{}, 1)
			c, peer := newPipeClient(t, testSpec, connection.SetRequestIDGenerator(delayedResponseID{}),
				connection.ReadTimeout(time.Second),
				connection.ReadTimeoutHandler(func(*connection.Connection) { timedOut <- struct{}{} }),
			)
			req, result := sendOverPipe(t, c, peer, message(t, "000001"))
			time.Sleep(900 * time.Millisecond)
			req.MTI("0810")
			require.NoError(t, wire.WriteMessage(peer, req))
			require.NoError(t, (<-result).err)
			synctest.Wait()
			require.Empty(t, timedOut)
		})
	})

	t.Run("a reply at the send deadline is handled as late", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			unmatched := make(chan *iso8583.Message, 1)
			c, peer := newPipeClient(t, testSpec, connection.SendTimeout(time.Second),
				connection.InboundMessageHandler(func(_ *connection.Connection, msg *iso8583.Message) { unmatched <- msg }),
			)
			req, result := sendOverPipe(t, c, peer, message(t, "000001"))
			req.MTI("0810")
			time.Sleep(time.Second)
			require.NoError(t, wire.WriteMessage(peer, req))
			synctest.Wait()
			require.ErrorIs(t, (<-result).err, connection.ErrSendTimeout)
			require.Len(t, unmatched, 1)

			// The reply consumed the ID even if it beat the timer goroutine.
			req, result = sendOverPipe(t, c, peer, message(t, "000001"))
			req.MTI("0810")
			require.NoError(t, wire.WriteMessage(peer, req))
			require.NoError(t, (<-result).err)
		})
	})

	t.Run("only one rejection succeeds and a later reply is unmatched", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			unmatched := make(chan *iso8583.Message, 1)
			c, peer := newPipeClient(t, testSpec, connection.InboundMessageHandler(func(_ *connection.Connection, msg *iso8583.Message) {
				unmatched <- msg
			}))
			req, result := sendOverPipe(t, c, peer, message(t, "000001"))
			reason := errors.New("declined")
			rejections := make(chan error, 4)
			for range cap(rejections) {
				go func() { rejections <- c.RejectMessage(req, reason) }()
			}
			synctest.Wait()
			require.Len(t, rejections, cap(rejections))
			accepted := 0
			for range cap(rejections) {
				if <-rejections == nil {
					accepted++
				}
			}
			require.Equal(t, 1, accepted)
			req.MTI("0810")
			require.NoError(t, wire.WriteMessage(peer, req))
			synctest.Wait()
			var rejected *connection.RejectedMessageError
			require.ErrorAs(t, (<-result).err, &rejected)
			require.ErrorIs(t, rejected, reason)
			require.Len(t, unmatched, 1)
		})
	})
}

func TestClient_CompositeMTI(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		spec := &iso8583.MessageSpec{
			Name: "ISO header followed by MTI",
			Fields: map[int]field.Field{
				0: field.NewComposite(&field.Spec{
					Length: 16,
					Pref:   prefix.ASCII.Fixed,
					Tag:    &field.TagSpec{Sort: sort.Strings},
					Subfields: map[string]field.Field{
						"1": field.NewString(&field.Spec{Length: 12, Enc: encoding.ASCII, Pref: prefix.ASCII.Fixed}),
						"2": testSpec.Fields[0],
					},
				}),
				1:  testSpec.Fields[1],
				11: testSpec.Fields[11],
			},
		}
		inbound := make(chan *iso8583.Message, 2)
		c, peer := newPipeClient(t, spec, connection.SendTimeout(time.Second),
			connection.SetMTIPath("0.2"),
			connection.InboundMessageHandler(func(_ *connection.Connection, msg *iso8583.Message) { inbound <- msg }),
		)
		msg := iso8583.NewMessage(spec)
		require.NoError(t, msg.Field(0, "ISO0060000200800"))
		require.NoError(t, msg.Field(11, "000001"))
		request, result := sendOverPipe(t, c, peer, msg)

		// An incoming request with the same STAN must not resolve Send.
		wire := &messageIO{Spec: spec}
		require.NoError(t, wire.WriteMessage(peer, request))
		require.NoError(t, request.Field(0, "ISO0060000200810"))
		require.NoError(t, wire.WriteMessage(peer, request))
		got := <-result
		require.NoError(t, got.err)
		mti, err := got.reply.GetMTI()
		require.NoError(t, err)
		require.Equal(t, "ISO0060000200810", mti)
		synctest.Wait()
		require.Len(t, inbound, 1)
	})
}

func TestClient_PeerEOF(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{"between messages", nil, io.EOF},
		{"partial header", []byte{0}, io.ErrUnexpectedEOF},
		{"missing body", []byte{0, 2}, io.ErrUnexpectedEOF},
		{"partial body", []byte{0, 2, 1}, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				errs := make(chan error, 1)
				_, peer := newPipeClient(t, testSpec, connection.ErrorHandler(func(err error) { errs <- err }))
				if len(tc.data) > 0 {
					_, err := peer.Write(tc.data)
					require.NoError(t, err)
				}
				require.NoError(t, peer.Close())
				synctest.Wait()
				require.Len(t, errs, 1)
				require.ErrorIs(t, <-errs, tc.want)
			})
		})
	}
}

func TestClient_Options(t *testing.T) {
	t.Run("ErrorHandler is called when connection is closed", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength)
		require.NoError(t, err)

		var callsCounter int32

		errorHandler := func(err error) {
			atomic.AddInt32(&callsCounter, 1)
		}
		c.SetOptions(connection.ErrorHandler(errorHandler))

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()
		require.Equal(t, int32(0), atomic.LoadInt32(&callsCounter))

		// let's wait for server and client to connect
		// before we close the server
		time.Sleep(100 * time.Millisecond)

		// when we close server
		server.Close()

		// then errorHandler should be called at least once
		require.Eventually(t, func() bool {
			return atomic.LoadInt32(&callsCounter) > 0
		}, 500*time.Millisecond, 50*time.Millisecond, "error handler was never called")
	})

	t.Run("ClosedHandler is called when connection is closed", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.SendTimeout(500*time.Millisecond))
		require.NoError(t, err)

		// to avoid data race with `isClosedHandlerCalled` when
		// handling conn closed and checking it in the
		// require.Eventually
		var m sync.Mutex
		var isClosedHandlerCalled bool
		var callsCounter int
		closedHandler := func(c *connection.Connection) {
			m.Lock()
			isClosedHandlerCalled = true
			callsCounter += 1
			m.Unlock()
		}
		c.SetOptions(connection.ConnectionClosedHandler(closedHandler))

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// trigger server to close connection
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:          field.NewStringValue("0800"),
			TestCaseCode: field.NewStringValue(TestCaseCloseConnection),
			STAN:         field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		// we can get reply or connection can be closed here too
		_, err = c.Send(message)
		if err != nil && !errors.Is(err, connection.ErrConnectionClosed) {
			require.NoError(t, err)
		}

		require.Eventually(t, func() bool {
			m.Lock()
			defer m.Unlock()

			return isClosedHandlerCalled
		}, 200*time.Millisecond, 10*time.Millisecond)

		require.Equal(t, 1, callsCounter)
	})

	t.Run("ConnectionEstablishedHandler is called when connection is connected", func(t *testing.T) {
		server, err := NewTestServer()
		require.NoError(t, err)
		defer server.Close()

		c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength, connection.SendTimeout(500*time.Millisecond))
		require.NoError(t, err)

		// to avoid data race with `isClosedHandlerCalled` when
		// handling conn closed and checking it in the
		// require.Eventually
		var m sync.Mutex
		var isConnectedHandlerCalled bool
		var callsCounter int
		connectedHandler := func(c *connection.Connection) {
			m.Lock()
			isConnectedHandlerCalled = true
			callsCounter += 1
			m.Unlock()
		}
		c.SetOptions(connection.ConnectionEstablishedHandler(connectedHandler))

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		require.Eventually(t, func() bool {
			m.Lock()
			defer m.Unlock()

			return isConnectedHandlerCalled
		}, 200*time.Millisecond, 10*time.Millisecond)

		require.Equal(t, 1, callsCounter)
	})
}

func TestClientWithMessageReaderAndWriter(t *testing.T) {
	server, err := NewTestServer()
	require.NoError(t, err)
	defer server.Close()

	// create client with custom message reader and writer
	msgIO := &messageIO{Spec: testSpec}

	t.Run("send and receive iso 8583 message", func(t *testing.T) {
		c, err := connection.New(server.Addr, nil, nil, nil,
			connection.SetMessageReader(msgIO),
			connection.SetMessageWriter(msgIO),
			connection.ErrorHandler(func(err error) {
				require.NoError(t, err)
			}),
		)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)

		// network management message
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:  field.NewStringValue("0800"),
			STAN: field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		// we can send iso message to the server
		response, err := c.Send(message)
		require.NoError(t, err)
		time.Sleep(1 * time.Second)

		mti, err := response.GetMTI()
		require.NoError(t, err)
		require.Equal(t, "0810", mti)

		require.NoError(t, c.Close())
	})

	t.Run("continue to read messages if message reader returns nil message and nil error", func(t *testing.T) {
		// skipMessage is used to skip first message
		skipMessage := &atomic.Bool{}
		messagesReceived := &atomic.Int32{}

		// create connection with custom message reader so we can
		// control what message is returned. msgReader will return nil
		// message and nil error for the first message and return real
		// message for the second message
		msgReader := &messageReader{
			MessageReader: func(r io.Reader) (*iso8583.Message, error) {
				msg, err := msgIO.ReadMessage(r)
				if err != nil {
					return nil, err
				}

				messagesReceived.Add(1)

				if skipMessage.Load() {
					return nil, nil
				}

				return msg, nil
			},
		}

		c, err := connection.New(server.Addr, nil, nil, nil,
			connection.SetMessageReader(connection.MessageReader(msgReader)),
			connection.SetMessageWriter(msgIO),
			connection.ErrorHandler(func(err error) {
				require.NoError(t, err)
			}),
			connection.SendTimeout(500*time.Millisecond),
		)
		require.NoError(t, err)

		err = c.Connect()
		require.NoError(t, err)
		defer c.Close()

		// set skipMessage to true so readMessage will return nil message
		skipMessage.Store(true)

		// send first message
		message := iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:  field.NewStringValue("0800"),
			STAN: field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		// this message will timeout because we are skipping its reply
		_, err = c.Send(message)
		require.ErrorIs(t, err, connection.ErrSendTimeout)

		// set skipMessage to false to read message as usual
		skipMessage.Store(false)

		message = iso8583.NewMessage(testSpec)
		err = message.Marshal(baseFields{
			MTI:  field.NewStringValue("0800"),
			STAN: field.NewStringValue(getSTAN()),
		})
		require.NoError(t, err)

		_, err = c.Send(message)
		require.NoError(t, err)

		// we should receive two replies even if first message was
		// skipped
		require.Equal(t, int32(2), messagesReceived.Load())
	})
}

// messageIO is a helper struct to read/write iso8583 messages from/to
// io.Reader/io.Writer
type messageIO struct {
	Spec *iso8583.MessageSpec
}

func (m *messageIO) ReadMessage(r io.Reader) (*iso8583.Message, error) {
	// read 2 bytes header
	h := &header{}
	err := binary.Read(r, binary.BigEndian, h)
	if err != nil {
		return nil, fmt.Errorf("failed to read message length: %w", err)
	}

	// read message
	rawMessage := make([]byte, h.Length)
	_, err = io.ReadFull(r, rawMessage)
	if err != nil {
		return nil, fmt.Errorf("failed to read message: %w", err)
	}

	// unpack message
	message := iso8583.NewMessage(m.Spec)
	err = message.Unpack(rawMessage)
	if err != nil {
		return nil, fmt.Errorf("failed to unpack message: %w", err)
	}

	return message, nil
}

func (m *messageIO) WriteMessage(w io.Writer, message *iso8583.Message) error {
	// pack message
	rawMessage, err := message.Pack()
	if err != nil {
		return fmt.Errorf("failed to pack message: %w", err)
	}

	// create header with message length
	if len(rawMessage) > math.MaxUint16 {
		return fmt.Errorf("message length is out of uint16 range: %d", len(rawMessage))
	}
	h := header{
		Length: uint16(len(rawMessage)), //nolint:gosec // disable G115 as it's a false positive
	}

	// write header
	err = binary.Write(w, binary.BigEndian, h)
	if err != nil {
		return fmt.Errorf("failed to write message length: %w", err)
	}

	// write message
	_, err = w.Write(rawMessage)
	if err != nil {
		return fmt.Errorf("failed to write message: %w", err)
	}

	return nil
}

// messageReader is a helper struct to read iso8583 messages from
// io.Reader with custom message reader that test can control
type messageReader struct {
	MessageReader func(r io.Reader) (*iso8583.Message, error)
}

func (r *messageReader) ReadMessage(reader io.Reader) (*iso8583.Message, error) {
	return r.MessageReader(reader)
}

// header is 2 bytes length of the message
type header struct {
	Length uint16
}

func TestConnection(t *testing.T) {
	t.Run("Status", func(t *testing.T) {
		c, err := connection.New("1.1.1.1", nil, nil, nil)

		require.NoError(t, err)
		require.Empty(t, c.Status())

		c.SetStatus(connection.StatusOnline)
		require.Equal(t, connection.StatusOnline, c.Status())
	})
}

type TrackingRWCloser struct {
	used atomic.Bool
}

func (m *TrackingRWCloser) Write(p []byte) (n int, err error) {
	m.used.Store(true)

	return 0, nil
}

func (m *TrackingRWCloser) Read(p []byte) (n int, err error) {
	return 0, nil
}

func (m *TrackingRWCloser) Close() error {
	return nil
}

func (m *TrackingRWCloser) Used() bool {
	return m.used.Load()
}

// interface guard
var _ io.ReadWriteCloser = (*TrackingRWCloser)(nil)

func TestClient_SetOptions(t *testing.T) {
	c, err := connection.New("", testSpec, readMessageLength, writeMessageLength)
	require.NoError(t, err)
	require.NotNil(t, c)

	require.Nil(t, c.Opts.PingHandler)
	require.Nil(t, c.Opts.InboundMessageHandler)
	require.Nil(t, c.Opts.TLSConfig)

	require.NoError(t, c.SetOptions(connection.InboundMessageHandler(func(c *connection.Connection, m *iso8583.Message) {})))
	require.NotNil(t, c.Opts.InboundMessageHandler)

	require.NoError(t, c.SetOptions(connection.PingHandler(func(c *connection.Connection) {})))
	require.NotNil(t, c.Opts.PingHandler)

	require.NoError(t, c.SetOptions(connection.RootCAs("./testdata/ca.crt")))
	require.NotNil(t, c.Opts.TLSConfig)
}

func BenchmarkParallel(b *testing.B) {
	server, err := NewTestServer()
	if err != nil {
		b.Fatal("starting test server: ", err)
	}

	c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength,
		connection.SendTimeout(500*time.Millisecond),
	)
	if err != nil {
		b.Fatal("creating client: ", err)
	}

	err = c.Connect()
	if err != nil {
		b.Fatal("connecting to the server: ", err)
	}

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			message := iso8583.NewMessage(testSpec)
			message.MTI("0800")
			message.Field(11, getSTAN())

			_, err := c.Send(message)
			if err != nil {
				b.Fatal("sending message: ", err)
			}
		}
	})

	err = c.Close()
	if err != nil {
		b.Fatal("closing client: ", err)
	}
	server.Close()
}

func BenchmarkProcess100(b *testing.B) { benchmarkProcess(100, b) }

func BenchmarkProcess1000(b *testing.B) { benchmarkProcess(1000, b) }

func BenchmarkProcess10000(b *testing.B) { benchmarkProcess(10000, b) }

func BenchmarkProcess100000(b *testing.B) { benchmarkProcess(100000, b) }

func benchmarkProcess(m int, b *testing.B) {
	server, err := NewTestServer()
	if err != nil {
		b.Fatal("starting test server: ", err)
	}

	c, err := connection.New(server.Addr, testSpec, readMessageLength, writeMessageLength,
		connection.SendTimeout(500*time.Millisecond),
	)
	if err != nil {
		b.Fatal("creating client: ", err)
	}

	err = c.Connect()
	if err != nil {
		b.Fatal("connecting to the server: ", err)
	}

	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		processMessages(b, m, c)
	}

	err = c.Close()
	if err != nil {
		b.Fatal("closing client: ", err)
	}
	server.Close()
}

// send/receive m messages
func processMessages(b *testing.B, m int, c *connection.Connection) {
	var wg sync.WaitGroup
	var gerr error

	for i := 0; i < m; i++ {
		wg.Add(1)
		go func() {
			defer func() {
				wg.Done()
			}()

			message := iso8583.NewMessage(testSpec)
			message.MTI("0800")
			message.Field(11, getSTAN())

			_, err := c.Send(message)
			if err != nil {
				gerr = err
				return
			}
		}()
	}

	wg.Wait()
	if gerr != nil {
		b.Fatal("sending message: ", gerr)
	}
}
