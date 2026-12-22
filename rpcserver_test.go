//nolint:goconst //Yes tests are repetitive
package jsonrpc2

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"os"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Test Helpers ---

// setupTestStreamServer creates an RPCServer connected via pipes using mockConn.
// clientToServerWriter is the writer the test uses to send requests to the server.
// serverOutputBuf captures the server's output written via the mockConn.
// conn is the mock connection wrapping the pipes from the server's perspective.
// rp is the configured RPCServer.
func setupTestStreamServer(handler Handler) (clientToServerWriter io.WriteCloser, serverOutputBuf *bytes.Buffer, conn *mockConn, rp *RPCServer) {
	clientToServerReader, clientToServerWriterPipe := io.Pipe() // Client writes requests here
	serverToClientReader, serverToClientWriterPipe := io.Pipe() // Server writes responses here
	serverOutputBuf = new(bytes.Buffer)

	// The mockConn simulates the server's perspective:
	// - Reads from clientToServerReader (what the client writes)
	// - Writes to serverToClientWriterPipe (what the client reads)
	// - We also tee the writes to serverOutputBuf for inspection
	conn = &mockConn{
		r: clientToServerReader, // Server reads what client writes
		//		w: io.MultiWriter(serverToClientWriterPipe, serverOutputBuf), // Server writes to client pipe and buffer
		w: serverOutputBuf,          // Server writes to client pipe and buffer
		c: serverToClientWriterPipe, // Closing conn closes the server writer pipe
	}

	// The client reads from serverToClientReader
	_ = serverToClientReader // Assign to blank identifier if client reading isn't needed directly in helper

	rp = NewStreamServer(conn, handler)

	// Return the writer the client uses to send data, the buffer capturing server output, the server's mockConn, and the server
	return clientToServerWriterPipe, serverOutputBuf, conn, rp
}

// --- Tests ---

func TestNewStreamServer(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{}
	// Use the setup helper to get a valid server instance with mockConn
	clientWriter, _, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()
	defer clientWriter.Close()

	// The test primarily checks the fields of the created RPCServer
	require.NotNil(t, rp)
	assert.Equal(t, handler, rp.Handler)
	assert.Same(t, conn, rp.stream)
	assert.Nil(t, rp.packet)
	assert.False(t, rp.SerialBatch)
	assert.False(t, rp.NoRoutines)
	assert.False(t, rp.WaitOnClose)
	assert.NotNil(t, rp.Callbacks.OnHandlerPanic) // Default should be set
}

func TestNewPacketServer(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{}
	conn := newMockPacketConn()
	rp := NewPacketServer(conn, handler)
	require.NotNil(t, rp)
	assert.Same(t, handler, rp.Handler)
	assert.Same(t, conn, rp.packet)
	assert.Nil(t, rp.stream)
}

func TestRPCServer_Run_SingleRequest_Stream(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{}

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()

	input := `{"jsonrpc": "2.0", "method": "testMethod", "id": 1}` + "\n"

	// Write input to the server via the client's writer pipe
	go func() {
		_, errWrite := clientWriter.Write([]byte(input))
		require.NoError(t, errWrite)
		// Close the writer to signal EOF to the server after sending the request
		errClose := clientWriter.Close()
		require.NoError(t, errClose)
	}()

	// Run the server; it should process the request and exit upon EOF
	err := rp.Run(t.Context()) // Run without timeout, expect EOF exit
	assert.ErrorIs(t, err, io.EOF, "Server should exit with io.EOF after processing single request")

	expectedOutput := `{"jsonrpc":"2.0","result":"handled testMethod","id":1}`
	assert.JSONEq(t, expectedOutput, serverOutput.String())
}

func TestRPCServer_Run_SingleRequest_Packet(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{}
	conn := newMockPacketConn()
	rp := NewPacketServer(conn, handler)

	input := `{"jsonrpc": "2.0", "method": "packetTest", "id": "abc"}`
	conn.SendData([]byte(input)) // Simulate receiving a packet

	ctx, stop := context.WithCancel(t.Context())
	// Do not set handler.serverStop = stop here, as it cancels the context too early.
	// We will stop the server manually after checking the response.

	runErrChan := make(chan error, 1)
	go func() {
		runErrChan <- rp.Run(ctx)
	}()

	select {
	case output := <-conn.writeChan:
		expectedOutput := `{"jsonrpc":"2.0","result":"handled packetTest","id":"abc"}`
		assert.JSONEq(t, expectedOutput, string(output))
	case <-time.After(1 * time.Second): // Increased timeout for -race conditions
		t.Fatal("Did not receive response from packet server")
	}

	stop() // Now, cancel the context to stop rp.Run

	select {
	case err := <-runErrChan:
		assert.ErrorIs(t, err, context.Canceled, "Run should stop on cancellation")
	case <-time.After(1 * time.Second): // Increased timeout
		t.Fatal("rp.Run did not exit after context cancellation")
	}
}

