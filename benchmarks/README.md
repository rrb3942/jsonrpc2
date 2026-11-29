# Server workload benchmarks

From this directory, run the suite with Go 1.26 or later:

```sh
~/.agents/bin/agent-lock bench -- go test -run='^$' -bench=. -benchtime=1x -count=1 ./...
```

The module uses the parent checkout by default. To compare tags, copy this
directory outside the checkout and point the copy at the other checkout:

```sh
go mod edit -replace github.com/rrb3942/jsonrpc2=/absolute/path/to/checkout
```

Collect repeated, interleaved samples under `agent-lock bench --quiet --` and
compare the output with `benchstat`.

## Workloads

- CDR params have 103 keys modeled on `sipengine.cdr.v1`. Text values range
  from empty to 39 bytes, timestamps are 24-byte RFC 3339 strings where
  present, and intervals are 8–12-byte strings. The object includes ints,
  decimal numbers, bools, five text arrays, and nested JSON for route trace
  and STIR chain details. A request with ID 1 is 3,413 bytes. ID lengths
  increase within each batch. The HTTP `n=max` case is 292 requests in
  997,365 bytes, and the packet `shape=batch` case is 19 requests in
  64,877 bytes.
- LRN params have 16 keys, including RFC 3339 timestamps, documentation IP
  addresses, fictional 10-digit numbers, short text, three ints, and a bool.
  A request with ID 1 is 413 bytes.
- The small request has three integer params and is 56 bytes.

HTTP invokes `ServeHTTP` directly, and its `ns/elem` divides the cost of
one POST by the number of requests in the batch. Stream and packet iterations
process 64 messages. The `ns/msg` metric counts one JSON value or datagram
per message, including any requests it batches.
