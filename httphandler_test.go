package jsonrpc2

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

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

func TestHTTPHandler_ServeHTTP_ContentType(t *testing.T) {
	for _, tc := range []struct {
		name        string
		contentType string
		accepted    bool
	}{
		{name: "bare", contentType: "application/json", accepted: true},
		{name: "utf8", contentType: "application/json; charset=utf-8", accepted: true},
		{name: "mixed case", contentType: "Application/JSON; charset=UTF-8", accepted: true},
		{name: "other parameter", contentType: "application/json; profile=rpc", accepted: true},
		{name: "latin1", contentType: "application/json; charset=latin1"},
		{name: "empty charset", contentType: `application/json; charset=""`},
		{name: "plain text", contentType: "text/plain"},
		{name: "missing"},
		{name: "garbage", contentType: ";;;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32

			handler := NewHTTPHandler(countingPingHandler(&calls))
			rr := executeRequest(t, handler, http.MethodPost, "/", tc.contentType, strings.NewReader(reqPingBody))

			if tc.accepted {
				assert.Equal(t, http.StatusOK, rr.Code, "ServeHTTP with %q", tc.contentType)
				assert.EqualValues(t, 1, calls.Load(), "dispatch count with %q", tc.contentType)
			} else {
				assert.Equal(t, http.StatusUnsupportedMediaType, rr.Code, "ServeHTTP with %q", tc.contentType)
				assert.Empty(t, rr.Body.String(), "response body with %q", tc.contentType)
				assert.Zero(t, calls.Load(), "dispatch count with %q", tc.contentType)
			}
		})
	}
}