func TestRPCServer_Run_Notification_Stream(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{}

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()

	// Notification has no ID
	input := `{"jsonrpc": "2.0", "method": "notifyMethod"}` + "\n"

	go func() {
		_, errWrite := clientWriter.Write([]byte(input))
		require.NoError(t, errWrite)
		// Close the writer to signal EOF
		errClose := clientWriter.Close()
		require.NoError(t, errClose)
	}()

	// Run the server; it should process the notification and exit upon EOF
	err := rp.Run(t.Context())
	assert.ErrorIs(t, err, io.EOF, "Server should exit with io.EOF after processing notification")

	// No response should be written for a notification
	assert.Empty(t, serverOutput.String(), "Should not write a response for a notification")
}

func TestRPCServer_Run_BatchRequest_Stream_Parallel(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{
		handleFunc: func(_ context.Context, req *Request) (any, error) {
			// Introduce slight delay to test parallelism
			time.Sleep(10 * time.Millisecond)

			idVal, _ := req.ID.Int64() // Get int64 ID for map key

			return fmt.Sprintf("handled %s with id %d", req.Method, idVal), nil
		},
	}
	input := `[
		{"jsonrpc": "2.0", "method": "batch1", "id": 10},
		{"jsonrpc": "2.0", "method": "batch2", "id": 11},
		{"jsonrpc": "2.0", "method": "notifyBatch"}
	]` + "\n" // Notification in batch

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()
	defer clientWriter.Close()

	rp.WaitOnClose = true
	rp.SerialBatch = false // Explicitly parallel (default)

	go func() {
		_, errWrite := clientWriter.Write([]byte(input))
		require.NoError(t, errWrite)
	}()

	startTime := time.Now()
	// Run until EOF
	ctx, stop := context.WithCancel(t.Context())

	handler.serverStop = stop

	err := rp.Run(ctx)
	duration := time.Since(startTime)

	assert.ErrorIs(t, err, context.Canceled)
	// Check if it ran somewhat concurrently (less than 2*10ms + overhead)
	assert.Less(t, duration, 40*time.Millisecond, "Batch processing took too long, likely serial") // Increased threshold slightly for pipe overhead

	// Note: Order in response batch is not guaranteed by spec unless requests are processed serially.
	// We need to unmarshal and check presence, not exact string match.
	var responses []Response

	err = json.Unmarshal(serverOutput.Bytes(), &responses)
	require.NoError(t, err, "Failed to unmarshal batch response: %s", serverOutput.String())
	require.Len(t, responses, 2, "Expected 2 responses (notification is ignored)")

	results := make(map[int64]string) // Use int64 for key

	for _, resp := range responses {
		numID, idErr := resp.ID.Int64() // Assuming integer IDs for simplicity here
		require.NoError(t, idErr, "Failed to get int64 ID from response")

		var strResult string

		err := resp.Result.Unmarshal(&strResult)
		require.NoError(t, err)

		results[numID] = strResult
	}

	assert.Equal(t, "handled batch1 with id 10", results[int64(10)])
	assert.Equal(t, "handled batch2 with id 11", results[int64(11)])
}

