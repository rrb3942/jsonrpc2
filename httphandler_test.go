package jsonrpc2

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const reqPingBody = `{"jsonrpc": "2.0", "method": "ping", "id": 1}`

// testHandler is a simple handler for testing purposes.
func testHandler(ctx context.Context, req *Request) (any, error) {
	switch req.Method {
	case "echo":
		var params []any
		if err := req.Params.Unmarshal(&params); err != nil {
			return nil, ErrInvalidParams.WithData(err.Error())
		}

		return params, nil
	case "ping":
		return "pong", nil
	case "error":
		return nil, NewError(123, "test error")
	case "notify":
		//nolint:nilnil //No response for notifications
		return nil, nil
	case "checkContext":
		httpReq, ok := ctx.Value(CtxHTTPRequest).(*http.Request)
		if !ok {
			return "context key not found", nil
		}

		return httpReq.Method, nil
	default:
		return nil, ErrMethodNotFound
	}
}

func TestNewHTTPHandler(t *testing.T) {
	h := NewHTTPHandler(NewFuncHandler(testHandler))
	require.NotNil(t, h)
	assert.NotNil(t, h.handler)
	assert.NotNil(t, h.NewEncoder) // Should default to jsonrpc2.NewEncoder
	assert.NotNil(t, h.NewDecoder) // Should default to jsonrpc2.NewDecoder
	assert.Zero(t, h.MaxBytes)
}

func TestHTTPHandler_ServeHTTP_SimpleRequest(t *testing.T) {
	handler := NewHTTPHandler(&funcHandler{funcHandle: testHandler})

	server := httptest.NewServer(handler)
	defer server.Close()

	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqPingBody))
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var rpcResp Response

	err = json.Unmarshal(bodyBytes, &rpcResp)
	require.NoError(t, err)

	assert.Equal(t, json.Number("1"), rpcResp.ID.value)
	assert.True(t, rpcResp.Error.IsZero())
	require.False(t, rpcResp.Result.IsZero())

	var result string

	err = rpcResp.Result.Unmarshal(&result)
	require.NoError(t, err)
	assert.Equal(t, "pong", result)
}

func TestHTTPHandler_ServeHTTP_BatchRequest(t *testing.T) {
	handler := NewHTTPHandler(NewFuncHandler(testHandler))

	server := httptest.NewServer(handler)
	defer server.Close()

	reqBody := `[
		{"jsonrpc": "2.0", "method": "ping", "id": 1},
		{"jsonrpc": "2.0", "method": "echo", "params": ["hello"], "id": 2}
	]`
	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqBody))
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var rpcResps []Response

	err = json.Unmarshal(bodyBytes, &rpcResps)
	require.NoError(t, err)
	require.Len(t, rpcResps, 2)

	// Response order might not be guaranteed, check both
	foundPing := false
	foundEcho := false

	for _, rpcResp := range rpcResps {
		assert.True(t, rpcResp.Error.IsZero())
		require.False(t, rpcResp.Result.IsZero())

		idNum, _ := rpcResp.ID.Number()
		switch idNum {
		case "1": // ping response
			var result string

			err = rpcResp.Result.Unmarshal(&result)
			require.NoError(t, err)
			assert.Equal(t, "pong", result)

			foundPing = true
		case "2": // echo response
			var result []string

			err = rpcResp.Result.Unmarshal(&result)
			require.NoError(t, err)
			assert.Equal(t, []string{"hello"}, result)

			foundEcho = true
		default:
			t.Fatalf("Unexpected response ID: %v", rpcResp.ID)
		}
	}

	assert.True(t, foundPing, "Did not find ping response")
	assert.True(t, foundEcho, "Did not find echo response")
}

func TestHTTPHandler_ServeHTTP_Notification(t *testing.T) {
	handler := NewHTTPHandler(NewFuncHandler(testHandler))

	server := httptest.NewServer(handler)
	defer server.Close()

	reqBody := `{"jsonrpc": "2.0", "method": "notify"}` // No ID means notification
	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqBody))
	require.NoError(t, err)

	defer resp.Body.Close()

	// Notifications should result in No Content
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)

	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Empty(t, bodyBytes)
}

func TestHTTPHandler_ServeHTTP_InvalidContentType(t *testing.T) {
	handler := NewHTTPHandler(NewFuncHandler(testHandler))

	server := httptest.NewServer(handler)
	defer server.Close()

	reqPingBody := `{"jsonrpc": "2.0", "method": "ping", "id": 1}`
	resp, err := http.Post(server.URL, "text/plain", strings.NewReader(reqPingBody)) // Invalid Content-Type
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusUnsupportedMediaType, resp.StatusCode)
}

