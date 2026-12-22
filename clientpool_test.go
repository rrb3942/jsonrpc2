package jsonrpc2

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/puddle/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Mocks ---

// mockPoolClient simulates replies and write failures on a stream.
type mockPoolClient struct {
	encodeFunc  func(context.Context, json.RawMessage) error
	decodeFunc  func(context.Context, any) error
	closeFunc   func() error
	writeCtx    context.Context //nolint:containedctx // Models the lifetime of the current write deadline.
	cancelWrite context.CancelFunc
	pending     []byte
	initWrite   sync.Once
	readReady   bool
	closeCount  atomic.Int32
}

func (m *mockPoolClient) writeContext() context.Context {
	m.initWrite.Do(func() {
		m.writeCtx, m.cancelWrite = context.WithCancel(context.Background())
	})

	return m.writeCtx
}

func (*mockPoolClient) SetReadDeadline(time.Time) error { return nil }

func (m *mockPoolClient) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		_ = m.writeContext()
		m.cancelWrite()
	}

	return nil
}

func (m *mockPoolClient) Write(data []byte) (int, error) {
	if m.encodeFunc != nil {
		if err := m.encodeFunc(m.writeContext(), data); err != nil {
			return 0, err
		}
	}

	m.readReady = true

	return len(data), nil
}

func (m *mockPoolClient) Read(dst []byte) (int, error) {
	if m.readReady {
		m.readReady = false

		raw := json.RawMessage(`{"jsonrpc":"2.0","id":1,"result":"ok"}`)
		if m.decodeFunc != nil {
			if err := m.decodeFunc(context.Background(), &raw); err != nil {
				return 0, err
			}
		}

		raw = append(raw, '\n')
		m.pending = raw
	}

	if len(m.pending) == 0 {
		return 0, io.EOF
	}

	count := copy(dst, m.pending)
	m.pending = m.pending[count:]

	return count, nil
}

func (m *mockPoolClient) Close() error {
	m.closeCount.Add(1)

	if m.closeFunc != nil {
		return m.closeFunc()
	}

	return nil
}

// --- Test Helper ---.
func setupTestPool(t *testing.T, config ClientPoolConfig, dialFunc func(ctx context.Context, uri string) (*TransportClient, error)) (_ *ClientPool, cleanup func()) {
	t.Helper()

	if dialFunc == nil {
		// Default mock dialer if none provided
		dialFunc = func(_ context.Context, _ string) (*TransportClient, error) {
			mockC := &mockPoolClient{}
			// Exercise the stream client against the mock wire.
			return NewTransportClientIO(mockC), nil
		}
	}

	pool, err := NewClientPoolWithDialer(t.Context(), config, dialFunc)
	require.NoError(t, err, "Failed to create client pool")

	cleanup = func() {
		pool.Close()
	}

	return pool, cleanup
}

// --- Tests ---

