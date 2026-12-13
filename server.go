package jsonrpc2

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"log"
	"maps"
	"net"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"time"
)

// ContextKey defines the type for keys used to store values in a [context.Context].
// These keys are used by the Server and RPCServer to provide access to underlying
// connection details or request information within Handler functions.
type ContextKey int

const (
	// CtxNetConn is the context key for the underlying [net.Conn] in stream-based servers ([Server.Serve], [Server.ServeDetached]).
	CtxNetConn ContextKey = iota
	// CtxNetPacketConn is the context key for the underlying [net.PacketConn] in packet-based servers ([Server.ServePacket]).
	CtxNetPacketConn
	// CtxHTTPRequest is the context key for the [*http.Request] when using [HTTPHandler] or [Server.ListenAndServe] with an "http" or "https" scheme.
	CtxHTTPRequest
	// CtxFromAddr is the context key for the sender's [net.Addr] in packet-based servers ([RPCServer] used by [Server.ServePacket]).
	CtxFromAddr
	// CtxRPCServer is the context key for the parent [*RPCServer] handling the current request or connection.
	CtxRPCServer
)

const (
	// DefaultHTTPReadTimeout specifies the default [http.Server.ReadHeaderTimeout] (5 seconds).
	DefaultHTTPReadTimeout = 5
	// DefaultHTTPShutdownTimeout specifies the default graceful shutdown timeout (30 seconds) for the HTTP server.
	DefaultHTTPShutdownTimeout = 30
)

// ErrMissingTLSConfig indicates that a TLS listener lacks a source of server certificates.
var ErrMissingTLSConfig = errors.New("jsonrpc2: TLSConfig has no Certificates, GetCertificate, or GetConfigForClient")

// ErrServerClosed is returned by [Server.ServeDetached] after [Server.ShutdownDetached]
// has been called, unless ServeDetached's ctx is already done. It is also the cause,
// as reported by [context.Cause], of the connection contexts ShutdownDetached cancels.
// It is distinct from [http.ErrServerClosed], which [Server.ListenAndServe] returns
// for http and https.
var ErrServerClosed = errors.New("jsonrpc2: Server closed")

