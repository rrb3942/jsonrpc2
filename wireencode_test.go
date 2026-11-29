package jsonrpc2

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAppendResponseMatchesJSON(t *testing.T) {
	success := NewResponseWithResult(int64(42), "ok")
	raw := NewResponseWithResult("quote\"<", json.RawMessage(`{ "data": "<b>" }`))
	errReply := NewResponseWithError("err", ErrInternalError.WithData(map[string]string{"value": "<&>"}))
	nullID := NewResponseError(ErrParseError)
	nullResult := NewResponseWithResult("null", nil)
	number := &Response{ID: NewID(json.Number("1.1e+7")), Result: NewResult(true)}

	rawResponse := RawResponse(`{ "jsonrpc": "2.0", "result": "<", "id": "raw" }`)
	for _, tt := range []struct {
		value    any
		name     string
		verbatim bool
	}{
		{name: "success", value: success, verbatim: false},
		{name: "error data", value: errReply, verbatim: false},
		{name: "null id", value: nullID, verbatim: false},
		{name: "nil result", value: nullResult, verbatim: false},
		{name: "number id", value: number, verbatim: false},
		{name: "raw result and string id", value: raw, verbatim: true},
		{name: "raw response", value: rawResponse, verbatim: true},
		{name: "batch", value: []any{success, errReply, nullID, nullResult, number, raw, json.RawMessage(rawResponse)}, verbatim: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wantValue := tt.value
			if value, ok := tt.value.(RawResponse); ok {
				wantValue = json.RawMessage(value)
			}

			want, err := jsonv2.Marshal(wantValue, jsontext.AllowDuplicateNames(true))
			require.NoError(t, err)
			got, err := appendResponse(nil, tt.value)
			require.NoError(t, err)

			if tt.verbatim {
				assert.JSONEq(t, string(want), string(got))
			} else {
				assert.Equal(t, want, got)
			}
		})
	}
}

func TestResponseWriterCopiesRaw(t *testing.T) {
	var output bytes.Buffer

	server := NewStreamServer(&serverTestStream{Writer: &output}, nil)
	original := json.RawMessage(`{ "jsonrpc": "2.0", "result": 1, "id": 2 }`)
	require.NoError(t, server.writeResponse(t.Context(), original, nil))
	require.NoError(t, server.writeResponse(t.Context(), NewResponseWithResult(int64(1), "next"), nil))
	assert.Equal(t, `{ "jsonrpc": "2.0", "result": 1, "id": 2 }`, string(original))
	assert.Contains(t, output.String(), string(original)+"\n")
}
