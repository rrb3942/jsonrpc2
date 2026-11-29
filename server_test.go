package jsonrpc2

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockListener implements net.Listener for testing Serve.
type mockListener struct {
	addr       net.Addr
	acceptErr  error
	acceptChan chan net.Conn
	closeChan  chan struct{}
	mu         sync.Mutex
	closed     bool
}

func newMockListener(addr string) *mockListener {
	tcpAddr, _ := net.ResolveTCPAddr("tcp", addr) // Use TCPAddr for simplicity

	return &mockListener{
		acceptChan: make(chan net.Conn),
		closeChan:  make(chan struct{}),
		addr:       tcpAddr,
	}
}

func (m *mockListener) Accept() (net.Conn, error) {
	m.mu.Lock()
	closed := m.closed
	acceptErr := m.acceptErr
	m.mu.Unlock()

	if closed {
		return nil, net.ErrClosed
	}

	if acceptErr != nil {
		return nil, acceptErr
	}

	select {
	case conn := <-m.acceptChan:
		return conn, nil
	case <-m.closeChan:
		return nil, net.ErrClosed
	}
}

func (m *mockListener) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return net.ErrClosed
	}

	m.closed = true
	close(m.closeChan)

	return nil
}

func (m *mockListener) Addr() net.Addr {
	return m.addr
}

func (m *mockListener) InjectConn(conn net.Conn) {
	m.acceptChan <- conn
}

func (m *mockListener) SetAcceptError(err error) {
	m.mu.Lock()
	m.acceptErr = err
	m.mu.Unlock()
}

// mockNetConn implements net.Conn for testing.
type mockNetConn struct {
	deadlineTime time.Time
	io.Reader
	io.Writer
	localAddr  net.Addr
	remoteAddr net.Addr
	closeFunc  func() error
	deadline   *time.Timer
	readChan   chan []byte
	readReq    chan struct{}
	mu         sync.Mutex
	readMu     sync.Mutex
}

func newMockNetConn(r io.Reader, w io.Writer) *mockNetConn {
	mc := &mockNetConn{
		Reader:     r, // Underlying pipe reader
		Writer:     w,
		localAddr:  &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 1234},
		remoteAddr: &net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 5678},
		readChan:   make(chan []byte, 1),   // Buffer 1 read result/error signal
		readReq:    make(chan struct{}, 1), // Buffer 1 read request
		deadline:   time.NewTimer(10 * time.Second),
	}

	mc.deadline.Stop()

	// Start a goroutine to proxy reads from the underlying reader
	go mc.proxyReads()

	return mc
}

// proxyReads runs in a goroutine, handling blocking reads from the underlying Reader.
func (m *mockNetConn) proxyReads() {
	buf := make([]byte, 4096) // Reasonable buffer size

	for {
		// Wait for a read request from the Read method
		_, ok := <-m.readReq
		if !ok {
			// readReq channel was closed by Close(), stop proxying
			return
		}

		// Perform the actual blocking read
		n, err := m.Reader.Read(buf)
		if err != nil {
			// Send error signal (nil slice) or close channel on EOF/close
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				close(m.readChan) // Signal permanent closure
				return
			}
			// For other errors, signal with nil slice for now
			m.readChan <- nil

			continue // Allow further read attempts if needed
		}

		// Send data read (copy to avoid buffer reuse issues)
		dataCopy := make([]byte, n)
		copy(dataCopy, buf[:n])

		m.readChan <- dataCopy
	}
}

func (m *mockNetConn) Read(b []byte) (n int, err error) {
	m.readMu.Lock() // Ensure only one Read call interacts with proxy at a time
	defer m.readMu.Unlock()

	m.mu.Lock()
	deadline := m.deadlineTime
	timer := m.deadline // Get the timer itself for select
	m.mu.Unlock()

	// Check if deadline has already passed *before* attempting read
	if !deadline.IsZero() && time.Now().After(deadline) {
		return 0, os.ErrDeadlineExceeded
	}

	// Signal the proxy goroutine to perform a read
	select {
	case m.readReq <- struct{}{}:
		// Successfully requested a read from the proxy
	default:
		// This case should ideally not happen due to readMu,
		// but indicates a logic error or proxy not running.
		return 0, errors.New("mockNetConn: concurrent read attempt or proxy stopped")
	}

	// Wait for data from the proxy or deadline timeout
	var deadlineC <-chan time.Time
	if timer != nil {
		deadlineC = timer.C
	}

	select {
	case data, ok := <-m.readChan:
		if !ok {
			// Channel closed by proxy, indicating EOF or pipe closed
			return 0, io.EOF
		}

		if data == nil {
			// Proxy signaled an error other than EOF/close
			// Return a generic error; specific error info isn't passed via nil signal
			return 0, io.ErrUnexpectedEOF // Or os.ErrDeadlineExceeded if that's the likely cause?
		}
		// Got data
		n = copy(b, data)

		return n, nil
	case <-deadlineC:
		// Deadline timer fired while waiting for read result
		return 0, os.ErrDeadlineExceeded
	}
}

