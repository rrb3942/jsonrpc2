package jsonrpc2

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOversizedStreamResponse(t *testing.T) {
	dec := NewStreamDecoder(strings.NewReader(`{"jsonrpc":"2.0","method":"ping","id":1}`))
	dec.SetLimit(16)

	var output bytes.Buffer

	server := NewStreamServer(dec, NewEncoder(&output), NewFuncHandler(testHandler))

	var callbackErr error

	server.Callbacks.OnDecodingError = func(_ context.Context, _ json.RawMessage, err error) { callbackErr = err }
	err := server.Run(t.Context())
	assert.ErrorIs(t, err, ErrJSONTooLarge)
	assert.ErrorIs(t, callbackErr, ErrJSONTooLarge)
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"Message too large"}}`, output.String())
}

func TestOversizedTCPPool(t *testing.T) {
	const limit = 1 << 20

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)

		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}

			go func() {
				dec := NewStreamDecoder(conn)
				dec.SetLimit(limit)
				server := NewStreamServer(dec, NewEncoder(conn), NewFuncHandler(testHandler))
				_ = server.Run(context.Background())
			}()
		}
	}()

	defer func() { _ = ln.Close(); <-done }()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	for _, mode := range []string{"call", "batch", "raw"} {
		t.Run(mode, func(t *testing.T) {
			pool, err := NewClientPool(ctx, ClientPoolConfig{URI: "tcp:" + ln.Addr().String(), MaxSize: 1})
			require.NoError(t, err)

			defer pool.Close()

			params := NewParamsArray([]string{strings.Repeat("x", limit+limit/10)})
			req := NewRequestWithParams(int64(1), "ping", params)

			var resp *Response

			switch mode {
			case "call":
				resp, err = pool.Call(ctx, req)
			case "batch":
				var batch Batch[*Response]

				batch, err = pool.CallBatch(ctx, Batch[*Request]{req})
				require.NoError(t, err)
				require.Len(t, batch, 1)
				resp = batch[0]
			case "raw":
				var raw []byte

				raw, err = json.Marshal(req)
				require.NoError(t, err)
				resp, err = pool.CallRaw(ctx, RawRequest(raw))
			}

			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.True(t, resp.ID.IsNull())
			assert.ErrorIs(t, resp.Error, ErrMessageTooLarge)

			resp, err = pool.Call(ctx, NewRequestWithParams(int64(2), "ping", NewParamsArray([]string{strings.Repeat("x", limit-1024)})))
			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.False(t, resp.IsError())

			var result string
			require.NoError(t, resp.Result.Unmarshal(&result))
			assert.Equal(t, "pong", result)
		})
	}
}

func TestOversizedHTTPResponse(t *testing.T) {
	for _, mode := range []string{"decoder", "maxbytes"} {
		t.Run(mode, func(t *testing.T) {
			handler := NewHTTPHandler(NewFuncHandler(testHandler))
			if mode == "decoder" {
				handler.NewDecoder = func(r io.Reader) Decoder { dec := NewStreamDecoder(r); dec.SetLimit(64); return dec }
			} else {
				handler.MaxBytes = 64
			}

			server := httptest.NewServer(handler)
			defer server.Close()

			body := `{"jsonrpc":"2.0","method":"ping","id":1,"params":["` + strings.Repeat("x", 128) + `"]}`
			resp, err := http.Post(server.URL, "application/json", strings.NewReader(body))
			require.NoError(t, err)

			defer resp.Body.Close()

			assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
			data, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.JSONEq(t, `{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"Message too large"}}`, string(data))

			bridge := NewHTTPBridge(server.URL)

			client := NewTransportClient(bridge, bridge)
			defer client.Close()

			rpcResp, err := client.Call(t.Context(), NewRequestWithParams(int64(1), "ping", NewParamsArray([]string{strings.Repeat("x", 128)})))
			require.NoError(t, err)
			require.NotNil(t, rpcResp)
			assert.ErrorIs(t, rpcResp.Error, ErrMessageTooLarge)
		})
	}
}
