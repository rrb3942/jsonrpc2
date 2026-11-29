# Migrating to v0.2.0

v0.2.0 removes pluggable JSON and the custom encoder and decoder seams. The built-in codecs use the standard library's `encoding/json/v2` and `encoding/json/jsontext` for typed values and parsing. The server owns stream, datagram and HTTP handling. The client uses its stream codec for network connections, including connected datagram sockets, and a separate HTTP transport. The public API still uses encoding/json's `RawMessage` and `Number`. Other exported identifiers keep their names and signatures. Error message text of the HTTP sentinels changed (prefix `jsonrpc2/http:`).

## API changes

### Removed

| v0.1.x | v0.2.0 |
|---|---|
| Vars `Marshal`, `Unmarshal`, `NewJSONEncoder`, `NewJSONDecoder`; interfaces `JSONEncoder`, `JSONDecoder` | None. JSON handling is not pluggable. |
| Interfaces `Decoder`, `Encoder`; func types `NewDecoderFunc`, `NewEncoderFunc`; funcs `NewDecoder`, `NewEncoder` | None. |
| `StreamDecoder`, `NewStreamDecoder`; methods `Decode`, `Unmarshal`, `Close` | None. |
| `StreamDecoder.SetLimit(n)` | `Server.MaxMessageSize`, `RPCServer.MaxMessageSize` or `HTTPHandler.MaxBytes` |
| `StreamDecoder.SetIdleTimeout(d)`, `StreamEncoder.SetIdleTimeout(d)` | `Server.IdleTimeout` or `RPCServer.IdleTimeout` |
| `StreamEncoder`, `NewStreamEncoder`; methods `Encode`, `Close` | None. |
| Interfaces `PacketDecoder`, `PacketEncoder`; func types `NewPacketDecoderFunc`, `NewPacketEncoderFunc`; funcs `NewPacketDecoder`, `NewPacketEncoder` | None. |
| `PacketConnDecoder`, `NewPacketConnDecoder`; methods `DecodeFrom`, `Unmarshal`, `Close` | None. |
| `PacketConnEncoder`, `NewPacketConnEncoder`; methods `EncodeTo`, `Close` | None. |
| `PacketConnDecoder.SetLimit(n)` | `Server.MaxMessageSize` or `RPCServer.MaxMessageSize` |
| `PacketConnDecoder.SetIdleTimeout(d)`, `PacketConnEncoder.SetIdleTimeout(d)` | `Server.IdleTimeout` or `RPCServer.IdleTimeout` |
| `DeadlineReader`, `DeadlineWriter` | None. |
| `NewStreamServerFromIO(...)` | `NewStreamServer(rw, handler)` |
| `NewRPCServerFromPacket(...)` | `NewPacketServer(conn, handler)` |
| `NewTransportClient(Encoder, Decoder)` | `NewTransportClientIO(rw)` |
| `HTTPBridge`, `NewHTTPBridge`; methods `Encode`, `Decode`, `Unmarshal`, `Close` | `DialTransport` with an `http` or `https` URL |
| `Server.NewDecoder`, `Server.NewEncoder`, `Server.NewPacketDecoder`, `Server.NewPacketEncoder` | None. Set `Server.MaxMessageSize` and `Server.IdleTimeout`. |
| `HTTPHandler.NewDecoder`, `HTTPHandler.NewEncoder` | None. Set `HTTPHandler.MaxBytes`. |

### Changed

| v0.1.x | v0.2.0 |
|---|---|
| `NewStreamServer(NewDecoder(rw), NewEncoder(rw), h)` | `NewStreamServer(rw io.ReadWriter, handler Handler) *RPCServer`, as `NewStreamServer(rw, h)` |
| `NewPacketServer(NewPacketDecoder(conn), NewPacketEncoder(conn), h)` | `NewPacketServer(conn net.PacketConn, handler Handler) *RPCServer`, as `NewPacketServer(conn, h)` |
| `Request.Params`, `Response.Result`, `Response.Error` and `Error.Data` tagged `omitempty,omitzero` | Tagged `omitzero`. Under v2, `omitempty` would drop empty `[]`, `{}` and `""` values, so `omitzero` keeps v1's omission behavior for these four fields. |

### Added

- `RPCServer.MaxMessageSize int64`: the per-message limit.
  - On a stream it counts the bytes read for one message, including any whitespace before its value. Exceeding it gives `ErrJSONTooLarge`. A nonpositive value disables the stream limit.
  - On a packet server it is the largest datagram accepted, and a nonpositive value selects `DefaultPacketBufferSize`. Larger values are allowed, to accommodate IPv6 UDP and Unix datagrams. Each packet routine allocates the effective limit plus one byte. An oversized datagram is discarded, with a best-effort Message too large reply when the sender address is known.
- `RPCServer.IdleTimeout time.Duration`: it applies per message, as v0.1.11's per-Decode timeout was. A positive timeout sets one stream read deadline per message (installed on the message's first underlying read) and one write deadline per response. If the stream lacks the applicable deadline method, the server closes it when it can be closed. Packet routines set deadlines on their shared socket. A nonpositive value disables it.
- `Server.MaxMessageSize` and `Server.IdleTimeout`: `Server` copies them to each stream and packet `RPCServer` it creates, and `Server.MaxMessageSize` also sets `HTTPHandler.MaxBytes` on the `HTTPHandler` it builds.