func (m *mockNetConn) Write(b []byte) (n int, err error) {
	m.mu.Lock()
	deadline := m.deadlineTime
	m.mu.Unlock()

	// Check if deadline has already passed
	if !deadline.IsZero() && time.Now().After(deadline) {
		return 0, os.ErrDeadlineExceeded
	}

	// Basic implementation using the embedded writer
	return m.Writer.Write(b)
}

func (m *mockNetConn) Close() error {
	// Use the custom closeFunc if provided (used in tests to track closure)
	if m.closeFunc != nil {
		// The closeFunc MUST now handle closing pipes appropriately
		// (specifically the writer pipe to unblock the proxy reader).
		return m.closeFunc()
	}

	// Default close behavior: stop proxy and close underlying reader/writer
	m.mu.Lock()
	select {
	case <-m.readReq: // Already closed?
	default:
		close(m.readReq) // Stop the proxy goroutine by closing the request channel
	}
	m.mu.Unlock()

	var errs []error
	// Close underlying pipes/closers if they implement io.Closer
	if rc, ok := m.Reader.(io.Closer); ok {
		if err := rc.Close(); err != nil && !errors.Is(err, os.ErrClosed) { // Ignore already closed error
			errs = append(errs, err)
		}
	}

	if wc, ok := m.Writer.(io.Closer); ok {
		if err := wc.Close(); err != nil && !errors.Is(err, os.ErrClosed) { // Ignore already closed error
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (m *mockNetConn) LocalAddr() net.Addr {
	return m.localAddr
}

func (m *mockNetConn) RemoteAddr() net.Addr {
	return m.remoteAddr
}

func (m *mockNetConn) SetDeadline(t time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.deadlineTime = t // Store the actual deadline time

	if m.deadline != nil {
		m.deadline.Stop()
	}

	// If the deadline is zero or in the past, don't start a timer
	if t.IsZero() {
		return nil
	}

	m.deadline.Reset(time.Until(t))

	return nil
}

func (m *mockNetConn) SetReadDeadline(t time.Time) error {
	return m.SetDeadline(t) // Simplified for mock
}

func (m *mockNetConn) SetWriteDeadline(t time.Time) error {
	return m.SetDeadline(t) // Simplified for mock
}

func TestNewServer(t *testing.T) {
	handler := &mockHandler{}
	server := NewServer(handler)

	require.NotNil(t, server, "NewServer should return a non-nil server")
	assert.Equal(t, handler, server.handler, "Handler should be set")
	assert.NotNil(t, server.NewEncoder, "NewEncoder should be set to default")
	assert.NotNil(t, server.NewDecoder, "NewDecoder should be set to default")
	assert.NotNil(t, server.NewPacketEncoder, "NewPacketEncoder should be set to default")
	assert.NotNil(t, server.NewPacketDecoder, "NewPacketDecoder should be set to default")
	assert.Equal(t, time.Duration(DefaultHTTPReadTimeout)*time.Second, server.HTTPReadTimeout, "HTTPReadTimeout should have default value")
	assert.Equal(t, time.Duration(DefaultHTTPShutdownTimeout)*time.Second, server.HTTPShutdownTimeout, "HTTPShutdownTimeout should have default value")

	expectedPacketRoutines := min(runtime.NumCPU(), runtime.GOMAXPROCS(-1))
	assert.Equal(t, expectedPacketRoutines, server.PacketRoutines, "PacketRoutines should have default value")
}

func TestServer_ListenAndServe_SchemeRouting(t *testing.T) {
	handler := &mockHandler{}
	server := NewServer(handler)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel() // Ensure context is cancelled eventually

	//nolint:govet //Do not reorder test struct
	tests := []struct {
		name        string
		uri         string
		expectError error
		expectType  string // "conn", "packet", "http", "error"
	}{
		{"tcp", "tcp:127.0.0.1:0", net.ErrClosed, "conn"}, // Use port 0 for auto-assign, expect ErrClosed on cancel
		{"tcp4", "tcp4:127.0.0.1:0", net.ErrClosed, "conn"},
		{"tcp6", "tcp6:[::1]:0", net.ErrClosed, "conn"},
		{"udp", "udp:127.0.0.1:0", net.ErrClosed, "packet"},
		{"udp4", "udp4:127.0.0.1:0", net.ErrClosed, "packet"},
		{"udp6", "udp6:[::1]:0", net.ErrClosed, "packet"},
		{"http", "http://127.0.0.1:8080", http.ErrServerClosed, "http"},
		{"unix", "unix:" + filepath.Join(t.TempDir(), "test.sock"), net.ErrClosed, "conn"},
		{"unixgram", "unixgram://" + filepath.Join(t.TempDir(), "testgram.sock"), net.ErrClosed, "packet"},
		// unixpacket might not be supported on all platforms, skip for broad compatibility or add build tags
		// {"unixpacket", "unixpacket:///tmp/testpacket.sock", net.ErrClosed, "packet"},
		{"invalid_uri", "::invalid::", &url.Error{}, "error"},
		{"unknown_scheme", "ftp://localhost/file", ErrUnknownScheme, "error"},
		{"no_scheme", "127.0.0.1:9090", &url.Error{}, "error"}, // url.Parse needs scheme
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Use a short timeout context for listen calls to prevent hangs
			listenCtx, listenCancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer listenCancel()

			err := server.ListenAndServe(listenCtx, tt.uri)
			urlErr := &url.Error{}

			if tt.expectError != nil {
				require.Error(t, err, "ListenAndServe should return an error for %s", tt.uri)
				// Use errors.Is for wrapped errors, check type for others
				//nolint:gocritic //If we edit this, remake to switch statement
				if errors.Is(tt.expectError, net.ErrClosed) || errors.Is(tt.expectError, http.ErrServerClosed) {
					// These errors occur because the context timed out / was cancelled quickly, which is expected
					assert.ErrorIs(t, err, tt.expectError, "Error should be or wrap %T for %s", tt.expectError, tt.uri)
				} else if errors.As(tt.expectError, &urlErr) {
					assert.IsType(t, tt.expectError, err, "Error should be type %T for %s", tt.expectError, tt.uri)
				} else {
					assert.ErrorIs(t, err, tt.expectError, "Error should be %v for %s", tt.expectError, tt.uri)
				}
			} else {
				// This case should ideally not be hit with the timeout context,
				// but check for no error if tt.expectError was nil.
				assert.NoError(t, err, "ListenAndServe should not return an error for %s", tt.uri)
			}
			// We can't easily verify the *type* of listener started without more complex mocks or reflection.
			// The error checking above gives some confidence the correct path was taken.
		})
	}
}

func TestServer_Serve(t *testing.T) {
	handler := &mockHandler{}
	server := NewServer(handler)
	listener := newMockListener("127.0.0.1:12345")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var wg sync.WaitGroup

	wg.Add(1)

	serveErr := make(chan error, 1)

	go func() {
		defer wg.Done()

		serveErr <- server.Serve(ctx, listener)
	}()

	// Inject a connection
	connReadPipe, connWritePipe := io.Pipe()
	mockNetConn := newMockNetConn(connReadPipe, connWritePipe)
	connClosed := make(chan struct{})
	mockNetConn.closeFunc = func() error { // Ensure close is tracked
		select {
		case <-connClosed:
		default:
			close(connClosed)
		}
		// Close the writer pipe to signal EOF to the reader side (proxyReads)
		return connWritePipe.Close()
	}

	listener.InjectConn(mockNetConn)

	// Cancel the context to stop the server
	cancel()

	// Wait for the connection to be processed (or timeout)
	// We expect the RPCServer.Run inside Serve to block until context cancel or conn close
	select {
	case <-connClosed:
		// Connection was closed, likely by RPCServer exiting
	case <-time.After(2 * time.Second): // Increased timeout
		t.Fatal("Timeout waiting for mock connection to be closed")
	}

	// Wait for Serve goroutine to exit
	wg.Wait()

	// Check the error returned by Serve
	err := <-serveErr
	require.Error(t, err, "Serve should return an error after context cancellation")
	// The error might be context.Canceled or net.ErrClosed depending on timing
	assert.True(t, errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed), "Serve error should be context.Canceled or net.ErrClosed")

	// Test Accept error
	ctxErr, cancelErr := context.WithCancel(t.Context())
	defer cancelErr()

	listenerErr := newMockListener("127.0.0.1:12346")
	expectedErr := errors.New("accept failed")
	listenerErr.SetAcceptError(expectedErr)

	err = server.Serve(ctxErr, listenerErr) // Run synchronously for error check
	require.Error(t, err, "Serve should return error from Accept")
	assert.ErrorIs(t, err, expectedErr, "Serve error should wrap the Accept error")
}

