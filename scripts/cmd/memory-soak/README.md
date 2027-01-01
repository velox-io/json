# memory-soak

Runs a mixed Velox workload for minutes to days and fails when memory keeps
growing or a decoded result changes. It runs on Linux and macOS.

## Run

Build once, so that the binary records the commit it came from:

```sh
cd scripts/cmd/memory-soak
go build -o /tmp/memory-soak .

/tmp/memory-soak -duration 5m                     > soak.jsonl   # smoke test
/tmp/memory-soak -duration 6h  -profiles soak-6h  > soak-6h.jsonl
/tmp/memory-soak -duration 24h -profiles soak-24h > soak-24h.jsonl
```

`-procs 3` limits the CPU used. On macOS put `caffeinate -i` in front of long
runs. To prove on your machine that a leak is found, inject one. This run must
exit with 1:

```sh
/tmp/memory-soak -duration 15m -inject-leak-bytes 32   # per 100 operations
```

Output is one JSON object per line: `start`, one `sample` per interval, and a
final `summary` with the status and the trend of every metric.

| Exit | Status | Meaning |
| --- | --- | --- |
| 0 | `pass` | no sustained growth, every result intact |
| 1 | `growth`, `corruption` | a finding, see `detail` and `trends` |
| 2 | `stalled` | a worker hung, stacks are on stderr. Usage errors and Go runtime crashes also return 2 |
| 3 | `insufficient_samples`, `inconclusive` | no verdict, run longer |
| 130 | `interrupted` | SIGINT or SIGTERM, never a pass |

A finding names the workload, worker and operation. `-only` runs single
workloads, which is the way to isolate growth.

## What it checks

32 goroutines pick operations at random: fixed structs, `map[string]any`,
recursive types, a large document followed by a small one, malformed input,
hooks that re-enter, fail or panic, 96 root types, `Stream` fields, `Decoder`
over short reads, `Value` documents, and encoding. `regressions.go` adds the
shapes that once broke memory safety or returned wrong data: variants, content
after a stream, destinations that already hold values, trailing tokens,
embedded pointers, deep nesting, `DeepCopy`, maps whose value type leads back
to the map, and types with a `Value` that the input leaves out. ZeroCopy is on, off or
unset at random. Expected values come from `encoding/json` and are compared
after every call. Each worker keeps one result in about a thousand, verifies
it again after a garbage collection at the next sample, and then drops it.

There is no throttle, no memory limit and no `GOMAXPROCS` cap by default. A
memory limit would make the collector work harder and hide a slow leak.

## How growth is judged

At each sample all workers stop, the kept results are dropped, and two
collections empty `sync.Pool`. The first fifth of the run is warm-up. The rest
is reduced to eight medians against operations, not time, so other load on the
machine does not bend the line. `growth` needs all of:

- a rise of at least the floor (`-heap-floor-mib`, `-rss-floor-mib`),
- a rank test that finds the medians rising (p < 0.01),
- a second half that rises at least half as fast as the whole.

The last half is judged on its own too, so a cache that fills early cannot
hide a leak. Live heap, objects, spans in use, resident memory and goroutines
are judged separately.

`detectable_per_op` in the summary is the smallest even leak that the run
would have found reliably:

    max(1.25 * floor, 14 * standard error of a block median) / operations after warm-up

It falls with the number of operations, so a longer run finds smaller leaks.

## Reading a rise

| Cause | How it looks | How to confirm |
| --- | --- | --- |
| True leak | `heap_alloc_bytes` and `heap_objects` rise evenly to the end, `growth` | the slope per operation stays the same in a longer run; `go tool pprof -diff_base baseline.pprof end.pprof` names the allocation |
| Cache high-water mark | a rise that flattens, `high_water` or `flat` | a longer run ends at the same level. Descriptors per type, parser reserves and pools stop growing once every type and size was seen |
| Small results pinning a large arena | `heap_alloc_with_retained_bytes` is far above `heap_alloc_bytes`, few objects | goes away when the results are dropped. In your own program, the heap grows with the number of results you keep, and the profile shows `MakeDirtyBytes` or input buffers. Copy what you keep, or marshal with `BufSize` |
| Memory not returned to the OS | `rss_bytes` high while the heap is flat and `heap_released_bytes` is large | `resident_bytes` stays flat. macOS keeps counting released pages in RSS, so `resident_bytes` subtracts them there. That adds an offset, so only its trend means something and it can be negative |
| Memory outside the Go heap | `resident_bytes` rises, all heap metrics are flat | not in a heap profile. Compare `go_sys_bytes`, then use `vmmap` or `/proc/PID/smaps` |

A small result can pin much more than its size. After one 1.5 MiB document of
a type, keeping one small `Marshal` result in a thousand held about 32 KiB for
each, and 39 bytes with `BufSize`. This is bounded by what you keep and is not
a leak.

## Limits

- Types and indent strings are fixed sets. Velox keeps a descriptor per type
  and a template per `MarshalIndent` prefix and indent for the life of the
  process, so a program that invents new ones without end grows without end.
- A leak confined to a workload that runs rarely is diluted: divide
  `detectable_per_op` by the share of that workload (`weight` in
  `workload.go`), or run it alone with `-only`.
- A leak below the detectable rate passes.