func TestNewTransportClientPool(t *testing.T) {
	t.Run("Defaults", func(t *testing.T) {
		dialCount := atomic.Int32{}
		dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
			dialCount.Add(1)

			mockC := &mockPoolClient{}

			return NewTransportClientIO(mockC), nil
		}
		config := ClientPoolConfig{URI: "mock://"}

		pool, cleanup := setupTestPool(t, config, dialFunc)
		defer cleanup()

		// Cannot directly access puddle config's MaxIdleTime after creation.
		// assert.Equal(t, time.Duration(DefaultPoolIdleTimeout)*time.Second, pool.pool.Config().MaxIdleTime, "Default IdleTimeout mismatch")
		assert.Equal(t, 2, pool.retries, "Default Retries mismatch (should be 1 + 1)") // Default is 1, plus the initial try
		assert.Zero(t, pool.pool.Stat().TotalResources(), "Pool should be empty initially")
		assert.Zero(t, dialCount.Load(), "Dial should not happen without AcquireOnCreate")
	})

	t.Run("AcquireOnCreate_Success", func(t *testing.T) {
		dialCount := atomic.Int32{}
		dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
			dialCount.Add(1)

			mockC := &mockPoolClient{}

			return NewTransportClientIO(mockC), nil
		}
		config := ClientPoolConfig{URI: "mock://", AcquireOnCreate: true}
		pool, err := NewClientPoolWithDialer(t.Context(), config, dialFunc)
		require.NoError(t, err)

		defer pool.Close()

		assert.EqualValues(t, 1, dialCount.Load(), "Dial should happen with AcquireOnCreate")
		assert.EqualValues(t, 1, pool.pool.Stat().TotalResources(), "Pool should have one resource")
		assert.EqualValues(t, 1, pool.pool.Stat().IdleResources(), "Pool resource should be idle")
	})

	t.Run("AcquireOnCreate_Failure", func(t *testing.T) {
		dialErr := errors.New("dial failed")
		dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
			return nil, dialErr
		}
		config := ClientPoolConfig{URI: "mock://", AcquireOnCreate: true}
		_, err := NewClientPoolWithDialer(t.Context(), config, dialFunc)
		require.Error(t, err)
		assert.ErrorIs(t, err, dialErr, "Expected dial error during AcquireOnCreate")
	})

	t.Run("CustomTimeouts", func(t *testing.T) {
		config := ClientPoolConfig{
			URI:         "mock://",
			IdleTimeout: 5 * time.Second,
			DialTimeout: 1 * time.Second,
		}

		pool, cleanup := setupTestPool(t, config, nil) // Use default dialer
		defer cleanup()

		// Note: We can't easily check DialTimeout without a slow dialer.
		// We also cannot directly access puddle config's MaxIdleTime after creation.
		// assert.Equal(t, 5*time.Second, pool.pool.Config().MaxIdleTime)
		// We can check that the pool's idle timer is configured based on the input.
		pool.mu.Lock()
		hasIdleTimer := pool.idle != nil
		pool.mu.Unlock()
		assert.True(t, hasIdleTimer, "Pool should have an idle timer with positive IdleTimeout")
	})

	t.Run("NegativeIdleTimeout", func(t *testing.T) {
		config := ClientPoolConfig{
			URI:         "mock://",
			IdleTimeout: -1 * time.Second, // Disable idle timeout
		}

		pool, cleanup := setupTestPool(t, config, nil)
		defer cleanup()

		assert.Nil(t, pool.idle, "Idle timer should be nil when timeout is negative")
		// Cannot directly access puddle config's MaxIdleTime after creation.
		// assert.Equal(t, time.Duration(0), pool.pool.Config().MaxIdleTime, "Puddle MaxIdleTime should be 0")
	})
}

func TestClientPool_Call_Success(t *testing.T) {
	encodeCount := atomic.Int32{}
	decodeCount := atomic.Int32{}
	mockC := &mockPoolClient{
		encodeFunc: func(_ context.Context, v json.RawMessage) error {
			encodeCount.Add(1)

			var req Request
			require.NoError(t, json.Unmarshal(v, &req))
			assert.Equal(t, "testMethod", req.Method)

			return nil // Simulate successful encode
		},
		decodeFunc: func(_ context.Context, v any) error {
			decodeCount.Add(1)
			// Simulate server sending a successful response
			resp := NewResponseWithResult(int64(1), "success") // Assuming ID 1 from req
			raw, err := json.Marshal(resp)
			assert.NoError(t, err)
			// Read asks the fixture to fill a *json.RawMessage.
			return json.Unmarshal(raw, v)
		},
	}
	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		return NewTransportClientIO(mockC), nil
	}
	config := ClientPoolConfig{URI: "mock://", Retries: 1} // 1 retry = 2 attempts

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	req := NewRequest(int64(1), "testMethod")
	resp, err := pool.Call(t.Context(), req)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.EqualValues(t, 1, encodeCount.Load(), "Encode count mismatch")
	assert.EqualValues(t, 1, decodeCount.Load(), "Decode count mismatch")

	id, _ := resp.ID.Int64()
	assert.Equal(t, int64(1), id)

	var result string

	err = resp.Result.Unmarshal(&result)
	require.NoError(t, err)
	assert.Equal(t, "success", result)
	assert.EqualValues(t, 1, pool.pool.Stat().AcquireCount(), "Acquire count mismatch")
	assert.EqualValues(t, 0, pool.pool.Stat().AcquiredResources(), "Resources should be released")
}