// Server manages listening for incoming JSON-RPC 2.0 connections or packets
// and dispatching them to a configured [Handler]. It simplifies setting up
// listeners for various network protocols (TCP, TLS, UDP, Unix sockets, HTTP, HTTPS).
//
// For stream-based protocols (TCP, TLS, Unix, unixpacket), it accepts connections and creates
// a dedicated [*RPCServer] instance and goroutine for each connection.
// For packet-based protocols (UDP, Unixgram), it typically uses multiple
// goroutines (controlled by PacketRoutines) reading from a single [net.PacketConn],
// each served by an [*RPCServer].
// For HTTP and HTTPS, it sets up an [net/http.Server] using an [HTTPHandler].
//
// [Server.Serve], [Server.ServePacket], and [Server.ListenAndServe] tie what they
// start to the context of the call. [Server.ServeDetached] ties only its accept
// loop to that context and keeps the accepted connections until they end or
// [Server.ShutdownDetached] ends them, so listeners can be added and removed
// without dropping clients.
//
// Use [NewServer] to create instances. Configure limits, timeouts, a [Binder], and the number of packet
// processing routines on the Server before serving.
//
// A Server must not be copied after first use.
type Server struct {
	// handler is the core [Handler] responsible for processing incoming RPC requests.
	// This is mandatory and set via NewServer.
	handler Handler

	// Binder allows optional binding of the RPC server lifecycle or context,
	// called just before an RPCServer starts processing requests for a connection or packet stream.
	Binder Binder

	// OnAcceptError, if non-nil, is called by [Server.Serve] and [Server.ServeDetached]
	// once per temporary Accept error they retry, with the error and backoff delay, synchronously
	// before waiting. It corresponds to the [http.Server.ErrorLog] message
	// "http: Accept error: %v; retrying in %v". Permanent Accept errors are only
	// returned. The hook must not block for long because it delays the retry,
	// and it may be called concurrently when serving multiple listeners.
	// With the default nil hook, retries are silent.
	OnAcceptError func(err error, delay time.Duration)

	// OnListen, if non-nil, runs synchronously once per successful [Server.ListenAndServe]
	// startup before serving clients. It receives the original URI and the bound
	// socket's local address, including the assigned port if the URI specified port 0.
	// For HTTP and HTTPS, startup requires listener registration. Shutdown can
	// prevent registration and skip the hook. Cancellation can also race with
	// notification after registration.
	// Configure the hook before serving. It must return promptly and may be called
	// concurrently by separate ListenAndServe calls on the same Server.
	OnListen func(listenURI string, addr net.Addr)

	// TLSConfig supplies server certificates and TLS settings for tls, tls4, tls6, and https.
	TLSConfig *tls.Config
	// HTTPErrorLog is passed to [http.Server.ErrorLog] for http and https.
	// A nil value uses net/http's default logger.
	HTTPErrorLog *log.Logger

	// The detached lifecycle state (stops, idle, and closed) is guarded by mu.
	stops map[*context.CancelCauseFunc]struct{}
	idle  chan struct{}

	// MaxMessageSize bounds the bytes in a message. On streams it includes
	// whitespace before the value. It is copied to each stream or packet [RPCServer],
	// and used as MaxBytes on the HTTP handler. Each packet routine holds a buffer
	// of MaxMessageSize + 1 bytes when the limit is positive, so a stream-sized
	// limit costs that much per packet routine; use a Binder to set a smaller
	// limit for packets. See [RPCServer.MaxMessageSize].
	MaxMessageSize int64
	// IdleTimeout is copied to each stream or packet [RPCServer]; see [RPCServer.IdleTimeout].
	IdleTimeout time.Duration

	// HTTPReadTimeout sets the ReadHeaderTimeout for the internal http.Server
	// when using ListenAndServe with an "http" or "https" scheme. Defaults to DefaultHTTPReadTimeout seconds.
	HTTPReadTimeout time.Duration
	// HTTPShutdownTimeout sets the timeout for graceful shutdown of the internal http.Server.
	// It bounds the wait for in-flight handlers that ignore context cancellation.
	// Defaults to DefaultHTTPShutdownTimeout seconds.
	HTTPShutdownTimeout time.Duration
	// PacketRoutines specifies the number of goroutines to spawn for processing packets
	// when using ServePacket or ListenAndServe with UDP/Unixgram schemes.
	// Defaults to min(runtime.NumCPU(), runtime.GOMAXPROCS()).
	PacketRoutines int

	mu     sync.Mutex
	closed bool
}

// NewServer creates a new [*Server] configured with the provided [Handler].
// It initializes default HTTP timeouts and a default number of packet routines based on CPU cores.
// These defaults can be overridden by modifying the fields of the returned Server instance
// before calling listening methods like [Server.ListenAndServe] or [Server.Serve].
//
// Example:
//
//	mux := jsonrpc2.NewMethodMux()
//	// ... register methods on mux ...
//	server := jsonrpc2.NewServer(mux)
//	// Optionally customize:
//	// server.HTTPShutdownTimeout = 60 * time.Second
//	// server.PacketRoutines = 8
//	// server.Binder = myCustomBinder
//	err := server.ListenAndServe(context.Background(), "tcp::9090")
//	// ... handle error ...
func NewServer(handler Handler) *Server {
	var server Server

	server.handler = handler
	// Set default timeouts
	server.HTTPReadTimeout = time.Duration(DefaultHTTPReadTimeout) * time.Second
	server.HTTPShutdownTimeout = time.Duration(DefaultHTTPShutdownTimeout) * time.Second
	// Set default packet routines
	server.PacketRoutines = min(runtime.NumCPU(), runtime.GOMAXPROCS(-1))

	return &server
}

