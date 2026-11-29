package benchmarks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	jrpc "github.com/rrb3942/jsonrpc2"
)

var paramsLen int

var handler = jrpc.NewFuncHandler(func(_ context.Context, req *jrpc.Request) (any, error) {
	paramsLen = len(req.Params.RawMessage())
	return "record handled", nil
})

func withJSONLibraries(b *testing.B, bench func(*testing.B)) {
	b.Helper()
	b.Run("lib=std", bench)
	b.Run("lib=sonic", func(b *testing.B) {
		unmarshal, marshal := jrpc.Unmarshal, jrpc.Marshal
		newDecoder, newEncoder := jrpc.NewJSONDecoder, jrpc.NewJSONEncoder
		b.Cleanup(func() {
			jrpc.Unmarshal, jrpc.Marshal = unmarshal, marshal
			jrpc.NewJSONDecoder, jrpc.NewJSONEncoder = newDecoder, newEncoder
		})

		jrpc.Unmarshal = sonic.ConfigDefault.Unmarshal
		jrpc.Marshal = sonic.ConfigDefault.Marshal
		jrpc.NewJSONDecoder = func(r io.Reader) jrpc.JSONDecoder { return sonic.ConfigDefault.NewDecoder(r) }
		jrpc.NewJSONEncoder = func(w io.Writer) jrpc.JSONEncoder {
			return sonic.Config{NoEncoderNewline: true}.Froze().NewEncoder(w)
		}

		for _, typ := range []reflect.Type{
			reflect.TypeFor[jrpc.Request](),
			reflect.TypeFor[[]json.RawMessage](),
			reflect.TypeFor[jrpc.Response](),
			reflect.TypeFor[[]any](),
		} {
			if err := sonic.Pretouch(typ); err != nil {
				b.Fatalf("sonic.Pretouch(%v): %v", typ, err)
			}
		}
		bench(b)
	})
}

type discardResponse struct {
	header http.Header
	status int
}

func (w *discardResponse) Header() http.Header { return w.header }

func (w *discardResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *discardResponse) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return len(p), nil
}

func BenchmarkHTTPBatch(b *testing.B) {
	withJSONLibraries(b, func(b *testing.B) {
		for _, shape := range []struct {
			method string
			params json.RawMessage
			sizes  []int
		}{
			{"cdr", cdrParams, []int{1, 100, httpCDRMax}},
			{"lrn", lrnParams, []int{1, 100, 1000}},
		} {
			b.Run("shape="+shape.method, func(b *testing.B) {
				for _, n := range shape.sizes {
					name := strconv.Itoa(n)
					payload := batch(shape.method, shape.params, n)
					if shape.method == "cdr" && n == httpCDRMax {
						name, payload = "max", httpCDRBatch
					}
					b.Run("n="+name, func(b *testing.B) { benchmarkHTTP(b, payload, n) })
				}
			})
		}
	})
}

func benchmarkHTTP(b *testing.B, payload []byte, n int) {
	h := jrpc.NewHTTPHandler(handler)
	h.NewDecoder = func(r io.Reader) jrpc.Decoder {
		dec := jrpc.NewStreamDecoder(r)
		dec.SetLimit(64 << 20)
		return dec
	}

	reader := bytes.NewReader(payload)
	req := httptest.NewRequestWithContext(b.Context(), http.MethodPost, "/", reader)
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		b.Fatalf("ServeHTTP status = %d, want %d", rec.Code, http.StatusOK)
	}
	var responses []map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &responses); err != nil {
		b.Fatalf("decode batch response: %v", err)
	}
	if len(responses) != n {
		b.Fatalf("ServeHTTP returned %d responses, want %d", len(responses), n)
	}
	for i, resp := range responses {
		if _, ok := resp["error"]; ok {
			b.Fatalf("response %d has error member: %s", i, resp["error"])
		}
		if string(resp["result"]) != `"record handled"` {
			b.Fatalf("response %d result = %s", i, resp["result"])
		}
	}

	w := &discardResponse{header: make(http.Header)}
	b.ReportAllocs()
	for b.Loop() {
		reader.Reset(payload)
		w.status = 0
		h.ServeHTTP(w, req)
		if w.status != http.StatusOK {
			b.Fatalf("ServeHTTP status = %d, want %d", w.status, http.StatusOK)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/elem")
}

type countingWriter struct{ writes int }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++
	return len(p), nil
}

