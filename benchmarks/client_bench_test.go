package benchmarks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	jrpc "github.com/rrb3942/jsonrpc2"
)

type cannedStream struct {
	body   []byte
	reader bytes.Reader
}

func (s *cannedStream) Read(p []byte) (int, error)  { return s.reader.Read(p) }
func (s *cannedStream) Write(p []byte) (int, error) { s.reader.Reset(s.body); return len(p), nil }

func (*cannedStream) Close() error                     { return nil }
func (*cannedStream) SetReadDeadline(time.Time) error  { return nil }
func (*cannedStream) SetWriteDeadline(time.Time) error { return nil }

type cannedHTTP struct {
	body []byte
}

func (t cannedHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
	_, err := io.Copy(io.Discard, req.Body)
	closeErr := req.Body.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(t.body)),
		ContentLength: int64(len(t.body)),
		Request:       req,
	}, nil
}

func benchmarkClient(b *testing.B, transport, method string, params json.RawMessage, n int) {
	requests := jrpc.NewBatch[*jrpc.Request](n)
	var raw []byte
	if n > 1 {
		raw = append(raw, '[')
	}
	for i := range n {
		requests.Add(&jrpc.Request{Method: method, Params: jrpc.NewParamsRaw(params), ID: jrpc.NewID(int64(i + 1))})
		if i > 0 {
			raw = append(raw, ',')
		}
		raw = fmt.Appendf(raw, `{"jsonrpc":"2.0","result":%q,"id":%d}`, recordHandled, i+1)
	}
	if n > 1 {
		raw = append(raw, ']')
	}

	var client *jrpc.TransportClient
	if transport == "http" {
		previous := http.DefaultTransport
		http.DefaultTransport = cannedHTTP{body: raw}
		b.Cleanup(func() { http.DefaultTransport = previous })
		var err error
		client, err = jrpc.DialTransport(b.Context(), "http://rpc.example/")
		if err != nil {
			b.Fatal(err)
		}
	} else {
		client = jrpc.NewTransportClientIO(&cannedStream{body: raw})
	}
	b.Cleanup(func() { _ = client.Close() })

	ctx := b.Context()
	call := func(ctx context.Context) (jrpc.Batch[*jrpc.Response], error) {
		if n == 1 {
			resp, err := client.Call(ctx, requests[0])
			return jrpc.Batch[*jrpc.Response]{resp}, err
		}
		return client.CallBatch(ctx, requests)
	}
	replies, err := call(ctx)
	if err != nil || len(replies) != n {
		b.Fatalf("replies=%d, want %d, error=%v", len(replies), n, err)
	}
	for i, reply := range replies {
		id, err := reply.ID.Int64()
		if err != nil || id != int64(i+1) || reply.IsError() || string(reply.Result.RawMessage()) != `"record handled"` {
			b.Fatalf("unexpected reply %d: %+v", i, reply)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		replies, err := call(ctx)
		if err != nil || len(replies) != n {
			b.Fatalf("replies=%d, want %d, error=%v", len(replies), n, err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/elem")
}

func BenchmarkClient(b *testing.B) {
	withJSONLibraries(b, func(b *testing.B) {
		for _, transport := range []string{"http", "stream"} {
			b.Run("transport="+transport, func(b *testing.B) {
				for _, tt := range []struct {
					method, name string
					params       json.RawMessage
					count        int
				}{
					{"lrn", "1", lrnParams, 1}, {"lrn", "1000", lrnParams, 1000},
					{"cdr", "1", cdrParams, 1}, {"cdr", "max", cdrParams, httpCDRMax},
				} {
					b.Run("shape="+tt.method+"/n="+tt.name, func(b *testing.B) { benchmarkClient(b, transport, tt.method, tt.params, tt.count) })
				}
			})
		}
	})
}