type acceptFuncListener struct {
	*mockListener
	accept func() (net.Conn, error)
}

func (l *acceptFuncListener) Accept() (net.Conn, error) {
	return l.accept()
}

func temporaryAcceptError() error {
	return &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", syscall.EMFILE)}
}

func TestServer_Serve_RetriesTemporaryAcceptError(t *testing.T) {
	client, conn := net.Pipe()
	defer client.Close()
	defer conn.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	listener := newMockListener("127.0.0.1:0")
	acceptErr := temporaryAcceptError()
	attempts := 0
	server := NewServer(NewFuncHandler(testHandler))
	done := make(chan error, 1)

	go func() {
		done <- server.Serve(ctx, &acceptFuncListener{
			mockListener: listener,
			accept: func() (net.Conn, error) {
				attempts++
				switch attempts {
				case 1, 2, 3:
					return nil, acceptErr
				case 4:
					return conn, nil
				default:
					return listener.Accept()
				}
			},
		})
	}()

	require.NoError(t, client.SetDeadline(time.Now().Add(2*time.Second)))
	_, err := io.WriteString(client, reqPingBody+"\n")
	require.NoError(t, err, "writing ping after temporary Accept errors")
	reply, err := bufio.NewReader(client).ReadString('\n')
	require.NoError(t, err, "reading ping reply after temporary Accept errors")
	assert.JSONEq(t, pingReply, reply)

	select {
	case err := <-done:
		t.Fatalf("Serve returned before cancellation: %v", err)
	default:
	}

	cancel()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}
}

