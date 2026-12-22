package jsonrpc2

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// inFlightConn counts the reads a server starts. Each datagram is also one Read
// of an inFlightStream.
type inFlightConn struct {
	*mockPacketConn
	reads atomic.Int32
}

func (c *inFlightConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.reads.Add(1)
	return c.mockPacketConn.ReadFrom(p)
}

type inFlightStream struct {
	*inFlightConn
	unread []byte
}

func (s *inFlightStream) Read(p []byte) (int, error) {
	if len(s.unread) == 0 {
		buf := make([]byte, DefaultPacketBufferSize)

		n, _, err := s.ReadFrom(buf)
		if err != nil {
			return 0, err
		}

		s.unread = buf[:n]
	}

	n := copy(p, s.unread)
	s.unread = s.unread[n:]

	return n, nil
}

func (s *inFlightStream) Write(p []byte) (int, error) {
	return s.WriteTo(p, nil)
}

// inFlightTest runs one server, in the test's synctest bubble, whose handlers
// block until released or canceled.
type inFlightTest struct {
	conn     *inFlightConn
	server   *RPCServer
	release  chan struct{}
	done     chan error
	cancel   context.CancelFunc
	calls    atomic.Int32
	canceled atomic.Int32
}

var inFlightTransports = []string{"stream", "packet"}

func newInFlightTest(transport string) *inFlightTest {
	ft := &inFlightTest{
		conn:    &inFlightConn{mockPacketConn: newMockPacketConn()},
		release: make(chan struct{}),
		done:    make(chan error, 1),
	}

	handler := NewFuncHandler(func(ctx context.Context, _ *Request) (any, error) {
		ft.calls.Add(1)

		select {
		case <-ft.release:
			return "pong", nil
		case <-ctx.Done():
			ft.canceled.Add(1)
			return nil, ctx.Err()
		}
	})

	if transport == "packet" {
		ft.server = NewPacketServer(ft.conn, handler)
	} else {
		ft.server = NewStreamServer(&inFlightStream{inFlightConn: ft.conn}, handler)
	}

	return ft
}

func (ft *inFlightTest) run(t *testing.T) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	ft.cancel = cancel

	go func() { ft.done <- ft.server.Run(ctx) }()
}

func inFlightPing(id int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","method":"ping","id":%d}`, id)
}

// send queues pings with IDs from first to last.
func (ft *inFlightTest) send(first, last int) {
	for id := first; id <= last; id++ {
		ft.conn.SendData([]byte(inFlightPing(id)))
	}
}

// assertSettled waits until the server is blocked, then checks how many handlers
// and reads it has started.
func (ft *inFlightTest) assertSettled(t *testing.T, calls, reads int32, when string) {
	t.Helper()
	synctest.Wait()
	assert.Equal(t, calls, ft.calls.Load(), "handlers started %s", when)
	assert.Equal(t, reads, ft.conn.reads.Load(), "reads started %s", when)
	assert.Zero(t, ft.canceled.Load(), "handlers canceled %s", when)
	assert.Empty(t, ft.done, "Run returned %s", when)
}

// assertReplies takes the queued replies and checks that IDs 1 to last each got one result.
func (ft *inFlightTest) assertReplies(t *testing.T, last int) {
	t.Helper()

	want := make([]string, 0, last)
	for id := range last {
		want = append(want, fmt.Sprint(id+1))
	}

	got := make([]string, 0, last)

	for len(ft.conn.writeChan) > 0 {
		var response Response

		require.NoError(t, json.Unmarshal(<-ft.conn.writeChan, &response))
		assert.False(t, response.IsError(), "reply %v", response)

		id, ok := response.ID.Number()
		require.True(t, ok, "reply ID in %v", response)

		got = append(got, id.String())
	}

	assert.ElementsMatch(t, want, got, "reply IDs")
}

func TestRPCServer_SetMaxInFlight_BoundsHandlers(t *testing.T) {
	for _, transport := range inFlightTransports {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ft := newInFlightTest(transport)
				ft.server.SetMaxInFlight(2)
				ft.send(1, 5)
				ft.run(t)
				ft.assertSettled(t, 2, 2, "at the limit")

				for calls := int32(3); calls <= 5; calls++ {
					ft.release <- struct{}{}

					ft.assertSettled(t, calls, calls, "after one more handler finished")
				}

				ft.release <- struct{}{}

				ft.assertSettled(t, 5, 6, "below the limit")

				ft.release <- struct{}{}

				ft.assertSettled(t, 5, 6, "with nothing in flight")
				ft.assertReplies(t, 5)
			})
		})
	}
}

