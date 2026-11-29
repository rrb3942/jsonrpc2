package jsonrpc2

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHTTPTransportStatus(t *testing.T) {
	for _, tt := range []struct {
		want        error
		name        string
		contentType string
		body        string
		status      int
	}{
		{name: "valid response", contentType: "application/json", body: `{"jsonrpc":"2.0","id":1,"result":"ok"}`, status: 200},
		{name: "valid error reply on non-2xx", contentType: "application/json", body: `{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"failed"}}`, status: 503},
		{name: "malformed non-2xx", contentType: "application/json", body: `{`, status: 503, want: ErrHTTPResponse},
		{name: "invalid reply non-2xx", contentType: "application/json", body: `{"id":true}`, status: 503, want: ErrHTTPResponse},
		{name: "invalid reply 2xx", contentType: "application/json", body: `{"id":true}`, status: 200, want: ErrDecoding},
		{name: "valid batch non-2xx on a single call", contentType: "application/json", body: `[{"jsonrpc":"2.0","id":1,"result":"ok"}]`, status: 503, want: ErrHTTPResponse},
		{name: "valid batch 2xx on a single call", contentType: "application/json", body: `[{"jsonrpc":"2.0","id":1,"result":"ok"}]`, status: 200, want: errResponseArray},
		{name: "empty non-2xx", contentType: "application/json", status: 503, want: ErrHTTPResponse},
		{name: "JSON with charset", contentType: "application/json; charset=utf-8", body: `{"jsonrpc":"2.0","id":1,"result":"ok"}`, status: 200},
		{name: "empty JSON 2xx", contentType: "application/json", status: 200, want: ErrHTTPEmptyResponse},
		{name: "non-JSON non-2xx", contentType: "text/plain", body: "unavailable", status: 503, want: ErrHTTPResponse},
		{name: "non-JSON 2xx", contentType: "text/plain", body: "ok", status: 200, want: ErrHTTPNotJSON},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				request, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.JSONEq(t, `{"jsonrpc":"2.0","method":"ping","id":1}`, string(request))
				w.Header().Set("Content-Type", tt.contentType)
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			client, err := DialTransport(t.Context(), server.URL)
			require.NoError(t, err)

			defer client.Close()

			reply, err := client.Call(t.Context(), NewRequest(int64(1), "ping"))
			if tt.want != nil {
				assert.ErrorIs(t, err, tt.want)

				if errors.Is(tt.want, ErrHTTPResponse) {
					assert.NotErrorIs(t, err, ErrHTTPNotJSON)
					assert.NotErrorIs(t, err, ErrHTTPEmptyResponse)
				}

				if tt.name == "valid batch 2xx on a single call" || tt.name == "valid batch non-2xx on a single call" {
					assert.ErrorIs(t, err, ErrDecoding)
				}

				if errors.Is(tt.want, ErrHTTPEmptyResponse) || errors.Is(tt.want, ErrHTTPNotJSON) || errors.Is(tt.want, ErrHTTPResponse) {
					assert.ErrorContains(t, err, strconv.Itoa(tt.status)+" "+http.StatusText(tt.status))
				}
			} else {
				require.NoError(t, err)
				require.NotNil(t, reply)

				if tt.status == http.StatusServiceUnavailable {
					assert.True(t, reply.ID.IsNull())
					assert.ErrorIs(t, reply.Error, ErrInternalError)
				} else {
					assert.Equal(t, NewID(json.Number("1")), reply.ID)

					var result string

					require.NoError(t, reply.Result.Unmarshal(&result))
					assert.Equal(t, "ok", result)
				}
			}
		})
	}
}

func TestHTTPTransportSyntax(t *testing.T) {
	for _, raw := range []string{"{", pingReply + "xyz", " ", `{"id":true,"result":]`} {
		t.Run(raw, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, raw)
			}))
			defer server.Close()

			client, err := DialTransport(t.Context(), server.URL)
			require.NoError(t, err)

			defer client.Close()

			_, err = client.Call(t.Context(), NewRequest(int64(1), "ping"))
			assert.ErrorAs(t, err, new(*jsontext.SyntacticError))
		})
	}
}

func TestHTTPTransportCloseAndNilRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "null", string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, pingReply)
	}))
	defer server.Close()

	client, err := DialTransport(t.Context(), server.URL)
	require.NoError(t, err)

	_, err = client.Call(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, client.Close())
	require.NoError(t, client.Close())

	_, err = client.Call(t.Context(), nil)
	assert.ErrorIs(t, err, io.EOF)
	assert.ErrorIs(t, client.Notify(t.Context(), nil), io.EOF)
}