// ListenAndServe parses the listenURI, determines the protocol, and starts listening
// for incoming connections or packets, serving them using the configured handler.
// It blocks until the provided context is cancelled or an unrecoverable error occurs.
//
// Supported URI schemes (case-insensitive):
//   - tcp, tcp4, tcp6: TCP stream (e.g., "tcp:127.0.0.1:9090" or "tcp::9090").
//   - tls, tls4, tls6: TLS stream over TCP (e.g., "tls:127.0.0.1:9443").
//   - unix, unixpacket: Unix domain stream or sequenced-packet connection (e.g., "unix:///tmp/mysocket.sock").
//     Incoming unixpacket records are capped at [DefaultPacketBufferSize] bytes.
//     [Server.MaxMessageSize] also applies to decoded messages.
//   - udp, udp4, udp6: UDP datagrams (e.g., "udp::9091").
//   - unixgram: Unix domain datagrams (e.g., "unixgram:///tmp/mydgram.sock").
//   - http, https: HTTP server with the handler mounted at the URL path, defaulting to "/".
//     For example, "https://localhost:8443/rpc" mounts the handler at "/rpc".
//
// TLS schemes use [Server.TLSConfig] and return [ErrMissingTLSConfig] if no source
// of certificates is configured. HTTP and HTTPS use [Server.HTTPErrorLog].
//
// HTTP and HTTPS request contexts carry values from ctx and are canceled when
// shutdown starts, whether ctx is canceled or serving fails. On ctx cancellation,
// ListenAndServe returns [http.ErrServerClosed] after graceful shutdown completes
// or the server forcibly closes connections when [Server.HTTPShutdownTimeout] expires.
// For other listeners, cancellation closes the listener, allowing active
// connections and goroutines to finish processing.
//
// It is safe to call ListenAndServe multiple times concurrently with non-conflicting listening URIs.
//
// Example:
//
//	ctx, cancel := context.WithCancel(context.Background())
//	defer cancel()
//
//	mux := jsonrpc2.NewMethodMux()
//	// ... register methods ...
//	server := jsonrpc2.NewServer(mux)
//
//	var wg sync.WaitGroup
//
//	wg.Add(1)
//	go func() {
//	    defer wg.Done()
//	    log.Println("Starting TCP server on :9090")
//	    if err := server.ListenAndServe(ctx, "tcp::9090"); err != nil && !errors.Is(err, net.ErrClosed) {
//	        log.Printf("TCP server error: %v", err)
//	    }
//	}()
//
//	wg.Add(1)
//	go func() {
//	    defer wg.Done()
//	    log.Println("Starting HTTP server on :8080/rpc")
//	    if err := server.ListenAndServe(ctx, "http://:8080/rpc"); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
//	        log.Printf("HTTP server error: %v", err)
//	    }
//	}()
//
//	// Wait for interrupt signal to cancel context and shut down servers
//	sigChan := make(chan os.Signal, 1)
//	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
//	<-sigChan
//	log.Println("Shutting down servers...")
//	cancel()
//	// Wait for servers to stop
//	wg.Wait()
func (s *Server) ListenAndServe(ctx context.Context, listenURI string) error {
	endpoint, path, err := parseURI(listenURI)
	if err != nil {
		return err
	}

	if endpoint.TLS && !hasServerCertificate(s.TLSConfig) {
		return ErrMissingTLSConfig
	}

	if isDatagramNetwork(endpoint.Network) {
		pc, listenErr := net.ListenPacket(endpoint.Network, endpoint.Address)
		if listenErr != nil {
			return listenErr
		}

		if s.OnListen != nil {
			s.OnListen(listenURI, pc.LocalAddr())
		}

		return s.ServePacket(ctx, pc)
	}

	ln, err := net.Listen(endpoint.Network, endpoint.Address)
	if err != nil {
		return err
	}

	if endpoint.HTTP {
		return s.serveHTTP(ctx, ln, listenURI, path, endpoint.TLS)
	}

	if endpoint.TLS {
		ln = tls.NewListener(ln, s.TLSConfig)
	}

	if s.OnListen != nil {
		s.OnListen(listenURI, ln.Addr())
	}

	return s.Serve(ctx, ln)
}

// hasServerCertificate mirrors the certificate-source check in [tls.Listen].
func hasServerCertificate(cfg *tls.Config) bool {
	return cfg != nil && (len(cfg.Certificates) != 0 || cfg.GetCertificate != nil || cfg.GetConfigForClient != nil)
}