func BenchmarkStream(b *testing.B) {
	withJSONLibraries(b, func(b *testing.B) {
		for _, shape := range []struct {
			name    string
			payload []byte
		}{
			{"small", []byte(smallRequest)},
			{"cdr", cdrRequest},
			{"lrn", lrnRequest},
			{"batch16", batch("cdr", cdrParams, 16)},
		} {
			b.Run("shape="+shape.name, func(b *testing.B) {
				stream := bytes.Repeat(append(bytes.Clone(shape.payload), '\n'), messages)
				ctx := b.Context()
				run := func(w io.Writer) {
					server := jrpc.NewStreamServer(jrpc.NewStreamDecoder(bytes.NewReader(stream)), jrpc.NewEncoder(w), handler)
					server.NoRoutines = true
					server.SerialBatch = true
					if err := server.Run(ctx); !errors.Is(err, io.EOF) {
						b.Fatalf("stream Run: got %v, want EOF", err)
					}
				}

				var w countingWriter
				run(&w)
				if w.writes != messages {
					b.Fatalf("stream returned %d responses, want %d", w.writes, messages)
				}

				b.ReportAllocs()
				for b.Loop() {
					run(io.Discard)
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*messages), "ns/msg")
			})
		}
	})
}

type packetConn struct {
	datagrams [][]byte
	next      int
	writes    int
}

var packetAddr net.Addr = &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 7000}

func (c *packetConn) ReadFrom(p []byte) (int, net.Addr, error) {
	if c.next == len(c.datagrams) {
		return 0, nil, net.ErrClosed
	}
	n := copy(p, c.datagrams[c.next])
	c.next++
	return n, packetAddr, nil
}

func (c *packetConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	c.writes++
	return len(p), nil
}

func (*packetConn) Close() error                     { return nil }
func (*packetConn) LocalAddr() net.Addr              { return packetAddr }
func (*packetConn) SetDeadline(time.Time) error      { return nil }
func (*packetConn) SetReadDeadline(time.Time) error  { return nil }
func (*packetConn) SetWriteDeadline(time.Time) error { return nil }

func BenchmarkPacket(b *testing.B) {
	withJSONLibraries(b, func(b *testing.B) {
		for _, shape := range []struct {
			name    string
			payload []byte
		}{
			{"small", []byte(smallRequest)},
			{"cdr", cdrRequest},
			{"lrn", lrnRequest},
			{"batch", packetCDRBatch},
		} {
			b.Run("shape="+shape.name, func(b *testing.B) {
				datagrams := make([][]byte, messages)
				for i := range datagrams {
					datagrams[i] = shape.payload
				}
				ctx := b.Context()
				run := func(conn *packetConn) {
					server := jrpc.NewPacketServer(jrpc.NewPacketConnDecoder(conn), jrpc.NewPacketEncoder(conn), handler)
					server.NoRoutines = true
					server.SerialBatch = true
					if err := server.Run(ctx); !errors.Is(err, net.ErrClosed) {
						b.Fatalf("packet Run: got %v, want net.ErrClosed", err)
					}
				}

				conn := new(packetConn{datagrams: datagrams})
				run(conn)
				if conn.writes != messages {
					b.Fatalf("packet returned %d responses, want %d", conn.writes, messages)
				}

				b.ReportAllocs()
				for b.Loop() {
					run(new(packetConn{datagrams: datagrams}))
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*messages), "ns/msg")
			})
		}
	})
}
