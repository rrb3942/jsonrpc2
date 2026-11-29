package jsonrpc2

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockPacketConn simulates a net.PacketConn for testing.
type mockPacketConn struct {
	readChan         chan []byte
	writeChan        chan []byte
	closeChan        chan struct{}
	readDeadline     *time.Timer
	writeDeadline    *time.Timer
	localAddr        net.Addr
	remoteAddr       net.Addr
	readErr          error // Error to return on ReadFrom
	readDeadlineErr  error // Error to return once on SetReadDeadline
	writeErr         error // Error to return on WriteTo
	closeErr         error // Error to return on Close
	mu               sync.Mutex
	closed           bool
	readDeadlineSet  bool // Tracks if SetReadDeadline was called with non-zero time
	writeDeadlineSet bool // Tracks if SetReadDeadline was called with non-zero time
}

func newMockPacketConn() *mockPacketConn {
	return &mockPacketConn{
		readChan:   make(chan []byte, 10), // Buffered to allow sending before read
		writeChan:  make(chan []byte, 10),
		closeChan:  make(chan struct{}),
		localAddr:  &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 1234},
		remoteAddr: &net.UDPAddr{IP: net.ParseIP("198.51.100.1"), Port: 5678},
	}
}

func (m *mockPacketConn) ReadFrom(p []byte) (n int, addr net.Addr, err error) {
	m.mu.Lock()
	deadline := m.readDeadline
	readErr := m.readErr
	closed := m.closed
	m.mu.Unlock()

	if closed {
		return 0, nil, net.ErrClosed
	}

	if readErr != nil {
		return 0, m.remoteAddr, readErr
	}

	select {
	case <-m.closeChan:
		return 0, nil, net.ErrClosed
	case data := <-m.readChan:
		n = copy(p, data)
		return n, m.remoteAddr, nil
	case <-deadline.C:
		return 0, nil, os.ErrDeadlineExceeded
	}
}

func (m *mockPacketConn) WriteTo(p []byte, _ net.Addr) (n int, err error) {
	m.mu.Lock()
	deadline := m.writeDeadline
	writeErr := m.writeErr
	closed := m.closed
	m.mu.Unlock()

	if closed {
		return 0, net.ErrClosed
	}

	if writeErr != nil {
		if writeErr.Error() == "force block" {
			<-deadline.C
			return 0, os.ErrDeadlineExceeded
		}

		return 0, writeErr
	}

	select {
	case <-m.closeChan:
		return 0, net.ErrClosed
	case m.writeChan <- p:
		return len(p), nil
	case <-deadline.C:
		return 0, os.ErrDeadlineExceeded
	}
}

func (m *mockPacketConn) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return m.closeErr // Typically net.ErrClosed if already closed
	}

	m.closed = true
	close(m.closeChan)

	if m.readDeadline != nil {
		m.readDeadline.Stop()
	}

	if m.writeDeadline != nil {
		m.writeDeadline.Stop()
	}

	return m.closeErr
}

func (m *mockPacketConn) LocalAddr() net.Addr {
	return m.localAddr
}

func (m *mockPacketConn) SetDeadline(t time.Time) error {
	if err := m.SetReadDeadline(t); err != nil {
		return err
	}

	return m.SetWriteDeadline(t)
}

func (m *mockPacketConn) SetReadDeadline(t time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.readDeadlineErr; err != nil {
		m.readDeadlineErr = nil
		return err
	}

	if m.readDeadline == nil {
		// Initialize timer in a stopped state
		m.readDeadline = time.NewTimer(time.Until(t)) // Long duration, will be reset
	}

	// Zero time means stop
	if t.IsZero() {
		m.readDeadline.Stop()
		m.readDeadlineSet = false // Mark deadline as cleared
	} else {
		m.readDeadline.Reset(time.Until(t))
		m.readDeadlineSet = true // Mark deadline as active
	}

	return nil
}

