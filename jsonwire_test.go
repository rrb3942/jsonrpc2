package jsonrpc2

import (
	jsonv2 "encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWireOmitZero(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		value any
		want  string
	}{
		{new(Request), `{"jsonrpc":"2.0","method":""}`},
		{new(Request{Params: NewParamsArray([]int(nil))}), `{"jsonrpc":"2.0","method":"","params":[]}`},
		{new(Request{Params: NewParamsObject(map[string]int(nil))}), `{"jsonrpc":"2.0","method":"","params":{}}`},
		{new(Response), `{"jsonrpc":"2.0","id":null}`},
		{NewResponseWithResult("x", ""), `{"jsonrpc":"2.0","result":"","id":"x"}`},
		{NewResponseWithResult("x", nil), `{"jsonrpc":"2.0","result":null,"id":"x"}`},
		{NewResponseWithError("x", NewError(100, "message")), `{"jsonrpc":"2.0","error":{"code":100,"message":"message"},"id":"x"}`},
		{NewResponseWithError("x", NewErrorWithData(100, "message", "")), `{"jsonrpc":"2.0","error":{"code":100,"message":"message","data":""},"id":"x"}`},
	} {
		got, err := jsonv2.Marshal(tt.value)
		require.NoError(t, err, "marshal %+v", tt.value)
		assert.JSONEq(t, tt.want, string(got), "marshal %+v", tt.value)
	}
}
