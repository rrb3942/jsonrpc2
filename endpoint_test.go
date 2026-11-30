package jsonrpc2

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseURI(t *testing.T) {
	for _, tt := range []struct {
		uri  string
		want Endpoint
	}{
		{"tcp:example.com:1", Endpoint{Network: "tcp", Address: "example.com:1"}},
		{"tcp4::9090", Endpoint{Network: "tcp4", Address: ":9090"}},
		{"tcp6:[::1]:1", Endpoint{Network: "tcp6", Address: "[::1]:1"}},
		{"udp:host:1", Endpoint{Network: "udp", Address: "host:1"}},
		{"udp4:host:1", Endpoint{Network: "udp4", Address: "host:1"}},
		{"udp6:[::1]:1", Endpoint{Network: "udp6", Address: "[::1]:1"}},
		{"tls:host:1", Endpoint{Network: "tcp", Address: "host:1", TLS: true}},
		{"tls4:host:1", Endpoint{Network: "tcp4", Address: "host:1", TLS: true}},
		{"tls6:[::1]:1", Endpoint{Network: "tcp6", Address: "[::1]:1", TLS: true}},
		{"unix:///tmp/x.sock", Endpoint{Network: "unix", Address: "/tmp/x.sock"}},
		{"unixgram:///tmp/x.sock", Endpoint{Network: "unixgram", Address: "/tmp/x.sock"}},
		{"unixpacket:///tmp/x.sock", Endpoint{Network: "unixpacket", Address: "/tmp/x.sock"}},
		{"http://h:1/x", Endpoint{Network: "tcp", Address: "h:1", HTTP: true}},
		{"https://h/x", Endpoint{Network: "tcp", Address: "h", TLS: true, HTTP: true}},
		{"TCP:127.0.0.1:1", Endpoint{Network: "tcp", Address: "127.0.0.1:1"}},
		{"HTTPS://h:1/x", Endpoint{Network: "tcp", Address: "h:1", TLS: true, HTTP: true}},
		{"Unix:///tmp/s", Endpoint{Network: "unix", Address: "/tmp/s"}},
	} {
		t.Run(tt.uri, func(t *testing.T) {
			got, err := ParseURI(tt.uri)
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseURIErrors(t *testing.T) {
	for _, tt := range []struct {
		uri     string
		want    error
		message string
	}{
		{"httpx://h/", ErrUnknownScheme, ErrUnknownScheme.Error()},
		{"tcpx:h:1", ErrUnknownScheme, ErrUnknownScheme.Error()},
		{"tlsfoo:h:1", ErrUnknownScheme, ErrUnknownScheme.Error()},
		{"ftp://h/", ErrUnknownScheme, ErrUnknownScheme.Error()},
		{"nocolon", ErrUnknownScheme, ErrUnknownScheme.Error()},
		{"tcp:myhost", ErrInvalidURI, "jsonrpc2: invalid uri: expected host:port"},
		{"tcp:h:", ErrInvalidURI, "jsonrpc2: invalid uri: missing port"},
		{"tcp://h:1", ErrInvalidURI, "jsonrpc2: invalid uri: expected host:port without leading slashes"},
		{"tcp:broken:host:port", ErrInvalidURI, "jsonrpc2: invalid uri: expected host:port"},
		{"unix:", ErrInvalidURI, "jsonrpc2: invalid uri: missing socket path"},
		{"unix://", ErrInvalidURI, "jsonrpc2: invalid uri: missing socket path"},
		{"http:///rpc", ErrInvalidURI, "jsonrpc2: invalid uri: missing URL host"},
		{"http://user:s3cr3tpw@h:1/%zz", ErrInvalidURI, "jsonrpc2: invalid uri: malformed URL"},
		{"tcp:user:s3cr3tpw@h:1", ErrInvalidURI, "jsonrpc2: invalid uri: expected host:port"},
	} {
		ep, err := ParseURI(tt.uri)
		require.ErrorIs(t, err, tt.want, "ParseURI(%q)", tt.uri)
		assert.Equal(t, Endpoint{}, ep, "ParseURI(%q)", tt.uri)
		assert.EqualError(t, err, tt.message, "ParseURI(%q)", tt.uri)
		assert.NotContains(t, err.Error(), "s3cr3tpw")
	}
}