func (m *mockPacketConn) SetWriteDeadline(t time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.writeDeadline == nil {
		// Initialize timer in a stopped state
		m.writeDeadline = time.NewTimer(time.Until(t)) // Long duration, will be reset
	}

	// Zero time means stop
	if t.IsZero() {
		m.writeDeadline.Stop()
		m.writeDeadlineSet = false
	} else {
		m.writeDeadline.Reset(time.Until(t))
		m.writeDeadlineSet = true
	}

	return nil
}

// SetReadError sets an error to be returned by the next ReadFrom call.
func (m *mockPacketConn) SetReadError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.readErr = err
}

// Helper to send data to the mock connection.
func (m *mockPacketConn) SendData(data []byte) {
	m.readChan <- data
}

// Helper to receive data from the mock connection's write channel.
func (m *mockPacketConn) ReceiveData(timeout time.Duration) ([]byte, error) {
	select {
	case data := <-m.writeChan:
		return data, nil
	case <-time.After(timeout):
		return nil, errors.New("timeout waiting for data on write channel")
	}
}

// Ensure mockPacketConn implements net.PacketConn.
var _ net.PacketConn = (*mockPacketConn)(nil)

func TestNewPacketDecoder(t *testing.T) {
	t.Parallel()

	conn := newMockPacketConn()
	defer conn.Close()

	decoder := NewPacketDecoder(conn)
	require.NotNil(t, decoder)

	// Send some data
	jsonData := `{"key": "value"}`
	conn.SendData([]byte(jsonData))

	var result map[string]string

	addr, err := decoder.DecodeFrom(t.Context(), &result)
	require.NoError(t, err)
	assert.Equal(t, conn.remoteAddr, addr)
	assert.Equal(t, "value", result["key"])
}

func TestPacketConnDecoder_DecodeFrom_Success(t *testing.T) {
	t.Parallel()

	conn := newMockPacketConn()
	defer conn.Close()

	decoder := NewPacketConnDecoder(conn)

	jsonData := `{"jsonrpc": "2.0", "id": 1, "method": "test"}`
	conn.SendData([]byte(jsonData))

	var req Request

	addr, err := decoder.DecodeFrom(t.Context(), &req)
	require.NoError(t, err)
	assert.Equal(t, conn.remoteAddr, addr)
	assert.Equal(t, json.Number("1"), req.ID.value)
	assert.Equal(t, "test", req.Method)
}

func TestPacketConnDecoder_SetIdleTimeout(t *testing.T) {
	t.Parallel()

	conn := newMockPacketConn()
	// Do not close conn immediately, let the timeout handle it or the test end
	decoder := NewPacketConnDecoder(conn)
	timeout := 50 * time.Millisecond
	decoder.SetIdleTimeout(timeout)

	ctx, cancel := context.WithTimeout(t.Context(), 2*timeout) // Context longer than idle timeout
	defer cancel()

	var result map[string]string

	startTime := time.Now()
	addr, err := decoder.DecodeFrom(ctx, &result)
	duration := time.Since(startTime)

	// Close connection after test finishes or times out
	defer conn.Close()

	require.Error(t, err)
	assert.Nil(t, addr) // No address received on timeout
	// Expecting the timeout error from the mock connection or context deadline exceeded
	assert.True(t, errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded), "Expected timeout error, got: %v", err)
	assert.GreaterOrEqual(t, duration, timeout, "DecodeFrom should have taken at least the idle timeout duration")
	assert.Less(t, duration, 2*timeout, "DecodeFrom should not have waited for the full context timeout")

	// Verify SetReadDeadline was called correctly
	conn.mu.Lock()
	deadlineWasSet := conn.readDeadlineSet
	conn.mu.Unlock()
	assert.True(t, deadlineWasSet, "SetReadDeadline should have been called with a non-zero time")
}

