package jsonrpc2

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const scanTestRequest = `{"jsonrpc":"2.0","method":"echo","params":[1],"id":"first"}`

func FuzzScanDifferential(f *testing.F) {
	for _, seed := range []string{
		scanTestRequest, " \n[" + scanTestRequest + ",null,{}, [0]]\t", `[]`,
		`{"jsonrpc":"2.0","method":"a","method":"b"}`, `{"method":"\ud800"}`,
		`{"jsonrpc":"2.0","method":"\u0061","params":{"key":0,"key":1},"id":-1.3e+12}`,
		`{"jsonrpc":"2.0","method":"a","id":null}`,
		`{"bad":[}`, " \t", `[1,]`, `[1]false`, `null`, "\xff",
		"{\"jsonrpc\":\"2.0\",\"method\":\"\xff\"}",
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		before := bytes.Clone(raw)
		msg, err := scan(raw, nil)
		require.Equal(t, before, raw, "scan mutated %q", before)

		opts := jsontext.AllowDuplicateNames(true)
		if !jsontext.Value(raw).IsValid(opts) {
			require.ErrorAs(t, err, new(*jsontext.SyntacticError), "scan(%q)", raw)
			return
		}

		require.NoError(t, err, "scan(%q)", raw)

		var elements []jsontext.Value

		switch jsontext.Value(raw).Kind() {
		case '[':
			require.True(t, msg.batch, "scan(%q)", raw)
			require.NoError(t, jsonv2.Unmarshal(raw, &elements, opts))
		case '{':
			require.False(t, msg.batch, "scan(%q)", raw)
			elements = append(elements, bytes.Trim(raw, " \t\r\n"))
		default:
			require.False(t, msg.batch, "scan(%q)", raw)
		}

		require.Len(t, msg.spans, len(elements), "scan(%q)", raw)

		for i, element := range msg.spans {
			assert.Equal(t, []byte(elements[i]), element.bytes(msg.raw, 0), "element %d of %q", i, raw)

			if element.validationError() != nil {
				continue
			}

			var want struct {
				Method string         `json:"method"`
				ID     ID             `json:"id"`
				Params jsontext.Value `json:"params"`
			}

			require.NoError(t, jsonv2.Unmarshal(elements[i], &want, opts))

			got := element.request(msg.raw, 0)
			assert.Equal(t, want.Method, got.Method, "method of %s", elements[i])
			assert.Equal(t, want.ID, got.ID, "id of %s", elements[i])
			assert.Equal(t, want.Params, got.Params.RawMessage(), "params of %s", elements[i])
		}
	})
}

func FuzzScanNoPanic(f *testing.F) {
	for _, seed := range []string{
		"", `{`, `[{]}`, `[null,{},` + scanTestRequest + `]`, scanTestRequest,
		`{"jsonrpc":"2.\u0030","m\u0065thod":"\ud83d\ude00","params":[],"id":"\u0000"}`,
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(_ *testing.T, raw []byte) {
		msg, err := scan(raw, nil)
		if err != nil {
			return
		}

		for _, element := range msg.spans {
			if element.validationError() == nil {
				element.request(msg.raw, 0)
			}
		}
	})
}

