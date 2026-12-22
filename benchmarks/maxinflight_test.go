//go:build !jsonrpc2_legacy

package benchmarks

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	jrpc "github.com/rrb3942/jsonrpc2"
)

// BenchmarkStreamMaxInFlight handles each message of a pipelined stream in its
// own goroutine, with enough messages to reach a limit of 250.
func BenchmarkStreamMaxInFlight(b *testing.B) {
	const pipelined = 2000

	stream := strings.Repeat(smallRequest+"\n", pipelined)
	handler := jrpc.NewFuncHandler(func(context.Context, *jrpc.Request) (any, error) {
		return recordHandled, nil
	})

	withJSONLibraries(b, func(b *testing.B) {
		for _, limit := range []int{0, 250} {
			b.Run("limit="+strconv.Itoa(limit), func(b *testing.B) {
				ctx := b.Context()
				b.ReportAllocs()
				for b.Loop() {
					var counted countingWriter
					server := streamServer(&streamConn{strings.NewReader(stream), &counted}, handler)
					server.WaitOnClose = true // Write every reply after the reader reaches EOF.
					server.SetMaxInFlight(limit)
					if err := server.Run(ctx); !errors.Is(err, io.EOF) {
						b.Fatalf("stream Run: got %v, want EOF", err)
					}
					if counted.writes != pipelined {
						b.Fatalf("stream returned %d responses, want %d", counted.writes, pipelined)
					}
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*pipelined), "ns/msg")
			})
		}
	})
}