func TestServer_Serve_CancelAcceptBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		client, conn := net.Pipe()
		require.NoError(t, client.Close())

		defer conn.Close()

		wantGaps := []time.Duration{
			5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond,
			80 * time.Millisecond, 160 * time.Millisecond, 320 * time.Millisecond, 640 * time.Millisecond,
			time.Second, time.Second,
			0,                    // Accept succeeds and the next call starts immediately.
			5 * time.Millisecond, // The first retry after success starts at the minimum again.
		}
		acceptSuccessCall := slices.Index(wantGaps, 0) + 1
		calls := make([]time.Time, 0, len(wantGaps)+1)
		backingOff := make(chan struct{})
		acceptErr := temporaryAcceptError()
		listener := &acceptFuncListener{
			mockListener: newMockListener("127.0.0.1:0"),
			accept: func() (net.Conn, error) {
				if len(calls) == cap(calls) {
					return nil, net.ErrClosed
				}

				calls = append(calls, time.Now())

				switch len(calls) {
				case acceptSuccessCall:
					return conn, nil
				case cap(calls):
					close(backingOff)
				}

				return nil, acceptErr
			},
		}
		server := NewServer(NewFuncHandler(testHandler))
		done := make(chan error, 1)

		go func() { done <- server.Serve(ctx, listener) }()

		select {
		case <-backingOff:
		case err := <-done:
			t.Fatalf("Serve returned before the final backoff: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("Serve did not reach the final backoff")
		}

		// Keep the fake clock at the start of the final retry timer.
		synctest.Wait()
		require.Len(t, calls, len(wantGaps)+1)

		for i, want := range wantGaps {
			assert.Equal(t, want, calls[i+1].Sub(calls[i]), "gap between Accept calls %d and %d", i+1, i+2)
		}

		start := time.Now()

		cancel()

		select {
		case err := <-done:
			assert.ErrorIs(t, err, context.Canceled)
			assert.ErrorIs(t, err, acceptErr)
			assert.Zero(t, time.Since(start), "fake time elapsed after cancellation")
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not return after cancellation during Accept backoff")
		}
	})
}