func TestClientPool_Call_RetryableError(t *testing.T) {
	encodeCount := atomic.Int32{}
	decodeCount := atomic.Int32{}
	dialCount := atomic.Int32{}
	closeCount := atomic.Int32{}

	retryableErr := io.EOF // Use a known retryable error

	var wg sync.WaitGroup

	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		currentDial := dialCount.Add(1)

		if currentDial == 1 {
			wg.Add(1)
		}

		mockC := &mockPoolClient{
			encodeFunc: func(_ context.Context, _ json.RawMessage) error {
				encodeCount.Add(1)

				if currentDial == 1 { // Fail encode on the first client
					return retryableErr
				}

				return nil // Succeed encode on the second client
			},
			decodeFunc: func(_ context.Context, v any) error {
				// This should only be called for the second client
				require.EqualValues(t, 2, currentDial, "Decode called on wrong client")
				decodeCount.Add(1)
				// Simulate successful response after retry
				resp := NewResponseWithResult(int64(1), "success_after_retry") // Assuming ID 1
				raw, err := json.Marshal(resp)
				assert.NoError(t, err)

				return json.Unmarshal(raw, v)
			},
			closeFunc: func() error {
				if currentDial == 1 {
					defer wg.Done()
				}

				closeCount.Add(1)

				return nil
			},
		}

		return NewTransportClientIO(mockC), nil
	}

	config := ClientPoolConfig{URI: "mock://", Retries: 1} // 1 retry = 2 attempts

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	req := NewRequest(int64(1), "retryMethod")
	resp, err := pool.Call(t.Context(), req)

	wg.Wait()
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.EqualValues(t, 2, encodeCount.Load(), "Encode count should be 2 (initial + retry)")
	assert.EqualValues(t, 1, decodeCount.Load(), "Decode count should be 1 (only on success)")
	assert.EqualValues(t, 2, dialCount.Load(), "Dial count should be 2 (initial + retry)")
	assert.EqualValues(t, 1, closeCount.Load())

	var result string

	err = resp.Result.Unmarshal(&result)
	require.NoError(t, err)
	assert.Equal(t, "success_after_retry", result)

	assert.EqualValues(t, 2, pool.pool.Stat().AcquireCount(), "Acquire count mismatch")
	// Cannot directly assert destroyed count via puddle.Stat, rely on closeCount check.
	// assert.EqualValues(t, 1, pool.pool.Stat().DestroyedResources(), "Destroy count mismatch")
	assert.EqualValues(t, 0, pool.pool.Stat().AcquiredResources(), "Resources should be released")
}

func TestClientPool_Call_NonRetryableError(t *testing.T) {
	encodeCount := atomic.Int32{}
	decodeCount := atomic.Int32{}
	dialCount := atomic.Int32{}
	closeCount := atomic.Int32{}

	nonRetryableErr := context.Canceled // Use a known non-retryable error

	var wg sync.WaitGroup

	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		wg.Add(1)
		dialCount.Add(1)

		mockC := &mockPoolClient{
			encodeFunc: func(_ context.Context, _ json.RawMessage) error {
				encodeCount.Add(1)
				return nonRetryableErr // Fail encode immediately
			},
			decodeFunc: func(_ context.Context, _ any) error {
				// Should not be called
				decodeCount.Add(1)
				t.Error("Decode should not be called on non-retryable error")

				return errors.New("decode should not be called")
			},
			closeFunc: func() error {
				defer wg.Done()

				closeCount.Add(1)

				return nil
			},
		}

		return NewTransportClientIO(mockC), nil
	}

	config := ClientPoolConfig{URI: "mock://", Retries: 3} // More retries shouldn't matter

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	req := NewRequest(int64(1), "nonRetryMethod")
	_, err := pool.Call(t.Context(), req)

	wg.Wait()

	require.Error(t, err)
	assert.ErrorIs(t, err, nonRetryableErr)
	assert.False(t, errors.Is(err, ErrRetriesExceeded), "Should not be ErrRetriesExceeded")

	assert.EqualValues(t, 1, encodeCount.Load(), "Encode count should be 1")
	assert.EqualValues(t, 0, decodeCount.Load(), "Decode count should be 0")
	assert.EqualValues(t, 1, dialCount.Load(), "Dial count should be 1")
	// Client is destroyed even on non-retryable errors if an error occurred during the call
	assert.EqualValues(t, 1, closeCount.Load())
	// Cannot directly assert destroyed count via puddle.Stat, rely on closeCount check.
	// assert.EqualValues(t, 1, pool.pool.Stat().DestroyedResources(), "Destroy count mismatch")
}