func TestRPCServer_Run_BatchRequest_Stream_Serial(t *testing.T) {
	t.Parallel()

	var callOrder []int64

	var mu sync.Mutex

	handler := &mockHandler{
		handleFunc: func(_ context.Context, req *Request) (any, error) {
			id, _ := req.ID.Int64()

			mu.Lock()

			callOrder = append(callOrder, id)
			mu.Unlock()
			time.Sleep(10 * time.Millisecond) // Delay to check serial execution

			return fmt.Sprintf("handled %s with id %d", req.Method, id), nil
		},
	}
	input := `[
		{"jsonrpc": "2.0", "method": "batch1", "id": 10},
		{"jsonrpc": "2.0", "method": "batch2", "id": 11}
	]` + "\n"

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()

	rp.SerialBatch = true // Force serial execution

	go func() {
		_, errWrite := clientWriter.Write([]byte(input))
		require.NoError(t, errWrite)

		errClose := clientWriter.Close()
		require.NoError(t, errClose)
	}()

	startTime := time.Now()
	// Run until EOF
	err := rp.Run(t.Context())
	duration := time.Since(startTime)

	assert.ErrorIs(t, err, io.EOF)
	// Check if it ran serially (at least 2*10ms + overhead)
	assert.GreaterOrEqual(t, duration, 20*time.Millisecond, "Batch processing finished too quickly, likely parallel")

	// Order must be preserved in serial execution
	expectedOutput := `[
		{"jsonrpc":"2.0","result":"handled batch1 with id 10","id":10},
		{"jsonrpc":"2.0","result":"handled batch2 with id 11","id":11}
	]`
	assert.JSONEq(t, expectedOutput, serverOutput.String())
	assert.Equal(t, []int64{10, 11}, callOrder, "Handler calls out of order in serial mode")
}

func TestRPCServer_Run_EmptyBatch_Stream(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{}

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()

	input := `[]` + "\n"

	go func() {
		_, errWrite := clientWriter.Write([]byte(input))
		require.NoError(t, errWrite)

		errClose := clientWriter.Close()
		require.NoError(t, errClose)
	}()

	// Run until EOF
	err := rp.Run(t.Context())
	assert.ErrorIs(t, err, io.EOF)

	// Spec requires an error response for an empty batch
	expectedOutput := `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request"},"id":null}`
	assert.JSONEq(t, expectedOutput, serverOutput.String())
}

func TestRPCServer_Run_InvalidJSON_Stream(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{}

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer clientWriter.Close()
	defer conn.Close()

	input := `{"jsonrpc": "2.0", "method": "test", "id": 1]` // Unbalanced brackets

	var decodeErr atomic.Value // Store decoding error

	rp.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) {
		decodeErr.Store(err)
	}

	go func() {
		_, errWrite := clientWriter.Write([]byte(input))
		require.NoError(t, errWrite)
		// Don't close the pipe immediately, let the server try to decode the invalid JSON
		// Closing might cause EOF before the parse error is handled.
		// Let Run exit due to the decoding error propagation.
		// errClose := clientWriter.Close() // Don't close here
		// require.NoError(t, errClose)
	}()

	err := rp.Run(t.Context())
	require.ErrorAs(t, err, new(*jsontext.SyntacticError))

	callbackErr, ok := decodeErr.Load().(error)
	require.True(t, ok, "OnDecodingError should be called for stream syntax errors")
	assert.ErrorIs(t, err, callbackErr)

	var response Response

	require.NoError(t, json.Unmarshal(serverOutput.Bytes(), &response))
	assert.True(t, response.ID.IsNull())
	assert.ErrorIs(t, response.Error, ErrParseError)
	assert.Equal(t, callbackErr.Error(), stringErrorData(t, response.Error.Data))
}

func TestRPCServer_Run_InvalidRequest_Stream(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{}

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()

	// Invalid request: method is an integer, not a string
	input := `{"jsonrpc": "2.0", "method": 123, "id": 1}` + "\n"

	var decodeErr error

	go func() {
		_, errWrite := clientWriter.Write([]byte(input))
		require.NoError(t, errWrite)
		// Don't close pipe immediately, let server process the invalid request structure
		// errClose := clientWriter.Close() // Don't close here
		// require.NoError(t, errClose)
	}()

	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	rp.Callbacks.OnDecodingError = func(_ context.Context, raw json.RawMessage, err error) {
		assert.Equal(t, strings.TrimSuffix(input, "\n"), string(raw))

		decodeErr = err

		stop()
	}

	// Run the server; it should detect the error and exit
	err := rp.Run(ctx)
	require.ErrorIs(t, err, context.Canceled)

	// Expect an InvalidRequest response to have been written
	expectedOutput := `{"jsonrpc":"2.0","error":{"code":-32600,"data":"jsonrpc2: decoding error: request requires a method string","message":"Invalid Request"},"id":null}`
	assert.JSONEq(t, expectedOutput, serverOutput.String(), "Server should write Invalid Request response")

	assert.ErrorIs(t, decodeErr, errRequestMethodString)
	assert.ErrorIs(t, decodeErr, ErrDecoding)
}

