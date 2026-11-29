package benchmarks

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	jrpc "github.com/rrb3942/jsonrpc2"
)

const streamIdleTimeout = 30 * time.Second

type discardResponse struct {
	header       http.Header
	status       int
	bytesWritten int
}

func (w *discardResponse) Header() http.Header { return w.header }

func (w *discardResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *discardResponse) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	w.bytesWritten += len(p)
	return len(p), nil
}

func BenchmarkHTTPBatch(b *testing.B) {
	withJSONLibraries(b, func(b *testing.B) {
		withHandlers(b, func(b *testing.B, kind string, newHandler func() jrpc.Handler) {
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
						if shape.method == "cdr" && n == httpCDRMax {
							b.Run("n=max", func(b *testing.B) {
								benchmarkHTTP(b, httpCDRBatch, n, kind, newHandler())
							})
							continue
						}
						b.Run("n="+strconv.Itoa(n), func(b *testing.B) {
							benchmarkHTTP(b, batch(shape.method, shape.params, n), n, kind, newHandler())
						})
					}
				})
			}
		})
	})
}

func benchmarkHTTP(b *testing.B, payload []byte, batchSize int, kind string, handler jrpc.Handler) {
	h := jrpc.NewHTTPHandler(handler)
	h.MaxBytes = 64 << 20

	reader := bytes.NewReader(payload)
	req := httptest.NewRequestWithContext(b.Context(), http.MethodPost, "/", reader)
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		b.Fatalf("ServeHTTP status = %d, want %d", rec.Code, http.StatusOK)
	}
	checkResponses(b, rec.Body.Bytes(), batchSize, kind)
	wantBytes := rec.Body.Len()

	w := &discardResponse{header: make(http.Header)}
	b.ReportAllocs()
	for b.Loop() {
		reader.Reset(payload)
		w.status = 0
		w.bytesWritten = 0
		h.ServeHTTP(w, req)
		if w.status != http.StatusOK {
			b.Fatalf("ServeHTTP status = %d, want %d", w.status, http.StatusOK)
		}
		if w.bytesWritten != wantBytes {
			b.Fatalf("ServeHTTP wrote %d bytes, want %d", w.bytesWritten, wantBytes)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*batchSize), "ns/elem")
}

type serverResponse struct {
	Error  json.RawMessage `json:"error"`
	Result json.RawMessage `json:"result"`
}

func checkResponses(b *testing.B, payload []byte, batchSize int, kind string) {
	b.Helper()
	var responses []serverResponse
	if batchSize == 0 {
		var response serverResponse
		if err := json.Unmarshal(payload, &response); err != nil {
			b.Fatalf("decode response: %v", err)
		}
		responses = []serverResponse{response}
	} else {
		if err := json.Unmarshal(payload, &responses); err != nil {
			b.Fatalf("decode batch response: %v", err)
		}
		if len(responses) != batchSize {
			b.Fatalf("got %d responses, want %d", len(responses), batchSize)
		}
	}
	for i, response := range responses {
		if response.Error != nil {
			b.Fatalf("response %d has error member: %s", i, response.Error)
		}
		if kind == "typed" {
			var result typedResult
			if err := json.Unmarshal(response.Result, &result); err != nil ||
				result != (typedResult{Status: recordHandled, Inserted: 1}) {
				b.Fatalf("response %d result = %s", i, response.Result)
			}
		} else if string(response.Result) != `"record handled"` {
			b.Fatalf("response %d result = %s", i, response.Result)
		}
	}
}

type countingWriter struct{ writes int }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++
	return len(p), nil
}

type checkingWriter struct {
	countingWriter
	b         *testing.B
	kind      string
	batchSize int
}

func (w *checkingWriter) Write(p []byte) (int, error) {
	checkResponses(w.b, p, w.batchSize, w.kind)
	return w.countingWriter.Write(p)
}

type streamConn struct {
	io.Reader
	io.Writer
}

func (*streamConn) Close() error                     { return nil }
func (*streamConn) SetReadDeadline(time.Time) error  { return nil }
func (*streamConn) SetWriteDeadline(time.Time) error { return nil }