func (s *Server) serveHTTP(ctx context.Context, ln net.Listener, listenURI, path string, useTLS bool) error {
	// ServeTLS can return before taking ownership of the listener.
	defer ln.Close()

	shutdownCtx, stop := context.WithCancel(ctx)
	httpMux := http.NewServeMux()

	handler := NewHTTPHandler(s.handler)
	handler.Binder = s.Binder
	handler.MaxBytes = s.MaxMessageSize
	httpMux.Handle(cmp.Or(path, "/"), handler)

	httpServer := &http.Server{
		Handler:           httpMux,
		ReadHeaderTimeout: s.HTTPReadTimeout,
		ErrorLog:          s.HTTPErrorLog,
		BaseContext: func(ln net.Listener) context.Context {
			// Report startup after HTTP and TLS setup succeed.
			if s.OnListen != nil {
				s.OnListen(listenURI, ln.Addr())
			}

			return shutdownCtx
		},
	}
	if useTLS {
		httpServer.TLSConfig = s.TLSConfig
	}

	var shutdown sync.WaitGroup
	shutdown.Go(func() {
		<-shutdownCtx.Done()

		sctx, sStop := context.WithTimeout(context.WithoutCancel(shutdownCtx), s.HTTPShutdownTimeout)
		defer sStop()

		if shutdownErr := httpServer.Shutdown(sctx); shutdownErr != nil {
			_ = httpServer.Close() // The graceful shutdown deadline has already expired.
		}
	})

	var err error
	if useTLS {
		err = httpServer.ServeTLS(ln, "", "")
	} else {
		err = httpServer.Serve(ln)
	}

	stop()
	shutdown.Wait()

	return err
}

const (
	acceptRetryFloor   = 5 * time.Millisecond
	acceptRetryCeiling = time.Second
)

// Serve accepts incoming connections from the provided [net.Listener] and serves
// them using the Server's configured [Handler]. It blocks until the listener
// returns a non-temporary error or the provided context is cancelled.
// Serve retries an Accept error only when the error itself implements [net.Error]
// and its Temporary method reports true, as in [http.Server.Serve].
// Retries back off from 5 ms to 1 second. See [Server.OnAcceptError] for retry notifications.
// Accept timeouts from a listener deadline are also temporary, so Serve keeps
// retrying after the deadline expires.
//
// For each accepted connection, it spawns a new goroutine running an [*RPCServer]
// instance on the accepted stream.
// The connection's [net.Conn] is added to the request context via the [CtxNetConn] key.
// If a [Binder] is configured on the Server, it is called for each new connection's RPCServer.
// Serve does not limit concurrent connections. Callers who need a cap can wrap
// the listener, for example with golang.org/x/net/netutil.LimitListener.
//
// The method ensures the listener is closed when the context is cancelled.
// It waits for all connection-handling goroutines to complete before returning.
//
// It is safe to call Serve multiple times concurrently with different listeners.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	var wg sync.WaitGroup
	defer wg.Wait()

	sctx, stop := context.WithCancel(ctx)
	defer stop()

	context.AfterFunc(sctx, func() { _ = ln.Close() })

	err := s.acceptLoop(sctx, ln, func(conn net.Conn) {
		wg.Go(func() {
			cctx, connStop := context.WithCancelCause(context.WithValue(sctx, CtxNetConn, conn))
			s.serveConn(cctx, connStop, conn)
		})
	})

	return errors.Join(err, sctx.Err())
}