func TestHTTPHandler_ServeHTTP_InvalidJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "empty"},
		{name: "whitespace", body: " \t\n"},
		{name: "truncated", body: `{"jsonrpc": "2.0", "method": "ping", "id": 1`},
		{name: "malformed", body: `{"jsonrpc":}`},
		{name: "concatenated", body: reqPingBody + reqPingBody},
		{name: "trailing garbage", body: reqPingBody + "xyz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32

			handler := NewHTTPHandler(countingPingHandler(&calls))
			handler.Binder = NewFuncBinder(func(context.Context, *RPCServer, context.CancelCauseFunc) {
				t.Error("bound malformed request")
			})
			rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", strings.NewReader(tc.body))
			assert.Equal(t, http.StatusOK, rr.Code, "ServeHTTP(%q)", tc.body)
			assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
			assert.JSONEq(t, parseErrorReply, rr.Body.String())
			assert.Zero(t, calls.Load(), "dispatch count for %q", tc.body)
		})
	}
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
	var calls atomic.Int32

	handler := NewHTTPHandler(countingPingHandler(&calls))
	handler.MaxBytes = int64(len(reqPingBody))
	body := reqPingBody + " "
	rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", strings.NewReader(body))

	assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"Message too large"}}`, rr.Body.String())
	assert.Zero(t, calls.Load(), "dispatch count for oversized body with a complete call")
}

func TestHTTPHandler_ServeHTTP_MaxBytesClosesConnection(t *testing.T) {
	var calls atomic.Int32

	handler := NewHTTPHandler(countingPingHandler(&calls))
	handler.MaxBytes = int64(len(reqPingBody))

	server := httptest.NewServer(handler)
	defer server.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader(reqPingBody+" "))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := server.Client().Do(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	assert.True(t, resp.Close, "oversized request must close the connection")
	assert.Zero(t, calls.Load())
}

type countingWhitespaceReader struct {
	bytesRead int64
}

func (r *countingWhitespaceReader) Read(p []byte) (int, error) {
	// Stop a regression from hanging the test if the body limit is bypassed.
	if r.bytesRead >= 4096 {
		return 0, errors.New("handler did not stop reading")
	}

	for i := range p {
		p[i] = ' '
	}

	r.bytesRead += int64(len(p))

	return len(p), nil
}

func TestHTTPHandler_ServeHTTP_SingleBudgetBoundsRead(t *testing.T) {
	const limit = 64

	for _, tc := range []struct {
		name   string
		prefix string
	}{
		{name: "value"},
		{name: "EOF check", prefix: reqPingBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32

			handler := NewHTTPHandler(countingPingHandler(&calls))
			handler.MaxBytes = limit

			whitespace := new(countingWhitespaceReader)
			body := io.MultiReader(strings.NewReader(tc.prefix), whitespace)
			rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", body)

			assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)
			assert.JSONEq(t, `{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"Message too large"}}`, rr.Body.String())
			assert.Zero(t, calls.Load())

			assert.EqualValues(t, limit+1, int64(len(tc.prefix))+whitespace.bytesRead)
		})
	}
}

func TestHTTPHandler_ServeHTTP_BodyReadError(t *testing.T) {
	var calls atomic.Int32

	handler := NewHTTPHandler(countingPingHandler(&calls))
	body := io.MultiReader(strings.NewReader(reqPingBody), iotest.ErrReader(errors.New("body read failed")))
	rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", body)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Empty(t, rr.Body.String())
	assert.Zero(t, calls.Load(), "dispatch count after body read error")
}

func TestHTTPHandler_ServeHTTP_Binder(t *testing.T) {
	var boundServer *RPCServer

	var boundCtx context.Context

	bindCalls := 0
	binder := func(ctx context.Context, server *RPCServer, _ context.CancelCauseFunc) {
		bindCalls++
		boundServer = server
		boundCtx = ctx
		server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, e error) {
			t.Logf("Binder OnDecodingError called: %v", e)
		}
	}

	handler := NewHTTPHandler(NewFuncHandler(testHandler))
	handler.Binder = NewFuncBinder(binder)

	rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", strings.NewReader(reqPingBody))
	assert.Equal(t, http.StatusOK, rr.Code)
	require.NotNil(t, boundServer, "Binder was not called")
	require.NotNil(t, boundCtx, "Binder was not called")
	assert.NotNil(t, boundServer.Callbacks.OnDecodingError, "Callback set by binder is nil")
	assert.Equal(t, 1, bindCalls)

	httpReqFromCtx, ok := boundCtx.Value(CtxHTTPRequest).(*http.Request)
	require.True(t, ok, "CtxHTTPRequest not found in context passed to Binder")
	assert.Equal(t, http.MethodPost, httpReqFromCtx.Method)

	reqBodyInvalid := `{"jsonrpc": "2.0", `
	rr = executeRequest(t, handler, http.MethodPost, "/", "application/json", strings.NewReader(reqBodyInvalid))
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, parseErrorReply, rr.Body.String())
	assert.Equal(t, 1, bindCalls, "invalid body must not reach the Binder")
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
		`"data":"jsonrpc2: decoding error: request requires a method string"},"id":null}`, rr.Body.String(), "ServeHTTP(%s)", body)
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

func TestHTTPHandler_ServeHTTP_ResponseFraming(t *testing.T) {
	handler := NewHTTPHandler(NewFuncHandler(testHandler))
	rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", strings.NewReader(reqPingBody))
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, `{"jsonrpc":"2.0","result":"pong","id":1}`, rr.Body.String())

	var rpcResp Response

	err := json.Unmarshal(rr.Body.Bytes(), &rpcResp)
	require.NoError(t, err)
	assert.Equal(t, json.Number("1"), rpcResp.ID.value)

	var result string

	err = rpcResp.Result.Unmarshal(&result)
	require.NoError(t, err)
	assert.Equal(t, "pong", result)
}

const (
	pingNotification          = `{"jsonrpc":"2.0","method":"ping"}`
	pingReply                 = `{"jsonrpc":"2.0","id":1,"result":"pong"}`
	parseErrorReply           = `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`
	pingReply2                = `{"jsonrpc":"2.0","id":2,"result":"pong"}`
	pingRequest2              = `{"jsonrpc":"2.0","method":"ping","id":2}`
	twoPingRequests           = "[" + reqPingBody + "," + pingRequest2 + "]"
	batchLimitReply           = `{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"Message too large","data":"batch exceeds the server's batch size limit"}}`
	notificationRejectedReply = `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request","data":"notifications are not accepted"}}`
	twoPingNotifications      = "[" + pingNotification + "," + pingNotification + "]"
)

const (
	mixedPingBatch      = "[" + reqPingBody + "," + pingNotification + "," + pingRequest2 + ",1]"
	mixedPingBatchReply = "[" + pingReply + "," + pingReply2 +
		`,{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request","data":"jsonrpc2: decoding error: malformed request object"}}]`
)

func countingPingHandler(calls *atomic.Int32) *funcHandler {
	return &funcHandler{funcHandle: func(context.Context, *Request) (any, error) {
		calls.Add(1)
		return "pong", nil
	}}
}

