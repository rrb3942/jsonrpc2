//go:build jsonrpc2_legacy

package benchmarks

import (
	"encoding/json"
	"io"
	"net"
	"reflect"
	"testing"

	"github.com/bytedance/sonic"
	jrpc "github.com/rrb3942/jsonrpc2"
)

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
		jrpc.NewJSONDecoder = func(r io.Reader) jrpc.JSONDecoder {
			return sonic.ConfigDefault.NewDecoder(r)
		}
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

func streamServer(conn *streamConn, handler jrpc.Handler) *jrpc.RPCServer {
	decoder := jrpc.NewStreamDecoder(conn)
	decoder.SetIdleTimeout(streamIdleTimeout)
	encoder := jrpc.NewStreamEncoder(conn)
	encoder.SetIdleTimeout(streamIdleTimeout)
	return jrpc.NewStreamServer(decoder, encoder, handler)
}

func packetServer(conn net.PacketConn, handler jrpc.Handler) *jrpc.RPCServer {
	return jrpc.NewPacketServer(jrpc.NewPacketConnDecoder(conn), jrpc.NewPacketEncoder(conn), handler)
}