func TestScanValidationOrder(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		raw    string
		method string
		want   error
		id     ID
	}{
		{name: "non-object element", raw: `[true]`, want: errMalformedRequest},
		{name: "duplicate before missing version", raw: `{"method":"a","method":null}`, want: errDuplicateRequestMember},
		{name: "duplicate in reverse before wrong version", raw: `{"method":null,"method":"a","jsonrpc":1}`, want: errDuplicateRequestMember},
		{name: "escaped duplicate", raw: `{"jsonrpc":"2.0","method":"a","m\u0065thod":"b"}`, want: errDuplicateRequestMember},
		{name: "missing version before missing method", raw: `{}`, want: errRequestVersion},
		{name: "numeric version before wrong method", raw: `{"jsonrpc":2.0,"method":null}`, want: errWrongProtoVerDecode},
		{name: "wrong version string", raw: `{"jsonrpc":"1.0","method":"a"}`, want: errWrongProtoVerDecode},
		{name: "folded name alone", raw: `{"jsonrpc":"2.0","Method":"x"}`, want: errRequestMethodString},
		{name: "empty method before bad params", raw: `{"jsonrpc":"2.0","method":"","params":false}`, want: errRequestMethodString},
		{name: "bad params before bad id", raw: `{"jsonrpc":"2.0","method":"a","params":null,"id":{}}`, want: errInvalidParamDecode},
		{name: "boolean id", raw: `{"jsonrpc":"2.0","method":"a","id":true}`, want: errInvalidIDType},
		{name: "object id", raw: `{"jsonrpc":"2.0","method":"a","id":{}}`, want: errInvalidIDType},
		{name: "array id", raw: `{"jsonrpc":"2.0","method":"a","id":[]}`, want: errInvalidIDType},
		{name: "null id", raw: `{"jsonrpc":"2.0","method":"a","id":null}`, method: "a", id: NewNullID()},
		{name: "number id", raw: `{"jsonrpc":"2.0","method":"a","id":-1.3e+12}`, method: "a", id: NewID(json.Number("-1.3e+12"))},
		{name: "string id", raw: `{"jsonrpc":"2.0","method":"a","id":"\u0031"}`, method: "a", id: NewID("1")},
		{name: "escaped exact names and literals", raw: `{"jsonrp\u0063":"2.\u0030","m\u0065thod":"\ud83d\ude00"}`, method: "😀"},
		{name: "folded name ignored", raw: `{"jsonrpc":"2.0","method":"a","METHOD":"b"}`, method: "a"},
		{name: "duplicate unknown and nested names", raw: `{"jsonrpc":"2.0","method":"a","x":0,"x":1,"params":{"x":0,"x":1}}`, method: "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			msg, err := scan([]byte(tt.raw), nil)
			require.NoError(t, err, "scan(%s)", tt.raw)
			require.Len(t, msg.spans, 1, "scan(%s)", tt.raw)

			element := msg.spans[0]
			err = element.validationError()

			if tt.want != nil {
				assert.ErrorIs(t, err, tt.want, "scan(%s)", tt.raw)
				assert.ErrorIs(t, err, ErrDecoding, "scan(%s)", tt.raw)

				if errors.Is(tt.want, ErrWrongProtocolVersion) {
					assert.ErrorIs(t, err, ErrWrongProtocolVersion, "scan(%s)", tt.raw)
				}

				return
			}

			require.NoError(t, err, "scan(%s)", tt.raw)

			req := element.request(msg.raw, 0)
			assert.True(t, req.Jsonrpc.IsValid(), "scan(%s)", tt.raw)
			assert.Equal(t, tt.method, req.Method, "scan(%s)", tt.raw)
			assert.Equal(t, tt.id, req.ID, "scan(%s)", tt.raw)
		})
	}
}

func TestScanOwnership(t *testing.T) {
	t.Parallel()

	for _, input := range []string{scanTestRequest, "[\n\t" + scanTestRequest + ", " + scanTestRequest + "]\r\n"} {
		raw := []byte(input)
		from := new(net.UDPAddr)
		msg, err := scan(raw, from)
		require.NoError(t, err, "scan(%s)", input)
		require.NotEmpty(t, msg.spans, "scan(%s)", input)
		assert.Same(t, from, msg.from, "scan(%s)", input)
		assert.Equal(t, input, string(raw), "scan(%s) mutated input", input)

		for _, element := range msg.spans {
			require.NoError(t, element.validationError())

			req := element.request(msg.raw, 0)
			params := req.Params.RawMessage()
			assert.Equal(t, "[1]", string(params))
			assert.Equal(t, len(params), cap(params))

			params[1] = '2'
			assert.Equal(t, "[2]", string(element.params.bytes(raw, 0)), "params should alias the message")
			params[1] = '1'
			assert.Equal(t, "[1] ", string(append(params, ' ')))
			assert.Equal(t, input, string(raw), "appending to params mutated input")

			own := bytes.Clone(element.bytes(raw, 0))
			req = element.request(own, element.start)
			assert.Equal(t, "[1]", string(req.Params.RawMessage()))
			assert.Equal(t, len(req.Params.RawMessage()), cap(req.Params.RawMessage()))

			clear(own)
			assert.Equal(t, "echo", req.Method)
			assert.Equal(t, NewID("first"), req.ID)
		}
	}
}