func TestServer_Serve_OnAcceptError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wantDelays := []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond}
		acceptErrors := []*net.OpError{
			{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", syscall.EMFILE)},
			{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", syscall.EINTR)},
			{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", syscall.ETIMEDOUT)},
		}
		permanentErr := errors.New("accept failed")

		var acceptTimes []time.Time

		listener := &acceptFuncListener{
			mockListener: newMockListener("127.0.0.1:0"),
			accept: func() (net.Conn, error) {
				acceptTimes = append(acceptTimes, time.Now())
				if len(acceptTimes) <= len(acceptErrors) {
					return nil, acceptErrors[len(acceptTimes)-1]
				}

				return nil, permanentErr
			},
		}

		type hookCall struct {
			err   error
			at    time.Time
			delay time.Duration
		}

		var calls []hookCall

		server := NewServer(NewFuncHandler(testHandler))
		server.OnAcceptError = func(err error, delay time.Duration) {
			calls = append(calls, hookCall{err: err, delay: delay, at: time.Now()})
		}

		err := server.Serve(t.Context(), listener)
		assert.ErrorIs(t, err, permanentErr)
		require.Len(t, calls, len(wantDelays), "OnAcceptError calls")
		require.Len(t, acceptTimes, len(wantDelays)+1, "Accept calls")

		for i, call := range calls {
			assert.ErrorIs(t, call.err, acceptErrors[i], "OnAcceptError call %d", i+1)
			assert.Equal(t, wantDelays[i], call.delay, "OnAcceptError delay for call %d", i+1)
			assert.Equal(t, acceptTimes[i], call.at, "OnAcceptError time for call %d", i+1)
			assert.Equal(t, call.delay, acceptTimes[i+1].Sub(call.at), "time from OnAcceptError call %d to the next Accept", i+1)
		}
	})
}

func TestServer_Serve_ReturnsPermanentAcceptError(t *testing.T) {
	check := func(t *testing.T, listener net.Listener, wantErr error) {
		t.Helper()

		server := NewServer(NewFuncHandler(testHandler))
		done := make(chan error, 1)

		go func() { done <- server.Serve(t.Context(), listener) }()

		select {
		case err := <-done:
			assert.ErrorIs(t, err, wantErr)
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not return after a permanent Accept error")
		}
	}

	t.Run("closed listener", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		require.NoError(t, listener.Close())

		check(t, listener, net.ErrClosed)
	})

	t.Run("wrapped temporary error is not retried", func(t *testing.T) {
		err := fmt.Errorf("wrapped: %w", context.DeadlineExceeded)
		listener := newMockListener("127.0.0.1:0")
		listener.SetAcceptError(err)

		check(t, listener, err)
	})
}

// mockBinder for testing Binder integration.
//
//nolint:containedctx //For testing
type mockBinder struct {
	bindCalled chan struct{}
	boundCtx   context.Context
	boundRPC   *RPCServer
	boundStop  context.CancelCauseFunc
}

func newMockBinder() *mockBinder {
	return &mockBinder{bindCalled: make(chan struct{}, 1)}
}

func (m *mockBinder) Bind(ctx context.Context, rpc *RPCServer, stop context.CancelCauseFunc) {
	m.boundCtx = ctx
	m.boundRPC = rpc

	m.boundStop = stop
	m.bindCalled <- struct{}{} // Signal that Bind was called
}