// ServeDetached accepts connections from ln and serves each one as [Server.Serve]
// does, but ctx controls only the accept loop. Accepted connections belong to the
// Server: they outlive ctx and this call, and run until they end on their own (the
// peer closes, [Server.IdleTimeout] expires, a [Binder]'s stop function is called)
// or [Server.ShutdownDetached] is called.
//
// A connection's context carries ctx's values and the [net.Conn] under [CtxNetConn].
// It does not carry ctx's cancellation or deadline.
//
// ServeDetached closes ln before it returns. It returns, in order of precedence:
//   - nil if ctx is done when the loop stops, whatever error Accept returned, so a
//     listener that closes itself when ctx is canceled still yields nil, and even if
//     ShutdownDetached was also called;
//   - [ErrServerClosed] when ShutdownDetached ended the loop or was called before
//     ServeDetached (ln is then closed without being accepted from);
//   - otherwise the Accept error that ended the loop, unchanged. If something other
//     than ServeDetached closed ln while ctx was live, that is typically an error
//     matching [net.ErrClosed].
//
// Temporary Accept errors are retried with backoff and reported to
// [Server.OnAcceptError] exactly as in Serve.
//
// ServeDetached may be called concurrently with different listeners. Calls start
// and stop independently: a call may start while others serve or after earlier
// calls on the same Server have returned. Connections accepted by a call that has
// returned keep being served, and ShutdownDetached still ends and waits for them.
func (s *Server) ServeDetached(ctx context.Context, ln net.Listener) error {
	lctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	if !s.track(&stop) {
		_ = ln.Close()

		if ctx.Err() != nil {
			return nil
		}

		return ErrServerClosed
	}
	// Keep the loop registered until the listener has closed.
	defer s.untrack(&stop)

	closeListener := sync.OnceFunc(func() { _ = ln.Close() })
	defer closeListener()

	context.AfterFunc(lctx, closeListener) // unblocks Accept on ctx end or shutdown

	base := context.WithoutCancel(ctx)

	err := s.acceptLoop(lctx, ln, func(conn net.Conn) {
		cctx, connStop := context.WithCancelCause(context.WithValue(base, CtxNetConn, conn))

		// cctx's parent never cancels, so a refused cctx holds nothing to release.
		if !s.track(&connStop) {
			_ = conn.Close()

			return
		}
		go func() {
			defer s.untrack(&connStop)

			s.serveConn(cctx, connStop, conn)
		}()
	})

	// A caller-owned Close can wake Accept before cancellation reaches lctx.
	// Read the cause first so a late shutdown cannot win using an earlier ctx.Err read.
	cause := context.Cause(lctx)

	switch {
	case ctx.Err() != nil:
		return nil
	case errors.Is(cause, ErrServerClosed):
		return ErrServerClosed
	default:
		return err
	}
}

// ShutdownDetached ends everything [Server.ServeDetached] started. It stops every
// ServeDetached accept loop, cancels the context of each connection they accepted
// with cause [ErrServerClosed], and waits for the loops to stop and the
// connections to finish. Requests in flight are canceled, not drained.
//
// ShutdownDetached does not stop [Server.Serve], [Server.ListenAndServe],
// [Server.ServePacket], or the connections they serve.
//
// A nil return means every admitted accept loop has closed its listener and
// stopped and every connection accepted by those loops has finished. An
// admitted ServeDetached call may still be finishing deferred cleanup.
//
// A ServeDetached call that ShutdownDetached refuses is not waited for; it closes its
// listener before it returns. If the caller also closes an admitted listener
// concurrently, the socket is released once ShutdownDetached has returned nil
// and the caller's Close has returned.
//
// If ctx is done before everything has finished, ShutdownDetached returns ctx.Err().
// Everything it covers stays canceled, but work already under way may continue:
// what is still running is waiting for caller code or the transport (a Handler,
// Binder, callback, or a listener's or connection's Accept, Read, Write, or Close),
// and a later call waits for it again. A ShutdownDetached call from code the
// Server runs for a detached loop or connection (Handler, Binder, Callbacks,
// OnAcceptError) cannot succeed until that code returns, so call it from another
// goroutine.
//
// A connection context that ShutdownDetached cancels has cause [ErrServerClosed]; a
// context already canceled earlier, for example by a Binder's stop, keeps its cause.
//
// ShutdownDetached is permanent: afterwards ServeDetached closes its listener and
// returns ErrServerClosed (nil if its ctx is already done). It may be called more
// than once and concurrently. If nothing is running when it is called, it returns
// nil even if ctx is already done.
func (s *Server) ShutdownDetached(ctx context.Context) error {
	s.mu.Lock()

	s.closed = true
	if len(s.stops) == 0 {
		s.mu.Unlock()
		return nil
	}

	stops := slices.Collect(maps.Keys(s.stops))
	if s.idle == nil {
		s.idle = make(chan struct{})
	}

	idle := s.idle
	s.mu.Unlock()

	// Cancel outside mu because the parent context can run caller code.
	for _, stop := range stops {
		(*stop)(ErrServerClosed)
	}

	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// track registers stop unless ShutdownDetached has run.
func (s *Server) track(stop *context.CancelCauseFunc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return false
	}

	if s.stops == nil {
		s.stops = make(map[*context.CancelCauseFunc]struct{})
	}

	s.stops[stop] = struct{}{}

	return true
}