func TestRPCServer_SetMaxInFlight_CountsUntilReplied(t *testing.T) {
	for _, name := range []string{"blocked write", "blocked OnEncodingError"} {
		t.Run(name, func(t *testing.T) {
			for _, transport := range inFlightTransports {
				t.Run(transport, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						ft := newInFlightTest(transport)
						close(ft.release)
						ft.server.SetMaxInFlight(1)

						var finishReply func()

						if name == "blocked write" {
							ft.conn.writeChan = make(chan []byte) // The peer reads only when finishReply does.
							finishReply = func() { <-ft.conn.writeChan }
						} else {
							callback := make(chan struct{})
							ft.conn.writeErr = io.ErrClosedPipe
							ft.server.Callbacks.OnEncodingError = func(context.Context, any, error) { <-callback }
							finishReply = func() { callback <- struct{}{} }
						}

						ft.send(1, 3)
						ft.run(t)

						for calls := int32(1); calls <= 3; calls++ {
							ft.assertSettled(t, calls, calls, "with a returned handler's reply unfinished")
							finishReply()
						}

						ft.assertSettled(t, 3, 4, "after the last reply")
					})
				})
			}
		})
	}
}

// synctest cannot settle while goroutines wait for writeMu, so this checks the
// bound for several blocked replies against the number the peer has read.
func TestRPCServer_SetMaxInFlight_PeerNotReading(t *testing.T) {
	const (
		limit    = 3
		messages = 200
	)

	var input strings.Builder
	for id := range messages {
		input.WriteString(inFlightPing(id))
	}

	replies, output := io.Pipe()
	defer replies.Close()

	entered := make(chan struct{}, messages)
	server := NewStreamServer(serverTestStream{strings.NewReader(input.String()), output},
		NewFuncHandler(func(context.Context, *Request) (any, error) {
			entered <- struct{}{}
			return "pong", nil
		}))
	server.SetMaxInFlight(limit)

	server.WaitOnClose = true

	ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
	defer cancel()

	context.AfterFunc(ctx, func() { _ = replies.Close() })

	done := make(chan error, 1)
	go func() { done <- server.Run(ctx) }()

	for range limit {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("the server did not reach the limit")
		}
	}

	decoder := json.NewDecoder(replies)

	for read := range messages {
		assert.LessOrEqual(t, len(entered), read, "handlers started beyond the limit after %d replies", read)

		var response Response

		require.NoError(t, decoder.Decode(&response), "reply %d", read)
	}

	assert.ErrorIs(t, <-done, io.EOF)
	assert.Len(t, entered, messages-limit)
}

func TestRPCServer_SetMaxInFlight_CancelWhileWaiting(t *testing.T) {
	for _, transport := range inFlightTransports {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ft := newInFlightTest(transport)
				ft.server.SetMaxInFlight(2)
				ft.send(1, 3)
				ft.run(t)
				ft.assertSettled(t, 2, 2, "at the limit")

				start := time.Now()

				ft.cancel()
				assert.ErrorIs(t, <-ft.done, context.Canceled)
				assert.Zero(t, time.Since(start), "time for Run to return")
				assert.EqualValues(t, 2, ft.canceled.Load(), "canceled handlers")
				assert.EqualValues(t, 2, ft.calls.Load(), "handlers started after cancellation")
				assert.EqualValues(t, 2, ft.conn.reads.Load(), "reads started after cancellation")
			})
		})
	}
}

func TestRPCServer_SetMaxInFlight_RaiseWhileWaiting(t *testing.T) {
	for _, tt := range []struct {
		name  string
		limit int
		calls int32
		reads int32
	}{
		{name: "raise", limit: 3, calls: 3, reads: 3},
		{name: "zero", limit: 0, calls: 5, reads: 6},
		{name: "negative", limit: -1, calls: 5, reads: 6},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, transport := range inFlightTransports {
				t.Run(transport, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						ft := newInFlightTest(transport)
						ft.server.SetMaxInFlight(1)
						ft.send(1, 5)
						ft.run(t)
						ft.assertSettled(t, 1, 1, "at the limit")

						ft.server.SetMaxInFlight(tt.limit)
						ft.assertSettled(t, tt.calls, tt.reads, "after the change")

						close(ft.release)
						ft.assertSettled(t, 5, 6, "after releasing the handlers")
						ft.assertReplies(t, 5)
					})
				})
			}
		})
	}
}

