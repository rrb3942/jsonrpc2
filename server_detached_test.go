package jsonrpc2

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	detachedTestAddr  = "127.0.0.1:0"
	detachedTestBound = 5 * time.Second
)

type closeCountingListener struct {
	net.Listener
	closeGate <-chan struct{}
	closes    atomic.Int32
}

func (ln *closeCountingListener) Close() error {
	ln.closes.Add(1)

	if ln.closeGate != nil {
		<-ln.closeGate
	}

	return ln.Listener.Close()
}

type closeGatedConn struct {
	net.Conn
	closeStarted chan struct{}
	closeGate    <-chan struct{}
}

func (conn *closeGatedConn) Close() error {
	close(conn.closeStarted)
	<-conn.closeGate

	return conn.Conn.Close()
}

func runAsync(fn func() error) <-chan error {
	done := make(chan error, 1)

	go func() { done <- fn() }()

	return done
}

func shutdownDetached(t *testing.T, server *Server) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), detachedTestBound)
	defer cancel()

	return server.ShutdownDetached(ctx)
}

func canceledDetachedContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	return ctx
}

func injectPipe(t *testing.T, ln *mockListener) net.Conn {
	t.Helper()

	client, conn := net.Pipe()

	t.Cleanup(func() { _ = client.Close() })
	ln.InjectConn(conn)

	return client
}

func writePing(t *testing.T, client net.Conn) {
	t.Helper()

	require.NoError(t, client.SetWriteDeadline(time.Now().Add(detachedTestBound)))

	_, err := io.WriteString(client, reqPingBody+"\n")
	require.NoError(t, err, "write ping")
}

func pingConn(t *testing.T, client net.Conn) {
	t.Helper()

	writePing(t, client)
	require.NoError(t, client.SetReadDeadline(time.Now().Add(detachedTestBound)))

	reply, err := bufio.NewReader(client).ReadString('\n')
	require.NoError(t, err, "read ping reply")
	assert.JSONEq(t, pingReply, reply)
}

func assertDetachedEOF(t *testing.T, client net.Conn) {
	t.Helper()

	// net.Pipe can already be closed by the server when setting the deadline.
	_ = client.SetReadDeadline(time.Now().Add(detachedTestBound))

	var buf [1]byte

	_, err := client.Read(buf[:])
	assert.ErrorIs(t, err, io.EOF, "read after detached connection stopped")
}

func TestServerDetachedConnOutlivesLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type key struct{}

		ctx := context.WithValue(t.Context(), key{}, "listener value")

		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()

		server := NewServer(NewFuncHandler(testHandler))
		server.MaxMessageSize = 1024
		server.IdleTimeout = 2 * time.Second

		boundCtx := make(chan context.Context, 1)
		boundRPC := make(chan *RPCServer, 1)
		server.Binder = NewFuncBinder(func(ctx context.Context, rpc *RPCServer, _ context.CancelCauseFunc) {
			boundCtx <- ctx

			boundRPC <- rpc
		})

		listener := newMockListener(detachedTestAddr)
		ln := &closeCountingListener{Listener: listener}
		done := runAsync(func() error { return server.ServeDetached(ctx, ln) })

		client, conn := net.Pipe()
		defer client.Close()

		listener.InjectConn(conn)
		pingConn(t, client)
		cancel()
		assert.NoError(t, <-done, "ServeDetached after listener cancellation")
		assert.EqualValues(t, 1, ln.closes.Load(), "Close calls at ServeDetached return")
		pingConn(t, client)

		connCtx, rpc := <-boundCtx, <-boundRPC
		assert.NoError(t, connCtx.Err(), "detached connection context")
		assert.Equal(t, "listener value", connCtx.Value(key{}))
		assert.Same(t, conn, connCtx.Value(CtxNetConn))

		_, hasDeadline := connCtx.Deadline()
		assert.False(t, hasDeadline, "detached connection deadline")
		assert.Equal(t, server.MaxMessageSize, rpc.MaxMessageSize)
		assert.Equal(t, server.IdleTimeout, rpc.IdleTimeout)
	})
}

func TestServerDetachedConnEndsOnItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type binding struct {
			stop   context.CancelCauseFunc
			exited chan struct{}
			done   <-chan struct{}
		}

		bound := make(chan binding, 1)
		server := NewServer(NewFuncHandler(testHandler))
		server.Binder = NewFuncBinder(func(ctx context.Context, rpc *RPCServer, stop context.CancelCauseFunc) {
			exited := make(chan struct{})
			rpc.Callbacks.OnExit = func(context.Context, error) { close(exited) }

			bound <- binding{stop: stop, exited: exited, done: ctx.Done()}
		})

		ln := newMockListener(detachedTestAddr)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		done := runAsync(func() error { return server.ServeDetached(ctx, ln) })
		first := injectPipe(t, ln)
		firstBinding := <-bound
		second := injectPipe(t, ln)
		secondBinding := <-bound
		third := injectPipe(t, ln)
		thirdBinding := <-bound

		cancel()
		assert.NoError(t, <-done, "ServeDetached after listener cancellation")

		firstBinding.stop(context.Canceled)
		assertDetachedEOF(t, first)
		<-firstBinding.exited

		pingConn(t, second)
		require.NoError(t, third.Close())
		<-thirdBinding.exited

		require.NoError(t, second.Close())
		<-secondBinding.exited
		synctest.Wait()

		select {
		case <-thirdBinding.done:
		default:
			t.Error("connection context is still live after peer close and OnExit")
		}

		assert.NoError(t, server.ShutdownDetached(canceledDetachedContext(t)), "shutdown after all detached connections exited")
	})
}

func TestServerDetachedAddRemoveLoops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const clientsTotal = 6

		exited := make(chan struct{}, clientsTotal)
		server := NewServer(NewFuncHandler(testHandler))
		server.Binder = NewFuncBinder(func(_ context.Context, rpc *RPCServer, _ context.CancelCauseFunc) {
			rpc.Callbacks.OnExit = func(context.Context, error) { exited <- struct{}{} }
		})

		lnA, lnB, lnC := newMockListener(detachedTestAddr), newMockListener(detachedTestAddr), newMockListener(detachedTestAddr)

		ctxB, cancelB := context.WithCancel(t.Context())
		defer cancelB()

		doneA := runAsync(func() error { return server.ServeDetached(t.Context(), lnA) })
		doneB := runAsync(func() error { return server.ServeDetached(ctxB, lnB) })
		doneC := runAsync(func() error { return server.ServeDetached(t.Context(), lnC) })
		clientA := injectPipe(t, lnA)
		clientB := injectPipe(t, lnB)
		clientC := injectPipe(t, lnC)

		for _, client := range []net.Conn{clientA, clientB, clientC} {
			pingConn(t, client)
		}

		cancelB()
		assert.NoError(t, <-doneB, "ServeDetached B after listener cancellation")
		pingConn(t, clientB)

		extraA := injectPipe(t, lnA)
		extraC := injectPipe(t, lnC)
		lnD := newMockListener(detachedTestAddr)
		doneD := runAsync(func() error { return server.ServeDetached(t.Context(), lnD) })
		clientD := injectPipe(t, lnD)

		for _, client := range []net.Conn{extraA, extraC, clientD} {
			pingConn(t, client)
		}

		synctest.Wait()
		require.NoError(t, shutdownDetached(t, server))
		assert.Len(t, exited, clientsTotal, "OnExit count at ShutdownDetached return")

		for _, done := range []<-chan error{doneA, doneC, doneD} {
			assert.ErrorIs(t, <-done, ErrServerClosed, "ServeDetached after shutdown")
		}

		for _, client := range []net.Conn{clientA, clientB, clientC, extraA, extraC, clientD} {
			assertDetachedEOF(t, client)
		}
	})
}

