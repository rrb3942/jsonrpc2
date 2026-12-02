package jsonrpc2

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testServerCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	now := time.Now()
	cert := &x509.Certificate{
		NotBefore:   now.Add(-time.Hour),
		NotAfter:    now.Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	require.NoError(t, err)

	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	roots := x509.NewCertPool()
	roots.AddCert(leaf)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, roots
}

func startEndpointServer(t *testing.T, server *Server, uri, addr string) (cancel context.CancelFunc, done <-chan error) {
	t.Helper()

	return startEndpointServerWithContext(t.Context(), t, server, uri, addr)
}

func startEndpointServerWithContext(parent context.Context, t *testing.T, server *Server, uri, addr string) (cancel context.CancelFunc, done <-chan error) {
	t.Helper()

	ctx, cancel := context.WithCancel(parent)
	t.Cleanup(cancel)

	done = launchEndpointServer(ctx, server, uri)

	var dialer net.Dialer

	require.Eventually(t, func() bool {
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return false
		}

		_ = conn.Close()

		return true
	}, 2*time.Second, 10*time.Millisecond, "listener at %s", addr)

	return cancel, done
}

func launchEndpointServer(ctx context.Context, server *Server, uri string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe(ctx, uri) }()

	return done
}

func assertEndpointStopped(t *testing.T, done <-chan error, want error) {
	t.Helper()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, want)
	case <-time.After(2 * time.Second):
		t.Error("ListenAndServe did not stop")
	}
}

type listenEvent struct {
	addr net.Addr
	uri  string
}

func recordListenEvents(t *testing.T, server *Server, count int) <-chan listenEvent {
	t.Helper()

	events := make(chan listenEvent, count)
	server.OnListen = func(uri string, addr net.Addr) {
		select {
		case events <- listenEvent{addr: addr, uri: uri}:
		default:
			t.Errorf("unexpected OnListen(%q, %v)", uri, addr)
		}
	}

	t.Cleanup(func() {
		assert.Empty(t, events, "extra OnListen calls")
	})

	return events
}

func awaitListenEvent(t *testing.T, events <-chan listenEvent) listenEvent {
	t.Helper()

	select {
	case event := <-events:
		require.NotNil(t, event.addr, "OnListen(%q)", event.uri)
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("OnListen was not called before the first client connected")
		return listenEvent{}
	}
}

func startNotifiedEndpointServer(t *testing.T, server *Server, uri string) (boundAddr string, cancel context.CancelFunc, done <-chan error) {
	t.Helper()

	events := recordListenEvents(t, server, 1)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	done = launchEndpointServer(ctx, server, uri)

	event := awaitListenEvent(t, events)
	assert.Equal(t, uri, event.uri)
	addr, ok := event.addr.(*net.TCPAddr)
	require.True(t, ok, "OnListen(%q) reported %T", uri, event.addr)
	assert.Positive(t, addr.Port, "OnListen(%q) port", uri)

	return addr.String(), cancel, done
}

func TestServerListenConcurrent(t *testing.T) {
	const (
		tcpURI = "TCP:127.0.0.1:0"
		udpURI = "uDp:127.0.0.1:0"
	)

	server := NewServer(NewFuncHandler(func(context.Context, *Request) (any, error) { return "listening", nil }))
	events := recordListenEvents(t, server, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)

	tcpDone := launchEndpointServer(ctx, server, tcpURI)
	udpDone := launchEndpointServer(ctx, server, udpURI)

	defer func() {
		cancel()
		assertEndpointStopped(t, tcpDone, net.ErrClosed)
		assertEndpointStopped(t, udpDone, context.Canceled)
	}()

	addrs := make(map[string]net.Addr)

	for range 2 {
		event := awaitListenEvent(t, events)
		addrs[event.uri] = event.addr
	}

	tcpAddr, ok := addrs[tcpURI].(*net.TCPAddr)
	require.True(t, ok, "OnListen(%q) reported %T", tcpURI, addrs[tcpURI])
	udpAddr, ok := addrs[udpURI].(*net.UDPAddr)
	require.True(t, ok, "OnListen(%q) reported %T", udpURI, addrs[udpURI])
	assert.Positive(t, tcpAddr.Port, "OnListen(%q) port", tcpURI)
	assert.Positive(t, udpAddr.Port, "OnListen(%q) port", udpURI)

	for _, uri := range []string{"tcp:" + tcpAddr.String(), "udp:" + udpAddr.String()} {
		client, err := DialTransport(ctx, uri)
		require.NoError(t, err, "DialTransport(%q)", uri)
		t.Cleanup(func() { _ = client.Close() })

		resp, err := client.Call(ctx, NewRequest(int64(1), "echo"))
		require.NoError(t, err, "RPC to %q", uri)

		var result string
		require.NoError(t, resp.Unmarshal(&result))
		assert.Equal(t, "listening", result, "RPC to %q", uri)
	}
}

