package jsonrpc2

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const serverTestTimeout = 2 * time.Second

func TestRPCServer_Run_StrayDelimiter(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		wantReply bool
		wantEOF   bool
	}{
		{name: "bracket", body: "]"},
		{name: "brace", body: "}"},
		{name: "after request", body: reqPingBody + "]", wantReply: true},
		{name: "garbage after request", body: reqPingBody + "xyz", wantReply: true},
		{name: "clean EOF after request", body: reqPingBody, wantReply: true, wantEOF: true},
		{name: "clean EOF after trailing whitespace", body: reqPingBody + "\n   ", wantReply: true, wantEOF: true},
		{name: "empty stream", wantEOF: true},
		{name: "whitespace only", body: "  \n ", wantEOF: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, source := range []string{"pipe", "EOF"} {
				t.Run(source, func(t *testing.T) {
					var reader io.Reader = strings.NewReader(tc.body)

					if source == "pipe" {
						pr, pw := io.Pipe()

						t.Cleanup(func() {
							_ = pr.Close()
							_ = pw.Close()
						})

						go func() {
							_, _ = io.WriteString(pw, tc.body)
							if tc.wantEOF {
								_ = pw.Close()
							}
						}()

						reader = pr
					}

					var output bytes.Buffer

					var callbackErrors []error

					server := NewStreamServer(&mockConn{r: reader, w: &output}, NewFuncHandler(testHandler))
					server.NoRoutines = true
					server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) {
						callbackErrors = append(callbackErrors, err)
					}

					done := make(chan error, 1)

					go func() { done <- server.Run(t.Context()) }()

					select {
					case err := <-done:
						if tc.wantEOF {
							assert.ErrorIs(t, err, io.EOF, "Run(%q)", tc.body)
						} else {
							assert.ErrorAs(t, err, new(*jsontext.SyntacticError), "Run(%q)", tc.body)
						}
					case <-time.After(serverTestTimeout):
						t.Fatalf("Run(%q) did not return within %s", tc.body, serverTestTimeout)
					}

					if tc.wantEOF {
						assert.Empty(t, callbackErrors, "OnDecodingError for %q", tc.body)

						if tc.wantReply {
							assert.JSONEq(t, pingReply, output.String(), "response to %q", tc.body)
						} else {
							assert.Empty(t, output.String(), "response to %q", tc.body)
						}

						return
					}

					require.Len(t, callbackErrors, 1, "OnDecodingError for %q", tc.body)
					assert.ErrorAs(t, callbackErrors[0], new(*jsontext.SyntacticError), "OnDecodingError for %q", tc.body)

					replies := strings.Split(strings.TrimSpace(output.String()), "\n")
					if tc.wantReply {
						require.Len(t, replies, 2, "responses to %q", tc.body)
						assert.JSONEq(t, pingReply, replies[0], "first response to %q", tc.body)
					} else {
						require.Len(t, replies, 1, "responses to %q", tc.body)
					}

					var response Response
					require.NoError(t, json.Unmarshal([]byte(replies[len(replies)-1]), &response))
					assert.ErrorIs(t, response.Error, ErrParseError, "last response to %q", tc.body)
					assert.True(t, response.ID.IsNull())
					assert.False(t, response.Error.Data.IsZero())
				})
			}
		})
	}
}