func TestRPCServer_SetMaxInFlight_LowerBelowCount(t *testing.T) {
	for _, transport := range inFlightTransports {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ft := newInFlightTest(transport)
				ft.server.SetMaxInFlight(3)
				ft.send(1, 5)
				ft.run(t)
				ft.assertSettled(t, 3, 3, "at the first limit")

				ft.server.SetMaxInFlight(1)
				ft.assertSettled(t, 3, 3, "after lowering the limit")

				for range 2 {
					ft.release <- struct{}{}

					ft.assertSettled(t, 3, 3, "while still at or above the lower limit")
				}

				ft.release <- struct{}{}

				ft.assertSettled(t, 4, 4, "once below the lower limit")

				close(ft.release)
				ft.assertSettled(t, 5, 6, "after releasing the handlers")
				ft.assertReplies(t, 5)
			})
		})
	}
}

func TestRPCServer_SetMaxInFlight_SetAfterDispatch(t *testing.T) {
	for _, transport := range inFlightTransports {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ft := newInFlightTest(transport)
				ft.send(1, 3)
				ft.run(t)
				ft.assertSettled(t, 3, 4, "without a limit")

				// The fourth read has already started, so it still delivers a message.
				ft.server.SetMaxInFlight(2)
				ft.send(4, 5)
				ft.assertSettled(t, 4, 4, "after setting the limit")

				for range 2 {
					ft.release <- struct{}{}

					ft.assertSettled(t, 4, 4, "while messages from before the limit hold it")
				}

				ft.release <- struct{}{}

				ft.assertSettled(t, 5, 5, "once below the limit")

				close(ft.release)
				ft.assertSettled(t, 5, 6, "after releasing the handlers")
				ft.assertReplies(t, 5)
			})
		})
	}
}

func TestRPCServer_SetMaxInFlight_WaitOutlastsIdleTimeout(t *testing.T) {
	for _, transport := range inFlightTransports {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ft := newInFlightTest(transport)
				ft.server.IdleTimeout = time.Second
				ft.server.SetMaxInFlight(1)
				ft.send(1, 2)
				ft.run(t)

				time.Sleep(10 * ft.server.IdleTimeout)
				ft.assertSettled(t, 1, 1, "after waiting past IdleTimeout")

				start := time.Now()

				close(ft.release)
				ft.assertSettled(t, 2, 3, "after releasing the handlers")
				ft.assertReplies(t, 2)

				assert.ErrorIs(t, <-ft.done, os.ErrDeadlineExceeded, "Run with an idle peer")
				assert.Equal(t, ft.server.IdleTimeout, time.Since(start), "idle time before Run returned")
			})
		})
	}
}

func TestRPCServer_SetMaxInFlight_BatchCountsOnce(t *testing.T) {
	for _, transport := range inFlightTransports {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ft := newInFlightTest(transport)
				ft.server.SetMaxInFlight(2)
				ft.conn.SendData([]byte(twoPingRequests))
				ft.conn.SendData([]byte(twoPingRequests))
				ft.send(3, 3)
				ft.run(t)
				ft.assertSettled(t, 4, 2, "with two batches in flight")

				close(ft.release)
				ft.assertSettled(t, 5, 4, "after releasing the handlers")
				assert.Len(t, ft.conn.writeChan, 3, "replies")
			})
		})
	}
}

func TestRPCServer_SetMaxInFlight_BadDatagrams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ft := newInFlightTest("packet")
		ft.server.MaxMessageSize = int64(len(reqPingBody))
		ft.server.SetMaxInFlight(2)
		ft.send(1, 1)

		for range 3 {
			ft.conn.SendData([]byte(reqPingBody + " ")) // Oversized.
			ft.conn.SendData([]byte("]"))               // Malformed.
		}

		ft.conn.SendData([]byte("12")) // Valid JSON, but not a message.
		ft.run(t)
		ft.assertSettled(t, 1, 9, "after the bad datagrams")
		assert.Len(t, ft.conn.writeChan, 7, "error replies")

		ft.send(2, 3)
		ft.assertSettled(t, 2, 9, "with one more good datagram handled")
	})
}

