package jsonrpc2

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	emptyDecodeTimeout = 2 * time.Second
	jsonWhitespace     = " \t\r\n"
)

type strayDelimiterDecoder struct {
	reader *bufio.Reader
	json   *json.Decoder
}

func newStrayDelimiterDecoder(r io.Reader) *strayDelimiterDecoder {
	reader := bufio.NewReader(r)
	return &strayDelimiterDecoder{reader: reader, json: json.NewDecoder(reader)}
}

func (d *strayDelimiterDecoder) Decode(ctx context.Context, v any) error {
	// Let the test stop a server that retries the same decode until canceled.
	if err := ctx.Err(); err != nil {
		return err
	}

	next, err := d.peekNonWhitespace()
	if err != nil {
		return err
	}

	if next == ']' || next == '}' {
		return nil
	}

	return d.json.Decode(v)
}

func (d *strayDelimiterDecoder) Unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

func (d *strayDelimiterDecoder) peekNonWhitespace() (byte, error) {
	// A preceding Decode can already have read the delimiter from an open pipe.
	buffered, err := io.ReadAll(d.json.Buffered())
	if err != nil {
		return 0, err
	}

	if rest := bytes.TrimLeft(buffered, jsonWhitespace); len(rest) > 0 {
		return rest[0], nil
	}

	for size := 1; ; size++ {
		peeked, err := d.reader.Peek(size)
		if err != nil {
			return 0, err
		}

		next := peeked[size-1]
		if !strings.ContainsRune(jsonWhitespace, rune(next)) {
			return next, nil
		}
	}
}

func TestRPCServer_Run_EmptyStreamDecode(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		wantReply bool
		wantEOF   bool
	}{
		{name: "bracket", body: "]"},
		{name: "brace", body: "}"},
		{name: "after request", body: reqPingBody + "]", wantReply: true},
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

					server := NewStreamServer(newStrayDelimiterDecoder(reader), NewEncoder(&output), NewFuncHandler(testHandler))
					server.NoRoutines = true
					server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) {
						callbackErrors = append(callbackErrors, err)
					}

					done := make(chan error, 1)

					go func() { done <- server.Run(t.Context()) }()

					wantErr := error(ErrParseError)
					if tc.wantEOF {
						wantErr = io.EOF
					}

					select {
					case err := <-done:
						assert.ErrorIs(t, err, wantErr, "Run(%q)", tc.body)
					case <-time.After(emptyDecodeTimeout):
						t.Fatalf("Run(%q) did not return within %s", tc.body, emptyDecodeTimeout)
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
					assert.ErrorIs(t, callbackErrors[0], ErrParseError, "OnDecodingError for %q", tc.body)

					replies := strings.Split(strings.TrimSpace(output.String()), "\n")
					if tc.wantReply {
						require.Len(t, replies, 2, "responses to %q", tc.body)
						assert.JSONEq(t, pingReply, replies[0], "first response to %q", tc.body)
					} else {
						require.Len(t, replies, 1, "responses to %q", tc.body)
					}

					assert.JSONEq(t, parseErrorReply, replies[len(replies)-1], "last response to %q", tc.body)
				})
			}
		})
	}
}

type emptyThenPingPacketDecoder struct {
	calls int
}

func (d *emptyThenPingPacketDecoder) DecodeFrom(_ context.Context, v any) (net.Addr, error) {
	d.calls++

	switch d.calls {
	case 1:
		return new(net.UDPAddr), nil
	case 2:
		return new(net.UDPAddr), d.Unmarshal([]byte(reqPingBody), v)
	default:
		return nil, io.EOF
	}
}

func (d *emptyThenPingPacketDecoder) Unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

type recordingPacketEncoder struct {
	output bytes.Buffer
}

func (e *recordingPacketEncoder) EncodeTo(_ context.Context, v any, _ net.Addr) error {
	return json.NewEncoder(&e.output).Encode(v)
}

func TestRPCServer_Run_EmptyPacketDecode(t *testing.T) {
	encoder := new(recordingPacketEncoder)
	server := NewPacketServer(new(emptyThenPingPacketDecoder), encoder, NewFuncHandler(testHandler))
	server.NoRoutines = true

	assert.ErrorIs(t, server.Run(t.Context()), io.EOF, "Run after empty packet and ping")
	assert.JSONEq(t, pingReply, encoder.output.String(), "response to ping after empty packet")
}