// untrack closes idle when the last registered operation finishes after shutdown.
func (s *Server) untrack(stop *context.CancelCauseFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.stops, stop)

	if len(s.stops) == 0 && s.idle != nil {
		close(s.idle)
	}
}

// acceptLoop retries temporary Accept errors as [http.Server.Serve] does.
// It runs handle on the accept goroutine, delaying the next Accept until handle returns.
// It returns the bare Accept error that ended the loop. Callers add context errors themselves.
func (s *Server) acceptLoop(ctx context.Context, ln net.Listener, handle func(net.Conn)) error {
	var tempDelay time.Duration

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Temporary() { //nolint:errorlint,staticcheck // SA1019: same retry classification as net/http.Server.Serve
				if tempDelay == 0 {
					tempDelay = acceptRetryFloor
				} else {
					tempDelay *= 2
					tempDelay = min(tempDelay, acceptRetryCeiling)
				}

				if s.OnAcceptError != nil {
					s.OnAcceptError(err, tempDelay)
				}

				select {
				case <-time.After(tempDelay):
				case <-ctx.Done():
					return err
				}

				continue
			}

			return err
		}

		tempDelay = 0

		handle(conn)
	}
}

// serveConn sets up and runs the RPC server with the given context. It calls stop when it returns.
func (s *Server) serveConn(ctx context.Context, stop context.CancelCauseFunc, conn net.Conn) {
	defer stop(nil)

	rpcServer := NewStreamServer(conn, s.handler)
	rpcServer.MaxMessageSize = s.MaxMessageSize
	rpcServer.IdleTimeout = s.IdleTimeout

	if s.Binder != nil {
		s.Binder.Bind(ctx, rpcServer, stop)
	}

	_ = rpcServer.Run(ctx)
}

// ServePacket reads packets from the provided [net.PacketConn] and processes them
// using the Server's configured [Handler]. It blocks until the connection
// returns an error or the provided context is cancelled.
//
// It spawns multiple goroutines (controlled by [Server.PacketRoutines]) to read
// and process packets concurrently. Each goroutine runs an [*RPCServer] instance
// sharing the packet connection.
// The underlying [net.PacketConn] is added to the context via the [CtxNetPacketConn] key.
// The sender's address for each packet is typically added to the request context
// using the [CtxFromAddr] key.
//
// If a [Binder] is configured on the Server, it is called for each spawned RPCServer instance.
//
// Restrict access to the socket path because replies share the socket and a
// unixgram peer that does not read its replies can stall replies to other peers.
//
// The method ensures the PacketConn is closed when the context is cancelled.
// It waits for all processing goroutines to complete before returning, aggregating
// any errors encountered.
//
// It is safe to call ServePacket multiple times concurrently with different PacketConns.
func (s *Server) ServePacket(ctx context.Context, packetConn net.PacketConn) error {
	// Create a context with the PacketConn value and cancellation capability.
	sctx, stop := context.WithCancelCause(context.WithValue(ctx, CtxNetPacketConn, packetConn))
	defer stop(nil) // Ensure context cancellation propagates.

	errs := make(chan error, s.PacketRoutines) // Channel to collect errors from goroutines.

	var wg sync.WaitGroup

	for range s.PacketRoutines {
		wg.Add(1)

		go func(gctx context.Context, ch chan<- error) {
			defer wg.Done()
			defer stop(nil)

			// Create a new packet server
			rpcServer := NewPacketServer(packetConn, s.handler)
			rpcServer.MaxMessageSize = s.MaxMessageSize
			rpcServer.IdleTimeout = s.IdleTimeout

			if s.Binder != nil {
				s.Binder.Bind(gctx, rpcServer, stop)
			}

			// And run it
			ch <- rpcServer.Run(gctx)
		}(sctx, errs)
	}

	wg.Wait()
	close(errs)

	var err error

	for e := range errs {
		err = errors.Join(err, e)
	}

	return errors.Join(err, context.Cause(sctx))
}