func TestServer_Serve_WithBinder(t *testing.T) {
	handler := &mockHandler{}
	binder := newMockBinder()
	server := NewServer(handler)
	server.Binder = binder // Assign the binder

	listener := newMockListener("127.0.0.1:12347")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var wg sync.WaitGroup

	wg.Add(1)

	serveErr := make(chan error, 1)

	go func() {
		defer wg.Done()

		serveErr <- server.Serve(ctx, listener)
	}()

	// Inject a connection
	connReadPipe, connWritePipe := io.Pipe()
	mockNetConn := newMockNetConn(connReadPipe, connWritePipe)
	connClosed := make(chan struct{})
	// Close the writer pipe to signal EOF to the reader side (proxyReads)
	mockNetConn.closeFunc = func() error {
		select {
		case <-connClosed:
		default:
			close(connClosed)
		}

		return connWritePipe.Close()
	}

	listener.InjectConn(mockNetConn)

	// Wait for Binder.Bind to be called
	select {
	case <-binder.bindCalled:
		// Bind was called, check parameters
		require.NotNil(t, binder.boundCtx, "Binder context should not be nil")
		require.NotNil(t, binder.boundRPC, "Binder RPCServer should not be nil")
		require.NotNil(t, binder.boundStop, "Binder stop func should not be nil")
		assert.Equal(t, mockNetConn, binder.boundCtx.Value(CtxNetConn), "Context should contain the net.Conn")

		// Simulate binder stopping the connection processing
		binder.boundStop(errors.New("stopped by binder"))

	case <-time.After(1 * time.Second):
		t.Fatal("Timeout waiting for Binder.Bind to be called")
	}

	// Wait for the connection handler goroutine to finish (due to stop call)
	select {
	case <-connClosed:
		// Connection was closed as expected
	case <-time.After(1 * time.Second):
		t.Fatal("Timeout waiting for mock connection to be closed after binder stop")
	}

	// Cancel the main server context
	cancel()
	wg.Wait() // Wait for Serve to exit

	err := <-serveErr
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed), "Serve error should be context.Canceled or net.ErrClosed")
}

func TestServer_ServePacket(t *testing.T) {
	handler := &mockHandler{}
	server := NewServer(handler)
	server.PacketRoutines = 2 // Use multiple routines for testing
	mockPC := newMockPacketConn()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var wg sync.WaitGroup

	wg.Add(1)

	serveErr := make(chan error, 1)

	go func() {
		defer wg.Done()
		// ServePacket blocks until context cancel or internal error in all routines
		serveErr <- server.ServePacket(ctx, mockPC)
	}()

	// Simulate receiving a packet (this would trigger DecodeFrom in RPCServer)
	// We can't easily test the full RPC flow here, but we can verify ServePacket runs
	// and stops correctly.
	mockPC.SendData([]byte(`{"jsonrpc":"2.0","method":"test","id":1}`))

	// Allow some time for routines to potentially start processing
	time.Sleep(100 * time.Millisecond)

	// Cancel the context to stop the server
	cancel()

	// Wait for ServePacket goroutine to exit
	wg.Wait()

	// Check the error returned by ServePacket
	err := <-serveErr
	// Expect context.Canceled or context.DeadlineExceeded if DecodeFrom was blocked
	// Or potentially net.ErrClosed if ReadFrom returned it due to Close.
	// Or nil if it exited cleanly on cancel before erroring.
	if err != nil {
		assert.True(t, errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, net.ErrClosed),
			"ServePacket error should reflect context cancellation or closed connection, got: %v", err)
	}

	// Verify context contains the packet conn
	pCtx := context.WithValue(t.Context(), CtxNetPacketConn, mockPC)
	assert.Equal(t, mockPC, pCtx.Value(CtxNetPacketConn), "Context should contain the net.PacketConn")

	// Test ReadFrom error propagation
	ctxErr, cancelErr := context.WithCancel(t.Context())
	defer cancelErr()

	mockPCErr := newMockPacketConn()
	expectedErr := errors.New("readfrom failed")
	mockPCErr.SetReadError(expectedErr) // Set error to be returned by ReadFrom

	err = server.ServePacket(ctxErr, mockPCErr) // Run synchronously
	require.Error(t, err, "ServePacket should return error from ReadFrom")
	// The error from Run inside ServePacket gets wrapped
	assert.ErrorContains(t, err, expectedErr.Error(), "ServePacket error should contain the ReadFrom error")
}