func TestServerListenSynchronous(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	entered := make(chan struct{})

	release := make(chan struct{}, 1)
	defer close(release)

	server := NewServer(&mockHandler{})
	server.OnListen = func(string, net.Addr) {
		cancel()
		close(entered)

		select {
		case <-release:
		case <-time.After(2 * time.Second):
		}
	}

	done := launchEndpointServer(ctx, server, "tcp:127.0.0.1:0")

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("OnListen did not start")
	}

	// Cancellation would let Serve return if it ran while the hook was blocked.
	select {
	case err := <-done:
		t.Fatalf("ListenAndServe returned before OnListen completed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	release <- struct{}{}

	assertEndpointStopped(t, done, net.ErrClosed)
}

func TestServerListenTLS(t *testing.T) {
	cert, roots := testServerCertificate(t)
	server := NewServer(&mockHandler{
		handleFunc: func(context.Context, *Request) (any, error) { return "encrypted", nil },
	})
	server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}

	addr, cancel, done := startNotifiedEndpointServer(t, server, "TLS:127.0.0.1:0")

	dialer := &tls.Dialer{Config: &tls.Config{RootCAs: roots}}

	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()

	conn, err := dialer.DialContext(ctx, "tcp", addr)
	require.NoError(t, err)

	client := NewTransportClientIO(conn)
	defer client.Close()

	resp, err := client.Call(ctx, NewRequest(int64(1), "echo"))
	require.NoError(t, err)

	var result string
	require.NoError(t, resp.Unmarshal(&result))
	assert.Equal(t, "encrypted", result)
	assert.NoError(t, client.Close())

	cancel()
	assertEndpointStopped(t, done, net.ErrClosed)
}

func TestServerListenMissingTLSConfig(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	defer ln.Close()

	for _, scheme := range []string{"tls:", "https://"} {
		for _, cfg := range []*tls.Config{nil, {}} {
			server := NewServer(&mockHandler{})
			server.TLSConfig = cfg
			recordListenEvents(t, server, 0)

			err := server.ListenAndServe(t.Context(), scheme+ln.Addr().String())
			assert.ErrorIs(t, err, ErrMissingTLSConfig, "scheme %q with TLSConfig %p", scheme, cfg)
			assert.NotErrorIs(t, err, ErrInvalidURI)
		}
	}
}

func TestServerListenFailedStartup(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	defer ln.Close()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)

	defer pc.Close()

	server := NewServer(&mockHandler{})
	recordListenEvents(t, server, 0)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	for _, uri := range []string{"tcp:" + ln.Addr().String(), "http://" + ln.Addr().String(), "udp:" + pc.LocalAddr().String()} {
		err := server.ListenAndServe(ctx, uri)

		opErr, ok := errors.AsType[*net.OpError](err)
		if assert.True(t, ok, "ListenAndServe(%q) returned %v, want a network error", uri, err) {
			assert.Equal(t, "listen", opErr.Op, "ListenAndServe(%q)", uri)
		}
	}

	assert.ErrorIs(t, server.ListenAndServe(ctx, "http:///rpc"), ErrInvalidURI)
}

