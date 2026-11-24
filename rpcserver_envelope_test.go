package jsonrpc2

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRPCServer_handleRequest_InvalidMembers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		want error
		name string
		raw  string
	}{
		{ErrWrongProtocolVersion, "missing jsonrpc without id", `{"method":"x"}`},
		{ErrWrongProtocolVersion, "wrong jsonrpc string", `{"jsonrpc":"1.0","method":"x","id":1}`},
		{ErrDecoding, "numeric jsonrpc", `{"jsonrpc":2.0,"method":"x","id":1}`},
		{ErrWrongProtocolVersion, "null jsonrpc", `{"jsonrpc":null,"method":"x","id":1}`},
		{errRequestMethodString, "missing method", `{"jsonrpc":"2.0","id":1}`},
		{errRequestMethodString, "null method", `{"jsonrpc":"2.0","method":null,"id":1}`},
		{errRequestMemberCase, "folded jsonrpc", `{"JSONRPC":"2.0","method":"x","id":1}`},
		{errRequestMemberCase, "folded method", `{"jsonrpc":"2.0","Method":"x","id":1}`},
		{errRequestMemberCase, "folded params", `{"jsonrpc":"2.0","method":"x","Params":[],"id":1}`},
		{errRequestMemberCase, "folded id", `{"jsonrpc":"2.0","method":"x","Id":1}`},
		{errRequestMemberCase, "long s in jsonrpc", `{"jſonrpc":"2.0","method":"x","id":1}`},
		{errRequestMemberCase, "long s in params", `{"jsonrpc":"2.0","method":"x","paramſ":[],"id":1}`},
		{errRequestMemberCase, "folded duplicate method", `{"jsonrpc":"2.0","method":"safe","Method":"evil","id":1}`},
		{errRequestMemberCase, "escaped folded method", `{"jsonrpc":"2.0","\u004dethod":"x","id":1}`},
		{errRequestMethodString, "last method is null", `{"jsonrpc":"2.0","method":"x","method":null,"id":1}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			called := false
			server := NewStreamServer(new(StreamDecoder), nil, NewFuncHandler(func(context.Context, *Request) (any, error) {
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

			response, ok := server.handleRequest(t.Context(), json.RawMessage(tt.raw)).(*Response)
			assert.False(t, called, "handleRequest(%s) called handler", tt.raw)
			assert.Equal(t, 1, callbackCalls, "handleRequest(%s) callback calls", tt.raw)
			assert.ErrorIs(t, callbackErr, ErrDecoding, "handleRequest(%s)", tt.raw)
			assert.ErrorIs(t, callbackErr, tt.want, "handleRequest(%s)", tt.raw)

			require.True(t, ok, "handleRequest(%s) did not return a response", tt.raw)
			require.Error(t, callbackErr)
			assert.True(t, response.ID.IsNull(), "handleRequest(%s) response ID", tt.raw)
			assert.Equal(t, ErrInvalidRequest.WithData(callbackErr.Error()), response.Error, "handleRequest(%s)", tt.raw)
		})
	}
}

type versionOmittingDecoder struct {
	PacketDecoder
}

func (versionOmittingDecoder) Unmarshal(_ []byte, target any) error {
	req, ok := target.(*Request)
	if !ok {
		return ErrDecoding
	}

	req.Method = "x"
	req.ID = NewID(json.Number("1"))

	return nil
}

func TestRPCServer_handleRequest_UnsetDecodedVersion(t *testing.T) {
	t.Parallel()

	const raw = `{"jsonrpc":"2.0","method":"x","id":1}`

	called := false
	server := NewPacketServer(versionOmittingDecoder{}, nil, NewFuncHandler(func(context.Context, *Request) (any, error) {
		called = true
		return true, nil
	}))

	var callbackErr error

	server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) {
		callbackErr = err
	}

	response, ok := server.handleRequest(t.Context(), json.RawMessage(raw)).(*Response)
	assert.False(t, called, "handleRequest(%s) called handler", raw)
	assert.ErrorIs(t, callbackErr, ErrWrongProtocolVersion, "handleRequest(%s) callback error", raw)

	require.True(t, ok, "handleRequest(%s) did not return a response", raw)
	assert.True(t, response.ID.IsNull(), "handleRequest(%s) response ID", raw)
	assert.ErrorIs(t, response.Error, ErrInvalidRequest, "handleRequest(%s) response error", raw)
}

func TestRPCServer_handleRequest_ValidMembers(t *testing.T) {
	t.Parallel()

	tests := []struct{ name, raw, method string }{
		{"empty method", `{"jsonrpc":"2.0","method":"","id":1}`, ""},
		{"exact escaped members", `{"j\u0073onrpc":"2.0","m\u0065thod":"x","i\u0064":1}`, "x"},
		{"unknown member", `{"jsonrpc":"2.0","meta":{"JSONRPC":"ignore"},"method":"x","id":1}`, "x"},
		{"nested members and escaped string", `{"params":{"Method":["}", "\"{", "\\"],"ID":2},"method":"x","jsonrpc":"2.0","id":1}`, "x"},
		{"last method is string", `{"jsonrpc":"2.0","method":null,"method":"last","id":1}`, "last"},
		{"last duplicate string wins", `{"jsonrpc":"2.0","method":"first","method":"last","id":1}`, "last"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			called := false
			server := NewStreamServer(new(StreamDecoder), nil, NewFuncHandler(func(_ context.Context, req *Request) (any, error) {
				called = true

				assert.Equal(t, tt.method, req.Method, "handleRequest(%s) method", tt.raw)

				return true, nil
			}))
			server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) {
				t.Errorf("handleRequest(%s) decoding error: %v", tt.raw, err)
			}

			response, ok := server.handleRequest(t.Context(), json.RawMessage(tt.raw)).(*Response)
			assert.True(t, called, "handleRequest(%s) did not call handler", tt.raw)
			require.True(t, ok, "handleRequest(%s) did not return a response", tt.raw)
			assert.True(t, response.Error.IsZero(), "handleRequest(%s) error: %v", tt.raw, response.Error)
			assert.Equal(t, NewID(json.Number("1")), response.ID, "handleRequest(%s) response ID", tt.raw)
		})
	}
}
