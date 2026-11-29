package jsonrpc2

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAppendRequestMatchesJSON(t *testing.T) {
	request := NewRequestWithParams(int64(1), "m<&>", NewParamsRaw(json.RawMessage(`{ "key": "<value>" }`)))
	other := NewRequestWithParams("str\"", "named", NewParamsArray([]int{1, 2}))
	nullID := &Request{Method: "null", ID: NewNullID()}
	notification := NewNotificationWithParams("notify", NewParamsObject(map[string]int{"id": 7}))

	raw := json.RawMessage(`{ "jsonrpc":"2.0", "method":"raw", "id":3 }`)
	for _, input := range []any{request, other, nullID, NewRequest(int64(1), "ping"), notification, NewNotification("notify"), Batch[*Request]{request, other}, Batch[*Notification]{notification}, Batch[*Request](nil), Batch[*Notification](nil), raw} {
		want, err := jsonv2.Marshal(input, jsontext.AllowDuplicateNames(true))
		require.NoError(t, err)
		got, err := appendRequest(nil, input)
		require.NoError(t, err)
		assert.JSONEq(t, string(want), string(got))
	}
}

func TestResponseFrameAfterTypeError(t *testing.T) {
	input := bytes.NewBufferString(`{"jsonrpc":"2.0","id":true,"result":1}{"jsonrpc":"2.0","id":1,"result":{"a":1}}`)
	client := NewTransportClientIO(&serverTestStream{Reader: input, Writer: new(bytes.Buffer)})
	req := NewRequest(int64(1), "probe")
	_, err := client.Call(t.Context(), req)
	assert.ErrorIs(t, err, ErrDecoding)
	reply, err := client.Call(t.Context(), req)
	require.NoError(t, err)
	assert.JSONEq(t, `{"a":1}`, string(reply.Result.RawMessage()))
}

func TestClientResponseShapes(t *testing.T) {
	const good = `{"jsonrpc":"2.0","id":1,"result":{"value":9}}`

	for _, tt := range []struct {
		cause error
		name  string
		body  string
		batch bool
	}{
		{name: "non-object", body: "null", cause: errResponseObject},
		{name: "non-object element", body: "[" + good + ",42]", cause: errResponseObject, batch: true},
		{name: "array to Call", body: "[" + good + "]", cause: errResponseArray},
		{name: "non-object error", body: `{"error":[]}`, cause: errResponseMember},
		{name: "non-int error code", body: `{"error":{"code":"-100"}}`, cause: errResponseMember},
		{name: "non-string error message", body: `{"error":{"message":[]}}`, cause: errResponseMember},
		{name: "wrong version", body: `{"jsonrpc":"1.0"}`, cause: ErrWrongProtocolVersion},
		{name: "bad id", body: `{"id":true}`, cause: errInvalidIDType},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Follow the invalid frame with a valid response to exercise recovery.
			client := NewTransportClientIO(serverTestStream{strings.NewReader(tt.body + " " + good), io.Discard})
			req := NewRequest(int64(1), "ping")

			var err error

			if tt.batch {
				_, err = client.CallBatch(t.Context(), Batch[*Request]{req})
			} else {
				_, err = client.Call(t.Context(), req)
			}

			assert.ErrorIs(t, err, tt.cause)
			assert.ErrorIs(t, err, ErrDecoding)

			reply, err := client.Call(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, json.RawMessage(`{"value":9}`), reply.Result.RawMessage())
		})
	}
}

func TestReadClientResponses(t *testing.T) {
	const (
		success = `{"jsonrpc":"2.0","id":1,"result":{"value":9}}`
		failure = `{"jsonrpc":"2.0","id":"bad","error":{"code":-32602,"message":"invalid","data":{"arg":2}}}`
	)

	for _, tt := range []struct {
		name  string
		body  string
		want  int
		batch bool
	}{
		{"single", success, 1, false},
		{"single answering batch", success, 1, true},
		{"batch", "[" + success + "," + failure + "]", 2, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var dec jsontext.Decoder

			resetJSONDecoder(&dec, strings.NewReader(tt.body))
			got, err := readResponses(&dec, tt.batch, 2)
			require.NoError(t, err)
			require.Len(t, got, tt.want)
			assert.True(t, got[0].Jsonrpc.IsValid())
			assert.Equal(t, NewID(json.Number("1")), got[0].ID)
			assert.Equal(t, json.RawMessage(`{"value":9}`), got[0].Result.RawMessage())

			if tt.want == 2 {
				assert.Equal(t, NewID("bad"), got[1].ID)
				assert.ErrorIs(t, got[1].Error, ErrInvalidParams)
				assert.Equal(t, "invalid", got[1].Error.Message)
				assert.Equal(t, json.RawMessage(`{"arg":2}`), got[1].Error.Data.RawMessage())
			}
		})
	}

	var dec jsontext.Decoder

	resetJSONDecoder(&dec, strings.NewReader(`{"result":{"bad":]}}`))
	_, err := readResponses(&dec, false, 0)
	assert.ErrorAs(t, err, new(*jsontext.SyntacticError))
}

func TestAppendRawParamsVerbatim(t *testing.T) {
	raw := `{ "first": 1, "first": 2, "incomplete": }`
	request := NewRequestWithParams(int64(1), "ping", NewParamsRaw(json.RawMessage(raw)))
	got, err := appendRequest(nil, request)
	require.NoError(t, err)
	assert.Equal(t, `{"jsonrpc":"2.0","method":"ping","params":`+raw+`,"id":1}`, string(got))
}

func TestStreamClientMultipleFrames(t *testing.T) {
	const (
		firstReply  = `{"jsonrpc":"2.0","result":{"first":1},"id":1}`
		secondReply = `{"jsonrpc":"2.0","result":{"second":2},"id":2}`
	)

	var output bytes.Buffer

	client := NewTransportClientIO(serverTestStream{strings.NewReader(firstReply + "\n" + secondReply + "\n"), &output})
	first, err := client.Call(t.Context(), NewRequest(int64(1), "first"))
	require.NoError(t, err)
	second, err := client.Call(t.Context(), NewRequest(int64(2), "second"))
	require.NoError(t, err)

	assert.Equal(t, NewID(json.Number("1")), first.ID)
	assert.Equal(t, json.RawMessage(`{"first":1}`), first.Result.RawMessage())
	assert.Equal(t, NewID(json.Number("2")), second.ID)
	assert.Equal(t, json.RawMessage(`{"second":2}`), second.Result.RawMessage())
	assert.Equal(t, "{\"jsonrpc\":\"2.0\",\"method\":\"first\",\"id\":1}\n"+
		"{\"jsonrpc\":\"2.0\",\"method\":\"second\",\"id\":2}\n", output.String())
}

func TestReadClientResponseCompatibility(t *testing.T) {
	for _, tt := range []struct {
		name    string
		body    string
		want    Error
		version bool
	}{
		{"escaped version", `{"jsonrpc":"2.\u0030","result":true,"id":1}`, Error{}, true},
		{"null error", `{"error":null}`, NewError(0, ""), false},
		{"null code", `{"error":{"code":null,"message":"message"}}`, NewError(0, "message"), false},
		{"null message", `{"error":{"code":-32603,"message":null}}`, NewError(-32603, ""), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var dec jsontext.Decoder

			resetJSONDecoder(&dec, strings.NewReader(tt.body))
			replies, err := readResponses(&dec, false, 0)
			require.NoError(t, err)
			require.Len(t, replies, 1)
			assert.Equal(t, tt.version, replies[0].Jsonrpc.IsValid())
			assert.Equal(t, tt.want, replies[0].Error)
		})
	}
}
