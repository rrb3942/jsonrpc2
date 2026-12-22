package jsonrpc2

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingPacketConn struct {
	net.PacketConn
	from   net.Addr
	writes int
}

func (c *recordingPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, from, err := c.PacketConn.ReadFrom(p)
	c.from = from

	return n, from, err
}

func (c *recordingPacketConn) WriteTo(p []byte, to net.Addr) (int, error) {
	c.writes++
	return c.PacketConn.WriteTo(p, to)
}

func TestRPCServer_PacketParseErrorWithoutSender(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unixgram sockets are unsupported on Windows")
	}

	for _, body := range []string{"{bad", "null", "true", "12", `"text"`} {
		t.Run(body, func(t *testing.T) {
			addr := &net.UnixAddr{Name: filepath.Join(t.TempDir(), "server"), Net: "unixgram"}
			conn, err := net.ListenUnixgram(addr.Net, addr)
			require.NoError(t, err)

			defer conn.Close()

			peer, err := net.DialUnix(addr.Net, nil, addr)
			require.NoError(t, err)

			defer peer.Close()

			_, err = io.WriteString(peer, body)
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
			defer cancel()

			stream := &recordingPacketConn{PacketConn: conn}
			server := NewPacketServer(stream, NewFuncHandler(testHandler))
			server.NoRoutines = true

			var decodingErr, encodingErr error

			server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) {
				decodingErr = err

				cancel()
			}
			server.Callbacks.OnEncodingError = func(_ context.Context, _ any, err error) { encodingErr = err }

			require.ErrorIs(t, server.Run(ctx), context.Canceled)

			if body == "{bad" {
				require.ErrorAs(t, decodingErr, new(*jsontext.SyntacticError))
			} else {
				require.ErrorIs(t, decodingErr, ErrParseError)
			}

			if stream.from != nil {
				t.Skipf("the platform supplies address %v for an unnamed peer", stream.from)
			}

			assert.Zero(t, stream.writes)
			assert.NoError(t, encodingErr)
		})
	}
}

// mockPacketConn simulates a net.PacketConn for testing.
type mockPacketConn struct {
	readChan        chan []byte
	writeChan       chan []byte
	closeChan       chan struct{}
	readDeadline    *time.Timer
	writeDeadline   *time.Timer
	localAddr       net.Addr
	remoteAddr      net.Addr
	readErr         error // Error to return on ReadFrom
	readDeadlineErr error // Error to return once on SetReadDeadline
	writeErr        error // Error to return on WriteTo
	closeErr        error // Error to return on Close
	mu              sync.Mutex
	closed          bool
}

func newMockPacketConn() *mockPacketConn {
	readDeadline := time.NewTimer(time.Hour)
	readDeadline.Stop()

	writeDeadline := time.NewTimer(time.Hour)
	writeDeadline.Stop()

	return &mockPacketConn{
		readDeadline:  readDeadline,
		writeDeadline: writeDeadline,
		readChan:      make(chan []byte, 10), // Buffered to allow sending before read
		writeChan:     make(chan []byte, 10),
		closeChan:     make(chan struct{}),
		localAddr:     &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 1234},
		remoteAddr:    &net.UDPAddr{IP: net.ParseIP("198.51.100.1"), Port: 5678},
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
	case m.writeChan <- bytes.Clone(p):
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
	} else {
		m.readDeadline.Reset(time.Until(t))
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
	} else {
		m.writeDeadline.Reset(time.Until(t))
	}

	return nil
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

