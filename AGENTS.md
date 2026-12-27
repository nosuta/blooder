# AGENTS.md

Guidance for AI coding agents working in the **blooder** repository.

blooder is the Blood replacement for `../godash`: a Flutter ↔ native bridge
core where the application backend is written in Blood instead of Go. The
Dart side (`lib/bridge`, generated clients) and the wire format
(`proto/core.proto`) stay identical to godash; only the native/web backend
implementation language changes.

## Ground rules

- **Comments and docs in English**, even if the user writes in another language.
- **Do not commit** unless explicitly asked.
- **Never edit generated files** (`DO NOT EDIT`); change the generator.
  Bridge runtime files shipped to projects are source-of-truth but deliberate
  to change.
- **Performance changes need evidence.** The reference numbers are in
  `../godash/benchmark/RESULTS.md` (hot path ~0.5µs mean, async envelope
  ~40–48µs p50 on macOS arm64). A port must measure against them, not assume.
- **Pre-alpha Blood**: pin the toolchain; Blood crypto/TLS unaudited.
- `blood check` / `blood test` must pass for Blood code; Dart side stays
  clean under `flutter analyze` (0 issues), as in godash.
- Wasm builds need `source ~/.local/wasi-sdk-env.sh` (see `docs/TODO.md`).

## Architecture invariants (inherited from godash — do not break)

### 1. Stable C ABI (Dart side is unchanged)

Dart resolves these symbols dynamically (`lib/bridge/native_library.dart`);
their signatures are the contract, verified against a Blood `@export` spike:

```c
int64_t InitializeDartAPI(void *api);
void    RPC(int64_t port, BytesContainer *payload);   // { void *message; int size; } = 16B/align8
void    FreeBytesContainer(BytesContainer *payload);
int32_t <Service>_<Method>(void *req, void *resp);   // hot path, 0 = OK
```

### 2. Allocator contract (native)

*Whoever allocates frees.* Request containers: Dart allocates and frees.
Response/push containers: the native side allocates (C heap) and Dart frees
them **through the exported `FreeBytesContainer`**, never with Dart's
`malloc.free`. Keep the container alloc/free in the vendored C shim
(`bridge.c` / `dart_api_dl.c` from godash `dart_api/`) so the C allocator
both allocates and frees, exactly as in godash. Hot-path buffers: Dart
allocates, native only borrows during the call.

Dispatcher snapshot: Dart frees the request container as soon as `RPC`
returns, but the handler runs later on a dispatcher thread (§6). The shim
therefore snapshots the container bytes (C `malloc` + `memcpy`) inside the
`RPC` export, before returning, and frees the snapshot only after `Dispatch`
returns. Blood borrows the snapshot for the duration of `Dispatch` and
copies anything it retains (path, payload). Note godash's `bridge.c` only
*frees* — the alloc/copy helpers are blooder additions to the vendored shim,
kept separate from the vendored code.

### 3. Unary calls are async; hot path stays synchronous

All unary RPCs run async (export parses the request, spawns work off the
Dart platform thread, posts responses via the native port). There is no
synchronous unary FFI path — it froze the UI in godash and must not return.
The packed hot path is the deliberate exception: synchronous, scalar-only,
`@export`-shaped, a few µs per handler.

Mechanism (§6): the `RPC` export itself must not parse or dispatch — it
snapshots the request bytes and hands off to a C dispatcher thread, then
returns immediately. Parsing, dispatch, and handler execution all happen
on dispatcher/pool threads, never on the Dart platform thread.

### 4. Envelope wire format is a compatibility boundary

`proto/core.proto` field numbers and oneof semantics never change. The
Blood envelope marshal must be byte-compatible; the web worker stamps
`Response.request_port`, native leaves it unset (0) because the
`ReceivePort` already identifies the call.

### 5. Dynamic bindings, no ffigen

No `ffigen_config.yaml`, no generated `native_library.g.dart`. Dart typedefs
must not carry positional parameter names; `package:fixnum`'s `Int32`
shadows `dart:ffi.Int32` — use prefixed `ffi.Int32` in native typedefs.

### 6. Embedding runtime (decided: C dispatcher threads)

Decided by spike + probe on blood 0.0.25 (2026-12-28); do not re-litigate
without new evidence:

- `@export` functions may only `need` extern services — never
  `std.tasks.Tasks` (the compiler rejects it). Task-using exports wire
  `provide { std.tasks.PoolTasks } { ... }` inside their own body.