var errMarshalHTTPParam = errors.New("unsupported HTTP param")

type invalidHTTPParam struct{}

func (invalidHTTPParam) MarshalJSON() ([]byte, error) { return nil, errMarshalHTTPParam }

func TestHTTPTransportMarshalErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a failed marshal must not send an HTTP request")
	}))
	defer server.Close()

	client, err := DialTransport(t.Context(), server.URL)
	require.NoError(t, err)

	defer client.Close()

	for _, tt := range []struct {
		value any
		cause error
	}{
		{make(chan int), nil},
		{"\xff", nil},
		{invalidHTTPParam{}, errMarshalHTTPParam},
	} {
		params := NewParamsObject(map[string]any{"value": tt.value})
		_, err := client.Call(t.Context(), NewRequestWithParams(int64(1), "ping", params))
		require.Error(t, err)

		if tt.cause != nil {
			assert.ErrorIs(t, err, tt.cause)
		}
	}
}

func TestHTTPTransportRequestErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Close()

	client, err := DialTransport(t.Context(), server.URL)
	require.NoError(t, err)

	defer client.Close()

	_, err = client.Call(t.Context(), NewRequest(int64(1), "ping"))
	require.ErrorAs(t, err, new(*url.Error))
	assert.ErrorContains(t, err, "dial tcp")

	_, err = DialTransport(t.Context(), "http://invalid host")
	assert.ErrorAs(t, err, new(*url.Error))
}

func TestHTTPTransportCancellation(t *testing.T) {
	for _, phase := range []string{"before send", "before headers", "while reading body"} {
		t.Run(phase, func(t *testing.T) {
			started := make(chan struct{})

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := io.Copy(io.Discard, r.Body)
				assert.NoError(t, err)

				if phase == "while reading body" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"jsonrpc":`)

					assert.NoError(t, http.NewResponseController(w).Flush())
				}

				close(started)

				select {
				case <-r.Context().Done():
				case <-time.After(serverTestTimeout):
					t.Error("HTTP cancellation did not reach the server")
				}
			}))
			defer server.Close()

			client, err := DialTransport(t.Context(), server.URL)
			require.NoError(t, err)

			defer client.Close()

			ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
			defer cancel()

			if phase == "before send" {
				cancel()
			}

			done := make(chan error, 1)

			go func() {
				_, err := client.Call(ctx, NewRequest(int64(1), "ping"))
				done <- err
			}()

			if phase != "before send" {
				select {
				case <-started:
					cancel()
				case <-ctx.Done():
					t.Fatal("HTTP exchange did not start")
				}
			}

			select {
			case err := <-done:
				assert.ErrorIs(t, err, context.Canceled)
			case <-time.After(serverTestTimeout):
				t.Fatal("client did not return after cancellation")
			}

			if phase == "before send" {
				select {
				case <-started:
					t.Error("pre-canceled call reached the server")
				default:
				}
			}
		})
	}
}

func TestHTTPTransportShortBody(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", strconv.Itoa(len(pingReply)+1))
				w.WriteHeader(status)
				_, _ = io.WriteString(w, pingReply)
			}))
			defer server.Close()

			client, err := DialTransport(t.Context(), server.URL)
			require.NoError(t, err)

			defer client.Close()

			_, err = client.Call(t.Context(), NewRequest(int64(1), "ping"))
			assert.ErrorIs(t, err, io.ErrUnexpectedEOF)

			if status == http.StatusServiceUnavailable {
				assert.ErrorIs(t, err, ErrHTTPResponse)
				assert.ErrorContains(t, err, "503 Service Unavailable")
			}
		})
	}
}

func TestHTTPTransportRawFrames(t *testing.T) {
	for _, tt := range []struct {
		name   string
		raw    string
		notify bool
	}{
		{"call", `{ "jsonrpc":"2.0", "method":"ping", "params":[ ], "id":1 }`, false},
		{"notify", `{ "jsonrpc":"2.0", "method":"ping", "params":[ ] }`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, tt.raw, string(got))

				if tt.notify {
					w.WriteHeader(http.StatusNoContent)
					return
				}

				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, pingReply)
			}))
			defer server.Close()

			client, err := DialTransport(t.Context(), server.URL)
			require.NoError(t, err)

			defer client.Close()

			if tt.notify {
				require.NoError(t, client.NotifyRaw(t.Context(), RawNotification(tt.raw)))
				return
			}

			response, err := client.CallRaw(t.Context(), RawRequest(tt.raw))
			require.NoError(t, err)
			assert.Equal(t, NewID(json.Number("1")), response.ID)
		})
	}
}