func TestServerListenHTTPSSetupError(t *testing.T) {
	t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",http2server=1")
	cert, _ := testServerCertificate(t)
	server := NewServer(&mockHandler{})
	server.TLSConfig = &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
		CipherSuites: []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384},
	}
	recordListenEvents(t, server, 0)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	err := server.ListenAndServe(ctx, "https://127.0.0.1:0/rpc")
	assert.ErrorContains(t, err, "HTTP/2-required AES_128_GCM_SHA256 cipher")
}

type httpLogLines chan string

func (lines httpLogLines) Write(p []byte) (int, error) {
	select {
	case lines <- string(p):
	default:
	}

	return len(p), nil
}

const endpointRPCRequest = `{"jsonrpc":"2.0","method":"echo","id":1}`

func TestServerListenHTTPS(t *testing.T) {
	cert, roots := testServerCertificate(t)
	server := NewServer(&mockHandler{
		handleFunc: func(context.Context, *Request) (any, error) { return "encrypted", nil },
	})
	server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	lines := make(httpLogLines, 8)
	server.HTTPErrorLog = log.New(lines, "", 0)

	addr, cancel, done := startNotifiedEndpointServer(t, server, "HtTpS://127.0.0.1:0/rpc")
	url := "https://" + addr + "/rpc"

	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}},
		Timeout:   2 * time.Second,
	}
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(endpointRPCRequest))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, `{"jsonrpc":"2.0","result":"encrypted","id":1}`, string(body))

	var dialer net.Dialer

	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	require.NoError(t, err)

	defer conn.Close()

	_, err = io.WriteString(conn, "GET /rpc HTTP/1.1\r\nHost: localhost\r\n\r\n")
	require.NoError(t, err)

	deadline := time.After(2 * time.Second)

	logged := false
	for !logged {
		select {
		case line := <-lines:
			logged = strings.Contains(line, "TLS handshake error") && strings.Contains(line, "client sent an HTTP request")
		case <-deadline:
			t.Fatal("HTTPErrorLog did not receive the plaintext client's TLS handshake error")
		}
	}

	cancel()
	assertEndpointStopped(t, done, http.ErrServerClosed)
}

func TestServerHTTPContext(t *testing.T) {
	type contextKey struct{}

	const value = "serve context value"

	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			entered := make(chan any, 1)
			handlerDone := make(chan error, 1)
			testCtx := t.Context()
			server := NewServer(&mockHandler{
				handleFunc: func(ctx context.Context, _ *Request) (any, error) {
					req, ok := ctx.Value(CtxHTTPRequest).(*http.Request)
					if assert.True(t, ok, "CtxHTTPRequest should hold an *http.Request") &&
						assert.NotNil(t, req, "CtxHTTPRequest should hold a non-nil request") &&
						assert.NotNil(t, req.URL, "HTTP request should have a URL") {
						assert.Equal(t, "/rpc", req.URL.Path)
					}

					entered <- ctx.Value(contextKey{})

					select {
					case <-ctx.Done():
					case <-testCtx.Done():
					}

					handlerDone <- ctx.Err()

					return "finished", nil
				},
			})
			server.HTTPShutdownTimeout = 30 * time.Second

			client := &http.Client{}
			defer client.CloseIdleConnections()

			if scheme == "https" {
				cert, roots := testServerCertificate(t)
				server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
				client.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
			}

			addr := findFreePort(t)
			url := scheme + "://" + addr + "/rpc"
			parent := context.WithValue(testCtx, contextKey{}, value)
			cancel, done := startEndpointServerWithContext(parent, t, server, url, addr)

			req, err := http.NewRequestWithContext(testCtx, http.MethodPost, url, strings.NewReader(endpointRPCRequest))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			clientDone := make(chan error, 1)

			go func() {
				resp, err := client.Do(req)
				if err == nil {
					err = resp.Body.Close()
				}

				clientDone <- err
			}()

			select {
			case got := <-entered:
				assert.Equal(t, value, got, "handler context should carry the ListenAndServe context value")
			case err := <-clientDone:
				t.Fatalf("client returned before handler started: %v", err)
			case <-time.After(2 * time.Second):
				t.Fatal("HTTP handler did not start")
			}

			cancel()

			deadline := time.After(2 * time.Second)

			select {
			case err := <-handlerDone:
				assert.ErrorIs(t, err, context.Canceled)
			case <-deadline:
				t.Fatal("HTTP handler context was not canceled at shutdown start")
			}

			select {
			case err := <-done:
				assert.ErrorIs(t, err, http.ErrServerClosed)
			case <-deadline:
				t.Fatal("ListenAndServe did not return after handler cancellation")
			}
		})
	}
}