func TestServer_ServePacket_SizeLimit(t *testing.T) {
	for _, network := range []string{"udp", "unixgram"} {
		t.Run(network, func(t *testing.T) {
			serverAddr, clientAddr := "127.0.0.1:0", "127.0.0.1:0"

			if network == "unixgram" {
				if runtime.GOOS == "windows" {
					t.Skip("unixgram sockets are unsupported on Windows")
				}

				dir := t.TempDir()
				serverAddr = filepath.Join(dir, "server")
				clientAddr = filepath.Join(dir, "client")
			}

			conn, err := net.ListenPacket(network, serverAddr)
			require.NoError(t, err)

			defer conn.Close()

			client, err := net.ListenPacket(network, clientAddr)
			require.NoError(t, err)

			defer client.Close()

			var calls atomic.Int32

			server := NewServer(NewFuncHandler(func(ctx context.Context, req *Request) (any, error) {
				calls.Add(1)
				return testHandler(ctx, req)
			}))
			server.PacketRoutines = 1
			server.NewPacketDecoder = func(conn net.PacketConn) PacketDecoder {
				decoder := NewPacketConnDecoder(conn)
				decoder.SetLimit(int64(len(reqPingBody)))

				return decoder
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)

			go func() { done <- server.ServePacket(ctx, conn) }()

			defer func() {
				cancel()

				select {
				case err := <-done:
					assert.ErrorIs(t, err, context.Canceled, "ServePacket after cancellation")
				case <-time.After(2 * time.Second):
					t.Error("ServePacket did not return after cancellation")
				}
			}()

			require.NoError(t, client.SetDeadline(time.Now().Add(2*time.Second)))

			send := func(request string) {
				t.Helper()

				_, err := client.WriteTo([]byte(request), conn.LocalAddr())
				require.NoError(t, err, "sending %q", request)
			}

			receive := func() string {
				t.Helper()

				var reply [512]byte

				n, _, err := client.ReadFrom(reply[:])
				require.NoError(t, err, "reading reply on %s", network)

				return string(reply[:n])
			}

			send(reqPingBody + "extra")

			// Windows ReadFrom loses the sender address on WSAEMSGSIZE.
			if runtime.GOOS != "windows" {
				assert.JSONEq(t, `{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"Message too large"}}`,
					receive(), "reply to oversized datagram")
				assert.Zero(t, calls.Load(), "handler calls after oversized datagram")
			}

			send(reqPingBody)
			assert.JSONEq(t, pingReply, receive(), "reply to datagram at the limit")
			assert.EqualValues(t, 1, calls.Load(), "handler calls after datagram at the limit")
		})
	}
}

func TestServer_ServePacket_WithBinder(t *testing.T) {
	handler := &mockHandler{}
	binder := newMockBinder()
	server := NewServer(handler)
	server.Binder = binder    // Assign the binder
	server.PacketRoutines = 1 // Simplify test with one routine

	mockPC := newMockPacketConn()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var wg sync.WaitGroup

	wg.Add(1)

	serveErr := make(chan error, 1)

	go func() {
		defer wg.Done()

		serveErr <- server.ServePacket(ctx, mockPC)
	}()

	// Wait for Binder.Bind to be called (should happen quickly as routine starts)
	select {
	case <-binder.bindCalled:
		// Bind was called, check parameters
		require.NotNil(t, binder.boundCtx, "Binder context should not be nil")
		require.NotNil(t, binder.boundRPC, "Binder RPCServer should not be nil")
		require.NotNil(t, binder.boundStop, "Binder stop func should not be nil")
		assert.Equal(t, mockPC, binder.boundCtx.Value(CtxNetPacketConn), "Context should contain the net.PacketConn")

		// Simulate binder stopping the server processing
		binder.boundStop(errors.New("stopped by binder"))

	case <-time.After(1 * time.Second):
		t.Fatal("Timeout waiting for Binder.Bind to be called")
	}

	// Wait for ServePacket goroutine to exit (due to stop call)
	wg.Wait()

	err := <-serveErr
	require.Error(t, err, "ServePacket should return an error after binder stop")
	// The error originates from the rpcServer.Run call which gets cancelled by the binder's stop
	assert.ErrorContains(t, err, "stopped by binder", "ServePacket error should reflect binder stop reason")

	// Ensure main context cancel doesn't interfere if already stopped
	cancel()
}