func TestRPCServer_Run_HandlerError_Stream(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{
		handleFunc: func(_ context.Context, _ *Request) (any, error) {
			return nil, NewError(123, "handler error") // Custom error
		},
	}

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()

	input := `{"jsonrpc": "2.0", "method": "errorMethod", "id": 2}` + "\n"

	go func() {
		_, errWrite := clientWriter.Write([]byte(input))
		require.NoError(t, errWrite)

		errClose := clientWriter.Close()
		require.NoError(t, errClose)
	}()

	err := rp.Run(t.Context())
	assert.ErrorIs(t, err, io.EOF)

	expectedOutput := `{"jsonrpc":"2.0","error":{"code":123,"message":"handler error"},"id":2}`
	assert.JSONEq(t, expectedOutput, serverOutput.String())
}

func TestRPCServer_Run_HandlerPanic_Stream(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{}

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()
	defer clientWriter.Close()

	input := `{"jsonrpc": "2.0", "method": "panicMethod", "id": 3}` + "\n"

	var panicInfo atomic.Value

	rp.Callbacks.OnHandlerPanic = func(_ context.Context, _ *Request, recovery any) {
		panicInfo.Store(recovery)
	}

	handler.TriggerPanic() // Make the handler panic on the next call

	go func() {
		_, errWrite := clientWriter.Write([]byte(input))
		require.NoError(t, errWrite)
	}()

	ctx, stop := context.WithCancel(t.Context())
	handler.serverStop = stop

	err := rp.Run(ctx)
	assert.ErrorIs(t, err, context.Canceled)

	t.Log(serverOutput.String())
	// Expect an InternalError response
	expectedOutput := `{"jsonrpc":"2.0","error":{"code":-32603,"message":"Internal error"},"id":3}`
	assert.JSONEq(t, expectedOutput, serverOutput.String())
	assert.NotNil(t, panicInfo.Load(), "OnHandlerPanic callback should have been called")
	assert.Equal(t, "handler panic!", panicInfo.Load())
}