## Behavior changes

### Wire and validation

- Envelope member names match case-sensitively. Variants such as `"Method"` are ignored as unknown members instead of being rejected. A request whose only method member is a case variant is Invalid Request (missing method).
- A duplicate envelope member (`jsonrpc`, `method`, `params`, `id`) is Invalid Request. v0.1.x's default decoder let a later valid member overwrite an earlier one. Duplicate keys inside params are still accepted.
- `"method": ""` is Invalid Request.
- Malformed UTF-8 bytes and unpaired surrogate escapes anywhere in a request are Parse Errors.
- Input that `encoding/json` rejected but other JSON libraries accepted, such as raw control characters or invalid escapes, is a Parse Error.
- Malformed input handling varies by transport:
  - Stream: a syntax error gets a Parse Error reply, then serving stops. A frame cut short by EOF gets no reply.
  - Packet: Parse Error and Message too large replies are best effort. They are skipped without a sender address, and serving continues.
  - HTTP: 200 Parse Error for malformed JSON once the body passes the HTTP checks and the size budget. Other body read failures give 400.
- Invalid request envelopes and invalid batch elements carry the library's scanner diagnostic in `Error.Data` (for example "request requires a method string"). Empty-batch, batch-limit and notification-policy errors carry their own data or none. Codes and the null id are unchanged.
- HTTP has a single body budget (`MaxBytes`). HTTP adds no framing newline.
- The stream `MaxMessageSize` counts whitespace before the value.
- Stream frames, both server responses and client requests, always end in `\n`: the stream writer appends it after the payload and keeps any whitespace that raw JSON carries. v0.1.x's default encoder already ended frames with a newline. The JSON-RPC 2.0 specification defines no framing, and under RFC 8259 a `\n` between values is only whitespace. A receiver with a stream size limit counts that separator toward its next message.
- `Server.MaxMessageSize` applies to stream and packet servers as given. Each packet routine allocates the effective datagram limit (`DefaultPacketBufferSize` if the limit is nonpositive) plus one byte, so a large shared limit means a large buffer per routine. Set a smaller limit for packets, for example in a `Binder`.
- Params kept from a single-message request alias the message buffer (capped), instead of being an exact copy.
- Non-nil server raw results (`RawResponse`, `json.RawMessage`) are written verbatim, with no validation or compaction, where v0.1.x's default encoder compacted them; nil is written as `null`.

### JSON

These changes apply to handlers and clients.

- `Params.Unmarshal` and `Result.Unmarshal` match member names case-sensitively by default; v2 honors a `case:ignore` tag.
- A nil slice or map encodes as `[]`/`{}`, and a nil `[]byte` as `""`.
- `omitempty` no longer omits 0 or false; use `omitzero`.
- A `string` tag on a string or bool field is an error.
- `time.Duration` has no default encoding, and `[N]byte` encodes as base64.
- HTML is not escaped.
- Invalid UTF-8 in a Go string is a marshal error. A handler result containing it gets no reply and goes to `OnEncodingError`; client params containing it fail to send.
- Errors include `*jsontext.SyntacticError` and `*json.SemanticError` (from `encoding/json/v2`) for parsing and conversion, as well as transport errors and package sentinels.
- `Data.MarshalJSON` marshals through encoding/json/v2. A decoded JSON `null` stays available as raw JSON, and `Data.Unmarshal` returns `ErrEmptyData` when the stored Go value is nil.
- Handler results use pointer-receiver `MarshalJSON` methods. For example, returning `req.Params` invokes its method, while v0.1.x encoded it as `{}`.

### Client

- The client wire writer inserts nonempty raw params (`NewParamsRaw`) without validation or compaction and omits empty raw params.
- Raw request, notification and response bytes (`RawRequest`, `RawNotification`, `RawResponse`) are preserved inside transport framing, and a nil payload is encoded as `null`.
- For syntactically valid replies, rejected shapes give an error wrapping `ErrDecoding`, for example an array returned to `Call` or a boolean id.
- Calls decode eligible `application/json` replies even on non-2xx statuses. A non-2xx response without an eligible, decodable reply gives an error wrapping `ErrHTTPResponse`. Notifications ignore the HTTP status.
- `DialTransport` creates a client for the destination URI. Network transports dial immediately; HTTP connects on the first request, so the first HTTP request can still fail after a successful dial.
- Datagram clients accept replies up to `DefaultPacketBufferSize` bytes. An oversized reply returns `ErrJSONTooLarge` on this and later calls. As in v0.1.x, replies arrive without matching IDs to requests, so a duplicate or stray datagram can be returned by a later call.
- HTTP response bodies are read without a size limit, as with net/http's client.

### Build

- Go 1.27 is required. `GOEXPERIMENT=nojsonv2` is no longer supported, because the library imports `encoding/json/v2`, so a build with it fails.
