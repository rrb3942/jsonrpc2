package jsonrpc2

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// TransportClient makes serialized JSON-RPC calls over a stream or HTTP.
// Use [NewTransportClientIO] or [DialTransport] to create one.
// Until Close, a stream write error or an unrecoverable read error is returned by later calls.
type TransportClient struct {
	stream      io.ReadWriter
	decoder     *jsontext.Decoder
	http        *httpTransport
	closeStream func() error
	streamErr   error
	requestBuf  []byte
	mu          sync.Mutex
	closed      bool
}

// NewTransportClientIO creates a JSON-RPC client over an established stream.
// Datagram connections accept replies up to [DefaultPacketBufferSize] bytes.
// An oversized reply returns [ErrJSONTooLarge] on this and later calls. Datagram
// replies arrive without matching IDs to requests, so a duplicate or stray
// datagram can be returned by a later call, as in v0.1.x.
func NewTransportClientIO(stream io.ReadWriter) *TransportClient {
	stream = wrapRecordStream(stream, true)

	client := &TransportClient{stream: stream, decoder: jsontext.NewDecoder(stream, wireJSONOptions)}
	if closer, ok := stream.(io.Closer); ok {
		client.closeStream = sync.OnceValue(closer.Close)
	}

	return client
}

func wrapRecordStream(stream io.ReadWriter, includeDatagrams bool) io.ReadWriter {
	if conn, ok := stream.(net.Conn); ok {
		if addr := conn.LocalAddr(); addr != nil {
			network := addr.Network()
			if network == unixpacketNetwork || (includeDatagrams && (strings.HasPrefix(network, udpNetwork) || network == unixgramNetwork)) {
				return &datagramStream{Conn: conn}
			}
		}
	}

	return stream
}

// datagramStream receives a whole datagram before serving the decoder's smaller reads.
type datagramStream struct {
	net.Conn
	pending []byte
	buffer  [DefaultPacketBufferSize + 1]byte
}

func (s *datagramStream) Read(dst []byte) (int, error) {
	if len(s.pending) == 0 {
		n, err := s.Conn.Read(s.buffer[:])
		if n == len(s.buffer) || isMsgSizeError(err) {
			return 0, ErrJSONTooLarge
		}

		if err != nil {
			return 0, err
		}

		s.pending = s.buffer[:n]
	}

	n := copy(dst, s.pending)
	s.pending = s.pending[n:]

	return n, nil
}

// Close releases the underlying connection or idle HTTP connections.
func (c *TransportClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil
	}

	c.closed = true
	if c.http != nil {
		c.http.client.CloseIdleConnections()
		return nil
	}

	if c.closeStream != nil {
		return c.closeStream()
	}

	return nil
}

func (c *TransportClient) call(ctx context.Context, rpc any, isNotify, batch bool, capacity int) (Batch[*Response], error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.streamErr != nil && !c.closed {
		return nil, c.streamErr
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if c.closed {
		return nil, io.EOF
	}

	if c.http != nil {
		// A RoundTripper may retain the body until it closes it asynchronously.
		raw, err := appendRequest(nil, rpc)
		if err != nil {
			return nil, err
		}

		return c.http.roundTrip(ctx, raw, isNotify, batch, capacity)
	}

	return c.callStream(ctx, rpc, isNotify, batch, capacity)
}

func (c *TransportClient) callStream(ctx context.Context, rpc any, isNotify, batch bool, capacity int) (_ Batch[*Response], err error) {
	raw, err := appendRequest(c.requestBuf[:0], rpc)
	if err != nil {
		return nil, err
	}

	raw = append(raw, '\n')
	c.requestBuf = raw

	if ctx.Done() != nil {
		finished := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			setTransportDeadline(c.stream, time.Now(), c.closeStream)
			close(finished)
		})

		defer func() {
			if !stop() {
				// Wait so the cancellation callback cannot set another deadline after we clear it.
				<-finished
				setTransportDeadline(c.stream, time.Time{}, nil)
			}

			if err != nil && ctx.Err() != nil {
				err = errors.Join(err, ctx.Err())
			}
		}()
	}

	recovered := false
	// Save the original error before the earlier defer joins the call's context error.
	defer func() {
		if err != nil && !recovered {
			c.streamErr = err
		}
	}()

	if _, writeErr := c.stream.Write(c.requestBuf); writeErr != nil || isNotify {
		return nil, writeErr
	}

	replies, err := readResponses(c.decoder, batch, capacity)
	if err != nil {
		recovered, err = finishResponseFrame(c.decoder, err)

		return nil, err
	}

	return replies, nil
}