func TestHTTPHandler_ServeHTTP_MaxBatch(t *testing.T) {
	for _, tc := range []struct {
		name               string
		input              string
		wantBody           string
		maxBatch           int
		wantCalls          int32
		wantRefused        bool
		wantDecodingErrors int
	}{
		{name: "above limit", input: twoPingRequests, maxBatch: 1, wantBody: batchLimitReply, wantDecodingErrors: 1, wantRefused: true},
		{name: "at limit", input: twoPingRequests, maxBatch: 2, wantCalls: 2, wantBody: "[" + pingReply + "," + pingReply2 + "]"},
		{name: "mixed batch at limit", input: mixedPingBatch, maxBatch: 4, wantCalls: 3, wantBody: mixedPingBatchReply, wantDecodingErrors: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32

			handler := NewHTTPHandler(countingPingHandler(&calls))
			handler.MaxBatch = tc.maxBatch

			decodeErrors := 0
			handler.Binder = NewFuncBinder(func(_ context.Context, rpc *RPCServer, _ context.CancelCauseFunc) {
				rpc.Callbacks.OnDecodingError = func(_ context.Context, raw json.RawMessage, err error) {
					decodeErrors++

					if tc.wantRefused {
						assert.ErrorIs(t, err, ErrBatchTooLarge, "OnDecodingError error for %s", tc.input)
						assert.Equal(t, tc.input, string(raw), "OnDecodingError raw")
					}
				}
			})

			rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", strings.NewReader(tc.input))
			assert.Equal(t, http.StatusOK, rr.Code)
			assert.JSONEq(t, tc.wantBody, rr.Body.String())
			assert.Equal(t, tc.wantCalls, calls.Load())
			assert.Equal(t, tc.wantDecodingErrors, decodeErrors, "OnDecodingError calls")
		})
	}
}

func TestHTTPHandler_ServeHTTP_BinderLowersMaxBatch(t *testing.T) {
	var calls atomic.Int32

	handler := NewHTTPHandler(countingPingHandler(&calls))
	handler.MaxBatch = 2

	var callbackErrors []error

	handler.Binder = NewFuncBinder(func(_ context.Context, rpc *RPCServer, _ context.CancelCauseFunc) {
		assert.Equal(t, 2, rpc.MaxBatch, "batch limit before binding")
		rpc.MaxBatch = 1
		rpc.Callbacks.OnDecodingError = func(_ context.Context, raw json.RawMessage, err error) {
			assert.Equal(t, twoPingRequests, string(raw), "OnDecodingError raw")

			callbackErrors = append(callbackErrors, err)
		}
	})

	rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", strings.NewReader(twoPingRequests))
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, batchLimitReply, rr.Body.String())
	assert.Zero(t, calls.Load(), "handler calls for a batch above the Binder's limit")
	require.Len(t, callbackErrors, 1, "OnDecodingError calls")
	assert.ErrorIs(t, callbackErrors[0], ErrBatchTooLarge, "OnDecodingError error")
}

