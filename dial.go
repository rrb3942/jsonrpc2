package jsonrpc2

import (
	"context"
	"crypto/tls"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// DialTransport establishes a JSON-RPC 2.0 client connection to the specified destination URI.
// It returns a [*TransportClient] ready for making RPC calls.
//
// The `destURI` format is `scheme:address` or an http/https URL.
//
// Supported Schemes:
//   - `tcp`, `tcp4`, `tcp6`: Establishes a standard TCP connection. Address is `host:port`.
//   - `udp`, `udp4`, `udp6`: Uses UDP. Address is `host:port`. Note: UDP is connectionless; `DialTransport` sets up the local side.
//   - `unix`, `unixgram`, `unixpacket`: Connects to a Unix domain socket. Address is the socket file path.
//   - `http`, `https`: Connects via HTTP(S). The full URL is used.
//   - `tls`: Establishes a TLS connection over TCP. Address is `host:port`. Uses default [*tls.Config].
//   - `tls4`: Establishes a TLS connection over TCPv4. Address is `host:port`. Uses default [*tls.Config].
//   - `tls6`: Establishes a TLS connection over TCPv6. Address is `host:port`. Uses default [*tls.Config].
//
// Examples:
//   - `tcp:127.0.0.1:9090`
//   - `tcp:localhost:9090`
//   - `udp::9090` (UDP to port 9090 on all interfaces)
//   - `http://127.0.0.1:8080/rpc`
//   - `https://api.example.com/jsonrpc`
//   - `unix:///tmp/mysocket.sock`
//   - `tls:127.0.0.1:9443`
//
// DialTransport creates a client for the destination URI. Network transports dial
// immediately; HTTP connects on the first request. HTTP response bodies are read without a size limit, as with the net/http client.
//
// Datagram replies can be up to [DefaultPacketBufferSize] bytes. An oversized reply
// returns [ErrJSONTooLarge] on this and later calls. Replies arrive without matching IDs
// to requests, so a duplicate or stray datagram can be returned by a later call, as in v0.1.x.
//
// Schemes are matched by prefix (`tcp`, `udp`, `tls`, `unix`, `http`), so `httpx:`
// returns a client that fails on use. [ErrUnknownScheme] is returned only when
// no prefix matches.
// Other errors may be returned from underlying network or TLS dialers, or URL parsing.
func DialTransport(ctx context.Context, destURI string) (*TransportClient, error) {
	uri, err := url.Parse(destURI)
	if err != nil {
		return nil, err
	}

	switch {
	case strings.HasPrefix(uri.Scheme, "tcp"), strings.HasPrefix(uri.Scheme, "udp"):
		return dial(ctx, uri.Scheme, strings.TrimPrefix(destURI, uri.Scheme+":"))
	case strings.HasPrefix(uri.Scheme, "tls"):
		return dialTLS(ctx, uri.Scheme, strings.TrimPrefix(destURI, uri.Scheme+":"))
	case strings.HasPrefix(uri.Scheme, "unix"):
		return dial(ctx, uri.Scheme, uri.Path)
	case strings.HasPrefix(uri.Scheme, "http"):
		return dialHTTP(ctx, destURI)
	}

	return nil, ErrUnknownScheme // Return error for unsupported schemes
}

// dial is an internal helper to establish standard network connections (TCP, UDP, Unix).
// It uses net.Dialer to create the connection and wraps it using [NewTransportClientIO].
func dial(ctx context.Context, network, addr string) (*TransportClient, error) {
	// Use default net.Dialer with context support.
	conn, err := new(net.Dialer).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}

	return NewTransportClientIO(conn), nil
}

func dialHTTP(ctx context.Context, uri string) (*TransportClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return &TransportClient{http: &httpTransport{client: new(http.Client), url: uri}}, nil
}

