package jsonrpc2

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	batchLimitErrorData           = "batch exceeds the server's batch size limit"
	notificationRejectedErrorData = "notifications are not accepted"
)

// RPCServer represents a single JSON-RPC 2.0 server instance that handles requests
// and notifications over a specific transport (like a single network connection or
// packet stream). It scans requests, dispatches them to its [Handler], and writes responses.
//
// Instances are typically created by a [Server] for each incoming connection or
// managed manually for specific use cases. Use constructor functions like
// [NewStreamServer] or [NewPacketServer] to create instances.
//
// # Configuration
//
// After creating an RPCServer using a constructor, you can customize its behavior:
//   - Callbacks: Set fields in the [Callbacks] struct to handle events like decoding
//     errors, encoding errors, or panics within handlers. A default panic handler is provided.
//   - Handler: The core logic that processes RPC methods. This is mandatory and
//     usually provided during construction. See [Handler].
//   - SerialBatch: If true, processes requests within a single JSON-RPC batch sequentially
//     in the order received. If false (default), processes them concurrently using goroutines.
//   - NoRoutines: If true, processes each incoming request or batch synchronously within
//     the main [RPCServer.Run] loop. If false (default), spawns a new goroutine for each
//     request or batch. Batch members may still be processed concurrently based on SerialBatch.
//   - [RPCServer.SetMaxInFlight]: Limits how many messages are handled at once. Unlimited by
//     default, so a peer that never reads its replies can grow memory without bound.
//   - WaitOnClose: If true, when [RPCServer.Run] shuts down on its own (a connection
//     error or fatal stream error), it defers cancelling handler contexts until active
//     request-handling goroutines return. If false (default), it cancels them immediately
//     and then waits. Cancelling the parent context passed to Run still propagates to
//     handlers immediately.
//   - MaxBatch: A positive limit rejects any larger batch in its entirety, with a single
//     null-ID [ErrMessageTooLarge] reply, and serving continues. It is enforced while
//     scanning, so elements past it are not recorded. With no limit, per-batch memory
//     and work grow with the element count.
//   - RejectNotifications: If true, valid notifications receive an Invalid Request error.
//
// # Context Values
//
// Within the [Handler.Handle] method, the context will contain:
//   - [CtxRPCServer]: The [*RPCServer] instance handling the request.
//   - [CtxFromAddr]: For packet-based servers ([NewPacketServer]), the sender's [net.Addr].
//   - Other values from the parent context passed to [RPCServer.Run].
type RPCServer struct {
	Callbacks   Callbacks
	packet      net.PacketConn
	stream      io.ReadWriter
	Handler     Handler
	closeStream func() error
	wake        chan struct{} // Capacity 1. Signals that a Run waiting for capacity should recheck.
	responseBuf []byte
	// IdleTimeout applies per message. A positive timeout sets one stream read
	// deadline per message (installed on the message's first underlying read) and
	// one write deadline per response. If the stream lacks the applicable deadline
	// method, the server closes it when it can be closed. Packet routines set
	// deadlines on their shared socket. A nonpositive value disables it.
	IdleTimeout time.Duration
	MaxBatch    int
	// MaxMessageSize limits the bytes read for one message. On streams that
	// count includes any whitespace (such as the newline after the previous
	// message) before the value, and exceeding it gives ErrJSONTooLarge. A
	// nonpositive value leaves streams unlimited and selects
	// DefaultPacketBufferSize for packets, where it is the largest datagram
	// accepted. Each packet routine holds a read buffer of MaxMessageSize + 1
	// bytes when a positive limit is set. Limits near math.MaxInt64 cannot be
	// allocated for packet transports.
	MaxMessageSize      int64
	maxInFlight         atomic.Int64
	writeMu             sync.Mutex
	readDeadlineSet     bool
	writeDeadlineSet    bool
	SerialBatch         bool
	NoRoutines          bool
	WaitOnClose         bool
	RejectNotifications bool
}

// NewStreamServer serves JSON-RPC requests on a byte stream such as a TCP connection.
// On unixpacket connections, an incoming record larger than [DefaultPacketBufferSize]
// returns [ErrJSONTooLarge]. [RPCServer.MaxMessageSize] also applies to decoded messages.
func NewStreamServer(rw io.ReadWriter, handler Handler) *RPCServer {
	if conn, network := connNetwork(rw); network == unixpacketNetwork {
		rw = &datagramStream{Conn: conn}
	}

	rp := &RPCServer{stream: rw, Handler: handler, wake: make(chan struct{}, 1), Callbacks: Callbacks{OnHandlerPanic: DefaultOnHandlerPanic}}
	if closer, ok := rw.(io.Closer); ok {
		rp.closeStream = sync.OnceValue(closer.Close)
	}

	return rp
}