func TestServerDetachedShutdownStopsLoopsAndConns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const loops = 3

		started := make(chan struct{}, loops)
		causes := make(chan error, loops)
		server := NewServer(NewFuncHandler(func(ctx context.Context, _ *Request) (any, error) {
			started <- struct{}{}

			<-ctx.Done()

			causes <- context.Cause(ctx)

			return nil, ctx.Err()
		}))

		exitGate := make(chan struct{})

		var binds, exits atomic.Int32

		server.Binder = NewFuncBinder(func(_ context.Context, rpc *RPCServer, _ context.CancelCauseFunc) {
			first := binds.Add(1) == 1
			rpc.Callbacks.OnExit = func(context.Context, error) {
				if first {
					<-exitGate
				}

				exits.Add(1)
			}
		})

		var (
			listeners [loops]*closeCountingListener
			results   [loops]<-chan error
		)

		for i := range loops {
			ln := newMockListener(detachedTestAddr)
			listeners[i] = &closeCountingListener{Listener: ln}
			results[i] = runAsync(func() error { return server.ServeDetached(t.Context(), listeners[i]) })

			writePing(t, injectPipe(t, ln))
			<-started
		}

		synctest.Wait()

		stopped := runAsync(func() error { return shutdownDetached(t, server) })

		synctest.Wait()
		assert.Empty(t, stopped, "ShutdownDetached while OnExit is blocked")

		close(exitGate)
		require.NoError(t, <-stopped)
		assert.EqualValues(t, loops, exits.Load(), "OnExit count at ShutdownDetached return")
		require.Len(t, causes, loops)

		for i := range loops {
			assert.Equal(t, ErrServerClosed, <-causes, "handler cancellation cause")
			assert.EqualValues(t, 1, listeners[i].closes.Load(), "listener %d Close calls", i)
			assert.ErrorIs(t, <-results[i], ErrServerClosed, "listener %d ServeDetached", i)
		}
	})
}

func TestServerDetachedConnAcceptedDuringShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, conn := net.Pipe()
		defer client.Close()

		acceptGate := make(chan struct{})
		closeGate := make(chan struct{})
		gated := &closeGatedConn{Conn: conn, closeStarted: make(chan struct{}), closeGate: closeGate}
		listener := newMockListener(detachedTestAddr)
		accepted := false
		ln := &closeCountingListener{Listener: &acceptFuncListener{
			mockListener: listener,
			accept: func() (net.Conn, error) {
				if accepted {
					return listener.Accept()
				}

				accepted = true

				<-acceptGate

				return gated, nil
			},
		}}

		var binds atomic.Int32

		server := NewServer(NewFuncHandler(testHandler))
		server.Binder = NewFuncBinder(func(context.Context, *RPCServer, context.CancelCauseFunc) { binds.Add(1) })
		// Bound the loop too, so a missed shutdown cancellation cannot strand Accept.
		loopCtx, cancelLoop := context.WithTimeout(t.Context(), 2*detachedTestBound)
		defer cancelLoop()

		done := runAsync(func() error { return server.ServeDetached(loopCtx, ln) })

		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), detachedTestBound)
		defer cancel()

		stopped := runAsync(func() error { return server.ShutdownDetached(ctx) })

		synctest.Wait()
		assert.Empty(t, stopped, "ShutdownDetached while the first Accept is held")

		close(acceptGate)
		synctest.Wait()
		assert.Zero(t, binds.Load(), "Bind calls for a refused connection")

		select {
		case <-gated.closeStarted:
		default:
			t.Error("refused connection did not start Close")
		}

		assert.Empty(t, stopped, "ShutdownDetached while the refused connection is closing")

		close(closeGate)
		assert.NoError(t, <-stopped, "ShutdownDetached after the refused connection closed")
		assert.ErrorIs(t, <-done, ErrServerClosed, "ServeDetached after shutdown")
		assert.Zero(t, binds.Load(), "final Bind count for a refused connection")
	})
}

func TestServerDetachedRaceStress(t *testing.T) {
	const rounds = 8

	for range rounds {
		runDetachedTCPRound(t)
	}
}