func (c *TransportClient) callSingle(ctx context.Context, r any) (*Response, error) {
	replies, err := c.call(ctx, r, false, false, 0)
	if err != nil {
		return nil, err
	}

	return replies[0], nil
}

// Call sends a JSON-RPC request and waits for its response.
// It encodes the provided [*Request], sends it to the server, waits for the
// server's response, decodes it, and returns the resulting [*Response].
//
// Example:
//
//	client := jsonrpc2.NewTransportClientIO(conn) // Assume conn is an established io.ReadWriter
//	defer client.Close()
//	req := jsonrpc2.NewRequestWithParams(int64(1), "arith.add", jsonrpc2.NewParamsArray([]int{2, 3}))
//	resp, err := client.Call(context.Background(), req)
//	if err != nil {
//	    log.Fatalf("Call failed: %v", err)
//	}
//	if resp.IsError() {
//	    log.Fatalf("RPC Error: %v", resp.Error)
//	}
//	var result int
//	if err := resp.Result.Unmarshal(&result); err != nil {
//	    log.Fatalf("Failed to unmarshal result: %v", err)
//	}
//	fmt.Println("Result:", result) // Output: Result: 5
func (c *TransportClient) Call(ctx context.Context, r *Request) (*Response, error) {
	return c.callSingle(ctx, r)
}

// CallBatch sends a batch of requests ([Batch[*Request]]) and waits for the batch response.
// The server should respond with a JSON array containing [Response] objects, potentially
// out of order and possibly omitting responses for notifications included in the batch.
//
// If the server incorrectly responds with a single JSON object instead of an array,
// this method attempts to parse that single object as a [Response] and returns it
// wrapped in a [Batch] of length 1.
//
// Example:
//
//	req1 := jsonrpc2.NewRequest(int64(1), "method1")
//	req2 := jsonrpc2.NewRequest(int64(2), "method2")
//	batchReq := jsonrpc2.NewBatch[*jsonrpc2.Request](0)
//	batchReq.Add(req1, req2)
//
//	batchResp, err := client.CallBatch(context.Background(), batchReq)
//	if err != nil {
//	    log.Fatalf("CallBatch failed: %v", err)
//	}
//	// Process responses in batchResp, potentially using BatchCorrelate
//	jsonrpc2.BatchCorrelate(batchReq, batchResp, func(req *jsonrpc2.Request, res *jsonrpc2.Response) bool {
//	    // ... handle matched req/res pairs ...
//	    return true
//	})
func (c *TransportClient) CallBatch(ctx context.Context, r Batch[*Request]) (Batch[*Response], error) {
	return c.call(ctx, r, false, true, len(r))
}

// CallRaw sends a pre-encoded JSON-RPC request ([RawRequest]) and waits for its response.
// This is useful when the request payload is already available as raw JSON bytes.
// The bytes are preserved inside the transport framing and a nil payload is
// sent as null. It decodes the response into a [*Response] struct.
//
// Example:
//
//	rawJSON := `{"jsonrpc":"2.0","method":"echo","params":["hello"],"id":10}`
//	rawReq := jsonrpc2.RawRequest(rawJSON)
//	resp, err := client.CallRaw(context.Background(), rawReq)
//	// ... process response as in Call example ...
func (c *TransportClient) CallRaw(ctx context.Context, r RawRequest) (*Response, error) {
	return c.callSingle(ctx, json.RawMessage(r))
}

// CallWithTimeout is a convenience method that calls [TransportClient.Call] with a derived context
// that includes the specified `timeout`.
// See [TransportClient.Call] for more details.
func (c *TransportClient) CallWithTimeout(ctx context.Context, timeout time.Duration, r *Request) (*Response, error) {
	tctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()

	return c.Call(tctx, r)
}

// CallBatchWithTimeout is a convenience method that calls [TransportClient.CallBatch] with a derived context
// that includes the specified `timeout`.
// See [TransportClient.CallBatch] for more details.
func (c *TransportClient) CallBatchWithTimeout(ctx context.Context, timeout time.Duration, r Batch[*Request]) (Batch[*Response], error) {
	tctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()

	return c.CallBatch(tctx, r)
}