func TestRPCServer_SetMaxInFlight_HandlerGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ft := newInFlightTest("stream")
		ft.server.Handler = NewFuncHandler(func(context.Context, *Request) (any, error) {
			ft.calls.Add(1)
			runtime.Goexit()

			return "unreachable", nil
		})
		ft.server.SetMaxInFlight(1)
		ft.send(1, 2)
		ft.run(t)
		ft.assertSettled(t, 2, 3, "after each handler exited its goroutine")
	})
}

func TestRPCServer_SetMaxInFlight_DisconnectCancelsHandlers(t *testing.T) {
	for _, transport := range inFlightTransports {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ft := newInFlightTest(transport)
				ft.server.SetMaxInFlight(2)
				ft.send(1, 1)
				ft.run(t)
				ft.assertSettled(t, 1, 2, "below the limit")

				require.NoError(t, ft.conn.Close())
				assert.ErrorIs(t, <-ft.done, net.ErrClosed)
				assert.EqualValues(t, 1, ft.canceled.Load(), "canceled handlers")
			})
		})
	}
}

func TestRPCServer_SetMaxInFlight_NoRoutines(t *testing.T) {
	for _, transport := range inFlightTransports {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ft := newInFlightTest(transport)
				close(ft.release)

				ft.server.NoRoutines = true
				ft.server.SetMaxInFlight(1)
				ft.send(1, 3)
				ft.run(t)
				ft.assertSettled(t, 3, 4, "with every message sent")
				ft.assertReplies(t, 3)
			})
		})
	}
}

func TestRPCServer_SetMaxInFlight_Notifications(t *testing.T) {
	for _, transport := range inFlightTransports {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ft := newInFlightTest(transport)
				close(ft.release)
				ft.server.SetMaxInFlight(1)

				for range 3 {
					ft.conn.SendData([]byte(pingNotification))
				}

				ft.run(t)
				ft.assertSettled(t, 3, 4, "with every notification sent")
				assert.Empty(t, ft.conn.writeChan, "replies to notifications")
			})
		})
	}
}

// Under -race this checks that the limit can change while Run reads it.
func TestRPCServer_SetMaxInFlight_ChangeDuringTraffic(t *testing.T) {
	const messages = 1000

	var calls atomic.Int32

	input := strings.NewReader(strings.Repeat(reqPingBody, messages))
	server := NewStreamServer(serverTestStream{input, io.Discard}, countingPingHandler(&calls))

	ctx, cancel := context.WithTimeout(t.Context(), serverTestTimeout)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- server.Run(ctx) }()

	for limit := 0; len(done) == 0; limit = (limit + 1) % 4 {
		server.SetMaxInFlight(limit)
	}

	assert.ErrorIs(t, <-done, io.EOF)
	assert.EqualValues(t, messages, calls.Load(), "handler calls")
}

// Handlers here finish while Run is deciding whether to wait. A lost wake-up
// leaves the bubble deadlocked, which synctest reports. This is best effort: the
// window is so small that a wrong order in the release can pass a run, even with
// this many messages under -race, and usually passes without it.
func TestRPCServer_SetMaxInFlight_NoLostWake(t *testing.T) {
	const messages = 20_000

	synctest.Test(t, func(t *testing.T) {
		var (
			calls, running atomic.Int32
			overlapped     atomic.Bool
		)

		input := strings.NewReader(strings.Repeat(reqPingBody, messages))
		server := NewStreamServer(serverTestStream{input, io.Discard},
			NewFuncHandler(func(context.Context, *Request) (any, error) {
				calls.Add(1)

				if running.Add(1) > 1 {
					overlapped.Store(true)
				}

				running.Add(-1)

				return "pong", nil
			}))
		server.SetMaxInFlight(1)

		assert.ErrorIs(t, server.Run(t.Context()), io.EOF)
		assert.EqualValues(t, messages, calls.Load(), "handler calls")
		assert.False(t, overlapped.Load(), "handlers overlapped at a limit of 1")
	})
}