func BenchmarkStream(b *testing.B) {
	withJSONLibraries(b, func(b *testing.B) {
		withHandlers(b, func(b *testing.B, kind string, newHandler func() jrpc.Handler) {
			for _, shape := range []struct {
				name      string
				payload   []byte
				batchSize int
			}{
				{"small", []byte(smallRequest), 0},
				{"cdr", cdrRequest, 0},
				{"lrn", lrnRequest, 0},
				{"batch16", batch("cdr", cdrParams, 16), 16},
			} {
				b.Run("shape="+shape.name, func(b *testing.B) {
					benchmarkStream(b, shape.payload, shape.batchSize, kind, newHandler())
				})
			}
		})
	})
}

func benchmarkStream(b *testing.B, payload []byte, batchSize int, kind string, handler jrpc.Handler) {
	stream := bytes.Repeat(append(bytes.Clone(payload), '\n'), messages)
	ctx := b.Context()
	run := func(w io.Writer) {
		server := streamServer(&streamConn{bytes.NewReader(stream), w}, handler)
		server.NoRoutines = true
		server.SerialBatch = true
		if err := server.Run(ctx); !errors.Is(err, io.EOF) {
			b.Fatalf("stream Run: got %v, want EOF", err)
		}
	}

	w := &checkingWriter{b: b, kind: kind, batchSize: batchSize}
	run(w)
	if w.writes != messages {
		b.Fatalf("stream returned %d responses, want %d", w.writes, messages)
	}

	var counted countingWriter
	b.ReportAllocs()
	for b.Loop() {
		counted.writes = 0
		run(&counted)
		if counted.writes != messages {
			b.Fatalf("stream returned %d responses, want %d", counted.writes, messages)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*messages), "ns/msg")
}

type packetConn struct {
	datagrams [][]byte
	writer    io.Writer
	next      int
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
	return c.writer.Write(p)
}

func (*packetConn) Close() error                     { return nil }
func (*packetConn) LocalAddr() net.Addr              { return packetAddr }
func (*packetConn) SetDeadline(time.Time) error      { return nil }
func (*packetConn) SetReadDeadline(time.Time) error  { return nil }
func (*packetConn) SetWriteDeadline(time.Time) error { return nil }

func BenchmarkPacket(b *testing.B) {
	withJSONLibraries(b, func(b *testing.B) {
		withHandlers(b, func(b *testing.B, kind string, newHandler func() jrpc.Handler) {
			for _, shape := range []struct {
				name      string
				payload   []byte
				batchSize int
			}{
				{"small", []byte(smallRequest), 0},
				{"cdr", cdrRequest, 0},
				{"lrn", lrnRequest, 0},
				{"batch", packetCDRBatch, packetCDRMax},
			} {
				b.Run("shape="+shape.name, func(b *testing.B) {
					benchmarkPacket(b, shape.payload, shape.batchSize, kind, newHandler())
				})
			}
		})
	})
}

func benchmarkPacket(b *testing.B, payload []byte, batchSize int, kind string, handler jrpc.Handler) {
	datagrams := make([][]byte, messages)
	for i := range datagrams {
		datagrams[i] = payload
	}
	ctx := b.Context()
	run := func(w io.Writer) {
		server := packetServer(&packetConn{datagrams: datagrams, writer: w}, handler)
		server.NoRoutines = true
		server.SerialBatch = true
		if err := server.Run(ctx); !errors.Is(err, net.ErrClosed) {
			b.Fatalf("packet Run: got %v, want net.ErrClosed", err)
		}
	}

	w := &checkingWriter{b: b, kind: kind, batchSize: batchSize}
	run(w)
	if w.writes != messages {
		b.Fatalf("packet returned %d responses, want %d", w.writes, messages)
	}

	var counted countingWriter
	b.ReportAllocs()
	for b.Loop() {
		counted.writes = 0
		run(&counted)
		if counted.writes != messages {
			b.Fatalf("packet returned %d responses, want %d", counted.writes, messages)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*messages), "ns/msg")
}
