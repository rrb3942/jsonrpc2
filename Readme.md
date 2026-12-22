# jsonrpc2

[![Go Reference](https://pkg.go.dev/badge/github.com/rrb3942/jsonrpc2.svg)](https://pkg.go.dev/github.com/rrb3942/jsonrpc2)

`jsonrpc2` provides a robust and extensible Go implementation of the [JSON-RPC 2.0 protocol specification](https://www.jsonrpc.org/specification).

## Overview

This library facilitates communication between clients and servers using JSON-RPC 2.0. It is **not compatible with JSON-RPC 1.0**. The core design focuses on a clear client-server architecture. Bi-directional communication (server initiating requests to the client) is not currently supported.

## Features

*   **Transport Agnostic**: Supports various underlying transports:
    *   Stream-based connections (`net.Conn` like TCP, Unix sockets) via `Server.Serve`, `Server.ServeDetached`, and `Client`.
    *   Packet-based connections (`net.PacketConn` like UDP, Unix datagram) via `Server.ServePacket` and `Client`.
    *   HTTP(S) via `HTTPHandler` for servers and `DialTransport` for clients.
*   **Request Validation**: Servers require `"jsonrpc":"2.0"` and a non-empty string `method`.
    *   Envelope member names (`jsonrpc`, `method`, `params`, `id`) match case-sensitively; any other member, including a case variant such as `"Method"`, is ignored.
    *   A duplicate envelope member is `-32600 Invalid Request`, as is an empty `method`.
    *   Malformed UTF-8 bytes and unpaired surrogate escapes are `-32700 Parse Error`s.
*   **JSON**: The built-in codecs use `encoding/json/v2` and `jsontext` for typed values and parsing, and JSON handling is not pluggable. Case-sensitive matching is the default, since v2 honors a `case:ignore` tag. The public API still uses encoding/json's `RawMessage` and `Number`. Errors include `*jsontext.SyntacticError` and `*json.SemanticError` for parsing and conversion, as well as transport errors and package sentinels.
*   **Framing**: HTTP adds no framing newline. The stream writer appends `\n` after each payload, for server responses and client requests, and keeps any whitespace that raw JSON carries. A receiver with a stream size limit counts that separator toward its next message. Raw JSON is written verbatim.
*   **Requirements**: Go 1.27.
*   **Extensible**: Easily integrate custom logic:
    *   **Middleware/Hooks**: Use `Binder` for server lifecycle management and `Callbacks` for event handling (errors, panics).
    *   **Method Routing**: Use `MethodMux` to route incoming requests to specific handler functions based on the method name.
*   **Concurrency Control**: Configure server-side concurrency using `RPCServer` options (`NoRoutines`, `SerialBatch`, `SetMaxInFlight`).
*   **Context Propagation**: Leverages Go's `context` package for cancellation and passing request-scoped values (`CtxHTTPRequest`, `CtxNetConn`, etc.).
*   **Client Pooling**: Built-in connection pooling (`ClientPool`) for managing client connections efficiently.
*   **Simplified Client**: `Client` provides a straightforward interface for simple request/response scenarios.

## Basic Usage

See the [Go package documentation](https://pkg.go.dev/github.com/rrb3942/jsonrpc2) for detailed API information. To upgrade from v0.1.x, see the [v0.2.0 migration guide](docs/migration-v0.2.0.md).

### Server (TCP Example)

```go
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/rrb3942/jsonrpc2"
)

// Simple echo handler function
func echoHandler(ctx context.Context, req *jsonrpc2.Request) (any, error) {
	// Access parameters via req.Params.Unmarshal(&yourStruct) or req.Params.RawMessage()
	log.Printf("Received echo request with params: %s", string(req.Params.RawMessage()))
	return req.Params.RawMessage(), nil // Echo back the parameters
}

func main() {
	mux := jsonrpc2.NewMethodMux()
	mux.RegisterFunc("echo", echoHandler) // Register the "echo" method

	server := jsonrpc2.NewServer(mux)
	server.OnListen = func(_ string, addr net.Addr) {
		log.Printf("JSON-RPC server listening on %s", addr)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Run the server until context is cancelled
	// ListenAndServe handles listener creation and shutdown.
	if err := server.ListenAndServe(ctx, "tcp::9090"); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Printf("Server error: %v", err)
	}
	log.Println("Server shut down gracefully")
}

```

### Adding and removing listeners

To add and remove listeners while the `Server` runs, make each listener yourself and call `Server.ServeDetached` once per listener, each with its own cancelable context. Canceling that context closes only that listener and stops accepting; clients already connected stay connected, because accepted connections belong to the `Server`, not to the context. When the `Server` is retired, call `Server.ShutdownDetached` with a timeout context. It stops every `ServeDetached` loop, cancels in-flight requests (they are not drained), and waits for the connections to finish. It is permanent and does not stop `Serve`, `ListenAndServe`, or `ServePacket`. `ServeDetached` returns `jsonrpc2.ErrServerClosed` after shutdown, so treat that as a normal exit. Ending only one listener's clients is not provided: use one `Server` per group of listeners, or plain `Serve` for that listener.

```go
server := jsonrpc2.NewServer(mux)

ln, err := net.Listen("tcp", ":9091")
if err != nil {
	log.Fatal(err)
}

lctx, removeListener := context.WithCancel(context.Background())
done := make(chan struct{})

go func() {
	defer close(done)

	if err := server.ServeDetached(lctx, ln); err != nil && !errors.Is(err, jsonrpc2.ErrServerClosed) {
		log.Printf("Listener error: %v", err)
	}
}()

// Later: stop accepting on this listener; connected clients stay up.
removeListener()
<-done

// When retiring the server: cancel in-flight requests and wait for connections.
sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()

if err := server.ShutdownDetached(sctx); err != nil {
	log.Printf("Shutdown error: %v", err)
}
```

### Client (TCP Example)

```go
package main

import (
	"context"
	"log"
	"time"

	"github.com/rrb3942/jsonrpc2"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Dial establishes the connection and creates a basic client.
	// It uses a ClientPool internally.
	client, err := jsonrpc2.Dial(ctx, "tcp:localhost:9090")
	if err != nil {
		log.Fatalf("Failed to dial server: %v", err)
	}
	defer client.Close() // Important to close the client connection pool

	// Optional: Set a default timeout for all calls via this client instance.
	client.SetDefaultTimeout(5 * time.Second)

	params := map[string]string{"message": "hello world"}
	var result map[string]string // Variable to hold the result

	// Call the "echo" method on the server
	// Client handles request ID generation.
	// Pass params directly (must be marshalable to JSON object/array or nil).
	response, err := client.Call(ctx, "echo", params)
	if err != nil {
		// This error could be a connection error, timeout, etc.
		log.Fatalf("RPC transport/call failed: %v", err)
	}

	// Check if the response itself indicates a JSON-RPC error
	if response.IsError() {
		log.Printf("Server returned JSON-RPC error: Code=%d, Message=%s, Data=%v",
			response.Error.Code, response.Error.Message, response.Error.Data.RawMessage())
		return
	}

	// Process the successful result
	// Use response.Result.Unmarshal(&yourStruct) or response.Result.RawMessage()
	if err := response.Result.Unmarshal(&result); err != nil {
		log.Fatalf("Failed to unmarshal result: %v", err)
	}
	log.Printf("Server responded successfully: %v", result)
}
```

## Endpoint URIs and TLS listeners

Use `jsonrpc2.ParseURI` to validate a URI and get its network, address, and
TLS and HTTP flags. Scheme names are case-insensitive. TCP, UDP, and TLS
endpoints use `scheme:host:port` (for example, `tls:localhost:9443`).
Unix endpoints use a socket path, such as `unix:///tmp/rpc.sock`.

Set `Server.TLSConfig` with a certificate or certificate callback to serve
`tls:`, `tls4:`, `tls6:`, or `https://` endpoints. For example,
`https://localhost:8443/rpc` serves JSON-RPC over HTTPS at `/rpc`.
Set `Server.HTTPErrorLog` to receive HTTP and HTTPS server errors, including
TLS handshake failures. HTTP and HTTPS request contexts inherit values from the
`ListenAndServe` context and are canceled when shutdown starts, whether the
context is canceled or serving fails. `Server.HTTPShutdownTimeout` bounds the
wait for handlers that ignore cancellation.

## Message size limits

`Server.MaxMessageSize` and `RPCServer.MaxMessageSize` apply to stream and packet servers, and `Server.MaxMessageSize` also sets `HTTPHandler.MaxBytes`; `HTTPHandler.MaxBytes` can also be set directly. Servers reject larger requests with JSON-RPC error `ErrMessageTooLarge` (code -32001). A nonpositive `MaxMessageSize` disables the stream limit and selects `DefaultPacketBufferSize` for packets. On streams the limit counts the bytes read for one message, including whitespace before its value. Each packet routine allocates the effective datagram limit plus one byte, so a large limit shared with packet servers costs that much per routine. An oversized datagram is discarded, with a best-effort Message too large reply when the sender address is known; larger limits accommodate IPv6 UDP and Unix datagrams. HTTP also returns status 413 when `MaxBytes` is exceeded. HTTP response bodies read by `DialTransport` have no size limit, as with net/http's client. Stream replies are best-effort: a sufficiently large request may reset the connection before the client reads the response, so a plain connection error remains a transport failure. An oversized notification may leave a null-ID rejection that the next call on a reused network connection receives; use Call when exact attribution matters.

`RPCServer.MaxBatch` and `HTTPHandler.MaxBatch` limit the number of entries in a batch; a nonpositive value means unlimited. A larger batch is refused as a whole with a single null-ID `ErrMessageTooLarge` reply, so the sender can split it. The server observes the refusal through `Callbacks.OnDecodingError`, which receives `ErrBatchTooLarge` and the complete batch message. Clients can tell it from a byte-size refusal with `errors.Is(resp.Error, jsonrpc2.ErrBatchTooLarge)`; `errors.Is(resp.Error, jsonrpc2.ErrMessageTooLarge)` is true for both. On the wire, the batch refusal's `Data` is a string, while a byte-size refusal has no `Data`. Stream and packet servers keep serving, and HTTP returns status 200 rather than 413. A `TransportClient` keeps its connection, but `ClientPool` treats any null-ID `ErrMessageTooLarge` reply as fatal to the connection: it does not retry the batch, discards the connection and dials a new one for a later call. A batch of notifications over the limit also gets this reply, which a later call on a reused stream or datagram connection can receive. `TransportClient` does not match response IDs, so each call after that gets an earlier call's reply with no error: check response IDs or reconnect. `ClientPool` recovers by discarding the connection, and HTTP is unaffected.

## Idle timeout

`Server.IdleTimeout` and `RPCServer.IdleTimeout` bound reading each stream or packet message and writing each response; a nonpositive value disables the timeout. See [`RPCServer`](https://pkg.go.dev/github.com/rrb3942/jsonrpc2#RPCServer) for how the deadlines are set.

## Limiting messages in flight

By default, a stream or packet server handles every message it reads in its own goroutine with no limit, so a client that never reads its replies can grow memory without bound. `RPCServer.SetMaxInFlight` limits how many messages one `RPCServer` handles at once. A message counts until its reply is written or fails to write, and a batch counts as one. At the limit the server stops reading until a message finishes, and refuses and drops nothing itself. Set it from a `Binder`:

```go
server.Binder = jsonrpc2.NewFuncBinder(func(_ context.Context, rpc *jsonrpc2.RPCServer, _ context.CancelCauseFunc) {
	rpc.SetMaxInFlight(250)
})
```

At the limit the server cannot notice a disconnect, and on UDP the kernel drops datagrams once the socket buffer is full. The limit counts messages, not bytes, so set `MaxMessageSize` and `MaxBatch` too. Set `IdleTimeout` so that a reply the client never reads times out and frees its place. Each of a packet server's `PacketRoutines` has its own limit. See [`SetMaxInFlight`](https://pkg.go.dev/github.com/rrb3942/jsonrpc2#RPCServer.SetMaxInFlight) for details.

## Client notes

`DialTransport` and the default `Dial` configuration dial network transports immediately (`DialWithConfig` can defer acquisition); HTTP connects on the first request, so the first HTTP request can still fail after a successful dial. Stream notifications return after writing; HTTP notifications wait for the HTTP exchange, discard the RPC reply, and can return a response read error. Configure `Client.SetDefaultTimeout` before sharing the client, or synchronize it with calls on the client.

## License

MIT

***Copyright (c) 2025 Ryan Bullock***
