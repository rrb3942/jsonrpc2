# Workload benchmarks

Run the default harness from this directory with Go 1.27 or later. It uses
the parent checkout and labels its results `lib=std`.

```sh
~/.agents/bin/agent-lock bench -- go test -run='^$' -bench=. -benchtime=1x ./...
```

## Workloads

- A 103-key call-detail record (`cdr`) includes text, timestamps, intervals,
  numbers, bools, arrays, and nested objects. One request is 3,413 bytes with
  ID 1. The largest HTTP batch contains 292 requests in 997,365 bytes. The
  packet batch contains 19 requests in 64,877 bytes.
- A 16-key lookup record (`lrn`) includes timestamps, documentation IP
  addresses, fictional phone numbers, text, ints, and a bool. One request
  is 413 bytes with ID 1.
- The small request has three integer params and is 56 bytes.

The server benchmarks run each shape with three handlers. `handler=raw` reads
the length of the raw params. `handler=stage` walks params with sonic's `ast`
visitor. `handler=typed` decodes via `Params.Unmarshal` into structs with one
column per record field, or a slice of ints for the small request.

`BenchmarkHTTPBatch` calls `ServeHTTP` directly and reports `ns/elem` per request
in a POST. `BenchmarkStream` and `BenchmarkPacket` report `ns/msg` per JSON value
or datagram, respectively, and process 64 messages per iteration.
`BenchmarkStream` uses `streamIdleTimeout` on its fake connection, which
supports closing and setting deadlines. `BenchmarkPacket` runs without an
idle timeout.

`BenchmarkStreamMaxInFlight` pipelines 2,000 small requests per iteration, each
handled in its own goroutine, with no limit (`limit=0`) and with
`SetMaxInFlight(250)`. The legacy harness omits it.

`BenchmarkClient` sends requests over in-memory HTTP and stream transports
that return fixed responses. It measures single calls and batches for
`lrn` (`n=1` and `n=1000`) and `cdr` (`n=1` and `n=max`) and reports
`ns/elem` per request.

## Compare with an old tag

The `jsonrpc2_legacy` build tag selects the harness for v0.1.6 and v0.1.11.
It uses the old codec API and runs each workload with both `lib=std` and
`lib=sonic`. To try v0.1.11, run these commands from the `benchmarks` directory.
Set `tag=v0.1.6` to try that release.

```sh
tag=v0.1.11
scratch=$(mktemp -d)
git worktree add --detach "$scratch/$tag" "$tag"
cp -R . "$scratch/benchmarks"
(
    cd "$scratch/benchmarks" &&
    go mod edit -replace "github.com/rrb3942/jsonrpc2=../$tag" &&
    ~/.agents/bin/agent-lock bench -- go test -tags=jsonrpc2_legacy -run='^$' -bench=. -benchtime=1x ./...
)
git worktree remove "$scratch/$tag"
rm -r "$scratch"
```

For performance comparisons, collect repeated, interleaved samples under
`agent-lock bench --quiet`. The std rows have identical names in both builds.
Run benchstat separately for each legacy codec. For sonic, keep the legacy
sonic samples and ignore the `/lib` name component to align them with the
default harness.

```sh
benchstat -filter '/lib:std' legacy.txt current.txt
awk '$1 !~ /^Benchmark/ || $1 ~ /\/lib=sonic\//' legacy.txt > legacy-sonic.txt
benchstat -ignore /lib legacy-sonic.txt current.txt
```