func TestHTTPHandler_ServeHTTP_InvalidJSON(t *testing.T) {
	handler := NewHTTPHandler(NewFuncHandler(testHandler))

	server := httptest.NewServer(handler)
	defer server.Close()

	reqBody := `{"jsonrpc": "2.0", "method": "ping", "id": 1` // Missing closing brace
	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqBody))
	require.NoError(t, err)

	defer resp.Body.Close()

	// The server should still try to process and return a JSON-RPC error
	assert.Equal(t, http.StatusOK, resp.StatusCode) // Or potentially InternalServerError depending on exact failure point
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var rpcResp Response

	err = json.Unmarshal(bodyBytes, &rpcResp)
	require.NoError(t, err)

	assert.False(t, rpcResp.Error.IsZero())
	assert.True(t, rpcResp.Error.Is(ErrParseError)) // Or InvalidRequest
}

func TestHTTPHandler_ServeHTTP_HandlerError(t *testing.T) {
	handler := NewHTTPHandler(NewFuncHandler(testHandler))

	server := httptest.NewServer(handler)
	defer server.Close()

	reqBody := `{"jsonrpc": "2.0", "method": "error", "id": 1}`
	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqBody))
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var rpcResp Response

	err = json.Unmarshal(bodyBytes, &rpcResp)
	require.NoError(t, err)

	assert.Equal(t, json.Number("1"), rpcResp.ID.value)
	assert.True(t, rpcResp.Result.IsZero())
	require.False(t, rpcResp.Error.IsZero())
	assert.Equal(t, int64(123), rpcResp.Error.Code)
	assert.Equal(t, "test error", rpcResp.Error.Error())
}

func TestHTTPHandler_ServeHTTP_MaxBytes(t *testing.T) {
	handler := NewHTTPHandler(NewFuncHandler(testHandler))
	handler.MaxBytes = 10 // Set a small limit

	server := httptest.NewServer(handler)
	defer server.Close()

	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqPingBody))
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
}

func TestHTTPHandler_ServeHTTP_Binder(t *testing.T) {
	var boundServer *RPCServer

	var boundCtx context.Context

	binder := func(ctx context.Context, server *RPCServer, _ context.CancelCauseFunc) {
		boundServer = server
		boundCtx = ctx
		// Example: Add a specific callback via binder
		server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, e error) {
			t.Logf("Binder OnDecodingError called: %v", e)
		}
	}

	handler := NewHTTPHandler(NewFuncHandler(testHandler))
	handler.Binder = NewFuncBinder(binder) // Use NewFuncBinder adapter

	server := httptest.NewServer(handler)
	defer server.Close()

	// 1. Test successful request to ensure binder was called
	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqPingBody))
	require.NoError(t, err)
	resp.Body.Close() // Close immediately, just checking status and binder call
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotNil(t, boundServer, "Binder was not called")
	require.NotNil(t, boundCtx, "Binder was not called")
	assert.NotNil(t, boundServer.Callbacks.OnDecodingError, "Callback set by binder is nil")

	// Check context value set by HTTPHandler
	httpReqFromCtx, ok := boundCtx.Value(CtxHTTPRequest).(*http.Request)
	require.True(t, ok, "CtxHTTPRequest not found in context passed to Binder")
	assert.Equal(t, http.MethodPost, httpReqFromCtx.Method) // Check if it's the correct request

	// 2. Test if binder-set callback works (trigger decoding error)
	reqBodyInvalid := `{"jsonrpc": "2.0", `
	resp, err = http.Post(server.URL, "application/json", strings.NewReader(reqBodyInvalid))
	require.NoError(t, err)

	defer resp.Body.Close()
	// Expecting OK status because the server handles the error and returns a JSON-RPC error response
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	// We can't easily assert that the specific log line appeared without more complex test setup,
	// but we know the callback was set. If the test passes, it implies the binder logic ran.
}

func TestHTTPHandler_ServeHTTP_ContextPropagation(t *testing.T) {
	handler := NewHTTPHandler(NewFuncHandler(testHandler))

	server := httptest.NewServer(handler)
	defer server.Close()

	reqBody := `{"jsonrpc": "2.0", "method": "checkContext", "id": 1}`
	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqBody))
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var rpcResp Response

	err = json.Unmarshal(bodyBytes, &rpcResp)
	require.NoError(t, err)

	assert.True(t, rpcResp.Error.IsZero())

	var result string

	err = rpcResp.Result.Unmarshal(&result)
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, result) // Handler should return the HTTP method from context
}

// Helper to create a request and recorder for direct handler testing.
func executeRequest(t *testing.T, h http.Handler, method, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, path, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	return rr
}

