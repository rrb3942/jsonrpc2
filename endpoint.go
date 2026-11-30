package jsonrpc2

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// ErrInvalidURI indicates that a URI with a supported scheme has an invalid address.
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
	network string
	tls     bool
	http    bool
	kind    addressKind
}{
	tcpNetwork:        {network: tcpNetwork},
	tcp4Network:       {network: tcp4Network},
	tcp6Network:       {network: tcp6Network},
	udpNetwork:        {network: udpNetwork},
	udp4Network:       {network: udp4Network},
	udp6Network:       {network: udp6Network},
	"tls":             {network: tcpNetwork, tls: true},
	"tls4":            {network: tcp4Network, tls: true},
	"tls6":            {network: tcp6Network, tls: true},
	"unix":            {network: "unix", kind: unixAddress},
	unixgramNetwork:   {network: unixgramNetwork, kind: unixAddress},
	unixpacketNetwork: {network: unixpacketNetwork, kind: unixAddress},
	"http":            {network: tcpNetwork, http: true, kind: httpAddress},
	"https":           {network: tcpNetwork, tls: true, http: true, kind: httpAddress},
}

// ParseURI parses a listen or dial URI with a case-insensitive scheme.
// It returns [ErrUnknownScheme] for missing or unsupported schemes and wraps
// [ErrInvalidURI] for invalid addresses. See [DialTransport] for supported schemes.
func ParseURI(uri string) (Endpoint, error) {
	endpoint, _, err := parseURI(uri)
	return endpoint, err
}

func parseURI(uri string) (Endpoint, *url.URL, error) {
	scheme, rest, ok := strings.Cut(uri, ":")
	if !ok {
		return Endpoint{}, nil, ErrUnknownScheme
	}

	entry, ok := endpointSchemes[strings.ToLower(scheme)]
	if !ok {
		return Endpoint{}, nil, ErrUnknownScheme
	}

	endpoint := Endpoint{Network: entry.network, TLS: entry.tls, HTTP: entry.http}
	if entry.kind == inetAddress {
		if strings.HasPrefix(rest, "//") {
			return Endpoint{}, nil, fmt.Errorf("%w: expected host:port without leading slashes", ErrInvalidURI)
		}

		_, port, err := net.SplitHostPort(rest)
		if err != nil {
			return Endpoint{}, nil, fmt.Errorf("%w: expected host:port", ErrInvalidURI)
		}

		if port == "" {
			return Endpoint{}, nil, fmt.Errorf("%w: missing port", ErrInvalidURI)
		}

		endpoint.Address = rest

		return endpoint, nil, nil
	}

	// The underlying parse errors can include credentials from the input.
	parsed, err := url.Parse(uri)
	if err != nil {
		return Endpoint{}, nil, fmt.Errorf("%w: malformed URL", ErrInvalidURI)
	}

	if entry.kind == unixAddress {
		if parsed.Path == "" {
			return Endpoint{}, nil, fmt.Errorf("%w: missing socket path", ErrInvalidURI)
		}

		endpoint.Address = parsed.Path
	} else {
		if parsed.Host == "" {
			return Endpoint{}, nil, fmt.Errorf("%w: missing URL host", ErrInvalidURI)
		}

		endpoint.Address = parsed.Host
	}

	return endpoint, parsed, nil
}
