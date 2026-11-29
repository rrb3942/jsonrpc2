package jsonrpc2

import (
	"bytes"
	"context"
	"encoding/json"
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
//     MaxBytes and any configured decoder read limit bound the read. With neither
//     limit in place, the read is unbounded. Set MaxBytes for untrusted clients.
//     Read time can be bounded by [http.Server.ReadTimeout],
//     [http.ResponseController.SetReadDeadline], or a configured decoder idle timeout.
//   - Uses a per-request [RPCServer] configured for synchronous, serial processing,
//     with the configured NewDecoder, NewEncoder, MaxBatch, and RejectNotifications.
//   - Makes the [*http.Request] available through [CtxHTTPRequest] and lets the Binder
//     override server settings before processing.
type HTTPHandler struct {
	handler Handler // The core JSON-RPC request handler.

	// Binder allows optional binding of the RPC server lifecycle or context.
	// Can be set after creating the handler with NewHTTPHandler.
	Binder Binder

	// NewEncoder specifies the function to create a JSON encoder for responses.
	// Defaults to the package-level jsonrpc2.NewEncoder.
	// Can be set after creating the handler with NewHTTPHandler.
	NewEncoder NewEncoderFunc

	// NewDecoder specifies the function to create a JSON decoder for requests.
	// Defaults to the package-level jsonrpc2.NewDecoder.
	// Can be set after creating the handler with NewHTTPHandler.
	NewDecoder NewDecoderFunc

	// MaxBytes specifies the maximum number of bytes to read from the request body.
	// If 0 or less, no limit is enforced by this handler (http.MaxBytesReader is not used).
	// Can be set after creating the handler with NewHTTPHandler.
	MaxBytes int64

	// MaxBatch is copied to [RPCServer.MaxBatch] before binding.
	MaxBatch int

	// RejectNotifications is copied to [RPCServer.RejectNotifications] before binding.
	RejectNotifications bool
}

// NewHTTPHandler creates a new [*HTTPHandler] that wraps the provided jsonrpc2 [Handler].
// It uses the default package-level [NewEncoder] and [NewDecoder] functions.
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
	return &HTTPHandler{handler: handler, NewEncoder: NewEncoder, NewDecoder: NewDecoder}
}

// ServeHTTP processes an incoming HTTP request, expecting it to be a JSON-RPC 2.0 call.
// It implements the [net/http.Handler] interface.
//
// The method performs the following steps:
//  1. Rejects any method other than POST with 405 Method Not Allowed and an "Allow: POST" header.
//  2. Requires an application/json Content-Type. If charset is present, it must be UTF-8
//     (case-insensitive). Other parameters are ignored. An invalid or missing type yields 415.
//  3. Sets the response Content-Type to application/json.
//  4. Adds the HTTP request to the context using [CtxHTTPRequest] and decodes the body using
//     NewDecoder, applying MaxBytes if positive. Exceeding either read limit yields 413
//     with a JSON-RPC Message too large error. Other body read failures yield 400 with no body.
//  5. Requires a single JSON value followed by EOF. An empty, malformed, or multi-value body
//     yields 200 with a JSON-RPC Parse error, without dispatching any calls.
//  6. Creates an [RPCServer] over the validated value and the configured encoder. The server runs
//     synchronously with serial batches and waits for processing to finish on close.
//  7. Copies MaxBatch and RejectNotifications onto the server, then calls the Binder if set.
//     If the Binder's context is canceled when Bind returns, responds with 500 and no body.
//  8. Runs the RPCServer. EOF is ignored. [ErrJSONTooLarge] yields 413 with a JSON-RPC
//     Message too large error. Other errors yield 500.
//  9. Writes the buffered JSON-RPC response, or returns 204 if no response was generated.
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

	body := req.Body
	if h.MaxBytes > 0 {
		body = http.MaxBytesReader(resp, body, h.MaxBytes)
	}

	sctx, stop := context.WithCancelCause(context.WithValue(req.Context(), CtxHTTPRequest, req))
	defer stop(nil)

	dec := &oneShotDecoder{Decoder: h.NewDecoder(body)}

	var extra json.RawMessage

	// Require EOF before the RPCServer can dispatch the leading value.
	if !checkHTTPDecode(resp, dec.Decoder.Decode(sctx, &dec.raw), false) ||
		!checkHTTPDecode(resp, dec.Decoder.Decode(sctx, &extra), true) {
		_ = dec.Close()

		return
	}

	var buffer bytes.Buffer

	rpcServer := NewStreamServer(dec, h.NewEncoder(&buffer), h.handler)
	rpcServer.NoRoutines = true
	rpcServer.SerialBatch = true
	rpcServer.WaitOnClose = true
	rpcServer.MaxBatch = h.MaxBatch
	rpcServer.RejectNotifications = h.RejectNotifications

	if h.Binder != nil {
		h.Binder.Bind(sctx, rpcServer, stop)

		if sctx.Err() != nil {
			_ = rpcServer.Close()

			resp.WriteHeader(http.StatusInternalServerError)

			return
		}
	}

	if err := rpcServer.Run(sctx); err != nil && !errors.Is(err, io.EOF) {
		if errors.Is(err, ErrJSONTooLarge) {
			writeHTTPRPCError(resp, http.StatusRequestEntityTooLarge, ErrMessageTooLarge)
		} else {
			resp.WriteHeader(http.StatusInternalServerError)
		}

		return
	}

	if buffer.Len() > 0 {
		_, _ = buffer.WriteTo(resp)
	} else {
		resp.WriteHeader(http.StatusNoContent)
	}
}

// checkHTTPDecode writes a rejection when the decoder does not return the
// expected value or EOF. Size errors take precedence over joined EOF errors.
func checkHTTPDecode(resp http.ResponseWriter, err error, wantEOF bool) bool {
	if errors.Is(err, ErrJSONTooLarge) || isMaxBytesError(err) {
		writeHTTPRPCError(resp, http.StatusRequestEntityTooLarge, ErrMessageTooLarge)
		return false
	}

	if (wantEOF && errors.Is(err, io.EOF)) || (!wantEOF && err == nil) {
		return true
	}

	_, syntaxError := errors.AsType[*json.SyntaxError](err)
	if err == nil || syntaxError || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		writeHTTPRPCError(resp, http.StatusOK, ErrParseError)
	} else {
		resp.WriteHeader(http.StatusBadRequest)
	}

	return false
}

// oneShotDecoder feeds the validated value to RPCServer and retains the
// configured decoder's Unmarshal behavior for individual requests.
type oneShotDecoder struct {
	Decoder
	raw json.RawMessage
}

func (d *oneShotDecoder) Decode(_ context.Context, v any) error {
	if d.raw == nil {
		return io.EOF
	}

	raw := d.raw
	d.raw = nil

	if target, ok := v.(*json.RawMessage); ok {
		*target = raw
		return nil
	}

	return d.Unmarshal(raw, v)
}

func (d *oneShotDecoder) Close() error {
	if closer, ok := d.Decoder.(io.Closer); ok {
		return closer.Close()
	}

	return nil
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

	if buf, err := Marshal(NewResponseError(rpcErr)); err == nil {
		_, _ = resp.Write(buf)
	}
}

func isMaxBytesError(err error) bool {
	_, ok := errors.AsType[*http.MaxBytesError](err)
	return ok
}