func TestClientPool_Call_RetriesExceeded(t *testing.T) {
	encodeCount := atomic.Int32{}
	decodeCount := atomic.Int32{}
	dialCount := atomic.Int32{}
	closeCount := atomic.Int32{}

	persistentErr := net.ErrClosed // A retryable error

	var wg sync.WaitGroup

	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		wg.Add(1)
		dialCount.Add(1)

		mockC := &mockPoolClient{
			encodeFunc: func(_ context.Context, _ json.RawMessage) error {
				encodeCount.Add(1)
				return persistentErr // Always fail encode
			},
			decodeFunc: func(_ context.Context, _ any) error {
				// Should not be called
				decodeCount.Add(1)
				t.Error("Decode should not be called when encode fails")

				return errors.New("decode should not be called")
			},
			closeFunc: func() error {
				defer wg.Done()

				closeCount.Add(1)

				return nil
			},
		}

		return NewTransportClientIO(mockC), nil
	}

	config := ClientPoolConfig{URI: "mock://", Retries: 2} // 2 retries = 3 attempts

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	req := NewRequest(int64(1), "failMethod")
	_, err := pool.Call(t.Context(), req)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRetriesExceeded, "Expected ErrRetriesExceeded")
	assert.ErrorIs(t, err, persistentErr, "Expected wrapped original error") // Check original error is wrapped

	wg.Wait()
	assert.EqualValues(t, 3, encodeCount.Load(), "Encode count should be 3 (initial + 2 retries)")
	assert.EqualValues(t, 0, decodeCount.Load(), "Decode count should be 0")
	assert.EqualValues(t, 3, dialCount.Load(), "Dial count should be 3")
	assert.EqualValues(t, 3, closeCount.Load())
	// Cannot directly assert destroyed count via puddle.Stat, rely on closeCount check.
	// assert.EqualValues(t, 3, pool.pool.Stat().DestroyedResources(), "Destroy count mismatch")
}

func TestClientPool_Notify_Success(t *testing.T) {
	encodeCount := atomic.Int32{}
	decodeCount := atomic.Int32{}
	mockC := &mockPoolClient{
		encodeFunc: func(_ context.Context, v json.RawMessage) error {
			encodeCount.Add(1)

			var request Request
			require.NoError(t, json.Unmarshal(v, &request))
			assert.True(t, request.IsNotification())
			assert.Equal(t, "testNotify", request.Method)
			// The notification is written without a follow-up Read.
			return nil
		},
		decodeFunc: func(_ context.Context, _ any) error {
			// Should not be called for Notify
			decodeCount.Add(1)
			t.Error("Decode should not be called for Notify")

			return errors.New("decode should not be called for Notify")
		},
	}
	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		return NewTransportClientIO(mockC), nil
	}
	config := ClientPoolConfig{URI: "mock://"}

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	notify := NewNotification("testNotify")
	err := pool.Notify(t.Context(), notify)

	require.NoError(t, err)
	assert.EqualValues(t, 1, encodeCount.Load(), "Encode count mismatch")
	assert.EqualValues(t, 0, decodeCount.Load(), "Decode count mismatch")
}

func TestClientPool_Notify_RetryableError(t *testing.T) {
	encodeCount := atomic.Int32{}
	decodeCount := atomic.Int32{}
	dialCount := atomic.Int32{}
	closeCount := atomic.Int32{}
	retryableErr := os.ErrClosed // Another retryable error

	var wg sync.WaitGroup

	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		currentDial := dialCount.Add(1)

		if currentDial == 1 {
			wg.Add(1)
		}

		mockC := &mockPoolClient{
			encodeFunc: func(_ context.Context, _ json.RawMessage) error {
				encodeCount.Add(1)

				if currentDial == 1 {
					return retryableErr // Fail encode first time
				}

				return nil // Succeed encode second time
			},
			decodeFunc: func(_ context.Context, _ any) error {
				// Should not be called for Notify
				decodeCount.Add(1)
				t.Error("Decode should not be called for Notify")

				return errors.New("decode should not be called for Notify")
			},
			closeFunc: func() error {
				if currentDial == 1 {
					defer wg.Done()
				}

				closeCount.Add(1)

				return nil
			},
		}

		return NewTransportClientIO(mockC), nil
	}

	config := ClientPoolConfig{URI: "mock://", Retries: 1}

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	notify := NewNotification("retryNotify")
	err := pool.Notify(t.Context(), notify)

	require.NoError(t, err)

	wg.Wait()
	assert.EqualValues(t, 2, encodeCount.Load(), "Encode count mismatch")
	assert.EqualValues(t, 0, decodeCount.Load(), "Decode count mismatch")
	assert.EqualValues(t, 2, dialCount.Load())
	assert.EqualValues(t, 1, closeCount.Load())
}

func TestClientPool_Notify_RetriesExceeded(t *testing.T) {
	encodeCount := atomic.Int32{}
	decodeCount := atomic.Int32{}
	persistentErr := io.ErrUnexpectedEOF // Yet another retryable error

	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		mockC := &mockPoolClient{
			encodeFunc: func(_ context.Context, _ json.RawMessage) error {
				encodeCount.Add(1)
				return persistentErr // Always fail encode
			},
			decodeFunc: func(_ context.Context, _ any) error {
				// Should not be called for Notify
				decodeCount.Add(1)
				t.Error("Decode should not be called for Notify")

				return errors.New("decode should not be called for Notify")
			},
		}

		return NewTransportClientIO(mockC), nil
	}

	config := ClientPoolConfig{URI: "mock://", Retries: 1} // 1 retry = 2 attempts

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	notify := NewNotification("failNotify")
	err := pool.Notify(t.Context(), notify)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRetriesExceeded)
	assert.ErrorIs(t, err, persistentErr)
	assert.EqualValues(t, 2, encodeCount.Load(), "Encode count mismatch") // Initial + 1 retry
	assert.EqualValues(t, 0, decodeCount.Load(), "Decode count mismatch")
}