// NewPacketServer serves JSON-RPC requests carried in individual datagrams.
func NewPacketServer(conn net.PacketConn, handler Handler) *RPCServer {
	return &RPCServer{packet: conn, Handler: handler, wake: make(chan struct{}, 1), Callbacks: Callbacks{OnHandlerPanic: DefaultOnHandlerPanic}}
}

// SetMaxInFlight limits how many messages [RPCServer.Run] handles at once. The
// default, like any nonpositive n, is unlimited. A message counts from its
// dispatch until its handler has returned, its reply, if any, has been written
// or has failed to write, and its callbacks have returned. A batch counts as one
// message.
//
// At the limit Run stops reading until a message finishes. It refuses and drops
// nothing, and the wait does not count toward this RPCServer's IdleTimeout. Streams
// push back on the sender, while on UDP the kernel drops datagrams once the socket
// buffer is full.
//
// SetMaxInFlight may be called before or during Run, for example from a [Binder]
// or a handler. Raising or removing the limit takes effect at once. Lowering it
// cancels nothing, and a read already started can still deliver one more message.
// Run then reads again once fewer than n messages remain.
//
// The limit has costs and gaps to weigh when choosing n:
//   - At the limit Run cannot notice that the peer has gone or that Close was
//     called, and so cancel the running handlers, until a message finishes. That
//     never happens if every handler waits only for its context, so cancel the
//     context passed to Run to end it. A limit of 1 behaves like NoRoutines in
//     this respect.
//   - It bounds messages, not bytes. Requests can hold about n times MaxMessageSize,
//     plus a cost per batch element that can be many times larger, so set both
//     MaxMessageSize and MaxBatch. A batch's elements still run concurrently
//     unless SerialBatch is set.
//   - It applies to one RPCServer. [Server.ServePacket] runs PacketRoutines of them
//     on one socket, so the socket's total is n times PacketRoutines. They share one
//     read deadline, extended only when one of them starts a read. While some wait
//     at the limit, an idle one's older deadline can expire and end the whole server
//     less than IdleTimeout after the last datagram.
//   - Without an IdleTimeout, a stream peer that stops reading replies can hold all
//     n slots, and Run then reads nothing more from it, until the peer reads again,
//     its connection fails, or ctx is canceled. With one, blocked writes time out
//     one after another, and each frees its slot.
//
// It has no effect with NoRoutines or behind an [HTTPHandler], which already
// handle one message at a time.
func (rp *RPCServer) SetMaxInFlight(n int) {
	rp.maxInFlight.Store(int64(n))
	rp.wakeRun()
}

func (rp *RPCServer) wakeRun() {
	select {
	case rp.wake <- struct{}{}:
	default:
	}
}

// awaitCapacity waits while inFlight is at the limit. It reports false once ctx
// is done.
func (rp *RPCServer) awaitCapacity(ctx context.Context, inFlight *atomic.Int64) bool {
	for ctx.Err() == nil {
		if limit := rp.maxInFlight.Load(); limit <= 0 || inFlight.Load() < limit {
			return true
		}

		select {
		case <-rp.wake:
		case <-ctx.Done():
		}
	}

	return false
}

func (rp *RPCServer) dispatch(ctx context.Context, req *Request) (res any) {
	if rp.RejectNotifications && req.IsNotification() {
		return NewResponseError(ErrInvalidRequest.WithData(notificationRejectedErrorData))
	}

	// Catch panics from inside the handler
	defer func() {
		if r := recover(); r != nil {
			res = req.ResponseWithError(ErrInternalError)

			rp.Callbacks.runOnHandlerPanic(ctx, req, r)
		}
	}()

	result, err := rp.Handler.Handle(ctx, req)

	if req.IsNotification() {
		return nil
	}

	if err != nil {
		return req.ResponseWithError(err)
	}

	// Special return types
	switch r := result.(type) {
	case *Response:
		return r
	case RawResponse:
		return json.RawMessage(r)
	}

	if result == nil {
		result = nullValue
	}

	return req.ResponseWithResult(result)
}