// dialTLS is an internal helper to establish TLS connections.
// It determines the underlying TCP network type (tcp, tcp4, tcp6) based on the
// input network string ("tls", "tls4", "tls6") and uses tls.Dialer.
// The resulting tls.Conn is wrapped using [NewTransportClientIO].
func dialTLS(ctx context.Context, network, addr string) (*TransportClient, error) {
	// Determine the underlying TCP network based on the "tls" prefix variant.
	tcpNetwork := "tcp" // Default for "tls"

	switch {
	case strings.HasSuffix(network, "6"): // "tls6"
		tcpNetwork = "tcp6"
	case strings.HasSuffix(network, "4"): // "tls4"
		tcpNetwork = "tcp4"
	}

	// Use default tls.Dialer with context support.
	// Note: This uses a nil tls.Config, resulting in default TLS settings.
	conn, err := new(tls.Dialer).DialContext(ctx, tcpNetwork, addr)
	if err != nil {
		return nil, err
	}

	// Wrap the TLS connection with a new client.
	return NewTransportClientIO(conn), nil
}

// Dial is a convenience function that establishes a connection to the destination URI
// and returns a [*Client] ready for making simplified RPC calls.
//
// It internally creates a [ClientPool] using default settings, but explicitly sets
// AcquireOnCreate=true to ensure the connection is established and validated
// immediately during the dial process for network transports; HTTP connects on the
// first request. The underlying connection management
// and retries are handled by the pool.
//
// Use [DialWithConfig] for more control over pool settings like timeouts and size.
// See [DialTransport] for details on supported URI schemes.
//
// Example:
//
//	bc, err := jsonrpc2.Dial(context.Background(), "tcp:localhost:9090")
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer bc.Close()
//	bc.SetDefaultTimeout(5 * time.Second) // Optional: Set default timeout
//
//	response, err := bc.Call(context.Background(), "echo", []string{"hello"})
//	// ... handle result/error ...
func Dial(ctx context.Context, destURI string) (*Client, error) {
	// Create a default config, explicitly setting AcquireOnCreate=true
	// to ensure the connection is validated during the dial process.
	config := ClientPoolConfig{
		URI:             destURI,
		AcquireOnCreate: true,
	}
	// Delegate to DialWithConfig.
	return DialWithConfig(ctx, config)
}

// DialWithConfig establishes a connection using a provided ClientPoolConfig
// and returns a [*Client] ready for making simplified RPC calls.
//
// It's similar to [Dial] but allows customization of the underlying connection
// pool's behavior (e.g., timeouts, size, retries, AcquireOnCreate) via the `config` parameter.
// The `URI` field within the provided `config` specifies the destination address.
//
// See [DialTransport] for details on supported URI schemes specified in `config.URI`.
//
// Example:
//
//	// Example: Dial with custom settings, deferring initial connection.
//	customConfig := jsonrpc2.ClientPoolConfig{
//	    URI:             "tcp:localhost:9090",
//	    MaxSize:         5,
//	    IdleTimeout:     2 * time.Minute,
//	    Retries:         3,
//	    DialTimeout:     10 * time.Second,
//	    AcquireOnCreate: false, // Defer connection until first call
//	}
//	bc, err := jsonrpc2.DialWithConfig(context.Background(), customConfig)
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer bc.Close()
//
//	response, err := bc.Call(context.Background(), "echo", []string{"hello"})
//	// ... handle result/error ...
func DialWithConfig(ctx context.Context, config ClientPoolConfig) (*Client, error) {
	// Create the pool using the provided config and the default DialTransport function.
	// NewClientPool will respect the AcquireOnCreate setting within the config.
	pool, err := NewClientPool(ctx, config)
	if err != nil {
		return nil, err // Failed to create pool (likely connection failure)
	}

	// Wrap the pool in a Client.
	bc := &Client{pool: pool}
	// Initialize the atomic ID with a random starting value.
	//nolint:gosec // We just want to avoid always starting at 0
	bc.id.Store(rand.Uint32())

	return bc, nil
}
