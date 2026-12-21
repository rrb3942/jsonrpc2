package jsonrpc2

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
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

func TestHTTPClientPoolDoesNotRetryReplyParseError(t *testing.T) {
	const truncated = `{"jsonrpc":"2.0","id":1,"result":`

	for _, tt := range []struct {
		name   string
		body   string
		status int
		batch  bool
	}{
		{name: "call", body: truncated, status: http.StatusOK},
		{name: "batch", body: "[" + truncated, status: http.StatusOK, batch: true},
		{name: "non-2xx", body: truncated, status: http.StatusInternalServerError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
			defer cancel()

			pool, err := NewClientPoolWithDialer(ctx, ClientPoolConfig{URI: server.URL, MaxSize: 1, Retries: 2}, DialTransport)
			require.NoError(t, err)

			defer pool.Close()

			req := NewRequest(int64(1), "ping")
			if tt.batch {
				_, err = pool.CallBatch(ctx, Batch[*Request]{req})
			} else {
				_, err = pool.Call(ctx, req)
			}

			assert.ErrorAs(t, err, new(*jsontext.SyntacticError), "ping reply")

			if tt.status != http.StatusOK {
				assert.ErrorIs(t, err, ErrHTTPResponse, "ping reply")
			}

			assert.Equal(t, int32(1), requests.Load(), "requests sent for %s", tt.name)
		})
	}
}

func TestHTTPClientPoolRetriesIncompleteBody(t *testing.T) {
	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) != 1 {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, pingReply)

			return
		}

		_, err := io.Copy(io.Discard, r.Body)
		if !assert.NoError(t, err, "read the first request body") {
			return
		}

		conn, rw, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err, "hijack the first connection") {
			return
		}

		defer func() { _ = conn.Close() }()

		_, err = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{")
		assert.NoError(t, err, "write the partial reply")
		assert.NoError(t, rw.Flush(), "flush the partial reply")
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
	defer cancel()

	pool, err := NewClientPoolWithDialer(ctx, ClientPoolConfig{URI: server.URL, MaxSize: 1, Retries: 2}, DialTransport)
	require.NoError(t, err)

	defer pool.Close()

	_, err = pool.Call(ctx, NewRequest(int64(1), "ping"))
	assert.NoError(t, err, "pool.Call(ping)")
	assert.Equal(t, int32(2), requests.Load(), "requests sent for pool.Call(ping)")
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

func TestHTTPTransportConnectionOwnership(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			closedConn := make(chan string, 1)
			wantProto := "HTTP/1.1"

			if scheme == "https" {
				t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",http2client=1,http2server=1")

				wantProto = "HTTP/2.0"
			}

			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, wantProto, r.Proto)
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.NewEncoder(w).Encode(NewResponseWithResult(int64(1), r.RemoteAddr)))
			}))
			defer server.Close()

			server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
				if state == http.StateClosed {
					select {
					case closedConn <- conn.RemoteAddr().String():
					default: // Cleanup can close additional connections.
					}
				}
			}
			if scheme == "https" {
				server.EnableHTTP2 = true
				server.StartTLS()

				previous := http.DefaultTransport

				http.DefaultTransport = server.Client().Transport
				defer func() { http.DefaultTransport = previous }()
			} else {
				server.Start()
			}

			ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
			defer cancel()

			pool, err := NewClientPoolWithDialer(ctx, ClientPoolConfig{URI: server.URL, MaxSize: 1}, DialTransport)
			require.NoError(t, err)

			defer pool.Close()

			probe, err := DialTransport(ctx, server.URL)
			require.NoError(t, err)

			defer probe.Close()

			call := func(callRPC func(context.Context, *Request) (*Response, error), name string) string {
				t.Helper()

				reply, err := callRPC(ctx, NewRequest(int64(1), "ping"))
				require.NoError(t, err, "%s.Call(ping)", name)

				var conn string

				require.NoError(t, reply.Result.Unmarshal(&conn), "%s.Call(ping) connection identity", name)

				return conn
			}

			defaultClient := &TransportClient{http: &httpTransport{client: http.DefaultClient, url: server.URL}}
			defaultConn := call(defaultClient.Call, "default client")
			poolConn := call(pool.Call, "pool")
			probeConn := call(probe.Call, "probe")

			assert.NotEqual(t, defaultConn, poolConn, "pool.Call(ping) must use a separate connection from the default client")
			assert.NotEqual(t, defaultConn, probeConn, "probe.Call(ping) must use a separate connection from the default client")
			assert.NotEqual(t, poolConn, probeConn, "probe.Call(ping) must use a separate connection")
			assert.Equal(t, probeConn, call(probe.Call, "probe"), "probe.Call(ping) must reuse its connection")
			require.NoError(t, probe.Close(), "probe.Close()")

			select {
			case conn := <-closedConn:
				assert.Equal(t, probeConn, conn, "probe.Close() must close its idle connection")
			case <-ctx.Done():
				t.Fatal("probe.Close() did not close its idle connection")
			}

			assert.Equal(t, poolConn, call(pool.Call, "pool"), "pool.Call(ping) must reuse its connection after probe.Close()")
			assert.Equal(t, defaultConn, call(defaultClient.Call, "default client"), "the default client must reuse its connection after probe.Close()")
		})
	}
}

type customHTTPRoundTripper struct {
	requests   int
	idleCloses int
}

func (rt *customHTTPRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.requests++
	_ = req.Body.Close()

	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(pingReply)),
	}, nil
}

func (rt *customHTTPRoundTripper) CloseIdleConnections() { rt.idleCloses++ }

func TestHTTPTransportCustomDefaultOwnership(t *testing.T) {
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()

	original := new(customHTTPRoundTripper)
	replacement := new(customHTTPRoundTripper)
	http.DefaultTransport = original
	client, err := DialTransport(t.Context(), "http://example.invalid/rpc")
	require.NoError(t, err)

	defer client.Close()

	http.DefaultTransport = replacement
	_, err = client.Call(t.Context(), NewRequest(int64(1), "ping"))
	require.NoError(t, err, "client.Call(ping)")
	assert.Equal(t, 1, original.requests, "client.Call(ping) must use the default from dial time")
	assert.Zero(t, replacement.requests, "client.Call(ping) must leave the replacement alone")
	require.NoError(t, client.Close(), "client.Close()")
	assert.Zero(t, original.idleCloses, "client.Close() must leave idle connections of the original custom transport alone")
	assert.Zero(t, replacement.idleCloses, "client.Close() must leave idle connections of the replacement alone")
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
	assert.ErrorIs(t, err, ErrInvalidURI)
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
