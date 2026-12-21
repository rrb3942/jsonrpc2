package jsonrpc2

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type serverTestStream struct {
	io.Reader
	io.Writer
}

type shutdownDeadlineStream struct {
	serverTestStream
	interrupted   chan struct{}
	release       chan struct{}
	readDeadline  time.Time
	writeDeadline time.Time
}

func (s *shutdownDeadlineStream) SetReadDeadline(deadline time.Time) error {
	if s.interrupted != nil && !deadline.IsZero() {
		close(s.interrupted)
		<-s.release
	}

	s.readDeadline = deadline

	return nil
}

func (s *shutdownDeadlineStream) SetWriteDeadline(deadline time.Time) error {
	s.writeDeadline = deadline
	return nil
}

func TestRPCServer_Run_ReadAfterCancel_Stream(t *testing.T) {
	for _, tt := range []struct {
		want           error
		name           string
		input          string
		maxMessageSize int64
		noRoutines     bool
	}{
		{name: "inline", input: reqPingBody + "\n", noRoutines: true},
		{name: "goroutine", input: reqPingBody + "\n"},
		{name: "oversized", input: reqPingBody + "\n", maxMessageSize: int64(len(reqPingBody) - 1)},
		{name: "malformed", input: "]\n"},
		{name: "eof", want: io.EOF},
		{name: "truncated", input: `{"jsonrpc":"2.0"`, want: io.ErrUnexpectedEOF},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				frame := strings.NewReader(tt.input)
				input := streamReadFunc(func(p []byte) (int, error) {
					<-release
					return frame.Read(p)
				})

				var (
					output bytes.Buffer
					calls  atomic.Int32
				)

				stream := serverTestStream{input, &output}
				server := NewStreamServer(stream, countingPingHandler(&calls))
				server.NoRoutines = tt.noRoutines
				server.MaxMessageSize = tt.maxMessageSize

				decodeCallbacks := 0
				server.Callbacks.OnDecodingError = func(context.Context, json.RawMessage, error) {
					decodeCallbacks++
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				done := make(chan error, 1)
				go func() { done <- server.Run(ctx) }()

				synctest.Wait() // Run is blocked in Read.
				require.Empty(t, done, "Run returned before cancellation")
				cancel()
				close(release)

				synctest.Wait()
				require.Len(t, done, 1, "Run did not return after Read")
				err := <-done
				assert.ErrorIs(t, err, context.Canceled)
				assert.NotErrorIs(t, err, ErrJSONTooLarge, "Run(%q) after cancellation", tt.input)

				if tt.want != nil {
					assert.ErrorIs(t, err, tt.want, "Run(%q) after cancellation", tt.input)
				} else {
					syntaxErr, ok := errors.AsType[*jsontext.SyntacticError](err)
					assert.False(t, ok, "Run(%q) after cancellation returned a syntax error: %v", tt.input, syntaxErr)
				}

				assert.Zero(t, calls.Load(), "handler calls after cancellation")
				assert.Zero(t, output.Len(), "bytes written after cancellation")
				assert.Zero(t, decodeCallbacks, "OnDecodingError calls after cancellation")
			})
		})
	}
}

func TestRPCServer_RunWaitsForInterrupt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := &shutdownDeadlineStream{
			serverTestStream: serverTestStream{strings.NewReader(""), io.Discard},
			interrupted:      make(chan struct{}),
			release:          make(chan struct{}),
		}
		server := NewStreamServer(stream, NewFuncHandler(testHandler))
		returned := make(chan error, 1)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		go func() { returned <- server.Run(ctx) }()

		synctest.Wait()

		select {
		case <-stream.interrupted:
		default:
			t.Error("Run did not start its cancellation callback")
		}

		assert.Empty(t, returned, "Run returned while the cancellation callback was blocked")
		close(stream.release)

		synctest.Wait()
		require.Len(t, returned, 1)
		assert.ErrorIs(t, <-returned, context.Canceled)
		assert.True(t, stream.readDeadline.IsZero(), "read deadline after Run")
		assert.True(t, stream.writeDeadline.IsZero(), "write deadline after Run")
	})
}