func (rp *RPCServer) sendResponse(ctx, transportCtx context.Context, resp any, from net.Addr) {
	if resp != nil && (rp.packet == nil || from != nil) {
		if err := rp.writeResponse(transportCtx, resp, from); err != nil {
			rp.Callbacks.runOnEncodingError(ctx, resp, err)
		}
	}
}

func (rp *RPCServer) runBatch(ctx, transportCtx context.Context, msg message) {
	if msg.overLimit {
		rp.sendResponse(ctx, transportCtx, NewResponseError(ErrMessageTooLarge.WithData(batchLimitErrorData)), msg.from)
		rp.Callbacks.runOnDecodingError(ctx, bytes.Trim(msg.raw, jsonWhitespace), ErrBatchTooLarge)

		return
	}

	count := len(msg.spans)
	if count == 0 {
		rp.sendResponse(ctx, transportCtx, NewResponseError(ErrInvalidRequest), msg.from)

		return
	}

	resps := make([]any, 0, count)
	if count == 1 || rp.SerialBatch {
		for i := range count {
			if resp := rp.handleSpan(ctx, msg.raw, &msg.spans[i], true); resp != nil {
				resps = append(resps, resp)
			}
		}
	} else {
		var (
			wg     sync.WaitGroup
			respMu sync.Mutex
		)

		for i := range count {
			wg.Go(func() {
				if resp := rp.handleSpan(ctx, msg.raw, &msg.spans[i], true); resp != nil {
					respMu.Lock()

					resps = append(resps, resp)
					respMu.Unlock()
				}
			})
		}

		wg.Wait()
	}

	if len(resps) > 0 {
		rp.sendResponse(ctx, transportCtx, resps, msg.from)
	}
}

func (rp *RPCServer) runMessage(ctx, transportCtx context.Context, msg message) {
	// Add sender address to context if available (primarily for packet servers).
	if msg.from != nil {
		ctx = context.WithValue(ctx, CtxFromAddr, msg.from)
	}

	if msg.batch {
		rp.runBatch(ctx, transportCtx, msg)

		return
	}

	if len(msg.spans) == 0 {
		rp.sendResponse(ctx, transportCtx, NewResponseError(ErrParseError), msg.from)
		rp.Callbacks.runOnDecodingError(ctx, bytes.Trim(msg.raw, jsonWhitespace), ErrParseError)

		return
	}

	rp.sendResponse(ctx, transportCtx, rp.handleSpan(ctx, msg.raw, &msg.spans[0], false), msg.from)
}

func (rp *RPCServer) handleSpan(ctx context.Context, raw []byte, element *span, batch bool) any {
	if err := element.validationError(); err != nil {
		elementRaw := element.bytes(raw, 0)
		if batch {
			// A retained callback argument should pin only this element.
			elementRaw = bytes.Clone(elementRaw)
		}

		rp.Callbacks.runOnDecodingError(ctx, elementRaw, err)

		return NewResponseError(ErrInvalidRequest.WithData(err.Error()))
	}

	if batch {
		return rp.dispatch(ctx, element.request(bytes.Clone(element.bytes(raw, 0)), element.start))
	}

	return rp.dispatch(ctx, element.request(raw, 0))
}

// Close closes the underlying transport when it supports closing.
func (rp *RPCServer) Close() error {
	if rp.packet != nil {
		return rp.packet.Close()
	}

	if rp.closeStream != nil {
		return rp.closeStream()
	}

	return nil
}

// exit reports the end of a bound server even if its context canceled before Run.
func (rp *RPCServer) exit(ctx context.Context, err error) error {
	err = errors.Join(err, ctx.Err(), rp.Close())
	rp.Callbacks.runOnExit(ctx, err)

	return err
}

// Run reads and processes requests until cancellation, a transport error, or a
// fatal stream error. Malformed input handling varies by transport: a stream
// syntax error gets a Parse Error reply and then serving stops (a frame cut short
// by EOF gets no reply), while a packet server's Parse Error and Message too large
// replies are best effort, skipped without a sender address, and serving continues.
// On cancellation, Run tries to interrupt a blocked stream Read by setting an
// immediate read deadline, or by closing a stream that supports Close and lacks
// either deadline method. If the read deadline setter fails, as on an [os.File]
// without poller support ([os.ErrNoDeadline]), the Read continues until the peer
// sends data or closes.
// Once Run observes that ctx is canceled, it discards what it reads without
// dispatching, replying, calling [Callbacks.OnDecodingError], or returning an
// error for malformed or oversized content; a stream frame cut short by EOF
// still returns an error matching [io.ErrUnexpectedEOF]. A message read just
// before a concurrent cancel may still be dispatched.
// WaitOnClose decides when shutdown cancels handlers. Run calls [Callbacks.OnExit]
// after cleanup.
func (rp *RPCServer) Run(ctx context.Context) error {
	return rp.run(ctx, nil)
}

