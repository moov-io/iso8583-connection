// A client and a server that show sign-on, echo, idle timeout and shutdown.
//
// The server handles 0800 network management messages. Field 70 holds the
// network management information code, so the example adds field 70 to a copy
// of specs.Spec87ASCII, which does not define it.
//
//	go run ./examples/server
package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"sync/atomic"
	"time"

	"github.com/moov-io/iso8583"
	connection "github.com/moov-io/iso8583-connection"
	"github.com/moov-io/iso8583-connection/examples"
	"github.com/moov-io/iso8583-connection/server"
	"github.com/moov-io/iso8583/encoding"
	"github.com/moov-io/iso8583/field"
	"github.com/moov-io/iso8583/prefix"
	"github.com/moov-io/iso8583/specs"
)

// Network management information codes (field 70).
const (
	codeSignOn   = "001"
	codeSignOff  = "002"
	codeEchoTest = "301"
)

// idleTimeout is the time without inbound messages after which the server
// closes a connection.
const idleTimeout = time.Second

func main() {
	if err := run(os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// newSpec returns a copy of specs.Spec87ASCII that also defines field 70.
// The field is a string of 3 characters with no padding, so GetString(70)
// returns "001" and not "1".
func newSpec() *iso8583.MessageSpec {
	fields := maps.Clone(specs.Spec87ASCII.Fields)
	fields[70] = field.NewString(&field.Spec{
		Length:      3,
		Description: "Network Management Information Code",
		Enc:         encoding.ASCII,
		Pref:        prefix.ASCII.Fixed,
	})

	return &iso8583.MessageSpec{
		Name:   "ISO 8583 v1987 ASCII with field 70",
		Fields: fields,
	}
}

// newNetworkMessage creates a 0800 message with a STAN and a network
// management information code.
func newNetworkMessage(spec *iso8583.MessageSpec, stan, code string) (*iso8583.Message, error) {
	message := iso8583.NewMessage(spec)
	message.MTI("0800")
	if err := message.Field(11, stan); err != nil {
		return nil, fmt.Errorf("setting STAN: %w", err)
	}
	if err := message.Field(70, code); err != nil {
		return nil, fmt.Errorf("setting network management code: %w", err)
	}
	return message, nil
}

func run(out io.Writer) error {
	spec := newSpec()

	var (
		signedOn atomic.Int32
		echoes   atomic.Int32
	)

	// The server handles the 0800 messages. Without this handler the server
	// drops each inbound message, and the client gets a send timeout.
	inboundHandler := func(c *connection.Connection, message *iso8583.Message) {
		code, err := message.GetString(70)
		if err != nil {
			log.Printf("getting field 70: %v", err)
			return
		}

		switch code {
		case codeSignOn:
			signedOn.Add(1)
		case codeEchoTest:
			echoes.Add(1)
		case codeSignOff:
			signedOn.Add(-1)
		}

		// Reply with the same fields, but with the response MTI.
		message.MTI("0810")
		if err := c.Reply(message); err != nil {
			log.Printf("reply: %v", err)
		}
	}

	// The server closes a connection when no message arrives within
	// idleTimeout. Without the ReadTimeoutHandler, nothing happens
	// when the timeout passes.
	readTimeoutHandler := func(c *connection.Connection) {
		if err := c.Close(); err != nil {
			log.Printf("closing idle connection: %v", err)
		}
	}

	// A peer that closes its connection is reported as an io.EOF error.
	// This is not a failure, so the example does not log it.
	errorHandler := func(err error) {
		if errors.Is(err, io.EOF) {
			return
		}
		log.Printf("server connection error: %v", err)
	}

	srv := server.New(spec, examples.ReadMessageLength, examples.WriteMessageLength,
		connection.InboundMessageHandler(inboundHandler),
		connection.ReadTimeout(idleTimeout),
		connection.ReadTimeoutHandler(readTimeoutHandler),
		connection.ErrorHandler(errorHandler),
	)

	// "127.0.0.1:" lets the system choose a free port. Read it from srv.Addr.
	if err := srv.Start("127.0.0.1:"); err != nil {
		return fmt.Errorf("starting server: %w", err)
	}
	// Close closes the listener and all connections.
	defer srv.Close()

	// First client: sign on, send an echo test, sign off.
	c, err := connection.New(srv.Addr, spec, examples.ReadMessageLength, examples.WriteMessageLength,
		connection.SendTimeout(time.Second),
		connection.OnConnect(func(c *connection.Connection) error {
			return sendNetworkMessage(c, spec, "000001", codeSignOn)
		}),
		connection.OnClose(func(c *connection.Connection) error {
			return sendNetworkMessage(c, spec, "000003", codeSignOff)
		}),
	)
	if err != nil {
		return fmt.Errorf("creating connection: %w", err)
	}
	if err := c.Connect(); err != nil {
		return fmt.Errorf("connecting: %w", err)
	}
	if _, err := fmt.Fprintf(out, "signed on: %d\n", signedOn.Load()); err != nil {
		return fmt.Errorf("writing output: %w", err)
	}

	if err := sendNetworkMessage(c, spec, "000002", codeEchoTest); err != nil {
		return fmt.Errorf("echo test: %w", err)
	}
	if _, err := fmt.Fprintf(out, "echo tests: %d\n", echoes.Load()); err != nil {
		return fmt.Errorf("writing output: %w", err)
	}

	// Close sends the sign-off message (OnClose) and then closes the connection.
	if err := c.Close(); err != nil {
		return fmt.Errorf("closing connection: %w", err)
	}
	if _, err := fmt.Fprintf(out, "signed on after sign-off: %d\n", signedOn.Load()); err != nil {
		return fmt.Errorf("writing output: %w", err)
	}

	// Second client: connect and stay idle. The server closes the connection.
	idle, err := connection.New(srv.Addr, spec, examples.ReadMessageLength, examples.WriteMessageLength)
	if err != nil {
		return fmt.Errorf("creating idle connection: %w", err)
	}
	if err := idle.Connect(); err != nil {
		return fmt.Errorf("connecting idle connection: %w", err)
	}
	select {
	case <-idle.Done():
		if _, err := fmt.Fprintln(out, "idle connection closed by the server"); err != nil {
			return fmt.Errorf("writing output: %w", err)
		}
	case <-time.After(10 * idleTimeout):
		return errors.New("the server did not close the idle connection")
	}

	return nil
}

// sendNetworkMessage sends a 0800 message and checks that the response is a
// 0810 message with the same network management information code.
func sendNetworkMessage(c *connection.Connection, spec *iso8583.MessageSpec, stan, code string) error {
	message, err := newNetworkMessage(spec, stan, code)
	if err != nil {
		return err
	}

	response, err := c.Send(message)
	if err != nil {
		return fmt.Errorf("sending message: %w", err)
	}

	mti, err := response.GetMTI()
	if err != nil {
		return fmt.Errorf("getting MTI: %w", err)
	}
	got, err := response.GetString(70)
	if err != nil {
		return fmt.Errorf("getting field 70: %w", err)
	}
	if mti != "0810" || got != code {
		return fmt.Errorf("unexpected response: MTI=%s field 70=%s", mti, got)
	}
	return nil
}