func TestRPCServer_RunPreservesCallerDeadlines(t *testing.T) {
	for _, idleTimeout := range []time.Duration{0, time.Second} {
		t.Run(idleTimeout.String(), func(t *testing.T) {
			stream := &shutdownDeadlineStream{serverTestStream: serverTestStream{strings.NewReader(""), io.Discard}}
			readDeadline := time.Now().Add(time.Minute)
			writeDeadline := readDeadline.Add(time.Minute)
			require.NoError(t, stream.SetReadDeadline(readDeadline))
			require.NoError(t, stream.SetWriteDeadline(writeDeadline))

			server := NewStreamServer(stream, NewFuncHandler(testHandler))
			server.IdleTimeout = idleTimeout
			require.ErrorIs(t, server.Run(t.Context()), io.EOF)

			if idleTimeout > 0 {
				assert.True(t, stream.readDeadline.IsZero(), "Run cleared its read deadline")
			} else {
				assert.Equal(t, readDeadline, stream.readDeadline, "Run preserved the caller's read deadline")
			}

			assert.Equal(t, writeDeadline, stream.writeDeadline, "Run preserved the caller's write deadline")
		})
	}
}

type splitReader struct {
	input io.Reader
	rand  *rand.Rand
}

func (r splitReader) Read(p []byte) (int, error) {
	return r.input.Read(p[:min(len(p), 1+r.rand.IntN(23))])
}

func TestStreamReadSplits(t *testing.T) {
	for _, input := range []string{
		reqPingBody + pingRequest2 + twoPingRequests,
		reqPingBody + "xyz",
		reqPingBody + `{"id":`,
		`{"jsonrpc":"2.0","method":"\ud83d\ude00","params":{"x":1,"x":2},"id":1}`,
	} {
		run := func(reader io.Reader) ([]Response, error) {
			t.Helper()

			var output bytes.Buffer

			rp := NewStreamServer(serverTestStream{reader, &output}, NewFuncHandler(testHandler))
			rp.NoRoutines = true
			rp.SerialBatch = true
			err := rp.Run(t.Context())

			var responses []Response

			for line := range strings.SplitSeq(strings.TrimSpace(output.String()), "\n") {
				if line == "" {
					continue
				}

				if line[0] == '[' {
					var batch []Response
					require.NoError(t, json.Unmarshal([]byte(line), &batch))

					responses = append(responses, batch...)

					continue
				}

				var response Response

				require.NoError(t, json.Unmarshal([]byte(line), &response))

				if errors.Is(response.Error, ErrParseError) {
					response.Error.Data = Data{}
				}

				responses = append(responses, response)
			}

			return responses, err
		}

		want, wantErr := run(strings.NewReader(input))
		for _, reader := range []io.Reader{
			iotest.OneByteReader(strings.NewReader(input)),
			splitReader{strings.NewReader(input), rand.New(rand.NewPCG(1, 2))},
			splitReader{strings.NewReader(input), rand.New(rand.NewPCG(3, 4))},
		} {
			got, err := run(reader)
			assert.Equal(t, want, got, "responses to %q", input)

			switch {
			case errors.Is(wantErr, io.ErrUnexpectedEOF):
				assert.ErrorIs(t, err, io.ErrUnexpectedEOF, "Run(%q)", input)
			case errors.Is(wantErr, io.EOF):
				assert.ErrorIs(t, err, io.EOF, "Run(%q)", input)
			default:
				require.ErrorAs(t, wantErr, new(*jsontext.SyntacticError))
				assert.ErrorAs(t, err, new(*jsontext.SyntacticError), "Run(%q)", input)
			}
		}
	}
}

func TestStreamScannerSizeLimit(t *testing.T) {
	for _, tt := range []struct {
		err   error
		name  string
		input string
		want  string
		limit int64
	}{
		{name: "oversized number", input: "12345", limit: 2, err: ErrJSONTooLarge},
		{name: "exponent truncated by limit", input: "1e+42", limit: 2, err: ErrJSONTooLarge},
		{name: "incomplete exponent at EOF", input: "1e+", limit: 8, err: io.ErrUnexpectedEOF},
		{name: "exactly at limit then EOF", input: "12", limit: 2, want: "12"},
		{name: "exactly at limit then separator", input: "12 1", limit: 2, want: "12"},
		{name: "leading whitespace counts", input: "\n" + reqPingBody, limit: int64(len(reqPingBody)), err: ErrJSONTooLarge},
		{name: "MaxInt64", input: reqPingBody, limit: math.MaxInt64, want: reqPingBody},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, input := range []io.Reader{strings.NewReader(tt.input), iotest.OneByteReader(strings.NewReader(tt.input))} {
				msg, err := newStreamScanner(input, tt.limit, 0).next()
				if tt.err != nil {
					assert.ErrorIs(t, err, tt.err)
					assert.Empty(t, msg.raw)

					continue
				}

				require.NoError(t, err)
				assert.Equal(t, tt.want, string(msg.raw))
			}
		})
	}
}

