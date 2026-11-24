package jsonrpc2

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckRequestMembers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		want error
		name string
		raw  string
	}{
		{errMalformedRequest, "empty input", ""},
		{errMalformedRequest, "non-object", "null"},
		{errRequestVersion, "alias for jsonrpc", `{"json_rpc":"2.0","method":"x","id":1}`},
		{errRequestVersion, "empty object", " { } "},
		{errMalformedRequest, "truncated key", `{"method`},
		{errMalformedRequest, "dangling escape", `{"method":"\`},
		{errMalformedRequest, "missing colon", `{"method" "x"}`},
		{errMalformedRequest, "missing value", `{"method": }`},
		{errMalformedRequest, "unclosed object", `{"method":"x"`},
		{errMalformedRequest, "unclosed nested value", `{"method":"x","params":{"nested":[1,2`},
		{errMalformedRequest, "wrong nested terminator", `{"method":"x","params":[1,2}}`},
		{errMalformedRequest, "trailing comma", `{"method":"x",}`},
		{errMalformedRequest, "missing comma", `{"method":"x" "id":1}`},
		{errMalformedRequest, "trailing data", `{"method":"x"}{}`},
		{errMalformedRequest, "invalid escaped key", `{"\q":0,"method":"x"}`},
		{errRequestMethodString, "last method is null", `{"jsonrpc":"2.0","method":"x","method":null}`},
		{nil, "last method is string", `{"jsonrpc":"2.0","method":null,"method":"x"}`},
		{nil, "exact escaped method", `{"jsonrpc":"2.0","me\u0074hod":"x"}`},
		{errRequestMemberCase, "folded escaped method", `{"\u004dethod":"x"}`},
		{errRequestMemberCase, "folded escaped long s", `{"method":"x","param\u017f":[]}`},
		{nil, "escaped quote in unknown key", `{"jsonrpc":"2.0","me\"thod":true,"method":"x"}`},
		{nil, "nested delimiters in strings", `{"jsonrpc":"2.0","params":{"Method":["}", "\"{", "\\"]},"method":"\\"}`},
		{nil, "unbalanced brackets in nested string", `{"jsonrpc":"2.0","params":{"a":"]}"},"method":"x","id":1}`},
		{errRequestMemberCase, "folded member after nested string with unbalanced brackets", `{"jsonrpc":"2.0","params":{"a":"]}"},"method":"x","ID":1}`},
		{nil, "whitespace", "\t { \r\n \"jsonrpc\":\"2.0\", \"method\" \t:\n \"\" \n } \r"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := checkRequestMembers([]byte(tt.raw))
			assert.ErrorIs(t, err, tt.want, "checkRequestMembers(%q)", tt.raw)

			if tt.want != nil {
				assert.ErrorIs(t, err, ErrDecoding, "checkRequestMembers(%q)", tt.raw)
			}
		})
	}
}

func FuzzCheckRequestMembers(f *testing.F) {
	for _, seed := range []string{
		"", `[]`, `{}`, `1e309`, `{"method":"x","params":[`,
		`{"jsonrpc":"2.0","method":"x","params":[{"ID":"}\"\\"}],"id":1}`,
		`{"me\u0074hod":"","paramſ":false}`,
		`{"method":"x","\u004dethod":"y"}`,
		`{"jsonrpc":"2.0","method":"x","method":null}`,
		`{"jsonrpc":"2.0","method":null,"method":"x"}`,
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		err := checkRequestMembers(raw)
		if err != nil {
			assert.ErrorIs(t, err, ErrDecoding, "checkRequestMembers(%q)", raw)
		}

		if !json.Valid(raw) {
			return
		}

		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()

		token, decodeErr := dec.Token()
		require.NoError(t, decodeErr)

		if token != json.Delim('{') {
			return
		}

		var hasVersion, methodString, folded bool

		for dec.More() {
			keyToken, decodeErr := dec.Token()
			require.NoError(t, decodeErr)

			key, ok := keyToken.(string)
			require.True(t, ok)

			var value json.RawMessage

			require.NoError(t, dec.Decode(&value))

			switch key {
			case "jsonrpc":
				hasVersion = true
			case "method":
				methodString = value[0] == '"'
			}

			for _, name := range requestMemberNames {
				folded = folded || (key != name && strings.EqualFold(key, name))
			}
		}

		switch {
		case folded:
			assert.ErrorIs(t, err, errRequestMemberCase, "checkRequestMembers(%q)", raw)
		case !hasVersion:
			assert.ErrorIs(t, err, errRequestVersion, "checkRequestMembers(%q)", raw)
		case !methodString:
			assert.ErrorIs(t, err, errRequestMethodString, "checkRequestMembers(%q)", raw)
		default:
			assert.NoError(t, err, "checkRequestMembers(%q)", raw)
		}
	})
}