func TestHTTPHandler_ServeHTTP_MethodNotAllowed(t *testing.T) {
	methods := []string{
		http.MethodGet,
		http.MethodPut,
		http.MethodDelete,
		http.MethodPatch,
		http.MethodHead,
		http.MethodOptions,
		"PROPFIND",
	}
	for _, method := range methods {
		t.Run(method, func(t *testing.T) {
			called := false
			handler := NewHTTPHandler(NewFuncHandler(func(_ context.Context, _ *Request) (any, error) {
				called = true
				return "pong", nil
			}))

			rr := executeRequest(t, handler, method, "/", "application/json", strings.NewReader(reqPingBody))

			assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
			assert.Equal(t, []string{"POST"}, rr.Header().Values("Allow"))
			assert.Empty(t, rr.Body.String())
			assert.False(t, called)
		})
	}
}

func TestHTTPHandler_ServeHTTP_MethodCheckedBeforeContentType(t *testing.T) {
	handler := NewHTTPHandler(NewFuncHandler(testHandler))

	rr := executeRequest(t, handler, http.MethodGet, "/", "", nil)

	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
	assert.Equal(t, "POST", rr.Header().Get("Allow"))
}

func TestHTTPHandler_ServeHTTP_DirectCall(t *testing.T) {
	handler := NewHTTPHandler(NewFuncHandler(testHandler))

	rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", strings.NewReader(reqPingBody))

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))

	var rpcResp Response

	err := json.Unmarshal(rr.Body.Bytes(), &rpcResp)
	require.NoError(t, err)

	assert.Equal(t, json.Number("1"), rpcResp.ID.value)
	assert.True(t, rpcResp.Error.IsZero())

	var result string

	err = rpcResp.Result.Unmarshal(&result)
	require.NoError(t, err)
	assert.Equal(t, "pong", result)
}

func TestHTTPHandler_ServeHTTP_InvalidRequestEnvelope(t *testing.T) {
	called := false
	handler := NewHTTPHandler(NewFuncHandler(func(context.Context, *Request) (any, error) {
		called = true
		return "pong", nil
	}))
	body := `{"jsonrpc":"2.0","Method":"ping"}`
	rr := executeRequest(t, handler, http.MethodPost, "/rpc", "application/json", strings.NewReader(body))
	assert.False(t, called, "ServeHTTP(%s) called handler", body)
	assert.Equal(t, http.StatusOK, rr.Code, "ServeHTTP(%s)", body)
	assert.JSONEq(t, `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request",`+
		`"data":"jsonrpc2: decoding error: incorrect case for request member name"},"id":null}`, rr.Body.String(), "ServeHTTP(%s)", body)
}

func TestHTTPHandler_ServeHTTP_BatchWithInvalidRequests(t *testing.T) {
	var methods []string

	handler := NewHTTPHandler(NewFuncHandler(func(_ context.Context, req *Request) (any, error) {
		methods = append(methods, req.Method)
		return "pong", nil
	}))
	body := `[
		{"jsonrpc":"2.0","method":"ping","id":1},
		{"method":"missing version","id":2},
		{"jsonrpc":"2.0","method":null},
		{"jsonrpc":"2.0","method":"notify"},
		{"jsonrpc":"2.0","method":"ping","id":3}
	]`
	rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", strings.NewReader(body))
	assert.Equal(t, http.StatusOK, rr.Code, "ServeHTTP(%s)", body)
	assert.Equal(t, []string{"ping", "notify", "ping"}, methods, "ServeHTTP(%s) dispatched methods", body)

	var responses []Response

	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &responses), "ServeHTTP(%s) response", body)
	require.Len(t, responses, 4, "ServeHTTP(%s) responses", body)

	for _, i := range []int{1, 2} {
		assert.True(t, responses[i].ID.IsNull(), "response %d ID", i)
		assert.ErrorIs(t, responses[i].Error, ErrInvalidRequest, "response %d", i)
	}

	assert.Equal(t, NewID(json.Number("1")), responses[0].ID)
	assert.Equal(t, NewID(json.Number("3")), responses[3].ID)
	assert.Equal(t, `"pong"`, string(responses[0].Result.RawMessage()))
	assert.Equal(t, `"pong"`, string(responses[3].Result.RawMessage()))
}

func TestHTTPHandler_ServeHTTP_NoBodyResponse(t *testing.T) {
	// Handler that returns nothing successfully (like a notification handler, but with an ID)
	nullHandler := func(_ context.Context, _ *Request) (any, error) {
		// Simulate successful processing but no result data to return
		// Note: Returning `nil, nil` for a request with an ID technically violates
		// JSON-RPC spec (should have `result: null`), but we test how the HTTP handler deals with it.
		// A more correct handler would return `NewResult(nil), nil`
		//nolint:nilnil //See above
		return nil, nil
	}

	handler := NewHTTPHandler(NewFuncHandler(nullHandler))

	server := httptest.NewServer(handler)
	defer server.Close()

	reqBody := `{"jsonrpc": "2.0", "method": "anything", "id": 1}`
	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqBody))
	require.NoError(t, err)

	defer resp.Body.Close()

	// Even if the handler returns nil result, a valid JSON-RPC response with "result": null should be formed.
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	// Expect `{"jsonrpc":"2.0","result":null,"id":1}`
	var rpcResp Response

	err = json.Unmarshal(bodyBytes, &rpcResp)
	require.NoError(t, err, "Response body: %s", string(bodyBytes))

	assert.Equal(t, json.Number("1"), rpcResp.ID.value)
	assert.True(t, rpcResp.Error.IsZero())
	// Check that result is explicitly null
	assert.Equal(t, `null`, string(rpcResp.Result.RawMessage()))
}