func TestServerHTTPShutdownWait(t *testing.T) {
	const timeout = 300 * time.Millisecond

	const early = 200 * time.Millisecond

	for _, name := range []string{"graceful", "forced"} {
		t.Run(name, func(t *testing.T) {
			entered := make(chan struct{})

			release := make(chan struct{})
			defer close(release)

			server := NewServer(&mockHandler{
				handleFunc: func(context.Context, *Request) (any, error) {
					close(entered)
					<-release

					return "finished", nil
				},
			})

			server.HTTPShutdownTimeout = 2 * time.Second
			if name == "forced" {
				server.HTTPShutdownTimeout = timeout
			}

			addr := findFreePort(t)
			url := "http://" + addr + "/rpc"
			cancel, done := startEndpointServer(t, server, url, addr)

			ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(endpointRPCRequest))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			clientDone := make(chan error, 1)

			go func() {
				resp, err := http.DefaultClient.Do(req)
				if err == nil {
					err = resp.Body.Close()
				}

				clientDone <- err
			}()

			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("HTTP handler did not start")
			}

			started := time.Now()

			cancel()

			select {
			case err := <-done:
				t.Fatalf("ListenAndServe returned while handler was blocked after %s: %v", time.Since(started), err)
			case <-time.After(early):
			}

			if name == "graceful" {
				release <- struct{}{}
			}

			select {
			case err := <-done:
				elapsed := time.Since(started)

				assert.ErrorIs(t, err, http.ErrServerClosed)

				if name == "forced" {
					assert.GreaterOrEqual(t, elapsed, timeout)
					assert.Less(t, elapsed, time.Second)
				}
			case <-ctx.Done():
				t.Fatal("ListenAndServe did not return after shutdown")
			}

			select {
			case err := <-clientDone:
				if name == "forced" {
					assert.Error(t, err, "forced close should interrupt the client")
				} else {
					assert.NoError(t, err)
				}
			case <-ctx.Done():
				t.Fatal("HTTP client did not finish")
			}
		})
	}
}

func TestServerTLSConfigKeepsPlaintextSchemes(t *testing.T) {
	cert, _ := testServerCertificate(t)
	server := NewServer(NewFuncHandler(func(context.Context, *Request) (any, error) { return "plaintext", nil }))
	server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	server.HTTPErrorLog = log.New(io.Discard, "", 0)

	t.Run("tcp", func(t *testing.T) {
		addr := findFreePort(t)
		stopServer, done := startEndpointServer(t, server, "tcp:"+addr, addr)
		t.Cleanup(func() {
			stopServer()
			assertEndpointStopped(t, done, net.ErrClosed)
		})

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		var dialer net.Dialer

		conn, err := dialer.DialContext(ctx, "tcp", addr)
		require.NoError(t, err)

		client := NewTransportClientIO(conn)
		defer client.Close()

		resp, err := client.Call(ctx, NewRequest(int64(1), "echo"))
		require.NoError(t, err)

		var got string
		require.NoError(t, resp.Unmarshal(&got))
		assert.Equal(t, "plaintext", got)
	})

	t.Run("http", func(t *testing.T) {
		addr, stopServer, done := startNotifiedEndpointServer(t, server, "HTTP://127.0.0.1:0/rpc")
		url := "http://" + addr + "/rpc"

		t.Cleanup(func() {
			stopServer()
			assertEndpointStopped(t, done, http.ErrServerClosed)
		})

		client := &http.Client{Timeout: 2 * time.Second}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(endpointRPCRequest))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		require.NoError(t, err)

		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.JSONEq(t, `{"jsonrpc":"2.0","result":"plaintext","id":1}`, string(body))
	})
}