func TestStreamLargeThenSmallMessages(t *testing.T) {
	body := `{"jsonrpc":"2.0","method":"ping","id":1,"params":["` + strings.Repeat("x", 1<<20) + `"]}` +
		strings.Repeat("\n"+reqPingBody, 8)

	var output bytes.Buffer

	server := NewStreamServer(serverTestStream{strings.NewReader(body), &output}, NewFuncHandler(testHandler))
	server.NoRoutines = true
	server.MaxMessageSize = 2 << 20
	assert.ErrorIs(t, server.Run(t.Context()), io.EOF)

	const reply = "{\"jsonrpc\":\"2.0\",\"result\":\"pong\",\"id\":1}\n"

	assert.Equal(t, strings.Repeat(reply, 9), output.String())
}

func TestRPCServer_StreamReadErrors(t *testing.T) {
	for _, tt := range []struct {
		input io.Reader
		want  error
		name  string
	}{
		{strings.NewReader(`{"jsonrpc":`), io.ErrUnexpectedEOF, "incomplete frame"},
		{iotest.ErrReader(net.ErrClosed), net.ErrClosed, "transport error"},
		{strings.NewReader(" "), io.EOF, "EOF"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer

			rp := NewStreamServer(serverTestStream{tt.input, &output}, nil)
			assert.ErrorIs(t, rp.Run(t.Context()), tt.want)
			assert.Zero(t, output.Len())
		})
	}
}

func TestRPCServer_StreamReadTimeout(t *testing.T) {
	for _, deadlines := range []bool{true, false} {
		client, conn := net.Pipe()

		t.Cleanup(func() { _ = client.Close() })

		var stream io.ReadWriter = conn
		if !deadlines {
			stream = struct{ io.ReadWriteCloser }{conn}
		}

		rp := NewStreamServer(stream, nil)
		rp.IdleTimeout = 10 * time.Millisecond

		ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
		err := rp.Run(ctx)

		cancel()
		assert.ErrorIs(t, err, os.ErrDeadlineExceeded, "supports deadlines=%t", deadlines)
	}
}

func TestRPCServer_StreamReadTimeoutBoundsWholeMessage(t *testing.T) {
	const (
		idleTimeout = 200 * time.Millisecond
		byteSpacing = 10 * time.Millisecond
	)

	for _, mode := range []string{"deadline", "close-only"} {
		t.Run(mode, func(t *testing.T) {
			client, conn := net.Pipe()

			defer client.Close()

			observed := &observedStreamRead{Conn: conn}

			var stream io.ReadWriter = observed
			if mode == "close-only" {
				stream = struct{ io.ReadWriteCloser }{observed}
			}

			server := NewStreamServer(stream, NewFuncHandler(testHandler))
			server.IdleTimeout = idleTimeout
			server.NoRoutines = true

			var decodeCallbacks int

			server.Callbacks.OnDecodingError = func(context.Context, json.RawMessage, error) { decodeCallbacks++ }

			ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
			defer cancel()

			fed := make(chan struct{})

			go func() {
				defer close(fed)

				ticker := time.NewTicker(byteSpacing)
				defer ticker.Stop()

				for i := range len(reqPingBody) {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
					}

					if _, err := io.WriteString(client, reqPingBody[i:i+1]); err != nil {
						return
					}
				}
			}()

			err := server.Run(ctx)
			assert.NoError(t, ctx.Err(), "the message timeout should fire before the test context")
			assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
			assert.Zero(t, observed.written.Len(), "the trickled request must not complete")
			assert.Zero(t, decodeCallbacks)
			cancel()
			<-fed
		})
	}
}