func TestHTTPHandler_ServeHTTP_RejectNotifications(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		wantBody  string
		wantCalls int32
	}{
		{name: "single", body: pingNotification, wantBody: notificationRejectedReply},
		{
			name:      "mixed",
			body:      "[" + reqPingBody + "," + pingNotification + "," + pingRequest2 + "]",
			wantCalls: 2,
			wantBody:  "[" + pingReply + "," + notificationRejectedReply + "," + pingReply2 + "]",
		},
		{
			name:      "explicit null ID",
			body:      `{"jsonrpc":"2.0","method":"ping","id":null}`,
			wantCalls: 1,
			wantBody:  `{"jsonrpc":"2.0","id":null,"result":"pong"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32

			handler := NewHTTPHandler(countingPingHandler(&calls))
			handler.RejectNotifications = true
			rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", strings.NewReader(tc.body))
			assert.Equal(t, http.StatusOK, rr.Code)
			assert.JSONEq(t, tc.wantBody, rr.Body.String())
			assert.Equal(t, tc.wantCalls, calls.Load())
		})
	}
}

func TestHTTPHandler_ServeHTTP_BinderOverridesPolicies(t *testing.T) {
	var calls atomic.Int32

	handler := NewHTTPHandler(countingPingHandler(&calls))
	handler.MaxBatch = 1
	handler.RejectNotifications = true
	handler.Binder = NewFuncBinder(func(_ context.Context, rpc *RPCServer, _ context.CancelCauseFunc) {
		assert.Equal(t, 1, rpc.MaxBatch)
		assert.True(t, rpc.RejectNotifications)
		rpc.MaxBatch = 2
		rpc.RejectNotifications = false
	})

	body := "[" + reqPingBody + "," + pingNotification + "]"
	rr := executeRequest(t, handler, http.MethodPost, "/", "application/json", strings.NewReader(body))

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, "["+pingReply+"]", rr.Body.String())
	assert.EqualValues(t, 2, calls.Load())
}

func TestHTTPHandler_ServeHTTP_BindOnExit(t *testing.T) {
	for _, tc := range []struct {
		wantErr          error
		name             string
		wantStatus       int
		wantCalls        int32
		cancelBefore     bool
		cancelDuringBind bool
		binderStop       bool
	}{
		{
			name:             "parent canceled during Bind",
			cancelDuringBind: true,
			wantStatus:       http.StatusInternalServerError,
			wantErr:          context.Canceled,
		},
		{
			name:       "Binder calls stop",
			binderStop: true,
			wantStatus: http.StatusInternalServerError,
			wantErr:    context.Canceled,
		},
		{
			// The in-memory body still decodes and reaches Bind with a canceled context.
			name:         "context canceled before ServeHTTP",
			cancelBefore: true,
			wantStatus:   http.StatusInternalServerError,
			wantErr:      context.Canceled,
		},
		{name: "normal path", wantStatus: http.StatusOK, wantCalls: 1, wantErr: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32

			var binds, exits int

			var exitErr error

			parent, cancel := context.WithCancel(t.Context())
			defer cancel()

			handler := NewHTTPHandler(countingPingHandler(&calls))
			handler.Binder = NewFuncBinder(func(_ context.Context, rpc *RPCServer, stop context.CancelCauseFunc) {
				binds++
				rpc.Callbacks.OnExit = func(_ context.Context, err error) {
					exits++
					exitErr = err
				}

				if tc.cancelDuringBind {
					cancel()
				}

				if tc.binderStop {
					stop(errors.New("auth failed"))
				}
			})

			req := httptest.NewRequestWithContext(parent, http.MethodPost, "/", strings.NewReader(reqPingBody))
			req.Header.Set("Content-Type", "application/json")

			if tc.cancelBefore {
				cancel()
			}

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			assert.Equal(t, 1, binds, "ServeHTTP Bind calls")
			assert.Equal(t, 1, exits, "ServeHTTP OnExit calls")
			assert.EqualError(t, exitErr, tc.wantErr.Error(), "ServeHTTP OnExit error")
			assert.Equal(t, tc.wantStatus, rr.Code, "ServeHTTP status")
			assert.Equal(t, tc.wantCalls, calls.Load(), "ServeHTTP handler calls")

			if tc.wantStatus == http.StatusOK {
				assert.JSONEq(t, pingReply, rr.Body.String(), "ServeHTTP response body")
			} else {
				assert.Empty(t, rr.Body.String(), "ServeHTTP response body")
			}
		})
	}
}

type closeCountingBody struct {
	io.Reader
	closes int
}

func (b *closeCountingBody) Close() error {
	b.closes++
	return nil
}

func TestHTTPHandler_ServeHTTP_BodyClose(t *testing.T) {
	for _, tc := range []struct {
		eofErr     error
		name       string
		body       string
		wantBody   string
		wantStatus int
		wantCalls  int32
		stop       bool
	}{
		{name: "accepted", body: reqPingBody, wantStatus: http.StatusOK, wantCalls: 1},
		{name: "parse error", body: "{", wantStatus: http.StatusOK},
		{name: "two values", body: reqPingBody + pingRequest2, wantStatus: http.StatusOK, wantBody: parseErrorReply},
		{
			name:       "size error joined with EOF",
			body:       reqPingBody,
			eofErr:     errors.Join(&http.MaxBytesError{Limit: int64(len(reqPingBody))}, io.EOF),
			wantStatus: http.StatusRequestEntityTooLarge,
			wantBody:   `{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"Message too large"}}`,
		},
		{name: "Binder stop", body: reqPingBody, stop: true, wantStatus: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32

			handler := NewHTTPHandler(countingPingHandler(&calls))

			if tc.stop {
				handler.Binder = NewFuncBinder(func(_ context.Context, _ *RPCServer, stop context.CancelCauseFunc) {
					stop(errors.New("auth failed"))
				})
			}

			reader := io.Reader(strings.NewReader(tc.body))
			if tc.eofErr != nil {
				reader = io.MultiReader(reader, iotest.ErrReader(tc.eofErr))
			}

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
			req.Header.Set("Content-Type", "application/json")

			body := &closeCountingBody{Reader: reader}
			req.Body = body
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			assert.Equal(t, tc.wantStatus, rr.Code)
			assert.Equal(t, 1, body.closes, "request body Close calls")
			assert.Equal(t, tc.wantCalls, calls.Load(), "handler calls")

			if tc.wantBody != "" {
				assert.JSONEq(t, tc.wantBody, rr.Body.String())
			}
		})
	}
}

func TestHTTPHandler_ServeHTTP_BatchContextPropagation(t *testing.T) {
	for _, mode := range []string{"serial", "parallel"} {
		t.Run(mode, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(twoPingRequests))
			req.Header.Set("Content-Type", "application/json")

			var calls atomic.Int32

			handler := NewHTTPHandler(NewFuncHandler(func(ctx context.Context, rpcReq *Request) (any, error) {
				calls.Add(1)
				assert.Same(t, req, ctx.Value(CtxHTTPRequest), "HTTP context for batch element %v", rpcReq.ID)

				return "pong", nil
			}))
			if mode == "parallel" {
				handler.Binder = NewFuncBinder(func(_ context.Context, rpc *RPCServer, _ context.CancelCauseFunc) {
					rpc.SerialBatch = false
				})
			}

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			assert.Equal(t, http.StatusOK, rr.Code)
			assert.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestHTTPHandler_ServeHTTP_BatchContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	body := `[{"jsonrpc":"2.0","method":"cancel","id":1},{"jsonrpc":"2.0","method":"observe","id":2}]`
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	var observed atomic.Int32

	handler := NewHTTPHandler(NewFuncHandler(func(ctx context.Context, rpcReq *Request) (any, error) {
		if rpcReq.Method == "cancel" {
			assert.NoError(t, ctx.Err())
			cancel()
		} else {
			assert.ErrorIs(t, ctx.Err(), context.Canceled)
			observed.Add(1)
		}

		return "pong", nil
	}))
	handler.ServeHTTP(httptest.NewRecorder(), req)
	assert.EqualValues(t, 1, observed.Load())
}

func TestHTTPHandler_ServeHTTP_InvalidFirstValue(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "bracket", body: "]"},
		{name: "brace", body: "}"},
		{name: "after request", body: reqPingBody + "]"},
		{name: "null", body: "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32

			handler := NewHTTPHandler(countingPingHandler(&calls))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			assert.Equal(t, http.StatusOK, rr.Code, "status for %q", tc.body)
			assert.JSONEq(t, parseErrorReply, rr.Body.String(), "body for %q", tc.body)
			assert.Zero(t, calls.Load(), "handler calls for %q", tc.body)
		})
	}
}

func TestHTTPHandler_ServeHTTP_ContentLength(t *testing.T) {
	for _, tt := range []struct {
		name   string
		body   string
		want   string
		length int64
	}{
		{"unknown", reqPingBody, pingReply, -1},
		{"understated", reqPingBody, pingReply, 1},
		{"overstated", reqPingBody, parseErrorReply, int64(len(reqPingBody) + 1)},
		{"over one MiB", strings.Repeat(" ", (1<<20)+1) + reqPingBody, pingReply, (1 << 20) + 1 + int64(len(reqPingBody))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32

			binds := 0
			h := NewHTTPHandler(countingPingHandler(&calls))
			h.Binder = NewFuncBinder(func(context.Context, *RPCServer, context.CancelCauseFunc) { binds++ })

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			req.ContentLength = tt.length
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.JSONEq(t, tt.want, rec.Body.String())
			assert.False(t, strings.HasSuffix(rec.Body.String(), "\n"))

			wantCalls := 1
			if tt.want == parseErrorReply {
				wantCalls = 0
			}

			assert.Equal(t, wantCalls, binds)
			assert.EqualValues(t, wantCalls, calls.Load())
		})
	}
}

func TestHTTPHandler_ServeHTTP_UnexpectedEOF(t *testing.T) {
	h := NewHTTPHandler(NewFuncHandler(func(context.Context, *Request) (any, error) {
		t.Error("handler called for a cut-short body")
		return "unexpected", nil
	}))
	h.Binder = NewFuncBinder(func(context.Context, *RPCServer, context.CancelCauseFunc) {
		t.Error("binder called for a cut-short body")
	})

	rec := executeRequest(t, h, http.MethodPost, "/", "application/json", iotest.ErrReader(io.ErrUnexpectedEOF))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, parseErrorReply, rec.Body.String())
}
