package main

import (
	"bytes"
	"testing"

	"github.com/moov-io/iso8583/specs"
	"github.com/stretchr/testify/require"
)

func TestRun(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, run(&out))

	require.Equal(t, `signed on: 1
echo tests: 1
signed on after sign-off: 0
idle connection closed by the server
`, out.String())
}

func TestSpecField70(t *testing.T) {
	spec := newSpec()

	message, err := newNetworkMessage(spec, "000001", codeSignOn)
	require.NoError(t, err)

	// the value keeps its leading zeros
	got, err := message.GetString(70)
	require.NoError(t, err)
	require.Equal(t, "001", got)

	// the shared spec does not define field 70 and is not changed
	_, ok := specs.Spec87ASCII.Fields[70]
	require.False(t, ok)
}