func TestClientPool_ContextCancel_Acquire(t *testing.T) {
	// Use a dialer that blocks until context is cancelled
	dialStarted := make(chan struct{})
	dialFunc := func(ctx context.Context, _ string) (*TransportClient, error) {
		close(dialStarted) // Signal that dial has started
		<-ctx.Done()       // Wait for cancellation

		return nil, ctx.Err()
	}

	config := ClientPoolConfig{URI: "mock://", MaxSize: 1}

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	ctx, cancel := context.WithCancel(t.Context())

	var wg sync.WaitGroup

	wg.Add(1)

	var err error

	go func() {
		defer wg.Done()
		// This will block in the dialer
		_, err = pool.Call(ctx, NewRequest(int64(1), "test"))
	}()

	<-dialStarted // Wait for the dialer to start blocking
	cancel()      // Cancel the context
	wg.Wait()     // Wait for the Call goroutine to finish

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestClientPool_ContextCancel_DuringCall(t *testing.T) {
	encodeStarted := make(chan struct{})
	encodeCtxDone := make(chan struct{})

	mockC := &mockPoolClient{
		encodeFunc: func(ctx context.Context, _ json.RawMessage) error {
			close(encodeStarted)

			select {
			case <-ctx.Done():
				close(encodeCtxDone)
				return ctx.Err()
			case <-time.After(5 * time.Second): // Timeout for safety
				return errors.New("test timeout")
			}
		},
		decodeFunc: func(_ context.Context, _ any) error {
			// Should not be called if encode is cancelled
			t.Error("Decode should not be called when encode is cancelled")
			return errors.New("decode should not be called")
		},
	}
	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		return NewTransportClientIO(mockC), nil
	}
	config := ClientPoolConfig{URI: "mock://", MaxSize: 1}

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	ctx, cancel := context.WithCancel(t.Context())

	var wg sync.WaitGroup

	wg.Add(1)

	var err error

	go func() {
		defer wg.Done()

		_, err = pool.Call(ctx, NewRequest(int64(1), "test"))
	}()

	<-encodeStarted // Wait for the encodeFunc to start blocking
	cancel()        // Cancel the context
	<-encodeCtxDone // Wait for the encodeFunc to acknowledge cancellation
	wg.Wait()       // Wait for the Call goroutine to finish

	require.Error(t, err)
	// Because the error happens *during* the call, the client might be destroyed.
	// The error returned might be the context error directly, or wrapped if destroy fails.
	assert.ErrorIs(t, err, context.Canceled)
	// Non-retryable, so shouldn't be retries exceeded
	assert.False(t, errors.Is(err, ErrRetriesExceeded))
}

func TestClientPool_IdleTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping idle timeout test in short mode")
	}

	closeCount := atomic.Int32{}
	dialCount := atomic.Int32{}
	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		dialCount.Add(1)

		mockC := &mockPoolClient{
			closeFunc: func() error {
				closeCount.Add(1)
				return nil
			},
		}

		return NewTransportClientIO(mockC), nil
	}

	idleTime := 50 * time.Millisecond
	config := ClientPoolConfig{
		URI:         "mock://",
		IdleTimeout: idleTime,
		MaxSize:     1,
	}

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	// Acquire and release a client to make it idle
	res, err := pool.pool.Acquire(t.Context())
	require.NoError(t, err)
	assert.EqualValues(t, 1, dialCount.Load())
	res.Release()
	assert.EqualValues(t, 1, pool.pool.Stat().IdleResources())

	// Wait longer than the idle timeout
	time.Sleep(idleTime * 3)

	// Check if the client was closed (destroyed)
	assert.Eventually(t, func() bool {
		return closeCount.Load() == 1
	}, 2*idleTime, 5*time.Millisecond, "Client was not closed after idle timeout")

	assert.EqualValues(t, 0, pool.pool.Stat().IdleResources(), "Idle resources should be 0 after cleanup")
	assert.EqualValues(t, 0, pool.pool.Stat().TotalResources(), "Total resources should be 0 after cleanup")

	// Acquire again, should dial a new one
	res2, err := pool.pool.Acquire(t.Context())
	require.NoError(t, err)
	assert.EqualValues(t, 2, dialCount.Load(), "Should dial a new client")
	res2.Release()
}