func TestPacketConnDecoder_DecodeFrom_ContextCancellation(t *testing.T) {
	t.Parallel()

	conn := newMockPacketConn()
	defer conn.Close() // Ensure closed eventually

	decoder := NewPacketConnDecoder(conn)

	ctx, cancel := context.WithCancel(t.Context())

	var result map[string]string

	errChan := make(chan error, 1)
	addrChan := make(chan net.Addr, 1)

	go func() {
		addr, err := decoder.DecodeFrom(ctx, &result)
		addrChan <- addr

		errChan <- err
	}()

	// Wait a moment to ensure DecodeFrom has started and might be blocking
	time.Sleep(20 * time.Millisecond)

	// Cancel the context
	cancel()

	// Wait for DecodeFrom to return
	select {
	case err := <-errChan:
		addr := <-addrChan

		require.Error(t, err)
		assert.Nil(t, addr)
		// The error should include context.Canceled because the AfterFunc triggers SetReadDeadline(now)
		// which causes ReadFrom to return immediately (likely with 0 bytes or an error),
		// and the outer function joins the context error.
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(1 * time.Second):
		assert.Fail(t, "DecodeFrom did not return after context cancellation")
	}
}

func TestPacketConnDecoder_Unmarshal(t *testing.T) {
	conn := newMockPacketConn() // Connection not strictly needed but follows pattern
	defer conn.Close()

	decoder := NewPacketConnDecoder(conn)

	jsonData := []byte(`{"field": "value"}`)

	type testStruct struct {
		Field string `json:"field"`
	}

	var result testStruct

	// Use a custom unmarshaler to verify it's called
	originalUnmarshal := Unmarshal
	unmarshalCalled := false
	Unmarshal = func(data []byte, v any) error {
		unmarshalCalled = true
		// Use standard unmarshal for the actual test
		// Need to copy data as the original buffer might be reused
		bufCopy := make([]byte, len(data))
		copy(bufCopy, data)

		return json.Unmarshal(bufCopy, v)
	}

	defer func() { Unmarshal = originalUnmarshal }() // Restore original

	err := decoder.Unmarshal(jsonData, &result)
	require.NoError(t, err)
	assert.True(t, unmarshalCalled, "Custom Unmarshal should have been called")
	assert.Equal(t, "value", result.Field)
}

func TestPacketConnDecoder_Close(t *testing.T) {
	t.Parallel()

	conn := newMockPacketConn()
	decoder := NewPacketConnDecoder(conn)

	// Check initial state
	conn.mu.Lock()
	closed := conn.closed
	conn.mu.Unlock()
	assert.False(t, closed, "Connection should not be closed initially")

	err := decoder.Close()
	require.NoError(t, err)

	// Check state after close
	conn.mu.Lock()
	closed = conn.closed
	conn.mu.Unlock()
	assert.True(t, closed, "Close should have been called on the underlying connection")

	// Test double close
	err = decoder.Close()
	require.NoError(t, err, "Double close should be allowed and return nil or net.ErrClosed") // Allow nil or ErrClosed
}

func TestPacketConnDecoder_DecodeFrom_InvalidJSON(t *testing.T) {
	t.Parallel()

	conn := newMockPacketConn()
	defer conn.Close()

	decoder := NewPacketConnDecoder(conn)

	invalidJSON := `{"key": "value"]` // Unbalanced { ]
	conn.SendData([]byte(invalidJSON))

	var result map[string]string

	addr, err := decoder.DecodeFrom(t.Context(), &result)
	require.Error(t, err)
	assert.Equal(t, conn.remoteAddr, addr) // Address should still be returned

	var syntaxError *json.SyntaxError

	ok := errors.As(err, &syntaxError)
	assert.True(t, ok, "Expected a json.SyntaxError")
}