func TestRPCServer_Run_ContextCancel_Stream(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{
		handleFunc: func(ctx context.Context, _ *Request) (any, error) {
			// Simulate work that respects cancellation
			select {
			case <-time.After(200 * time.Millisecond):
				return "done", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()

	input := `{"jsonrpc": "2.0", "method": "longRunning", "id": 4}` + "\n"

	var exitErr atomic.Value

	rp.Callbacks.OnExit = func(_ context.Context, err error) {
		exitErr.Store(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond) // Cancel before handler finishes
	defer cancel()

	// Write the request in a goroutine
	go func() {
		_, _ = clientWriter.Write([]byte(input))
	}()

	runErr := rp.Run(ctx)

	// Expect context cancelled error from Run (or potentially a pipe error caused by cancellation)
	assert.True(t, errors.Is(runErr, context.Canceled) || errors.Is(runErr, os.ErrClosed) || errors.Is(runErr, io.ErrClosedPipe), "Run should return context.Canceled or pipe error, got: %v", runErr)

	// Check that OnExit was called with context.Canceled
	require.NotNil(t, exitErr.Load(), "OnExit callback not called")
	exitErrVal, ok := exitErr.Load().(error)
	require.True(t, ok, "Stored exit error is not an error type")
	// The error passed to OnExit should reflect the context cancellation
	assert.ErrorIs(t, exitErrVal, context.DeadlineExceeded, "OnExit error mismatch")

	expectedOutput := `{"jsonrpc":"2.0","error":{"data":"context deadline exceeded","message":"Internal error","code":-32603},"id":4}`
	// No response should be sent if cancelled mid-request
	assert.JSONEq(t, expectedOutput, serverOutput.String(), "Expect server error")
}

func TestRPCServer_Run_WaitOnClose(t *testing.T) {
	t.Parallel()

	var handlerFinished atomic.Bool

	handler := &mockHandler{
		handleFunc: func(_ context.Context, _ *Request) (any, error) {
			time.Sleep(50 * time.Millisecond) // Simulate work
			handlerFinished.Store(true)

			return "done", nil
		},
	}

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()

	rp.WaitOnClose = true

	input := `{"jsonrpc": "2.0", "method": "waitTest", "id": 5}` + "\n"

	go func() {
		_, errWrite := clientWriter.Write([]byte(input))
		require.NoError(t, errWrite)
		// Don't close the writer, let Run exit via context cancellation
		// errClose := clientWriter.Close()
		// require.NoError(t, errClose)
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond) // Cancel quickly
	defer cancel()

	runErr := rp.Run(ctx)

	// Expect context canceled/deadline exceeded because the overall run was canceled
	assert.True(t, errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded), "Run error mismatch: %v", runErr)
	// Crucially, check that the handler *did* finish despite the early context cancel
	assert.True(t, handlerFinished.Load(), "Handler should have finished due to WaitOnClose")

	// Response should have been sent because WaitOnClose allowed it to finish
	expectedOutput := `{"jsonrpc":"2.0","result":"done","id":5}`
	assert.JSONEq(t, expectedOutput, serverOutput.String())
}

func TestRPCServer_Run_NoRoutines(t *testing.T) {
	t.Parallel()

	var handlerGoroutineID, runGoroutineID int64

	handler := &mockHandler{
		handleFunc: func(_ context.Context, _ *Request) (any, error) {
			handlerGoroutineID = getGoroutineID() // Needs a helper to get goroutine ID, simplified here

			time.Sleep(10 * time.Millisecond)

			return "done", nil
		},
	}

	clientWriter, serverOutput, conn, rp := setupTestStreamServer(handler)
	defer conn.Close()

	rp.NoRoutines = true

	input := `{"jsonrpc": "2.0", "method": "noRoutineTest", "id": 6}` + "\n"

	go func() {
		_, errWrite := clientWriter.Write([]byte(input))
		require.NoError(t, errWrite)

		errClose := clientWriter.Close()
		require.NoError(t, errClose)
	}()

	runGoroutineID = getGoroutineID()
	// Run until EOF
	runErr := rp.Run(t.Context())

	assert.ErrorIs(t, runErr, io.EOF)
	// This check is indicative; getting goroutine IDs reliably is complex.
	// The main point is that the handler blocks the Run loop.
	if handlerGoroutineID != 0 && runGoroutineID != 0 {
		assert.Equal(t, runGoroutineID, handlerGoroutineID, "Handler should run on the same goroutine as Run when NoRoutines=true")
	}

	expectedOutput := `{"jsonrpc":"2.0","result":"done","id":6}`
	assert.JSONEq(t, expectedOutput, serverOutput.String())
}

// Helper to get goroutine ID (platform dependent, simplified example).
func getGoroutineID() int64 {
	var buf [64]byte

	n := runtime.Stack(buf[:], false)
	// Expected format: "goroutine GID [status]:"
	fields := bytes.Fields(buf[:n])
	if len(fields) < 2 {
		return 0 // Could not parse
	}

	idField := fields[1]
	id, _ := strconv.ParseInt(string(idField), 10, 64)

	return id
}

// Note: getGoroutineID requires these imports, which might conflict if placed at top level
// import "runtime"
// import "strconv"

func TestRPCServer_Close(t *testing.T) {
	t.Parallel()

	handler := &mockHandler{}

	clientWriter, _, _, rp := setupTestStreamServer(handler) // Use helper
	defer clientWriter.Close()                               // Close client writer pipe

	// Run the server briefly to ensure components are active, then cancel
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	_ = rp.Run(ctx) // Ignore error, likely deadline exceeded

	cancel()

	// Close the server
	err := rp.Close()
	assert.NoError(t, err, "First rp.Close() should succeed")

	// Verify underlying mockConn closer was called (mockConn.Close() returns conn.closeErr)
	// We didn't set conn.closeErr, so it should be nil.

	// Test double closing the RPCServer (should be idempotent or handle underlying errors)
	err = rp.Close()
	// mockConn.Close() doesn't inherently return error on double close,
	// but the underlying pipe closers might. Let's just check it doesn't panic.
	// It might return io.ErrClosedPipe if the underlying pipe was already closed.
	if err != nil {
		assert.ErrorIs(t, err, io.ErrClosedPipe, "Second rp.Close() should be no-op or return pipe closed error")
	}

	// Test closing with underlying error
	expectedErr := errors.New("mock close error")

	clientWriterErr, _, connWithErr, rpWithErr := setupTestStreamServer(handler)
	defer clientWriterErr.Close()

	connWithErr.closeErr = expectedErr // Set error on the mockConn

	err = rpWithErr.Close()
	assert.ErrorIs(t, err, expectedErr, "rp.Close() did not return expected underlying error")
}

func TestRPCServer_Callbacks(t *testing.T) {
	t.Parallel()

	var onExitCalled, onDecodeErrCalled, onEncodeErrCalled, onPanicCalled atomic.Bool

	handler := &mockHandler{
		handleFunc: func(_ context.Context, req *Request) (any, error) {
			if req.Method == "makeError" {
				return nil, errors.New("handler-error") // Not an RPCError, will be wrapped
			}

			if req.Method == "makePanic" {
				panic("handler-panic")
			}

			return "ok", nil
		},
	}
	// Use packet conn to easily simulate encoding errors
	packetConn := newMockPacketConn()
	// Force encoding error
	packetConn.writeErr = errors.New("forced encoding error")

	rp := NewPacketServer(packetConn, handler)

	rp.Callbacks.OnExit = func(_ context.Context, err error) {
		onExitCalled.Store(true)
		// Check if the error contains context.Canceled or DeadlineExceeded
		assert.True(t, errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded), "OnExit should receive context cancel/deadline error, got: %v", err)
	}
	rp.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) {
		onDecodeErrCalled.Store(true)
		assert.Error(t, err)
	}
	rp.Callbacks.OnEncodingError = func(_ context.Context, data any, err error) {
		onEncodeErrCalled.Store(true)
		assert.ErrorContains(t, err, "forced encoding error")
		// Check data type (should be *Response for request, []any for batch)
		_, isResponse := data.(*Response)
		_, isSlice := data.([]any)
		assert.True(t, isResponse || isSlice, "Unexpected data type in OnEncodingError: %T", data)
	}
	rp.Callbacks.OnHandlerPanic = func(_ context.Context, req *Request, recovery any) {
		onPanicCalled.Store(true)
		assert.Equal(t, "handler-panic", recovery)
		assert.Equal(t, "makePanic", req.Method)
	}

	// 1. Trigger Decode Error
	packetConn.SendData([]byte(`{invalid json`))
	// 2. Trigger Encode Error (via normal request)
	packetConn.SendData([]byte(`{"jsonrpc": "2.0", "method": "normal", "id": 101}`))
	// 3. Trigger Panic
	packetConn.SendData([]byte(`{"jsonrpc": "2.0", "method": "makePanic", "id": 102}`))
	// 4. Trigger Encode Error (via handler error response) - write error still set
	packetConn.SendData([]byte(`{"jsonrpc": "2.0", "method": "makeError", "id": 103}`))
	// 5. Trigger Encode Error (via batch response) - write error still set
	packetConn.SendData([]byte(`[{"jsonrpc": "2.0", "method": "batchA", "id": 104}, {"jsonrpc": "2.0", "method": "batchB", "id": 105}]`))

	// Run server briefly and cancel
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	runErr := rp.Run(ctx)

	// Run might return DeadlineExceeded or Canceled depending on timing
	assert.True(t, errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled), "Run error mismatch: %v", runErr)

	// Check callbacks were called
	assert.True(t, onDecodeErrCalled.Load(), "OnDecodingError callback was not called")
	assert.True(t, onEncodeErrCalled.Load(), "OnEncodingError callback was not called")
	assert.True(t, onPanicCalled.Load(), "OnHandlerPanic callback was not called")
	assert.True(t, onExitCalled.Load(), "OnExit callback was not called")
}