func runDetachedTCPRound(t *testing.T) {
	t.Helper()

	const (
		loops          = 4
		dialersPerLoop = 3
		pingsPerDialer = 3
	)

	var binds, exits atomic.Int32

	server := NewServer(NewFuncHandler(testHandler))
	server.Binder = NewFuncBinder(func(_ context.Context, rpc *RPCServer, _ context.CancelCauseFunc) {
		binds.Add(1)

		rpc.Callbacks.OnExit = func(context.Context, error) { exits.Add(1) }
	})

	ctx, cancel := context.WithTimeout(t.Context(), detachedTestBound)
	defer cancel()

	var results [loops]<-chan error

	start := make(chan struct{})
	pinging := make(chan struct{}, loops*dialersPerLoop)
	releaseDialers := sync.OnceFunc(func() { close(start) })

	var dialers sync.WaitGroup

	defer dialers.Wait()
	defer releaseDialers()

	for i := range loops {
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", detachedTestAddr)
		require.NoError(t, err)

		results[i] = runAsync(func() error { return server.ServeDetached(ctx, ln) })
		addr := ln.Addr().String()
		client, err := (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })

		pingConn(t, client)

		for range dialersPerLoop {
			dialers.Go(func() {
				<-start

				conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
				if err != nil {
					return // Shutdown can close the listener before Dial.
				}

				defer conn.Close()

				if err := conn.SetDeadline(time.Now().Add(detachedTestBound)); err != nil {
					return
				}

				reader := bufio.NewReader(conn)
				for i := range pingsPerDialer {
					if _, err := io.WriteString(conn, reqPingBody+"\n"); err != nil {
						return
					}

					if i == 0 {
						pinging <- struct{}{}
					}

					if _, err := reader.ReadString('\n'); err != nil {
						return // Shutdown can stop an in-flight ping.
					}
				}
			})
		}
	}

	releaseDialers()

	select {
	case <-pinging:
	case <-ctx.Done():
		t.Fatal("no TCP dialer started a ping before the test deadline")
	}

	require.NoError(t, shutdownDetached(t, server))

	bindsAtShutdown := binds.Load()
	assert.Equal(t, bindsAtShutdown, exits.Load(), "Bind and OnExit counts at ShutdownDetached return")

	for _, done := range results {
		assert.ErrorIs(t, <-done, ErrServerClosed, "TCP ServeDetached after shutdown")
	}

	dialers.Wait()
	assert.Equal(t, bindsAtShutdown, binds.Load(), "Bind count after shutdown and dialer completion")
}

func TestServerDetachedAfterShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := NewServer(NewFuncHandler(testHandler))

		var binds atomic.Int32

		server.Binder = NewFuncBinder(func(context.Context, *RPCServer, context.CancelCauseFunc) { binds.Add(1) })

		canceled := canceledDetachedContext(t)
		require.NoError(t, server.ShutdownDetached(canceled), "fresh Server shutdown with canceled context")

		var accepts atomic.Int32

		for _, ctx := range []context.Context{t.Context(), canceled} {
			var want error
			if ctx.Err() == nil {
				want = ErrServerClosed
			}

			ln := &closeCountingListener{Listener: &acceptFuncListener{
				mockListener: newMockListener(detachedTestAddr),
				accept: func() (net.Conn, error) {
					accepts.Add(1)

					return nil, net.ErrClosed
				},
			}}

			assert.ErrorIs(t, server.ServeDetached(ctx, ln), want, "ServeDetached on a closed Server")
			assert.EqualValues(t, 1, ln.closes.Load(), "refused listener Close calls")
		}

		synctest.Wait()
		assert.Zero(t, accepts.Load(), "Accept calls on refused listeners")
		assert.Zero(t, binds.Load(), "Bind calls on refused listeners")

		var zero Server

		assert.NoError(t, shutdownDetached(t, &zero), "zero Server shutdown")
	})
}

func TestServerDetachedBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})

		releaseHandler := sync.OnceFunc(func() { close(release) })
		defer releaseHandler()

		server := NewServer(NewFuncHandler(func(ctx context.Context, _ *Request) (any, error) {
			close(started)
			<-release

			return nil, ctx.Err()
		}))

		ln := newMockListener(detachedTestAddr)
		done := runAsync(func() error { return server.ServeDetached(t.Context(), ln) })

		writePing(t, injectPipe(t, ln))
		<-started
		synctest.Wait()

		start := time.Now()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		assert.ErrorIs(t, server.ShutdownDetached(ctx), context.DeadlineExceeded, "shutdown with a blocked handler")
		assert.Equal(t, time.Second, time.Since(start), "elapsed shutdown time")
		assert.ErrorIs(t, <-done, ErrServerClosed, "ServeDetached after shutdown timed out")

		waitCtx, cancelWait := context.WithTimeout(t.Context(), detachedTestBound)
		defer cancelWait()

		first := runAsync(func() error { return server.ShutdownDetached(waitCtx) })
		second := runAsync(func() error { return server.ShutdownDetached(waitCtx) })

		synctest.Wait()
		assert.Empty(t, first, "first shutdown waiter while handler is blocked")
		assert.Empty(t, second, "second shutdown waiter while handler is blocked")

		canceled := canceledDetachedContext(t)
		assert.ErrorIs(t, server.ShutdownDetached(canceled), context.Canceled, "canceled shutdown while handler is blocked")
		releaseHandler()
		assert.NoError(t, <-first, "first shutdown waiter after handler finished")
		assert.NoError(t, <-second, "second shutdown waiter after handler finished")
		assert.NoError(t, server.ShutdownDetached(canceled), "canceled shutdown after handler finished")
	})
}

func TestServerDetachedConcurrentStartsAndShutdowns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			loops     = 8
			shutdowns = 4
		)

		var (
			listeners       [loops]*closeCountingListener
			serveResults    [loops]<-chan error
			shutdownResults [shutdowns]<-chan error
		)

		server := NewServer(NewFuncHandler(testHandler))
		start := make(chan struct{})

		for i := range loops {
			ln := &closeCountingListener{Listener: newMockListener(detachedTestAddr)}
			listeners[i] = ln
			serveResults[i] = runAsync(func() error {
				<-start

				return server.ServeDetached(t.Context(), ln)
			})
		}

		for i := range shutdowns {
			shutdownResults[i] = runAsync(func() error {
				<-start

				return shutdownDetached(t, server)
			})
		}

		synctest.Wait()
		close(start)

		for _, done := range serveResults {
			assert.ErrorIs(t, <-done, ErrServerClosed, "concurrent ServeDetached result")
		}

		for _, done := range shutdownResults {
			assert.NoError(t, <-done, "concurrent ShutdownDetached result")
		}

		for i, ln := range listeners {
			assert.EqualValues(t, 1, ln.closes.Load(), "listener %d Close calls", i)
		}
	})
}