func TestRPCServer_DispatchesBufferedNotificationsAfterPeerClose(t *testing.T) {
	const notifications = `{"jsonrpc":"2.0","method":"a"}{"jsonrpc":"2.0","method":"b"}`

	for _, tt := range []struct {
		name       string
		noRoutines bool
	}{
		{"synchronous", true},
		{"concurrent", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			peer, conn := net.Pipe()
			defer peer.Close()
			defer conn.Close()

			ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
			defer cancel()

			require.NoError(t, peer.SetWriteDeadline(time.Now().Add(serverTestTimeout)))

			firstStarted := make(chan struct{})
			peerClosed := make(chan struct{})
			written := make(chan error, 1)
			methods := make(chan string, 2)

			go func() {
				defer close(peerClosed)
				defer peer.Close()

				_, err := io.WriteString(peer, notifications)

				written <- err

				if err != nil {
					return
				}

				select {
				case <-firstStarted:
				case <-ctx.Done():
				}
			}()

			stream := &deadlineAfterPeerClose{Conn: conn, peerClosed: peerClosed}
			server := NewStreamServer(stream, NewFuncHandler(func(_ context.Context, req *Request) (any, error) {
				if req.Method == "a" {
					close(firstStarted)
					<-peerClosed
				}

				methods <- req.Method

				return "ok", nil
			}))
			server.IdleTimeout = serverTestTimeout
			server.NoRoutines = tt.noRoutines

			_ = server.Run(ctx)

			require.NoError(t, <-written)
			assert.NoError(t, ctx.Err())
			close(methods)

			var got []string

			for method := range methods {
				got = append(got, method)
			}

			assert.ElementsMatch(t, []string{"a", "b"}, got)
		})
	}
}

type deadlineAfterPeerClose struct {
	net.Conn
	peerClosed <-chan struct{}
	firstSet   atomic.Bool
}

func (c *deadlineAfterPeerClose) SetReadDeadline(deadline time.Time) error {
	// Make a second deadline update observe the peer close even if the handler runs asynchronously.
	if c.firstSet.Swap(true) {
		<-c.peerClosed
	}

	return c.Conn.SetReadDeadline(deadline)
}

func TestRPCServer_StreamWriteInterruption(t *testing.T) {
	for _, mode := range []string{"idle", "idle close-only", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			client, conn := net.Pipe()

			t.Cleanup(func() { _ = client.Close() })

			ctx, stop := context.WithTimeout(t.Context(), serverTestTimeout)
			defer stop()

			writeStarted := make(chan struct{})
			observed := &observedStreamWrite{Conn: conn, started: writeStarted}

			var stream io.ReadWriter = observed
			if mode == "idle close-only" {
				stream = struct{ io.ReadWriteCloser }{observed}
			}

			rp := NewStreamServer(stream, NewFuncHandler(testHandler))
			rp.NoRoutines = true

			want := context.Canceled

			if mode != "cancel" {
				rp.IdleTimeout = 100 * time.Millisecond
				want = os.ErrDeadlineExceeded
			}

			var writeErr error

			rp.Callbacks.OnEncodingError = func(_ context.Context, value any, err error) {
				assert.IsType(t, &Response{}, value)

				writeErr = err

				stop()
			}

			done := make(chan error, 1)
			go func() { done <- rp.Run(ctx) }()

			require.NoError(t, client.SetWriteDeadline(time.Now().Add(serverTestTimeout)))
			_, err := io.WriteString(client, reqPingBody)
			require.NoError(t, err)

			if mode == "cancel" {
				select {
				case <-writeStarted:
					stop()
				case <-ctx.Done():
					t.Fatal("response write did not start")
				}
			}

			select {
			case err := <-done:
				assert.ErrorIs(t, err, context.Canceled)
				assert.ErrorIs(t, writeErr, want)

				if mode == "idle close-only" {
					// net.Pipe returns ErrClosedPipe when the blocked writer's endpoint closes.
					assert.ErrorIs(t, writeErr, io.ErrClosedPipe)
				}
			case <-time.After(serverTestTimeout):
				t.Fatal("Run did not return")
			}
		})
	}
}

type observedStreamWrite struct {
	net.Conn
	started chan struct{}
}

func (c *observedStreamWrite) Write(p []byte) (int, error) {
	close(c.started)
	return c.Conn.Write(p)
}