- A foreign thread calling an `@export` that allocates and runs scoped
  `fork`/`join` works **without** explicit `blood_thread_enter` — the
  thread is adopted on its first allocation. The shim still calls
  `blood_thread_enter/leave` explicitly around dispatch for a deterministic
  per-thread lifecycle, and checks `blood_last_trap_code()` immediately
  after the entry returns (entries return zero on trap; the generated
  `--emit-header` declares both).
- There is **no detached task spawn**: `fork` outside `scope { ... }` is a
  compile error, so an export cannot start a handler and return. The C
  shim therefore owns the threading:
  - `RPC` (Dart platform thread): snapshot bytes, `pthread_create`, return.
  - Dispatcher pthread: `blood_thread_enter()` → Blood-only `@export
    Dispatch(port, ptr, len)` (blocks for the call's lifetime; unary or
    stream) → trap-code check → `blood_thread_leave()` → free snapshot.
  - Watchdog pthread: sleeps 5s, calls a Blood `Tick` export for the
    slow-RPC scan (a scoped fork cannot outlive the call that created it).
  - `Dispatch`/`Tick` are shim-internal exports; Dart never resolves them.
- Thread-per-request, not a fixed pool: long-lived streams must not
  exhaust a pool and block unary calls (the goroutine model). Revisit only
  with benchmark evidence at the Phase 2 gate; `pthread_create` cost is
  part of what that gate measures.
- Responses may be posted from any Blood pool thread:
  `Dart_PostCObject_DL`/`Dart_CloseNativePort_DL` are dart_native_api
  symbols, documented any-thread safe in `dart_api_dl.h`.
- The Dart platform thread only runs `InitializeDartAPI`/`RPC`/
  `FreeBytesContainer`, which are extern forwards with no Blood-heap
  allocation; it needs no explicit registration. If a future export
  allocates on that thread, the entry wrapper adopts it automatically.
- Native-only: the web target (Phase 5) has no dispatcher threads —
  wasm is single-threaded and the JS host drives dispatch directly.

## Code generation pipeline (target)

| tool | output |
|---|---|
| `protoc-gen-blood-godash` (new) | `<file>.godash.blood` handler/service + dispatcher, `<file>.hot.blood` packed path |
| `protoc-gen-dart-godash` | Dart client (initially reused from ../godash; port last) |
| blooder `prepare` wiring | `blood/main*.blood`, dispatcher wiring, `version.dart` |

Generated Blood handlers replace Go `*_server.go` — this is a breaking
change for backend authors and gets a major version bump. The Dart client
API does not change.

## Build / test (target state)

```sh
blood check && blood test
# Native libraries (the three platforms godash supports):
source ~/.local/wasi-sdk-env.sh   # only for wasm targets
blood build app.main --emit cdylib    --target macos-arm64   -o libapp.dylib
blood build app.main --emit staticlib --target ios-arm64     -o libapp.a
blood build app.main --emit cdylib    --target android-arm64 -o libapp.so
```

Windows/Linux native were unsupported in godash and stay out of scope
(Blood can build them, but nothing in the Dart bridge targets them yet).

## Repo map (target layout)

| path | what it is |
|---|---|
| `csrc/` | vendored godash C glue (`bridge.c`, `dart_api_dl.c`, headers) + blooder dispatcher-thread/alloc extensions to `bridge.c` (§6) |
| `dart_api/` | Blood bindings over the C shim (InitializeDartAPI, PostPointerAddress, containers) |
| `rpc/` | dispatch core: Call/CallSink, push, reverse calls, port cancel |
| `pb/` | envelope types + marshal (hand-written, wire-compatible) |
| `hotlayout/` | packed-layout computation shared with generators |
| `web/` | wasm worker entry (last phase; JS host owns postMessage) |
| `cmd/protoc-gen-blood-godash/` | Blood protoc plugin |
| `docs/TODO.md` | phased plan |

## Status

Phase 0 scaffold is in place: `package.blood` (toolchain pinned
`0.0.25`), `main.blood` seed exports, vendored `csrc/` (incl. the Dart
header closure), `scripts/wasm-env.sh` + `wasmwrap/clang`. `blood check`
and `blood test` pass; macOS cdylib and both wasm cdylib targets build
from the seed. The export ABI was previously verified end-to-end in a
Blood spike (macOS cdylib / iOS staticlib / Android cdylib), and the
embedding contract is decided (§6: C dispatcher threads, probe-verified
on blood 0.0.25). Phase 1 (shim dispatcher + `dart_api`/`pb`/`rpc` cores)
is next. See `docs/TODO.md`.