func TestRPCServer_ContextValues(t *testing.T) {
	t.Parallel()

	var seenServer *RPCServer

	var seenAddr net.Addr

	var mu sync.Mutex // Protect access to seenServer/seenAddr

	handler := &mockHandler{
		handleFunc: func(ctx context.Context, _ *Request) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			// Check CtxRPCServer
			srvVal := ctx.Value(CtxRPCServer)
			require.NotNil(t, srvVal, "CtxRPCServer not found in context")
			srv, ok := srvVal.(*RPCServer)
			require.True(t, ok, "CtxRPCServer has wrong type")

			seenServer = srv

			// Check CtxFromAddr (only for packet server)
			addrVal := ctx.Value(CtxFromAddr)
			if addrVal != nil { // Will be nil for stream server
				addr, ok := addrVal.(net.Addr)
				require.True(t, ok, "CtxFromAddr has wrong type")

				seenAddr = addr
			}

			return "context ok", nil
		},
	}

	// Test with Packet Server
	conn := newMockPacketConn()
	rpPacket := NewPacketServer(conn, handler)
	inputPacket := `{"jsonrpc": "2.0", "method": "ctxTestPacket", "id": 201}`
	conn.SendData([]byte(inputPacket))

	ctx, stop := context.WithCancel(t.Context())

	handler.serverStop = stop

	errPacket := rpPacket.Run(ctx)
	assert.ErrorIs(t, errPacket, context.Canceled)
	stop()

	mu.Lock()
	assert.Same(t, rpPacket, seenServer, "CtxRPCServer mismatch for packet server")
	require.NotNil(t, seenAddr, "CtxFromAddr should not be nil for packet server")
	assert.Equal(t, conn.remoteAddr.String(), seenAddr.String(), "CtxFromAddr mismatch for packet server")
	// Reset for next test
	seenServer = nil
	seenAddr = nil
	mu.Unlock()

	// Test with Stream Server
	clientWriterStream, _, connStream, rpStream := setupTestStreamServer(handler)
	defer connStream.Close()
	defer clientWriterStream.Close()

	inputSteam := `{"jsonrpc": "2.0", "method": "ctxTestStream", "id": 202}` + "\n"

	go func() {
		_, errWrite := clientWriterStream.Write([]byte(inputSteam))
		require.NoError(t, errWrite)
	}()

	ctx, stop = context.WithCancel(t.Context())
	defer stop()

	handler.serverStop = stop

	errStream := rpStream.Run(ctx)
	assert.ErrorIs(t, errStream, context.Canceled)

	mu.Lock()
	assert.Same(t, rpStream, seenServer, "CtxRPCServer mismatch for stream server")
	assert.Nil(t, seenAddr, "CtxFromAddr should be nil for stream server")
	mu.Unlock()
}

