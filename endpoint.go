package jsonrpc2

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
)

// ErrUnknownScheme indicates that a URI has a missing or unsupported scheme.
var ErrUnknownScheme = errors.New("jsonrpc2: unknown scheme in uri")

// ErrInvalidURI indicates that a URI with a supported scheme is malformed or is
// missing a required address component.
var ErrInvalidURI = errors.New("jsonrpc2: invalid uri")

// Endpoint is a jsonrpc2 listen or dial URI split into the parts the net package uses.
type Endpoint struct {
	Network string // Network accepted by the net package.
	Address string // Host and port, HTTP URL host, or Unix socket path.
	TLS     bool   // tls, tls4, tls6, or https.
	HTTP    bool   // http or https.
}

type addressKind uint8

const (
	inetAddress addressKind = iota
	unixAddress
	httpAddress
)

const (
	tcpNetwork        = "tcp"
	tcp4Network       = "tcp4"
	tcp6Network       = "tcp6"
	udpNetwork        = "udp"
	udp4Network       = "udp4"
	udp6Network       = "udp6"
	unixgramNetwork   = "unixgram"
	unixpacketNetwork = "unixpacket"
)

var endpointSchemes = map[string]struct {
	endpoint Endpoint
	kind     addressKind
}{
	"tcp":        {endpoint: Endpoint{Network: tcpNetwork}},
	"tcp4":       {endpoint: Endpoint{Network: tcp4Network}},
	"tcp6":       {endpoint: Endpoint{Network: tcp6Network}},
	"udp":        {endpoint: Endpoint{Network: udpNetwork}},
	"udp4":       {endpoint: Endpoint{Network: udp4Network}},
	"udp6":       {endpoint: Endpoint{Network: udp6Network}},
	"tls":        {endpoint: Endpoint{Network: tcpNetwork, TLS: true}},
	"tls4":       {endpoint: Endpoint{Network: tcp4Network, TLS: true}},
	"tls6":       {endpoint: Endpoint{Network: tcp6Network, TLS: true}},
	"unix":       {endpoint: Endpoint{Network: "unix"}, kind: unixAddress},
	"unixgram":   {endpoint: Endpoint{Network: unixgramNetwork}, kind: unixAddress},
	"unixpacket": {endpoint: Endpoint{Network: unixpacketNetwork}, kind: unixAddress},
	"http":       {endpoint: Endpoint{Network: tcpNetwork, HTTP: true}, kind: httpAddress},
	"https":      {endpoint: Endpoint{Network: tcpNetwork, TLS: true, HTTP: true}, kind: httpAddress},
}

func connNetwork(rw io.ReadWriter) (conn net.Conn, network string) {
	conn, ok := rw.(net.Conn)
	if !ok {
		return nil, ""
	}

	addr := conn.LocalAddr()
	if addr == nil {
		return nil, ""
	}

	return conn, addr.Network()
}

func isDatagramNetwork(network string) bool {
	switch network {
	case udpNetwork, udp4Network, udp6Network, unixgramNetwork:
		return true
	default:
		return false
	}
}

// ParseURI parses a listen or dial URI with a case-insensitive scheme.
// It returns [ErrUnknownScheme] for missing or unsupported schemes and wraps
// [ErrInvalidURI] for invalid addresses. See [DialTransport] for supported schemes.
func ParseURI(uri string) (Endpoint, error) {
	endpoint, _, err := parseURI(uri)
	return endpoint, err
}

func parseURI(uri string) (Endpoint, string, error) {
	scheme, rest, ok := strings.Cut(uri, ":")
	if !ok {
		return Endpoint{}, "", ErrUnknownScheme
	}

	entry, ok := endpointSchemes[strings.ToLower(scheme)]
	if !ok {
		return Endpoint{}, "", ErrUnknownScheme
	}

	endpoint := entry.endpoint
	if entry.kind == inetAddress {
		if strings.HasPrefix(rest, "//") {
			return Endpoint{}, "", fmt.Errorf("%w: expected host:port without leading slashes", ErrInvalidURI)
		}

		_, port, err := net.SplitHostPort(rest)
		if err != nil {
			return Endpoint{}, "", fmt.Errorf("%w: expected host:port", ErrInvalidURI)
		}

		if port == "" {
			return Endpoint{}, "", fmt.Errorf("%w: missing port", ErrInvalidURI)
		}

		endpoint.Address = rest

		return endpoint, "", nil
	}

	// The underlying parse errors can include credentials from the input.
	parsed, err := url.Parse(uri)
	if err != nil {
		return Endpoint{}, "", fmt.Errorf("%w: malformed URL", ErrInvalidURI)
	}

	if entry.kind == unixAddress {
		if parsed.Path == "" {
			return Endpoint{}, "", fmt.Errorf("%w: missing socket path", ErrInvalidURI)
		}

		endpoint.Address = parsed.Path

		return endpoint, "", nil
	}

	if parsed.Host == "" {
		return Endpoint{}, "", fmt.Errorf("%w: missing URL host", ErrInvalidURI)
	}

	endpoint.Address = parsed.Host

	return endpoint, parsed.Path, nil
}