func TestHTTPHandler_ServeHTTP_EmptyBatchResponse(t *testing.T) {
	// Handler that handles notifications only
	notifyOnlyHandler := func(_ context.Context, req *Request) (any, error) {
		if req.IsNotification() {
			//nolint:nilnil //No response for notifications
			return nil, nil
		}

		return nil, ErrMethodNotFound // Error for non-notifications
	}

	handler := NewHTTPHandler(NewFuncHandler(notifyOnlyHandler))

	server := httptest.NewServer(handler)
	defer server.Close()

	// Batch containing only notifications
	reqBody := `[
		{"jsonrpc": "2.0", "method": "notify1"},
		{"jsonrpc": "2.0", "method": "notify2"}
	]`
	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqBody))
	require.NoError(t, err)

	defer resp.Body.Close()

	// If a batch request contains only notifications, the server MUST NOT return a response.
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Empty(t, bodyBytes)
}

func TestHTTPHandler_ServeHTTP_MixedBatchResponse(t *testing.T) {
	handler := NewHTTPHandler(NewFuncHandler(testHandler)) // Use standard test handler

	server := httptest.NewServer(handler)
	defer server.Close()

	// Batch containing a request and a notification
	reqBody := `[
		{"jsonrpc": "2.0", "method": "ping", "id": 123},
		{"jsonrpc": "2.0", "method": "notify"}
	]`
	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqBody))
	require.NoError(t, err)

	defer resp.Body.Close()

	// Response should contain only the response for the non-notification request
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	// Expecting a JSON array with a single response object
	var rpcResps []Response

	err = json.Unmarshal(bodyBytes, &rpcResps)
	require.NoError(t, err, "Failed to unmarshal response: %s", string(bodyBytes))
	require.Len(t, rpcResps, 1)

	// Check the single response object
	rpcResp := rpcResps[0]
	assert.Equal(t, json.Number("123"), rpcResp.ID.value)
	assert.True(t, rpcResp.Error.IsZero())

	var result string

	err = rpcResp.Result.Unmarshal(&result)
	require.NoError(t, err)
	assert.Equal(t, "pong", result)
}

// Custom encoder/decoder for testing injection.
type customEncoder struct {
	Encoder
	called bool
}

func (c *customEncoder) Encode(ctx context.Context, v any) error {
	c.called = true
	return c.Encoder.Encode(ctx, v)
}

type customDecoder struct {
	Decoder
	called bool
}

func (c *customDecoder) Decode(ctx context.Context, v any) error {
	c.called = true
	return c.Decoder.Decode(ctx, v)
}

func TestHTTPHandler_ServeHTTP_CustomEncoderDecoder(t *testing.T) {
	var enc *customEncoder

	var dec *customDecoder

	newEnc := func(w io.Writer) Encoder {
		enc = &customEncoder{Encoder: NewEncoder(w)}
		return enc
	}
	newDec := func(r io.Reader) Decoder {
		dec = &customDecoder{Decoder: NewDecoder(r)}
		return dec
	}

	handler := NewHTTPHandler(NewFuncHandler(testHandler))
	handler.NewEncoder = newEnc
	handler.NewDecoder = newDec

	server := httptest.NewServer(handler)
	defer server.Close()

	reqBody := `{"jsonrpc": "2.0", "method": "ping", "id": 1}`
	resp, err := http.Post(server.URL, "application/json", strings.NewReader(reqBody))
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotNil(t, enc, "Custom encoder func not called")
	require.NotNil(t, dec, "Custom decoder func not called")
	assert.True(t, enc.called, "Custom encoder Encode not called")
	// Note: Decode might be called multiple times depending on internal buffering or batch handling
	assert.True(t, dec.called, "Custom decoder Decode not called")

	// Verify response is still correct
	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var rpcResp Response

	err = json.Unmarshal(bodyBytes, &rpcResp)
	require.NoError(t, err)
	assert.Equal(t, json.Number("1"), rpcResp.ID.value)

	var result string

	err = rpcResp.Result.Unmarshal(&result)
	require.NoError(t, err)
	assert.Equal(t, "pong", result)
}