func TestScannedRequestOwnership(t *testing.T) {
	const second = `{"jsonrpc":"2.0","method":"other","params":[2],"id":"second"}`

	for _, transport := range []string{"stream", "packet", "batch"} {
		t.Run(transport, func(t *testing.T) {
			firstHandled := make(chan *Request, 1)
			handler := NewFuncHandler(func(_ context.Context, r *Request) (any, error) {
				raw := r.Params.RawMessage()
				assert.Equal(t, len(raw), cap(raw))

				if r.Method == "echo" {
					firstHandled <- r
				} else {
					first := <-firstHandled
					raw[1] = '3'

					assert.Equal(t, "echo", first.Method)
					assert.Equal(t, "first", first.ID.Value())
					assert.Equal(t, "[1]", string(first.Params.RawMessage()))
					assert.Equal(t, "second", r.ID.Value())
					assert.Equal(t, "[3]", string(raw))
				}

				return true, nil
			})

			var server *RPCServer

			switch transport {
			case "packet":
				conn := &finitePacketConn{mockPacketConn: newMockPacketConn()}
				conn.SendData([]byte(scanTestRequest))
				conn.SendData([]byte(second))
				server = NewPacketServer(conn, handler)
			case "stream":
				server = NewStreamServer(serverTestStream{strings.NewReader(scanTestRequest + second), io.Discard}, handler)
			case "batch":
				server = NewStreamServer(serverTestStream{strings.NewReader("[" + scanTestRequest + "," + second + "]"), io.Discard}, handler)
			}

			server.NoRoutines = true
			assert.ErrorIs(t, server.Run(t.Context()), io.EOF)
			assert.Empty(t, firstHandled, "the later request should have checked the first request")
		})
	}
}

func TestRPCServer_StreamParseErrorCancelsPendingHandler(t *testing.T) {
	var output bytes.Buffer

	server := NewStreamServer(serverTestStream{strings.NewReader(reqPingBody + "xyz"), &output},
		NewFuncHandler(func(ctx context.Context, _ *Request) (any, error) {
			<-ctx.Done()
			return "pong", nil
		}))

	ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
	defer cancel()

	err := server.Run(ctx)
	require.ErrorAs(t, err, new(*jsontext.SyntacticError))
	require.NoError(t, ctx.Err(), "the malformed frame should cancel the handler promptly")

	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	require.Len(t, lines, 2)
	assert.JSONEq(t, pingReply, lines[0])

	var tail Response

	require.NoError(t, json.Unmarshal([]byte(lines[1]), &tail))
	assert.ErrorIs(t, tail.Error, ErrParseError)
	assert.True(t, tail.ID.IsNull())
}

func TestRPCServer_StreamMarshalErrorDoesNotWrite(t *testing.T) {
	var output bytes.Buffer

	rp := NewStreamServer(serverTestStream{strings.NewReader(reqPingBody), &output},
		NewFuncHandler(func(context.Context, *Request) (any, error) { return "\xff", nil }))
	rp.NoRoutines = true

	var writeErr error

	rp.Callbacks.OnEncodingError = func(_ context.Context, value any, err error) {
		response, ok := value.(*Response)
		if assert.True(t, ok) {
			assert.Equal(t, "\xff", response.Result.Value())
		}

		writeErr = err
	}

	assert.ErrorIs(t, rp.Run(t.Context()), io.EOF)
	assert.Error(t, writeErr)
	assert.Zero(t, output.Len())
}

func TestRPCServer_StreamPeekPreservesTransportError(t *testing.T) {
	for _, tc := range []struct {
		prefix   string
		maxBatch int
	}{
		{prefix: ""},
		{prefix: "["},
		{prefix: "[{"},
		{prefix: `[{"method":`},
		{prefix: `{"params":{"x":[1,`},
		{prefix: `[{"params":{"x":["half`},
		{prefix: "[0,", maxBatch: 1},
		{prefix: `[{"a":1},`, maxBatch: 1},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			var (
				reads           int
				output          bytes.Buffer
				decodeCallbacks int
			)

			failed := errors.New("transient read failure")
			input := streamReadFunc(func(p []byte) (int, error) {
				reads++
				switch reads {
				case 1:
					return copy(p, tc.prefix), nil
				case 2:
					return 0, failed
				default:
					return 0, io.EOF
				}
			})
			rp := NewStreamServer(serverTestStream{input, &output}, nil)
			rp.MaxBatch = tc.maxBatch
			rp.Callbacks.OnDecodingError = func(context.Context, json.RawMessage, error) { decodeCallbacks++ }
			assert.ErrorIs(t, rp.Run(t.Context()), failed)
			assert.Equal(t, 2, reads)
			assert.Zero(t, output.Len())
			assert.Zero(t, decodeCallbacks)
		})
	}
}