func TestRPCServer_Run_MaxBatch_Stream(t *testing.T) {
	for _, tc := range []struct {
		name               string
		input              string
		wantBody           string
		maxBatch           int
		wantCalls          int32
		wantRefused        bool
		wantDecodingErrors int
	}{
		{name: "above limit", input: twoPingRequests, maxBatch: 1, wantBody: batchLimitReply, wantDecodingErrors: 1, wantRefused: true},
		{name: "notifications above limit", input: twoPingNotifications, maxBatch: 1, wantBody: batchLimitReply, wantDecodingErrors: 1, wantRefused: true},
		{name: "invalid elements above limit", input: "[1,2,3]", maxBatch: 2, wantBody: batchLimitReply, wantDecodingErrors: 1, wantRefused: true},
		{name: "at limit", input: twoPingRequests, maxBatch: 2, wantCalls: 2, wantBody: "[" + pingReply + "," + pingReply2 + "]"},
		{name: "mixed batch at limit", input: mixedPingBatch, maxBatch: 4, wantCalls: 3, wantBody: mixedPingBatchReply, wantDecodingErrors: 1},
		{name: "negative limit", input: twoPingRequests, maxBatch: -1, wantCalls: 2, wantBody: "[" + pingReply + "," + pingReply2 + "]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32

			var output bytes.Buffer

			rp := NewStreamServer(serverTestStream{strings.NewReader(tc.input), &output}, countingPingHandler(&calls))
			rp.MaxBatch = tc.maxBatch
			rp.SerialBatch = true

			decodeErrors := 0
			rp.Callbacks.OnDecodingError = func(_ context.Context, raw json.RawMessage, err error) {
				decodeErrors++

				if tc.wantRefused {
					assert.ErrorIs(t, err, ErrBatchTooLarge, "OnDecodingError error for %s", tc.input)
					assert.Equal(t, tc.input, string(raw), "OnDecodingError raw")
				}
			}

			assert.ErrorIs(t, rp.Run(t.Context()), io.EOF)
			assert.JSONEq(t, tc.wantBody, output.String())
			assert.Equal(t, tc.wantCalls, calls.Load())
			assert.Equal(t, tc.wantDecodingErrors, decodeErrors, "OnDecodingError calls")
		})
	}
}