func TestServerDetachedAcceptErrors(t *testing.T) {
	t.Run("permanent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			acceptErr := &os.SyscallError{Syscall: "accept", Err: context.DeadlineExceeded}
			listener := newMockListener(detachedTestAddr)
			listener.SetAcceptError(acceptErr)

			gate := make(chan struct{})
			ln := &closeCountingListener{Listener: listener, closeGate: gate}
			server := NewServer(NewFuncHandler(testHandler))
			done := runAsync(func() error { return server.ServeDetached(t.Context(), ln) })

			synctest.Wait()
			assert.EqualValues(t, 1, ln.closes.Load(), "listener Close started")
			assert.Empty(t, done, "ServeDetached while listener Close is blocked")
			assert.ErrorIs(t, server.ShutdownDetached(canceledDetachedContext(t)), context.Canceled,
				"ShutdownDetached still has an admitted loop while listener Close is blocked")

			close(gate)

			err := <-done
			assert.Same(t, acceptErr, err, "ServeDetached returns the original Accept error")
			assert.NotErrorIs(t, err, ErrServerClosed)
		})
	})

	t.Run("outside close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ln := newMockListener(detachedTestAddr)
			server := NewServer(NewFuncHandler(testHandler))
			done := runAsync(func() error { return server.ServeDetached(t.Context(), ln) })

			synctest.Wait()
			require.NoError(t, ln.Close())
			assert.ErrorIs(t, <-done, net.ErrClosed, "ServeDetached with live context after external Close")
		})
	})

	for _, tc := range []struct {
		want     error
		name     string
		shutdown bool
	}{
		{name: "cancel backoff"},
		{name: "shutdown during backoff", shutdown: true, want: ErrServerClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				acceptErr := temporaryAcceptError()
				ln := newMockListener(detachedTestAddr)
				ln.SetAcceptError(acceptErr)

				type retry struct {
					err   error
					delay time.Duration
				}

				retries := make(chan retry, 2)
				server := NewServer(NewFuncHandler(testHandler))
				server.OnAcceptError = func(err error, delay time.Duration) { retries <- retry{err: err, delay: delay} }

				start := time.Now()
				done := runAsync(func() error { return server.ServeDetached(ctx, ln) })

				synctest.Wait()
				require.Len(t, retries, 1, "OnAcceptError calls when backoff starts")

				first := <-retries
				assert.Same(t, acceptErr, first.err, "OnAcceptError error")
				assert.Equal(t, 5*time.Millisecond, first.delay, "initial retry delay")

				if tc.shutdown {
					require.NoError(t, shutdownDetached(t, server))
				} else {
					cancel()
				}

				assert.ErrorIs(t, <-done, tc.want, "ServeDetached interrupted during backoff")
				assert.Zero(t, time.Since(start), "elapsed time before return")
				assert.Empty(t, retries, "OnAcceptError calls after backoff interruption")
			})
		})
	}
}

func TestServerDetachedShutdownLeavesServeAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		server := NewServer(NewFuncHandler(testHandler))
		first := newMockListener(detachedTestAddr)
		firstDone := runAsync(func() error { return server.Serve(ctx, first) })

		client := injectPipe(t, first)
		pingConn(t, client)
		require.NoError(t, shutdownDetached(t, server))
		pingConn(t, client)
		synctest.Wait()
		assert.Empty(t, firstDone, "Serve after detached shutdown")

		second := newMockListener(detachedTestAddr)
		secondDone := runAsync(func() error { return server.Serve(ctx, second) })

		pingConn(t, injectPipe(t, second))
		cancel()

		for _, done := range []<-chan error{firstDone, secondDone} {
			err := <-done
			assert.ErrorIs(t, err, net.ErrClosed, "Serve after listener closes")
			assert.ErrorIs(t, err, context.Canceled, "Serve after context cancellation")
		}
	})
}

// heldCancelContext lets the test control when cancellation reaches the child.
// AfterFunc registers during ServeDetached setup. The test waits for Accept to
// block before changing the parent, then unblocks Accept or calls ShutdownDetached.
// If onErr propagates cancellation, it runs before the deferred stop clears after.
type heldCancelContext struct {
	after func()
	onErr func()
	done  chan struct{}
}