func (rp *RPCServer) run(ctx context.Context, httpMessage *message) (err error) {
	var (
		wg                                sync.WaitGroup
		inFlight                          atomic.Int64
		interruptedRead, interruptedWrite bool
	)

	transportCtx, stopTransport := context.WithCancel(ctx)
	sctx, stopHandlers := context.WithCancel(context.WithValue(transportCtx, CtxRPCServer, rp))
	interrupted := make(chan struct{})
	stopInterrupt := context.AfterFunc(transportCtx, func() {
		interruptedRead, interruptedWrite = rp.interrupt(ctx)

		close(interrupted)
	})

	defer func() {
		if !rp.WaitOnClose {
			stopTransport()
		}

		wg.Wait()

		if !stopInterrupt() {
			<-interrupted
		}

		if rp.stream != nil && rp.closeStream == nil {
			rp.clearStreamDeadlines(interruptedRead, interruptedWrite)
		}

		stopHandlers()
		stopTransport()

		err = rp.exit(ctx, err)
	}()

	waitBeforeParseError := func() {
		// Give earlier frames a chance to reply before the terminal error
		// while still signaling shutdown to handlers.
		if !rp.WaitOnClose {
			stopHandlers()
		}

		wg.Wait()
	}

	handle := func(msg message) {
		if rp.NoRoutines {
			rp.runMessage(sctx, transportCtx, msg)
			return
		}

		// Count even without a limit, since one can be set while messages are in flight.
		inFlight.Add(1)
		wg.Go(func() {
			// Deferred because a handler can call runtime.Goexit.
			defer func() {
				inFlight.Add(-1)
				rp.wakeRun()
			}()

			rp.runMessage(sctx, transportCtx, msg)
		})
	}

	if err := sctx.Err(); err != nil {
		return err
	}

	if httpMessage != nil {
		handle(*httpMessage)

		return io.EOF
	}

	var next func() (message, error)

	if rp.packet != nil {
		size := rp.MaxMessageSize
		if size <= 0 {
			size = DefaultPacketBufferSize
		}

		buffer := make([]byte, size+1)
		next = func() (message, error) { return rp.readPacket(transportCtx, buffer) }
	} else {
		next = rp.streamNext(transportCtx)
	}

	for rp.awaitCapacity(sctx, &inFlight) {
		msg, err := next()

		// A Read can complete before the interrupt takes effect. Discarding
		// its content after cancellation also discards errors about that content.
		if ctxErr := sctx.Err(); ctxErr != nil {
			if rp.isContentError(err) {
				return ctxErr
			}

			return cmp.Or(err, ctxErr)
		}

		if err == nil {
			handle(msg)
			continue
		}

		if !rp.handleReadError(sctx, transportCtx, msg, err, waitBeforeParseError) {
			return err
		}
	}

	return sctx.Err()
}

func (rp *RPCServer) isContentError(err error) bool {
	if errors.Is(err, ErrJSONTooLarge) {
		return true
	}

	// A stream frame cut short by EOF means the peer went away, not bad content.
	if rp.packet == nil && errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}

	_, ok := errors.AsType[*jsontext.SyntacticError](err)

	return ok
}

func (rp *RPCServer) handleReadError(ctx, transportCtx context.Context, msg message, err error, waitBeforeParseError func()) bool {
	if !rp.isContentError(err) {
		return false
	}

	if errors.Is(err, ErrJSONTooLarge) {
		rp.sendResponse(ctx, transportCtx, NewResponseError(ErrMessageTooLarge), msg.from)
	} else {
		if rp.packet == nil {
			waitBeforeParseError()
		}

		rp.sendResponse(ctx, transportCtx, NewResponseError(ErrParseError.WithData(err.Error())), msg.from)
	}

	rp.Callbacks.runOnDecodingError(ctx, msg.raw, err)

	return rp.packet != nil
}