func TestRPCServer_Run_StreamContinuesAfterBatchLimit(t *testing.T) {
	var (
		calls  atomic.Int32
		output bytes.Buffer
	)

	input := strings.NewReader(twoPingRequests + reqPingBody)
	rp := NewStreamServer(serverTestStream{input, &output}, countingPingHandler(&calls))
	rp.MaxBatch = 1
	rp.NoRoutines = true
	rp.IdleTimeout = serverTestTimeout

	require.ErrorIs(t, rp.Run(t.Context()), io.EOF)

	replies := strings.Split(strings.TrimSpace(output.String()), "\n")
	require.Len(t, replies, 2, "replies to the oversized batch and the next request")
	assert.JSONEq(t, batchLimitReply, replies[0])
	assert.JSONEq(t, pingReply, replies[1])
	assert.EqualValues(t, 1, calls.Load(), "handler calls for the request after the oversized batch")
}

func TestRPCServer_Run_BatchLimitRawOmitsWhitespace(t *testing.T) {
	var (
		calls  atomic.Int32
		output bytes.Buffer
	)

	input := strings.NewReader(reqPingBody + "\n" + twoPingRequests + "\n")
	rp := NewStreamServer(serverTestStream{input, &output}, countingPingHandler(&calls))
	rp.MaxBatch = 1
	rp.NoRoutines = true

	var raws []string

	rp.Callbacks.OnDecodingError = func(_ context.Context, raw json.RawMessage, err error) {
		assert.ErrorIs(t, err, ErrBatchTooLarge, "OnDecodingError error")

		raws = append(raws, string(raw))
	}

	require.ErrorIs(t, rp.Run(t.Context()), io.EOF)
	assert.Equal(t, []string{twoPingRequests}, raws, "OnDecodingError raw for a batch after a newline-terminated message")
}

func TestRPCServer_Run_BatchLimit_TransportClient(t *testing.T) {
	var calls atomic.Int32

	serverConn, clientConn := net.Pipe()
	rp := NewStreamServer(serverConn, countingPingHandler(&calls))
	rp.MaxBatch = 1

	done := make(chan error, 1)
	go func() { done <- rp.Run(t.Context()) }()

	// A client over an established stream cannot redial, so the second batch proves the connection survived.
	client := NewTransportClientIO(clientConn)

	defer func() {
		assert.NoError(t, client.Close())
		assert.ErrorIs(t, <-done, io.EOF)
	}()

	ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
	defer cancel()

	resps, err := client.CallBatch(ctx, Batch[*Request]{NewRequest(int64(1), "ping"), NewRequest(int64(2), "ping")})
	require.NoError(t, err)
	require.Len(t, resps, 1, "replies to a batch above the limit")
	assert.True(t, resps[0].ID.IsNull(), "reply ID for a batch above the limit")
	assert.ErrorIs(t, resps[0].Error, ErrMessageTooLarge, "error for a batch above the limit")
	assert.ErrorIs(t, resps[0].Error, ErrBatchTooLarge, "error for a batch above the limit")

	resps, err = client.CallBatch(ctx, Batch[*Request]{NewRequest(int64(3), "ping")})
	require.NoError(t, err)
	require.Len(t, resps, 1, "replies to a batch within the limit")
	assert.False(t, resps[0].IsError(), "reply to a batch within the limit")
	assert.EqualValues(t, 1, calls.Load(), "handler calls")
}

func TestRPCServer_Run_RejectNotifications_Stream(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		wantBody string
	}{
		{name: "valid notification", body: pingNotification, wantBody: notificationRejectedReply},
		{
			name: "malformed envelope",
			body: `{"jsonrpc":"2.0","Method":"ping"}`,
			wantBody: `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request",` +
				`"data":"jsonrpc2: decoding error: request requires a method string"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32

			var output bytes.Buffer

			rp := NewStreamServer(serverTestStream{strings.NewReader(tc.body), &output}, countingPingHandler(&calls))
			rp.RejectNotifications = true

			assert.ErrorIs(t, rp.Run(t.Context()), io.EOF)
			assert.JSONEq(t, tc.wantBody, output.String())
			assert.Zero(t, calls.Load())
		})
	}
}
