package jsonrpc2

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRPCServer_handleSpan_InvalidMembers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		want error
		name string
		raw  string
	}{
		{ErrWrongProtocolVersion, "missing jsonrpc without id", `{"method":"x"}`},
		{ErrWrongProtocolVersion, "wrong jsonrpc string", `{"jsonrpc":"1.0","method":"x","id":1}`},
		{ErrWrongProtocolVersion, "numeric jsonrpc", `{"jsonrpc":2.0,"method":"x","id":1}`},
		{ErrWrongProtocolVersion, "null jsonrpc", `{"jsonrpc":null,"method":"x","id":1}`},
		{errRequestMethodString, "missing method", `{"jsonrpc":"2.0","id":1}`},
		{errRequestMethodString, "null method", `{"jsonrpc":"2.0","method":null,"id":1}`},
		{errRequestVersion, "folded jsonrpc", `{"JSONRPC":"2.0","method":"x","id":1}`},
		{errRequestMethodString, "folded method", `{"jsonrpc":"2.0","Method":"x","id":1}`},
		{errRequestVersion, "long s in jsonrpc", `{"jſonrpc":"2.0","method":"x","id":1}`},
		{errRequestMethodString, "escaped folded method", `{"jsonrpc":"2.0","\u004dethod":"x","id":1}`},
		{errDuplicateRequestMember, "last method is null", `{"jsonrpc":"2.0","method":"x","method":null,"id":1}`},
		{errDuplicateRequestMember, "last method is string", `{"jsonrpc":"2.0","method":null,"method":"last","id":1}`},
		{errDuplicateRequestMember, "duplicate string", `{"jsonrpc":"2.0","method":"first","method":"last","id":1}`},
		{errRequestMethodString, "empty method", `{"jsonrpc":"2.0","method":"","id":1}`},
		{errInvalidParamDecode, "bad params", `{"jsonrpc":"2.0","method":"x","params":0,"id":1}`},
		{errInvalidIDType, "bad id", `{"jsonrpc":"2.0","method":"x","id":true}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			called := false
			server := NewStreamServer(nil, NewFuncHandler(func(context.Context, *Request) (any, error) {
				called = true
				return true, nil
			}))

			var callbackErr error

			callbackCalls := 0
			server.Callbacks.OnDecodingError = func(_ context.Context, raw json.RawMessage, err error) {
				callbackCalls++
				callbackErr = err

				assert.Equal(t, tt.raw, string(raw), "OnDecodingError raw request")
				assert.False(t, called, "handler called before OnDecodingError")
			}

			msg, err := scan([]byte(tt.raw), nil, 0)
			require.NoError(t, err)
			require.Len(t, msg.spans, 1)
			response, ok := server.handleSpan(t.Context(), msg.raw, &msg.spans[0], false).(*Response)
			assert.False(t, called, "handleSpan(%s) called handler", tt.raw)
			assert.Equal(t, 1, callbackCalls, "handleSpan(%s) callback calls", tt.raw)
			assert.ErrorIs(t, callbackErr, ErrDecoding, "handleSpan(%s)", tt.raw)
			assert.ErrorIs(t, callbackErr, tt.want, "handleSpan(%s)", tt.raw)

			require.True(t, ok, "handleSpan(%s) did not return a response", tt.raw)
			require.Error(t, callbackErr)
			assert.True(t, response.ID.IsNull(), "handleSpan(%s) response ID", tt.raw)
			assert.Equal(t, ErrInvalidRequest.WithData(callbackErr.Error()), response.Error, "handleSpan(%s)", tt.raw)
		})
	}
}

func TestRPCServer_handleSpan_ValidMembers(t *testing.T) {
	t.Parallel()

	tests := []struct{ name, raw, method string }{
		{"folded params", `{"jsonrpc":"2.0","method":"x","Params":[],"id":1}`, "x"},
		{"folded id beside exact id", `{"jsonrpc":"2.0","method":"x","Id":2,"id":1}`, "x"},
		{"long s in params", `{"jsonrpc":"2.0","method":"x","paramſ":[],"id":1}`, "x"},
		{"folded duplicate method", `{"jsonrpc":"2.0","method":"safe","Method":"evil","id":1}`, "safe"},
		{"exact escaped members", `{"j\u0073onrpc":"2.0","m\u0065thod":"x","i\u0064":1}`, "x"},
		{"unknown member", `{"jsonrpc":"2.0","meta":{"JSONRPC":"ignore"},"method":"x","id":1}`, "x"},
		{"nested members and escaped string", `{"params":{"Method":["}", "\"{", "\\"],"ID":2},"method":"x","jsonrpc":"2.0","id":1}`, "x"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			called := false
			server := NewStreamServer(nil, NewFuncHandler(func(_ context.Context, req *Request) (any, error) {
				called = true

				assert.Equal(t, tt.method, req.Method, "handleSpan(%s) method", tt.raw)

				if tt.name == "folded params" || tt.name == "long s in params" {
					assert.True(t, req.Params.IsZero())
				}

				return true, nil
			}))
			server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) {
				t.Errorf("handleSpan(%s) decoding error: %v", tt.raw, err)
			}

			msg, err := scan([]byte(tt.raw), nil, 0)
			require.NoError(t, err)
			require.Len(t, msg.spans, 1)
			response, ok := server.handleSpan(t.Context(), msg.raw, &msg.spans[0], false).(*Response)
			assert.True(t, called, "handleSpan(%s) did not call handler", tt.raw)
			require.True(t, ok, "handleSpan(%s) did not return a response", tt.raw)
			assert.True(t, response.Error.IsZero(), "handleSpan(%s) error: %v", tt.raw, response.Error)
			assert.Equal(t, NewID(json.Number("1")), response.ID, "handleSpan(%s) response ID", tt.raw)
		})
	}
}

func TestRPCServer_FoldedIDDoesNotProduceReply(t *testing.T) {
	var (
		output bytes.Buffer
		calls  atomic.Int32
	)

	server := NewStreamServer(serverTestStream{strings.NewReader(`{"jsonrpc":"2.0","method":"ping","Id":1}`), &output}, countingPingHandler(&calls))
	server.NoRoutines = true

	assert.ErrorIs(t, server.Run(t.Context()), io.EOF)
	assert.EqualValues(t, 1, calls.Load())
	assert.Empty(t, output.String())
}
