package jsonrpc2

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
)

// HTTPHandler adapts a jsonrpc2 [Handler] to the standard [net/http.Handler] interface.
// It allows serving JSON-RPC 2.0 requests over HTTP.
//
// Create instances using [NewHTTPHandler]. The handler:
//   - Accepts POST with an application/json media type and an optional UTF-8 charset.
//     Other media type parameters are ignored.
//   - Reads through EOF to verify a single JSON value before dispatch.
//     MaxBytes bounds the whole body when positive.
//     Read time can be bounded by [http.Server.ReadTimeout] or
//     [http.ResponseController.SetReadDeadline].
//   - Uses a per-request [RPCServer] configured for synchronous, serial processing,
//     with the configured MaxBatch and RejectNotifications policies.
//   - Makes the [*http.Request] available through [CtxHTTPRequest] and lets the Binder
//     override server settings before processing.
type HTTPHandler struct {
	handler Handler // The core JSON-RPC request handler.

	// Binder allows optional binding of the RPC server lifecycle or context.
	// Can be set after creating the handler with NewHTTPHandler.
	Binder Binder

	// MaxBytes is the maximum accepted request-body size in bytes; a nonpositive
	// value disables the limit.
	// Can be set after creating the handler with NewHTTPHandler.
	MaxBytes int64

	// MaxBatch is copied to [RPCServer.MaxBatch] before binding. A larger batch gets
	// a single [ErrMessageTooLarge] reply with status 200. The limit is enforced while
	// scanning, so elements past a positive limit are not recorded. With no limit,
	// per-batch memory and work grow with the element count. Set MaxBatch here to bound
	// how many elements the first scan records, since a Binder-only limit applies on the rescan.
	MaxBatch int

	// RejectNotifications is copied to [RPCServer.RejectNotifications] before binding.
	RejectNotifications bool
}

// NewHTTPHandler creates a new [*HTTPHandler] that wraps the provided jsonrpc2 [Handler].
//
// Example:
//
//	mux := jsonrpc2.NewMethodMux()
//	mux.RegisterFunc("echo", func(ctx context.Context, req *jsonrpc2.Request) (any, error) {
//	    return req.Params, nil
//	})
//	httpHandler := jsonrpc2.NewHTTPHandler(mux)
//	http.Handle("/rpc", httpHandler)
//	log.Fatal(http.ListenAndServe(":8080", nil))
func NewHTTPHandler(handler Handler) *HTTPHandler {
	return &HTTPHandler{handler: handler}
}

// ServeHTTP processes an incoming HTTP request, expecting it to be a JSON-RPC 2.0 call.
// It implements the [net/http.Handler] interface.
//
// The method performs the following steps:
//  1. Rejects any method other than POST with 405 Method Not Allowed and an "Allow: POST" header.
//  2. Requires an application/json Content-Type. If charset is present, it must be UTF-8
//     (case-insensitive). Other parameters are ignored. An invalid or missing type yields 415.
//  3. Sets the response Content-Type to application/json.
//  4. Reads the whole body with MaxBytes if positive. Exceeding the limit yields 413
//     with a JSON-RPC Message too large error. A cut-short body yields 200
//     with a JSON-RPC Parse Error. Other body read failures yield 400.
//  5. Requires a single JSON value followed by EOF. Empty, malformed and multi-value
//     bodies yield 200 with a JSON-RPC Parse Error, before binding or dispatch.
//  6. Configures an [RPCServer] to process the validated value in a serial batch.
//  7. Copies MaxBatch and RejectNotifications onto the server, then calls the Binder if set.
//     If the Binder's context is canceled when Bind returns, responds with 500 and no body.
//     If the Binder changed MaxBatch, rescans the body with the new limit.
//  8. Runs the RPCServer and writes the buffered JSON-RPC response, or returns 204
//     if no response was generated. A batch over MaxBatch yields 200 with a JSON-RPC
//     Message too large error.
func (h *HTTPHandler) ServeHTTP(resp http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		resp.Header().Set("Allow", http.MethodPost)
		resp.WriteHeader(http.StatusMethodNotAllowed)

		return
	}

	if !isJSONMediaType(req.Header.Get("Content-Type")) {
		resp.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}

	resp.Header().Set("Content-Type", "application/json")

	sctx, stop := context.WithCancelCause(context.WithValue(req.Context(), CtxHTTPRequest, req))
	defer stop(nil)

	defer func() { _ = req.Body.Close() }()

	body := req.Body
	if h.MaxBytes > 0 {
		body = http.MaxBytesReader(resp, body, h.MaxBytes)
	}

	raw, err := readBody(body, req.ContentLength, h.MaxBytes)
	if err != nil {
		switch {
		case isMaxBytesError(err):
			writeHTTPRPCError(resp, http.StatusRequestEntityTooLarge, ErrMessageTooLarge)
		case errors.Is(err, io.ErrUnexpectedEOF):
			writeHTTPRPCError(resp, http.StatusOK, ErrParseError)
		default:
			resp.WriteHeader(http.StatusBadRequest)
		}

		return
	}

	if int64(len(raw)) < req.ContentLength {
		writeHTTPRPCError(resp, http.StatusOK, ErrParseError)

		return
	}

	msg, err := scan(raw, nil, h.MaxBatch)
	if err != nil {
		writeHTTPRPCError(resp, http.StatusOK, ErrParseError)
		return
	}

	rpcServer := &RPCServer{Handler: h.handler, Callbacks: Callbacks{OnHandlerPanic: DefaultOnHandlerPanic}}
	rpcServer.NoRoutines = true
	rpcServer.SerialBatch = true
	rpcServer.WaitOnClose = true
	rpcServer.MaxBatch = h.MaxBatch
	rpcServer.RejectNotifications = h.RejectNotifications

	if h.Binder != nil {
		h.Binder.Bind(sctx, rpcServer, stop)

		if sctx.Err() != nil {
			_ = rpcServer.exit(sctx, nil)

			resp.WriteHeader(http.StatusInternalServerError)

			return
		}
	}

	// The Binder may change MaxBatch after the scan.
	if rpcServer.MaxBatch != h.MaxBatch {
		if msg, err = scan(raw, nil, rpcServer.MaxBatch); err != nil {
			writeHTTPRPCError(resp, http.StatusOK, ErrParseError)
			return
		}
	}

	_ = rpcServer.run(sctx, &msg)

	if len(rpcServer.responseBuf) > 0 {
		_, _ = resp.Write(rpcServer.responseBuf)
	} else {
		resp.WriteHeader(http.StatusNoContent)
	}
}

func isJSONMediaType(value string) bool {
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil || mediaType != "application/json" {
		return false
	}

	charset, present := params["charset"]

	return !present || strings.EqualFold(charset, "utf-8")
}

func writeHTTPRPCError(resp http.ResponseWriter, status int, rpcErr error) {
	resp.WriteHeader(status)

	if buf, err := appendResponse(nil, NewResponseError(rpcErr)); err == nil {
		_, _ = resp.Write(buf)
	}
}

func isMaxBytesError(err error) bool {
	_, ok := errors.AsType[*http.MaxBytesError](err)
	return ok
}