func TestRPCServer_Run_ReadAfterCancel_Packet(t *testing.T) {
	for _, tt := range []struct {
		name           string
		input          string
		maxMessageSize int64
	}{
		{name: "request", input: reqPingBody},
		{name: "oversized", input: reqPingBody, maxMessageSize: int64(len(reqPingBody) - 1)},
		{name: "malformed", input: `]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn := newMockPacketConn()
				conn.readDeadlineErr = os.ErrNoDeadline
				packet := &recordingPacketConn{PacketConn: conn}

				var calls atomic.Int32

				server := NewPacketServer(packet, countingPingHandler(&calls))
				server.MaxMessageSize = tt.maxMessageSize

				decodeCallbacks := 0
				server.Callbacks.OnDecodingError = func(context.Context, json.RawMessage, error) {
					decodeCallbacks++
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				done := make(chan error, 1)
				go func() { done <- server.Run(ctx) }()

				synctest.Wait() // Run is blocked in ReadFrom.
				require.Empty(t, done, "Run returned before cancellation")
				cancel()
				synctest.Wait() // The interrupt tries SetReadDeadline before the datagram arrives.
				conn.SendData([]byte(tt.input))

				synctest.Wait()
				require.Len(t, done, 1, "Run did not return after ReadFrom")
				err := <-done
				assert.ErrorIs(t, err, context.Canceled)
				assert.NotErrorIs(t, err, ErrJSONTooLarge, "Run(%q) after cancellation", tt.input)

				syntaxErr, ok := errors.AsType[*jsontext.SyntacticError](err)
				assert.False(t, ok, "Run(%q) after cancellation returned a syntax error: %v", tt.input, syntaxErr)

				assert.Equal(t, conn.remoteAddr, packet.from, "ReadFrom sender")
				assert.Zero(t, calls.Load(), "handler calls after cancellation")
				assert.Zero(t, packet.writes, "WriteTo calls after cancellation")
				assert.Zero(t, decodeCallbacks, "OnDecodingError calls after cancellation")
			})
		})
	}
}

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

func TestRPCServer_Run_MaxBatch_Packet(t *testing.T) {
	for _, tc := range []struct {
		name               string
		input              string
		wantBody           string
		maxBatch           int
		wantCalls          int32
		wantRefused        bool
		wantDecodingErrors int
	}{
		{name: "above limit", input: twoPingRequests, maxBatch: 1, wantCalls: 1, wantBody: batchLimitReply, wantDecodingErrors: 1, wantRefused: true},
		{name: "notifications above limit", input: twoPingNotifications, maxBatch: 1, wantCalls: 1, wantBody: batchLimitReply, wantDecodingErrors: 1, wantRefused: true},
		{name: "invalid elements above limit", input: "[1,2,3]", maxBatch: 2, wantCalls: 1, wantBody: batchLimitReply, wantDecodingErrors: 1, wantRefused: true},
		{name: "mixed batch at limit", input: mixedPingBatch, maxBatch: 4, wantCalls: 4, wantBody: mixedPingBatchReply, wantDecodingErrors: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &finitePacketConn{mockPacketConn: newMockPacketConn()}
			conn.SendData([]byte(tc.input))
			conn.SendData([]byte(reqPingBody))

			var calls atomic.Int32

			server := NewPacketServer(conn, countingPingHandler(&calls))
			server.MaxBatch = tc.maxBatch
			server.SerialBatch = true
			server.NoRoutines = true

			decodeErrors := 0
			server.Callbacks.OnDecodingError = func(_ context.Context, raw json.RawMessage, err error) {
				decodeErrors++

				if tc.wantRefused {
					assert.ErrorIs(t, err, ErrBatchTooLarge, "OnDecodingError error for %s", tc.input)
					assert.Equal(t, tc.input, string(raw), "OnDecodingError raw")
				}
			}

			require.ErrorIs(t, runPacketServerWithTimeout(t, server), io.EOF)
			require.Len(t, conn.writeChan, 2, "datagram replies")
			assert.JSONEq(t, tc.wantBody, string(<-conn.writeChan))
			assert.JSONEq(t, pingReply, string(<-conn.writeChan), "reply to the later datagram")
			assert.Equal(t, tc.wantCalls, calls.Load())
			assert.Equal(t, tc.wantDecodingErrors, decodeErrors, "OnDecodingError calls")
		})
	}
}

func TestRPCServer_Run_OversizedDatagramWithoutSender(t *testing.T) {
	conn := &finitePacketConn{mockPacketConn: newMockPacketConn()}
	conn.remoteAddr = nil
	conn.SendData([]byte(reqPingBody + "extra"))

	server := NewPacketServer(conn, NewFuncHandler(testHandler))
	server.MaxMessageSize = int64(len(reqPingBody))

	var callbackErrors []error

	server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) {
		callbackErrors = append(callbackErrors, err)
	}

	assert.ErrorIs(t, runPacketServerWithTimeout(t, server), io.EOF, "Run continues to the next read")
	assert.Empty(t, conn.writeAddrs, "reply destinations when the sender address is unavailable")
	require.Len(t, callbackErrors, 1, "OnDecodingError calls")
	assert.ErrorIs(t, callbackErrors[0], ErrJSONTooLarge, "OnDecodingError error")
}

func TestRPCServer_Run_BatchLimitDatagramWithoutSender(t *testing.T) {
	conn := &finitePacketConn{mockPacketConn: newMockPacketConn()}
	conn.remoteAddr = nil
	conn.SendData([]byte(twoPingRequests))

	server := NewPacketServer(conn, NewFuncHandler(testHandler))
	server.MaxBatch = 1
	server.NoRoutines = true

	var callbackErrors []error

	server.Callbacks.OnDecodingError = func(_ context.Context, raw json.RawMessage, err error) {
		assert.Equal(t, twoPingRequests, string(raw), "OnDecodingError raw")

		callbackErrors = append(callbackErrors, err)
	}

	assert.ErrorIs(t, runPacketServerWithTimeout(t, server), io.EOF, "Run continues to the next read")
	assert.Empty(t, conn.writeAddrs, "reply destinations when the sender address is unavailable")
	require.Len(t, callbackErrors, 1, "OnDecodingError calls")
	assert.ErrorIs(t, callbackErrors[0], ErrBatchTooLarge, "OnDecodingError error")
}

func TestRPCServer_Run_MalformedDatagram(t *testing.T) {
	for _, input := range []string{"", "]", "{", reqPingBody + "xyz"} {
		t.Run(input, func(t *testing.T) {
			conn := &finitePacketConn{mockPacketConn: newMockPacketConn()}
			conn.SendData([]byte(input))
			conn.SendData([]byte(reqPingBody))

			server := NewPacketServer(conn, NewFuncHandler(testHandler))
			server.NoRoutines = true

			var callbackErrors []error

			server.Callbacks.OnDecodingError = func(_ context.Context, raw json.RawMessage, err error) {
				assert.Equal(t, input, string(raw))

				callbackErrors = append(callbackErrors, err)
			}

			assert.ErrorIs(t, runPacketServerWithTimeout(t, server), io.EOF)
			require.Len(t, callbackErrors, 1)
			assert.ErrorAs(t, callbackErrors[0], new(*jsontext.SyntacticError))
			assert.Equal(t, []net.Addr{conn.remoteAddr, conn.remoteAddr}, conn.writeAddrs)
			require.Len(t, conn.writeChan, 2)

			var response Response

			require.NoError(t, json.Unmarshal(<-conn.writeChan, &response))
			assert.True(t, response.ID.IsNull())
			assert.ErrorIs(t, response.Error, ErrParseError)
			assert.Equal(t, callbackErrors[0].Error(), stringErrorData(t, response.Error.Data))
			assert.JSONEq(t, pingReply, string(<-conn.writeChan))
		})
	}
}

func stringErrorData(t *testing.T, data Data) string {
	t.Helper()

	var value string

	require.NoError(t, data.Unmarshal(&value))

	return value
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
			server := NewPacketServer(conn, NewFuncHandler(testHandler))
			server.IdleTimeout = time.Second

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
	case <-time.After(serverTestTimeout):
		t.Fatalf("Run did not return within %s", serverTestTimeout)
		return nil
	}
}

func TestRPCServer_PacketLimits(t *testing.T) {
	for _, limit := range []int64{0, int64(len(reqPingBody)), DefaultPacketBufferSize + 10} {
		t.Run(strconv.FormatInt(limit, 10), func(t *testing.T) {
			size := int(limit)
			if limit == 0 {
				size = DefaultPacketBufferSize
			}

			atLimit := reqPingBody + strings.Repeat(" ", size-len(reqPingBody))
			conn := &finitePacketConn{mockPacketConn: newMockPacketConn()}
			conn.SendData([]byte(atLimit + " "))
			conn.SendData([]byte(atLimit))

			var calls atomic.Int32

			rp := NewPacketServer(conn, countingPingHandler(&calls))
			rp.MaxMessageSize = limit
			rp.NoRoutines = true
			assert.ErrorIs(t, rp.Run(t.Context()), io.EOF)
			assert.EqualValues(t, 1, calls.Load())
			require.Len(t, conn.writeChan, 2)

			var oversized Response

			require.NoError(t, json.Unmarshal(<-conn.writeChan, &oversized))
			assert.True(t, oversized.ID.IsNull())
			assert.ErrorIs(t, oversized.Error, ErrMessageTooLarge)
			assert.JSONEq(t, pingReply, string(<-conn.writeChan))
		})
	}
}

func TestRPCServer_PacketReadTimeout(t *testing.T) {
	conn := newMockPacketConn()
	rp := NewPacketServer(conn, NewFuncHandler(testHandler))
	rp.IdleTimeout = 5 * time.Millisecond
	assert.ErrorIs(t, runPacketServerWithTimeout(t, rp), os.ErrDeadlineExceeded)
	assert.True(t, conn.closed)
}

func TestRPCServer_PacketWriteErrors(t *testing.T) {
	for _, tt := range []struct {
		writeErr error
		result   any
		want     error
		name     string
		idle     time.Duration
		cancel   bool
	}{
		{name: "transport error", writeErr: io.ErrClosedPipe, result: "ok", want: io.ErrClosedPipe},
		{name: "marshal error", result: make(chan int)},
		{name: "idle deadline", writeErr: errors.New("force block"), result: "ok", want: os.ErrDeadlineExceeded, idle: 5 * time.Millisecond},
		{name: "canceled", writeErr: errors.New("force block"), result: "ok", want: context.Canceled, cancel: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn := newMockPacketConn()
			conn.SendData([]byte(reqPingBody))
			conn.writeErr = tt.writeErr

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			writeStarted := make(chan struct{})
			packet := &observedPacketWrite{mockPacketConn: conn, started: writeStarted}
			rp := NewPacketServer(packet, NewFuncHandler(func(context.Context, *Request) (any, error) {
				return tt.result, nil
			}))
			rp.NoRoutines = true
			rp.IdleTimeout = tt.idle

			var encodingErr error

			rp.Callbacks.OnEncodingError = func(_ context.Context, response any, err error) {
				assert.IsType(t, &Response{}, response)

				encodingErr = err

				cancel()
			}

			done := make(chan error, 1)
			go func() { done <- rp.Run(ctx) }()

			if tt.cancel {
				select {
				case <-writeStarted:
					cancel()
				case <-time.After(serverTestTimeout):
					t.Fatal("WriteTo did not start")
				}
			}

			select {
			case err := <-done:
				assert.ErrorIs(t, err, context.Canceled)
			case <-time.After(serverTestTimeout):
				t.Fatal("Run did not return")
			}

			if tt.want == nil {
				assert.ErrorAs(t, encodingErr, new(*jsonv2.SemanticError))
			} else {
				assert.ErrorIs(t, encodingErr, tt.want)
			}

			assert.Empty(t, conn.writeChan)
		})
	}
}

type observedPacketWrite struct {
	*mockPacketConn
	started chan struct{}
}

func (c *observedPacketWrite) WriteTo(p []byte, addr net.Addr) (int, error) {
	close(c.started)
	return c.mockPacketConn.WriteTo(p, addr)
}

func TestRPCServer_PacketClose(t *testing.T) {
	conn := newMockPacketConn()
	conn.closeErr = io.ErrClosedPipe
	rp := NewPacketServer(conn, NewFuncHandler(testHandler))
	assert.False(t, conn.closed)
	assert.ErrorIs(t, rp.Close(), io.ErrClosedPipe)
	assert.True(t, conn.closed)
}

func TestServer_ServePacket_ReadAfterCancel(t *testing.T) {
	const input = `]`

	synctest.Test(t, func(t *testing.T) {
		conn := newMockPacketConn()
		conn.readDeadlineErr = os.ErrNoDeadline
		server := NewServer(NewFuncHandler(testHandler))
		server.PacketRoutines = 1

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		done := make(chan error, 1)
		go func() { done <- server.ServePacket(ctx, conn) }()

		synctest.Wait() // ServePacket's worker is blocked in ReadFrom.
		require.Empty(t, done, "ServePacket returned before cancellation")
		cancel()
		synctest.Wait() // Let the interrupt attempt SetReadDeadline before sending.
		conn.SendData([]byte(input))

		synctest.Wait()
		require.Len(t, done, 1, "ServePacket did not return after ReadFrom")
		err := <-done
		assert.ErrorIs(t, err, context.Canceled, "ServePacket(%q) after cancellation", input)
		syntaxErr, ok := errors.AsType[*jsontext.SyntacticError](err)
		assert.False(t, ok, "ServePacket(%q) after cancellation returned a syntax error: %v", input, syntaxErr)
	})
}

func TestServer_ServePacket_ConcurrentRoutines(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
	defer cancel()

	started := make(chan *RPCServer, 2)
	release := make(chan struct{})
	handler := NewFuncHandler(func(ctx context.Context, _ *Request) (any, error) {
		rp, _ := ctx.Value(CtxRPCServer).(*RPCServer)
		started <- rp

		select {
		case <-release:
			return "pong", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	server := NewServer(handler)
	server.PacketRoutines = 2
	server.MaxMessageSize = DefaultPacketBufferSize + 10
	server.IdleTimeout = time.Second
	server.Binder = NewFuncBinder(func(_ context.Context, rp *RPCServer, _ context.CancelCauseFunc) {
		rp.NoRoutines = true
	})

	conn := newMockPacketConn()
	conn.SendData([]byte(reqPingBody))
	conn.SendData([]byte(pingRequest2))

	done := make(chan error, 1)
	go func() { done <- server.ServePacket(ctx, conn) }()

	servers := make(map[*RPCServer]bool)

	for range 2 {
		select {
		case rp := <-started:
			require.NotNil(t, rp)
			assert.Equal(t, server.MaxMessageSize, rp.MaxMessageSize)
			assert.Equal(t, server.IdleTimeout, rp.IdleTimeout)
			servers[rp] = true
		case <-ctx.Done():
			t.Fatal("both packet routines did not dispatch")
		}
	}

	assert.Len(t, servers, 2)
	close(release)

	replies := make([]string, 0, 2)

	for range 2 {
		raw, err := conn.ReceiveData(serverTestTimeout)
		require.NoError(t, err)
		assert.False(t, bytes.HasSuffix(raw, []byte("\n")))

		var response Response

		require.NoError(t, json.Unmarshal(raw, &response))
		assert.False(t, response.IsError())
		assert.Equal(t, "pong", stringErrorData(t, response.Result))

		id, ok := response.ID.Number()
		require.True(t, ok)

		replies = append(replies, id.String())
	}

	assert.ElementsMatch(t, []string{"1", "2"}, replies)
	cancel()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(serverTestTimeout):
		t.Fatal("ServePacket did not return")
	}
}