// The reaper acquires every idle connection on each tick; connections that are
// not yet expired must go back to the pool, or capacity drains and Close hangs.
func TestClientPool_IdleReaperReleasesUnexpired(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping idle timeout test in short mode")
	}

	idleTime := 100 * time.Millisecond
	config := ClientPoolConfig{
		URI:         "mock://",
		IdleTimeout: idleTime,
		MaxSize:     1,
	}

	pool, err := NewClientPoolWithDialer(t.Context(), config, func(_ context.Context, _ string) (*TransportClient, error) {
		mockC := &mockPoolClient{}
		return NewTransportClientIO(mockC), nil
	})
	require.NoError(t, err)

	// Calling more often than IdleTimeout keeps the connection unexpired at
	// every reaper tick, so each tick takes the not-yet-expired path.
	deadline := time.Now().Add(5 * idleTime)
	for time.Now().Before(deadline) {
		_, err := pool.CallWithTimeout(t.Context(), idleTime, NewRequest(int64(1), "ping"))
		require.NoError(t, err, "Call should not block on a drained pool")
		time.Sleep(idleTime / 4)
	}

	closed := make(chan struct{})

	go func() {
		pool.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close did not return; a connection was never released")
	}
}

func TestClientPool_MaxSize(t *testing.T) {
	maxSize := int32(2)
	dialCount := atomic.Int32{}
	blockDial := make(chan struct{}) // Channel to block dials

	dialFunc := func(ctx context.Context, _ string) (*TransportClient, error) {
		dialCount.Add(1)
		// Block subsequent dials if requested
		if dialCount.Load() > maxSize {
			select {
			case <-blockDial: // Wait until unblocked
			case <-ctx.Done(): // Respect context cancellation
				return nil, ctx.Err()
			}
		}

		mockC := &mockPoolClient{}

		return NewTransportClientIO(mockC), nil
	}

	config := ClientPoolConfig{URI: "mock://", MaxSize: maxSize}

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	var resources []*puddle.Resource[*TransportClient]
	// Acquire up to MaxSize
	for i := int32(0); i < maxSize; i++ {
		res, err := pool.pool.Acquire(t.Context())
		require.NoError(t, err)

		resources = append(resources, res)
	}

	assert.EqualValues(t, maxSize, dialCount.Load())
	assert.EqualValues(t, maxSize, pool.pool.Stat().AcquiredResources())
	assert.EqualValues(t, maxSize, pool.pool.Stat().TotalResources())

	// Try to acquire one more, should block or fail if context times out
	acquireCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_, err := pool.pool.Acquire(acquireCtx)
	require.Error(t, err, "Acquire should fail when pool is full")
	assert.ErrorIs(t, err, context.DeadlineExceeded, "Error should be context deadline exceeded") // puddle returns ctx error

	assert.EqualValues(t, maxSize, dialCount.Load(), "Dial count should not increase beyond max size")

	// Release one resource
	resources[0].Release()
	assert.EqualValues(t, maxSize-1, pool.pool.Stat().AcquiredResources())
	assert.EqualValues(t, 1, pool.pool.Stat().IdleResources())

	// Try acquiring again, should succeed using the released resource
	acquireCtx2, cancel2 := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel2()

	res, err := pool.pool.Acquire(acquireCtx2)
	require.NoError(t, err)
	assert.EqualValues(t, maxSize, pool.pool.Stat().AcquiredResources())
	assert.EqualValues(t, 0, pool.pool.Stat().IdleResources())
	assert.EqualValues(t, maxSize, dialCount.Load(), "Dial count should still be max size")

	// Cleanup
	res.Release()

	for i := 1; i < len(resources); i++ {
		resources[i].Release()
	}

	close(blockDial) // Unblock any potentially waiting dialer
}