func TestPacketConnDecoder_DecodeFrom_EmptyPacket(t *testing.T) {
	t.Parallel()

	conn := newMockPacketConn()
	defer conn.Close()

	decoder := NewPacketConnDecoder(conn)

	conn.SendData([]byte{}) // Send empty packet

	var result map[string]string

	addr, err := decoder.DecodeFrom(t.Context(), &result)
	require.Error(t, err) // Expect error because empty data is not valid JSON
	assert.Equal(t, conn.remoteAddr, addr)
	// The specific error might be io.EOF from json decoder or a syntax error
	var syntaxError *json.SyntaxError

	assert.True(t, errors.Is(err, io.EOF) || errors.As(err, &syntaxError), "Expected EOF or json.SyntaxError for empty packet, got: %v", err)
}

func TestPacketConnDecoder_DecodeFrom_ReadError(t *testing.T) {
	t.Parallel()

	conn := newMockPacketConn()
	defer conn.Close()

	decoder := NewPacketConnDecoder(conn)

	expectedErr := errors.New("simulated read error")

	conn.mu.Lock()
	conn.readErr = expectedErr
	conn.mu.Unlock()

	var result map[string]string

	addr, err := decoder.DecodeFrom(t.Context(), &result)

	require.Error(t, err)
	assert.Equal(t, conn.remoteAddr, addr) // Address might still be returned with error
	assert.ErrorIs(t, err, expectedErr)
}

func TestPacketConnDecoder_DecodeFrom_Limit(t *testing.T) {
	t.Parallel()

	conn := newMockPacketConn()
	defer conn.Close()

	decoder := NewPacketConnDecoder(conn)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	jsonData := `{"data": "fits within default limit"}`
	conn.SendData([]byte(jsonData))

	var result map[string]string

	addr, err := decoder.DecodeFrom(ctx, &result)
	require.NoError(t, err)
	assert.Equal(t, conn.remoteAddr, addr)
	assert.Equal(t, "fits within default limit", result["data"])

	customLimit := int64(10)
	decoder.SetLimit(customLimit)

	smallJSONData := `{"a":1}` // Fits in 10 bytes
	conn.SendData([]byte(smallJSONData))

	var smallResult map[string]int

	addr, err = decoder.DecodeFrom(ctx, &smallResult)
	require.NoError(t, err, "DecodeFrom(%q) with limit %d", smallJSONData, customLimit)
	assert.Equal(t, conn.remoteAddr, addr)
	assert.Equal(t, 1, smallResult["a"])

	// Now send data larger than the custom limit
	largeJSONData := `{"key": "this is definitely larger than 10 bytes"}`
	conn.SendData([]byte(largeJSONData))

	var largeResult map[string]string

	addr, err = decoder.DecodeFrom(ctx, &largeResult)
	assert.ErrorIs(t, err, ErrJSONTooLarge, "DecodeFrom(%q) with limit %d", largeJSONData, customLimit)
	assert.Equal(t, conn.remoteAddr, addr)
}

type fakeCodecError struct{}

func (fakeCodecError) Error() string { return "invalid JSON in custom codec" }

type finitePacketConn struct {
	*mockPacketConn
	writeAddrs []net.Addr
}

func (c *finitePacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	if len(c.readChan) == 0 {
		return 0, nil, io.EOF
	}

	return c.mockPacketConn.ReadFrom(p)
}

func (c *finitePacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	c.writeAddrs = append(c.writeAddrs, addr)
	return c.mockPacketConn.WriteTo(p, addr)
}

func TestRPCServer_Run_OversizedDatagramWithoutSender(t *testing.T) {
	conn := &finitePacketConn{mockPacketConn: newMockPacketConn()}
	conn.remoteAddr = nil
	conn.SendData([]byte(reqPingBody + "extra"))

	decoder := NewPacketConnDecoder(conn)
	decoder.SetLimit(int64(len(reqPingBody)))
	server := NewPacketServer(decoder, NewPacketEncoder(conn), NewFuncHandler(testHandler))

	var callbackErrors []error

	server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) {
		callbackErrors = append(callbackErrors, err)
	}

	assert.ErrorIs(t, runPacketServerWithTimeout(t, server), io.EOF, "Run continues to the next read")
	assert.Empty(t, conn.writeAddrs, "reply destinations when the sender address is unavailable")
	require.Len(t, callbackErrors, 1, "OnDecodingError calls")
	assert.ErrorIs(t, callbackErrors[0], ErrJSONTooLarge, "OnDecodingError error")
}