func TestServer_listenAndServeHTTP(t *testing.T) {
	handler := &mockHandler{
		handleFunc: func(ctx context.Context, req *Request) (any, error) {
			// Check context propagation
			httpReq, ok := ctx.Value(CtxHTTPRequest).(*http.Request)
			assert.True(t, ok, "Should be an *http.Request")
			assert.NotNil(t, httpReq, "Context should contain HTTPRequest")
			assert.Equal(t, "/rpc", httpReq.URL.Path)

			if req.Method == "echo" {
				return "echo_response", nil
			}

			return nil, ErrMethodNotFound
		},
	}
	server := NewServer(handler)
	server.HTTPReadTimeout = 1 * time.Second
	server.HTTPShutdownTimeout = 2 * time.Second

	// Create a test HTTP server
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate the core logic of listenAndServeHTTP's handler setup
		httpHandler := NewHTTPHandler(server.handler)
		httpHandler.Binder = server.Binder // Pass binder if set
		httpHandler.NewDecoder = server.NewDecoder
		httpHandler.NewEncoder = server.NewEncoder
		httpHandler.ServeHTTP(w, r)
	}))
	defer testServer.Close()

	// --- Test successful request ---
	reqBody := `{"jsonrpc":"2.0", "method":"echo", "id": 1}`
	resp, err := http.Post(testServer.URL+"/rpc", "application/json", strings.NewReader(reqBody))
	require.NoError(t, err, "HTTP POST request failed")

	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode, "HTTP status code should be OK")
	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	expectedResp := `{"jsonrpc":"2.0","result":"echo_response","id":1}`
	assert.JSONEq(t, expectedResp, string(respBody), "HTTP response body mismatch")

	// --- Test shutdown behavior (simulated) ---
	// We can't directly test the httpServer.Shutdown logic easily without
	// actually running listenAndServeHTTP in a goroutine and cancelling its context.
	// However, we know NewServer sets the timeouts, and the code uses them.
	// We can verify the timeouts are set on the *Server instance.
	assert.Equal(t, 1*time.Second, server.HTTPReadTimeout)
	assert.Equal(t, 2*time.Second, server.HTTPShutdownTimeout)

	// --- Test listenAndServeHTTP directly (mocking ListenAndServe) ---
	// This part is tricky because listenAndServeHTTP calls httpServer.ListenAndServe()
	// which blocks. We can test the setup part.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Create a temporary listener to get a free port
	tempLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	addr := tempLn.Addr().String()
	require.NoError(t, tempLn.Close()) // Close immediately, we just needed the address

	httpURL := fmt.Sprintf("http://%s/rpc", addr)
	uri, err := url.Parse(httpURL)
	require.NoError(t, err)

	errChan := make(chan error, 1)
	go func() {
		// This will try to listen on the addr. We cancel quickly.
		errChan <- server.listenAndServeHTTP(ctx, uri)
	}()

	// Give it a moment to start listening, then cancel
	time.Sleep(50 * time.Millisecond)
	cancel()

	// Wait for the goroutine to exit and check the error
	select {
	case err := <-errChan:
		// Expect ErrServerClosed because we cancelled the context, triggering Shutdown
		require.ErrorIs(t, err, http.ErrServerClosed, "listenAndServeHTTP should return ErrServerClosed on context cancel")
	case <-time.After(3 * time.Second): // Use shutdown timeout + buffer
		t.Fatal("Timeout waiting for listenAndServeHTTP goroutine to exit")
	}
}

// Helper to clean up unix sockets if they exist.
func cleanupSocket(path string) {
	if _, err := os.Stat(path); err == nil {
		os.Remove(path)
	}
}

func TestServer_ListenAndServe_Unix(t *testing.T) {
	// Test Unix Domain Socket (connection-oriented)
	handler := &mockHandler{}
	server := NewServer(handler)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond) // Short timeout
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "test_conn.sock")
	cleanupSocket(sockPath) // Ensure clean state

	defer cleanupSocket(sockPath)

	uri := "unix://" + sockPath

	err := server.ListenAndServe(ctx, uri)
	// Expect ErrClosed because context times out quickly, closing the listener
	require.ErrorIs(t, err, net.ErrClosed, "ListenAndServe(unix) should return ErrClosed on context timeout")
}

func TestServer_ListenAndServe_UnixGram(t *testing.T) {
	// Test Unix Domain Socket (packet-oriented)
	handler := &mockHandler{}
	server := NewServer(handler)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond) // Short timeout
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "test_gram.sock")
	cleanupSocket(sockPath) // Ensure clean state

	defer cleanupSocket(sockPath)

	uri := "unixgram://" + sockPath

	err := server.ListenAndServe(ctx, uri)
	// Expect context.Canceled or similar from ServePacket when context times out
	require.Error(t, err, "ListenAndServe(unixgram) should return an error on context timeout")
	assert.True(t, errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) || errors.Is(err, context.DeadlineExceeded), "Error should indicate context cancellation or closed connection")
}
