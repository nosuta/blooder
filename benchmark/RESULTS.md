# Benchmark results — blooder bridge latency

First blooder measurements (Phase 2 gate), same harness shape as
the reference native bench harness: macOS arm64, blood 0.0.25,
Dart (Flutter SDK), 2026-12-28. Tool: `tool/hot_bench.dart`
(fresh `ReceivePort` per envelope call, 64-byte payload;
packed i32 add for the hot path).

## Results

| mode | n | min | p50 | p90 | p99 | max | mean |
|---|---|---|---|---|---|---|---|
| hot (`CalcService_Add`) | 20000 | 0 µs | 0 µs | 0 µs | 1 µs | 163 µs | 0.15 µs |
| envelope (async unary Ping) | 5000 | 22 µs | 38 µs | 52 µs | 99 µs | 312 µs | 39.8 µs |

Previous Go implementation reference (same machine class):
hot mean ~0.5 µs; async envelope p50 40–48 µs. Both blooder numbers are
in class; the hot mean is below the previous implementation's (Blood's export is a few
pointer reads/writes with no channel hop, and `p50 0 µs` is below the
`Stopwatch` microsecond resolution — the mean is the reliable figure).

## Finding: Done delivery latency (fixed before recording)

The first envelope run showed p50 ≈ 5.0 s per call: the supervisor only
drained handler completions after the C job queue's 5 s peek timed out
or the next request arrived. Fixed by forwarding completions back into
the shim queue as kind=1 (done) jobs (`Blooder_EnqueueDone` in
`csrc/bridge.c`, watcher task in `rpc/rpc.blood`), so the peek wakes
immediately on completion. The 5 s timeout now only drives the
watchdog/deadline scan. Envelope p50 went 5 s -> 38 µs.

## Reproduce

```sh
blood build blooder.initialize_dart_api --emit cdylib -o /tmp/libblooder.dylib
dart tool/hot_bench.dart /tmp/libblooder.dylib --mode hot --n 20000
dart tool/hot_bench.dart /tmp/libblooder.dylib --mode envelope --n 5000
# or the whole parity gate (includes both bench modes):
scripts/parity.sh --full
```

## Phase 7 rerun (2026-12-28, same harness/machine class)

| mode | n | min | p50 | p90 | p99 | max | mean |
|---|---|---|---|---|---|---|---|
| hot (`CalcService_Add`) | 20000 | 0 µs | 0 µs | 0 µs | 1 µs | 213 µs | 0.145 µs |
| envelope (async unary Ping) | 5000 | 23 µs | 34 µs | 47 µs | 87 µs | 233 µs | 36.9 µs |

Unchanged in class vs the Phase 2 record above (hot mean 0.15 µs,
envelope p50 38 µs); blooder reference remains hot ~0.5 µs mean /
envelope p50 40–48 µs.
