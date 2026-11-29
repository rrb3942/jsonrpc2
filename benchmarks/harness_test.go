//go:build !jsonrpc2_legacy

package benchmarks

import (
	"net"
	"testing"

	jrpc "github.com/rrb3942/jsonrpc2"
)

func withJSONLibraries(b *testing.B, bench func(*testing.B)) {
	b.Helper()
	b.Run("lib=std", bench)
}

func streamServer(conn *streamConn, handler jrpc.Handler) *jrpc.RPCServer {
	server := jrpc.NewStreamServer(conn, handler)
	server.IdleTimeout = streamIdleTimeout
	return server
}

func packetServer(conn net.PacketConn, handler jrpc.Handler) *jrpc.RPCServer {
	return jrpc.NewPacketServer(conn, handler)
}