func TestClientPool_Close(t *testing.T) {
	closeCount := atomic.Int32{}

	var wg sync.WaitGroup

	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		wg.Add(1)

		mockC := &mockPoolClient{
			closeFunc: func() error {
				defer wg.Done()

				closeCount.Add(1)

				return nil
			},
		}

		return NewTransportClientIO(mockC), nil
	}
	config := ClientPoolConfig{URI: "mock://", MaxSize: 2}

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	// Acquire some clients
	res1, _ := pool.pool.Acquire(t.Context())
	res2, _ := pool.pool.Acquire(t.Context())

	res1.Release() // One idle, one acquired

	assert.EqualValues(t, 1, pool.pool.Stat().IdleResources())
	assert.EqualValues(t, 1, pool.pool.Stat().AcquiredResources())
	assert.EqualValues(t, 2, pool.pool.Stat().TotalResources())

	// Close() will block waiting for all resources to be returned, return async
	go func() {
		time.Sleep(5 * time.Millisecond)
		// Release acquired resource after pool close (should be handled gracefully by puddle)
		res2.Release()
	}()

	pool.Close()

	wg.Wait()
	assert.True(t, pool.closed, "Pool should be marked as closed")
	assert.EqualValues(t, 2, closeCount.Load(), "Both clients should be closed")
	assert.EqualValues(t, 0, pool.pool.Stat().TotalResources(), "Pool stats should be zero after close")

	// Try acquiring after close
	_, err := pool.pool.Acquire(t.Context())
	require.Error(t, err)
	assert.ErrorIs(t, err, puddle.ErrClosedPool)

	// Double close should be safe
	pool.Close()
	assert.EqualValues(t, 2, closeCount.Load(), "Close count should not increase on double close")
}

func TestClientPool_Reset(t *testing.T) {
	closeCount := atomic.Int32{}
	dialCount := atomic.Int32{}

	var wg1 sync.WaitGroup

	var wg2 sync.WaitGroup

	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		dialcount := dialCount.Add(1)
		switch dialcount {
		case 1:
			wg1.Add(1)
		case 2:
			wg2.Add(1)
		}

		mockC := &mockPoolClient{
			closeFunc: func() error {
				defer func() {
					switch dialcount {
					case 1:
						wg1.Done()
					case 2:
						wg2.Done()
					}
				}()

				closeCount.Add(1)

				return nil
			},
		}

		return NewTransportClientIO(mockC), nil
	}
	config := ClientPoolConfig{URI: "mock://", MaxSize: 2}

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	// Acquire clients
	res1, _ := pool.pool.Acquire(t.Context())
	res2, _ := pool.pool.Acquire(t.Context())

	res1.Release() // One idle, one acquired

	assert.EqualValues(t, 2, dialCount.Load())
	assert.EqualValues(t, 1, pool.pool.Stat().IdleResources())
	assert.EqualValues(t, 1, pool.pool.Stat().AcquiredResources())

	go func() {
	}()

	pool.Reset()

	wg1.Wait()
	// Reset should destroy idle resources immediately
	assert.EqualValues(t, 1, closeCount.Load(), "Idle client should be closed on Reset")
	assert.EqualValues(t, 0, pool.pool.Stat().IdleResources())
	// Acquired resources are not closed by Reset itself, but marked for destruction on release
	assert.EqualValues(t, 1, pool.pool.Stat().AcquiredResources())
	assert.EqualValues(t, 1, pool.pool.Stat().TotalResources()) // Only acquired left

	// Release the acquired resource - it should now be destroyed
	res2.Release()
	wg2.Wait()
	assert.EqualValues(t, 2, closeCount.Load(), "Acquired client should be closed on release after Reset")
	assert.EqualValues(t, 0, pool.pool.Stat().TotalResources(), "Pool should be empty after releasing post-Reset")

	// Acquire again, should dial a new one
	res3, err := pool.pool.Acquire(t.Context())
	require.NoError(t, err)
	assert.EqualValues(t, 3, dialCount.Load(), "Should dial a new client after Reset")
	res3.Release()
}

// Test other call types (Batch, Raw, WithTimeout) briefly, assuming core logic is tested by Call/Notify

func TestClientPool_CallBatch(t *testing.T) {
	encodeCount := atomic.Int32{}
	decodeCount := atomic.Int32{}
	mockC := &mockPoolClient{
		encodeFunc: func(_ context.Context, v json.RawMessage) error {
			encodeCount.Add(1)

			assert.JSONEq(t, "[]", string(v))

			return nil
		},
		decodeFunc: func(_ context.Context, v any) error {
			decodeCount.Add(1)

			respBatch := NewBatch[*Response](0) // Dummy empty batch response
			raw, err := json.Marshal(respBatch)
			assert.NoError(t, err)

			return json.Unmarshal(raw, v)
		},
	}
	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		return NewTransportClientIO(mockC), nil
	}
	config := ClientPoolConfig{URI: "mock://"}

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	req := NewBatch[*Request](0)
	_, err := pool.CallBatch(t.Context(), req)

	require.NoError(t, err)
	assert.EqualValues(t, 1, encodeCount.Load(), "Encode count mismatch")
	assert.EqualValues(t, 1, decodeCount.Load(), "Decode count mismatch")
}

