package connection

import (
	"errors"
	"fmt"

	"github.com/moov-io/iso8583"
)

// RequestIDGenerator generates the same ID for a request and its response.
// The ID must be unique among pending requests on a connection.
//
// GenerateRequestID must be safe for concurrent use and must not block or
// call back into the connection. The read loop calls it synchronously for
// each response before reading the next message.
type RequestIDGenerator interface {
	GenerateRequestID(msg *iso8583.Message) (string, error)
}

// defaultRequestIDGenerator is the default implementation of RequestIDGenerator
// that uses the STAN (field 11) of the message as the request ID.
type defaultRequestIDGenerator struct{}

func (d *defaultRequestIDGenerator) GenerateRequestID(message *iso8583.Message) (string, error) {
	if message == nil {
		return "", fmt.Errorf("message required")
	}

	stan, err := message.GetString(11)
	if err != nil {
		return "", fmt.Errorf("getting STAN (field 11) of the message: %w", err)
	}

	if stan == "" {
		return "", errors.New("STAN is missing")
	}

	return stan, nil
}