// CallRawWithTimeout is a convenience method that calls [TransportClient.CallRaw] with a derived context
// that includes the specified `timeout`.
// See [TransportClient.CallRaw] for more details.
func (c *TransportClient) CallRawWithTimeout(ctx context.Context, timeout time.Duration, r RawRequest) (*Response, error) {
	tctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()

	return c.CallRaw(tctx, r)
}

// Notify sends a JSON-RPC notification.
// It encodes the provided [*Notification] and sends it to the server. A stream
// notification returns after writing, without waiting for any response. An HTTP
// notification returns after the HTTP exchange completes and discards the RPC reply.
//
// Example:
//
//	notif := jsonrpc2.NewNotificationWithParams("logEvent", jsonrpc2.NewParamsObject(map[string]string{"level": "info", "message": "User logged in"}))
//	err := client.Notify(context.Background(), notif)
//	if err != nil {
//	    log.Printf("Notify failed: %v", err) // Log error, but don't expect a response error
//	}
//
// An oversized notification may cause the next call on a reused network connection
// to receive the server’s message-too-large error; use Call when exact attribution matters.
func (c *TransportClient) Notify(ctx context.Context, n *Notification) error {
	if _, err := c.call(ctx, n, true, false, 0); err != nil {
		return err
	}

	return nil
}

// NotifyBatch sends a batch of notifications ([Batch[*Notification]]).
// A stream batch returns after writing; an HTTP batch returns after the HTTP
// exchange completes. No RPC response is processed.
//
// Example:
//
//	notif1 := jsonrpc2.NewNotification("event1")
//	notif2 := jsonrpc2.NewNotification("event2")
//	batchNotif := jsonrpc2.NewBatch[*jsonrpc2.Notification](0)
//	batchNotif.Add(notif1, notif2)
//	err := client.NotifyBatch(context.Background(), batchNotif)
//	// ... handle potential send error ...
//
// An oversized notification may cause the next call on a reused network connection
// to receive the server’s message-too-large error; use Call when exact attribution matters.
func (c *TransportClient) NotifyBatch(ctx context.Context, n Batch[*Notification]) error {
	if _, err := c.call(ctx, n, true, false, 0); err != nil {
		return err
	}

	return nil
}

// NotifyRaw sends a pre-encoded JSON-RPC notification ([RawNotification]).
// It sends the raw JSON bytes to the server, returning after writing on a stream
// or after the HTTP exchange completes, which discards the RPC reply. The bytes
// are preserved inside the transport framing and a nil payload is sent as null.
//
// Example:
//
//	rawJSON := `{"jsonrpc":"2.0","method":"systemUpdate"}`
//	rawNotif := jsonrpc2.RawNotification(rawJSON)
//	err := client.NotifyRaw(context.Background(), rawNotif)
//	// ... handle potential send error ...
//
// An oversized notification may cause the next call on a reused network connection
// to receive the server’s message-too-large error; use Call when exact attribution matters.
func (c *TransportClient) NotifyRaw(ctx context.Context, n RawNotification) error {
	if _, err := c.call(ctx, json.RawMessage(n), true, false, 0); err != nil {
		return err
	}

	return nil
}

// NotifyWithTimeout is a convenience method that calls [TransportClient.Notify] with a derived context
// that includes the specified `timeout`.
// See [TransportClient.Notify] for more details.
func (c *TransportClient) NotifyWithTimeout(ctx context.Context, timeout time.Duration, n *Notification) error {
	tctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()

	return c.Notify(tctx, n)
}

// NotifyBatchWithTimeout is a convenience method that calls [TransportClient.NotifyBatch] with a derived context
// that includes the specified `timeout`.
// See [TransportClient.NotifyBatch] for more details.
func (c *TransportClient) NotifyBatchWithTimeout(ctx context.Context, timeout time.Duration, n Batch[*Notification]) error {
	tctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()

	return c.NotifyBatch(tctx, n)
}

// NotifyRawWithTimeout is a convenience method that calls [TransportClient.NotifyRaw] with a derived context
// that includes the specified `timeout`.
// See [TransportClient.NotifyRaw] for more details.
func (c *TransportClient) NotifyRawWithTimeout(ctx context.Context, timeout time.Duration, n RawNotification) error {
	tctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()

	return c.NotifyRaw(tctx, n)
}