func TestRPCServer_NestedStreamReadInterruption(t *testing.T) {
	const prefix = `{"jsonrpc":"2.0","method":"ab","params":{"x":[1,`

	for _, mode := range []string{"idle", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			client, conn := net.Pipe()

			t.Cleanup(func() { _ = client.Close() })

			stream := &observedStreamRead{Conn: conn, reads: make(chan struct{}, 2)}
			server := NewStreamServer(stream, nil)

			if mode == "idle" {
				server.IdleTimeout = 50 * time.Millisecond
			}

			var decodeCallbacks int

			server.Callbacks.OnDecodingError = func(context.Context, json.RawMessage, error) { decodeCallbacks++ }

			ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
			defer cancel()

			done := make(chan error, 1)
			go func() { done <- server.Run(ctx) }()

			require.NoError(t, client.SetWriteDeadline(time.Now().Add(serverTestTimeout)))
			_, err := io.WriteString(client, prefix)
			require.NoError(t, err)

			if mode == "cancel" {
				// The first read takes the prefix. The next waits for its missing tail.
				for range 2 {
					select {
					case <-stream.reads:
					case <-ctx.Done():
						t.Fatal("server did not read the partial request")
					}
				}

				cancel()
			}

			select {
			case err := <-done:
				if mode == "cancel" {
					assert.ErrorIs(t, err, context.Canceled)
				} else {
					assert.NoError(t, ctx.Err(), "the idle timeout should fire before the test context")
					assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
				}

				assert.Zero(t, stream.written.Len())
				assert.Zero(t, decodeCallbacks)
			case <-time.After(serverTestTimeout):
				t.Fatal("Run did not return")
			}
		})
	}
}

type observedStreamRead struct {
	net.Conn
	reads   chan struct{}
	written bytes.Buffer
}

func (c *observedStreamRead) Read(p []byte) (int, error) {
	select {
	case c.reads <- struct{}{}:
	default:
	}

	return c.Conn.Read(p)
}

func (c *observedStreamRead) Write(p []byte) (int, error) {
	return c.written.Write(p)
}

func TestRPCServer_BatchParamsDoNotAliasMessage(t *testing.T) {
	msg, err := scan([]byte("["+scanTestRequest+","+scanTestRequest+"]"), nil, 0)
	require.NoError(t, err)
	require.Len(t, msg.spans, 2)

	calls := 0
	server := NewStreamServer(nil, NewFuncHandler(func(_ context.Context, req *Request) (any, error) {
		calls++

		params := req.Params.RawMessage()
		require.Equal(t, "[1]", string(params))

		for i := range msg.raw {
			require.NotSame(t, &msg.raw[i], &params[0], "retained params must not pin the full batch")
		}

		return true, nil
	}))

	for i := range msg.spans {
		server.handleSpan(t.Context(), msg.raw, &msg.spans[i], true)
	}

	assert.Equal(t, len(msg.spans), calls)
}

func TestStreamScannerLimitCountsReadAhead(t *testing.T) {
	const limit = 64

	body := strings.NewReader(reqPingBody + `{"params":["` + strings.Repeat("x", 2*limit) + `"]}`)
	read := 0
	scanner := newStreamScanner(streamReadFunc(func(p []byte) (int, error) {
		n, err := body.Read(p)
		read += n

		return n, err
	}), limit, 0)

	_, err := scanner.next()
	require.NoError(t, err)
	require.Greater(t, read, len(reqPingBody), "first read must read ahead into the second frame")

	_, err = scanner.next()
	require.ErrorIs(t, err, ErrJSONTooLarge)
	assert.LessOrEqual(t, read-len(reqPingBody), limit+1, "total bytes fetched for the second frame")
}

func TestRPCServer_StreamDispatchesFrameDeliveredWithReadError(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
		want  string
	}{
		{"single request", reqPingBody, pingReply},
		{"one-element batch", "[" + reqPingBody + "]", "[" + pingReply + "]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer

			readErr := errors.New("reset")
			input := tt.input
			reader := streamReadFunc(func(p []byte) (int, error) {
				if input == "" {
					return 0, io.EOF
				}

				n := copy(p, input)
				require.Equal(t, len(input), n, "the fixture must fit in one read")

				input = ""

				return n, readErr
			})
			server := NewStreamServer(serverTestStream{reader, &output}, NewFuncHandler(testHandler))
			server.NoRoutines = true

			assert.ErrorIs(t, server.Run(t.Context()), readErr)
			assert.JSONEq(t, tt.want, output.String())
		})
	}
}