func (ctx *heldCancelContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (ctx *heldCancelContext) Done() <-chan struct{}       { return ctx.done }
func (ctx *heldCancelContext) Value(any) any               { return nil }

func (ctx *heldCancelContext) Err() error {
	if run := ctx.onErr; run != nil {
		ctx.onErr = nil

		// Let a race occur after Err observes a live parent.
		run()

		return nil
	}

	select {
	case <-ctx.done:
		return context.Canceled
	default:
		return nil
	}
}

func (ctx *heldCancelContext) AfterFunc(fn func()) func() bool {
	ctx.after = fn

	return func() bool {
		ctx.after = nil

		return true
	}
}

func TestServerDetachedOutsideCloseOnCancel(t *testing.T) {
	t.Run("before propagation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := &heldCancelContext{done: make(chan struct{})}
			ln := newMockListener(detachedTestAddr)
			server := NewServer(NewFuncHandler(testHandler))
			done := runAsync(func() error { return server.ServeDetached(ctx, ln) })

			synctest.Wait()

			close(ctx.done)
			require.NoError(t, ln.Close())
			assert.NoError(t, <-done, "outside listener close while parent is done and child is live")
		})
	})

	t.Run("during classification", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := &heldCancelContext{done: make(chan struct{})}
			ln := newMockListener(detachedTestAddr)
			server := NewServer(NewFuncHandler(testHandler))
			done := runAsync(func() error { return server.ServeDetached(ctx, ln) })

			synctest.Wait()

			ctx.onErr = func() {
				close(ctx.done)
				ctx.after()
			}

			require.NoError(t, ln.Close())

			err := <-done

			assert.Nil(t, ctx.onErr, "caller cancellation ran during the ctx.Err read")
			assert.NotErrorIs(t, err, ErrServerClosed, "caller cancellation during the ctx.Err read")
		})
	})

	t.Run("shutdown during classification", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := &heldCancelContext{done: make(chan struct{})}
			ln := newMockListener(detachedTestAddr)
			server := NewServer(NewFuncHandler(testHandler))
			done := runAsync(func() error { return server.ServeDetached(ctx, ln) })

			synctest.Wait()

			ctx.onErr = func() {
				close(ctx.done)
				assert.ErrorIs(t, server.ShutdownDetached(canceledDetachedContext(t)), context.Canceled)
			}

			require.NoError(t, ln.Close())
			assert.ErrorIs(t, <-done, net.ErrClosed, "shutdown landed after the loop had stopped")
		})
	})

	t.Run("caller AfterFunc", func(t *testing.T) {
		const iterations = 200

		for i := range iterations {
			server := NewServer(NewFuncHandler(testHandler))
			listener := newMockListener(detachedTestAddr)
			accepting := make(chan struct{})
			ln := &acceptFuncListener{
				mockListener: listener,
				accept: func() (net.Conn, error) {
					close(accepting)

					return listener.Accept()
				},
			}

			ctx, cancel := context.WithCancel(t.Context())
			closed := make(chan struct{})

			context.AfterFunc(ctx, func() {
				_ = ln.Close()

				close(closed)
			})

			done := runAsync(func() error { return server.ServeDetached(ctx, ln) })

			<-accepting
			cancel()
			assert.NoError(t, <-done, "iteration %d ServeDetached after caller AfterFunc closes listener", i)
			<-closed
		}
	})

	t.Run("shutdown also canceled the loop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := &heldCancelContext{done: make(chan struct{})}
			ln := newMockListener(detachedTestAddr)
			server := NewServer(NewFuncHandler(testHandler))
			done := runAsync(func() error { return server.ServeDetached(ctx, ln) })

			synctest.Wait()

			close(ctx.done)
			require.NoError(t, shutdownDetached(t, server))
			assert.NoError(t, <-done, "parent cancellation takes precedence over shutdown cause")
		})
	})
}

func TestServerDetachedShrinkThenGrow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exited := make(chan struct{}, 2)
		server := NewServer(NewFuncHandler(testHandler))
		server.Binder = NewFuncBinder(func(_ context.Context, rpc *RPCServer, _ context.CancelCauseFunc) {
			rpc.Callbacks.OnExit = func(context.Context, error) { exited <- struct{}{} }
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		lnA := newMockListener(detachedTestAddr)
		doneA := runAsync(func() error { return server.ServeDetached(ctx, lnA) })
		clientA := injectPipe(t, lnA)

		pingConn(t, clientA)
		cancel()
		require.NoError(t, <-doneA, "ServeDetached A after listener cancellation")

		lnB := newMockListener(detachedTestAddr)
		doneB := runAsync(func() error { return server.ServeDetached(t.Context(), lnB) })
		clientB := injectPipe(t, lnB)

		pingConn(t, clientB)
		pingConn(t, clientA)
		pingConn(t, clientB)
		synctest.Wait()
		require.NoError(t, shutdownDetached(t, server))

		assertDetachedEOF(t, clientA)
		assertDetachedEOF(t, clientB)
		assert.Len(t, exited, 2, "OnExit count at ShutdownDetached return")
		assert.ErrorIs(t, <-doneB, ErrServerClosed, "ServeDetached B after shutdown")
	})
}