func TestClientPool_CallRaw(t *testing.T) {
	encodeCount := atomic.Int32{}
	decodeCount := atomic.Int32{}
	mockC := &mockPoolClient{
		encodeFunc: func(_ context.Context, v json.RawMessage) error {
			encodeCount.Add(1)

			assert.JSONEq(t, "{}", string(v))

			return nil
		},
		decodeFunc: func(_ context.Context, v any) error {
			decodeCount.Add(1)

			respObj := NewResponseWithResult("rawID", "raw_ok")
			raw, err := json.Marshal(respObj)
			assert.NoError(t, err)

			return json.Unmarshal(raw, v)
		},
	}
	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		return NewTransportClientIO(mockC), nil
	}
	config := ClientPoolConfig{URI: "mock://"}

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	req := RawRequest(`{}`)
	_, err := pool.CallRaw(t.Context(), req)

	require.NoError(t, err)
	assert.EqualValues(t, 1, encodeCount.Load(), "Encode count mismatch")
	assert.EqualValues(t, 1, decodeCount.Load(), "Decode count mismatch")
}

func TestClientPool_CallWithTimeout(t *testing.T) {
	encodeStarted := make(chan struct{})
	mockC := &mockPoolClient{
		encodeFunc: func(ctx context.Context, _ json.RawMessage) error {
			close(encodeStarted)

			select {
			case <-ctx.Done(): // Wait for timeout
				return ctx.Err()
			case <-time.After(1 * time.Second):
				return errors.New("should have timed out")
			}
		},
		decodeFunc: func(_ context.Context, _ any) error {
			// Should not be called if encode times out
			t.Error("Decode should not be called when encode times out")
			return errors.New("decode should not be called")
		},
	}
	dialFunc := func(_ context.Context, _ string) (*TransportClient, error) {
		return NewTransportClientIO(mockC), nil
	}
	config := ClientPoolConfig{URI: "mock://"}

	pool, cleanup := setupTestPool(t, config, dialFunc)
	defer cleanup()

	req := NewRequest(int64(1), "timeoutMethod")
	timeout := 50 * time.Millisecond
	_, err := pool.CallWithTimeout(t.Context(), timeout, req)

	require.Error(t, err)
	// The error comes from the encodeFunc context check
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestPoolReusesConnectionForApplicationMessageTooLarge(t *testing.T) {
	var dials atomic.Int32

	pool, cleanup := setupTestPool(t, ClientPoolConfig{MaxSize: 1}, func(_ context.Context, _ string) (*TransportClient, error) {
		dials.Add(1)

		mock := &mockPoolClient{decodeFunc: func(_ context.Context, v any) error {
			return json.Unmarshal([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"Message too large"}}`), v)
		}}

		return NewTransportClientIO(mock), nil
	})
	defer cleanup()

	for range 2 {
		resp, err := pool.Call(t.Context(), NewRequest(int64(1), "test"))
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.ErrorIs(t, resp.Error, ErrMessageTooLarge)
	}

	assert.EqualValues(t, 1, dials.Load())
}

func TestOversizedRejectionCheck(t *testing.T) {
	resp := NewResponseError(ErrMessageTooLarge)
	assert.True(t, isOversizedRejection(resp))

	var matched bool

	assert.Zero(t, testing.AllocsPerRun(100, func() { matched = isOversizedRejection(resp) }))
	assert.True(t, matched)
	assert.False(t, isOversizedRejection(nil))
	assert.True(t, isOversizedRejection(NewResponseError(ErrMessageTooLarge.WithData(batchLimitErrorData))), "batch-limit refusal")

	resp.ID = NewID(int64(1))
	assert.False(t, isOversizedRejection(resp))
	resp.ID = NewNullID()
	resp.Error = Error{}
	assert.False(t, isOversizedRejection(resp))
}

func TestNewClientPoolValidatesDefaultDialerURI(t *testing.T) {
	config := ClientPoolConfig{URI: "httpx://127.0.0.1:1/", AcquireOnCreate: false}

	pool, err := NewClientPool(t.Context(), config)
	assert.ErrorIs(t, err, ErrUnknownScheme)
	assert.Nil(t, pool)

	client, err := DialWithConfig(t.Context(), config)
	assert.ErrorIs(t, err, ErrUnknownScheme)
	assert.Nil(t, client)

	customPool, err := NewClientPoolWithDialer(t.Context(), config, func(context.Context, string) (*TransportClient, error) {
		return nil, errors.New("lazy pool unexpectedly dialed")
	})
	require.NoError(t, err)
	require.NotNil(t, customPool)
	customPool.Close()
}