func TestRPCServer_Run_MalformedDatagramWithCustomCodec(t *testing.T) {
	originalUnmarshal := Unmarshal

	t.Cleanup(func() { Unmarshal = originalUnmarshal })

	Unmarshal = func(data []byte, v any) error {
		if !json.Valid(data) {
			return fakeCodecError{}
		}

		return json.Unmarshal(data, v)
	}

	conn := &finitePacketConn{mockPacketConn: newMockPacketConn()}
	conn.SendData([]byte("]"))
	conn.SendData([]byte(reqPingBody))

	server := NewRPCServerFromPacket(conn, NewFuncHandler(testHandler))
	server.NoRoutines = true

	var callbackErrors []error

	server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) {
		callbackErrors = append(callbackErrors, err)
	}

	assert.ErrorIs(t, runPacketServerWithTimeout(t, server), io.EOF, "Run after malformed datagram and ping")

	require.Len(t, callbackErrors, 1, "OnDecodingError calls")
	assert.ErrorAs(t, callbackErrors[0], new(fakeCodecError), "OnDecodingError error")
	assert.Equal(t, []net.Addr{conn.remoteAddr, conn.remoteAddr}, conn.writeAddrs, "reply destinations")

	require.Len(t, conn.writeChan, 2, "datagram replies")
	assert.JSONEq(t, parseErrorReply, string(<-conn.writeChan), "reply to malformed datagram")
	assert.JSONEq(t, pingReply, string(<-conn.writeChan), "reply to subsequent ping")
}

func TestRPCServer_Run_MalformedDatagramWithDefaultCodec(t *testing.T) {
	conn := &finitePacketConn{mockPacketConn: newMockPacketConn()}
	conn.SendData([]byte("]"))
	conn.SendData([]byte(reqPingBody))

	server := NewRPCServerFromPacket(conn, NewFuncHandler(testHandler))
	server.NoRoutines = true

	assert.ErrorIs(t, runPacketServerWithTimeout(t, server), io.EOF, "Run after malformed datagram and ping")
	require.Len(t, conn.writeChan, 2, "datagram replies")
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error",`+
		`"data":"invalid character ']' looking for beginning of value"}}`, string(<-conn.writeChan), "reply to malformed datagram")
	assert.JSONEq(t, pingReply, string(<-conn.writeChan), "reply to subsequent ping")
}

func TestRPCServer_Run_PacketReadError(t *testing.T) {
	for _, tc := range []struct {
		readErr         error
		readDeadlineErr error
		name            string
	}{
		{name: "ReadFrom", readErr: net.ErrClosed},
		{name: "SetReadDeadline", readDeadlineErr: net.ErrClosed, readErr: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := newMockPacketConn()
			conn.readErr = tc.readErr
			conn.readDeadlineErr = tc.readDeadlineErr
			server := NewRPCServerFromPacket(conn, NewFuncHandler(testHandler))

			callbackCalls := 0
			server.Callbacks.OnDecodingError = func(context.Context, json.RawMessage, error) {
				callbackCalls++
			}

			assert.ErrorIs(t, runPacketServerWithTimeout(t, server), net.ErrClosed, "Run after %s failure", tc.name)
			assert.Empty(t, conn.writeChan, "datagram replies")
			assert.Zero(t, callbackCalls, "OnDecodingError calls")
		})
	}
}

func runPacketServerWithTimeout(t *testing.T, server *RPCServer) error {
	t.Helper()

	done := make(chan error, 1)

	go func() { done <- server.Run(t.Context()) }()

	select {
	case err := <-done:
		return err
	case <-time.After(emptyDecodeTimeout):
		t.Fatalf("Run did not return within %s", emptyDecodeTimeout)
		return nil
	}
}
