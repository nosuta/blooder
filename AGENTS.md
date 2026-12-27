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

### 3. Unary calls are async; hot path stays synchronous

All unary RPCs run async (export parses the request, spawns work off the
Dart platform thread, posts responses via the native port). There is no
synchronous unary FFI path — it froze the UI in godash and must not return.
The packed hot path is the deliberate exception: synchronous, scalar-only,
`@export`-shaped, a few µs per handler.

### 4. Envelope wire format is a compatibility boundary

`proto/core.proto` field numbers and oneof semantics never change. The
Blood envelope marshal must be byte-compatible; the web worker stamps
`Response.request_port`, native leaves it unset (0) because the
`ReceivePort` already identifies the call.

### 5. Dynamic bindings, no ffigen

No `ffigen_config.yaml`, no generated `native_library.g.dart`. Dart typedefs
must not carry positional parameter names; `package:fixnum`'s `Int32`
shadows `dart:ffi.Int32` — use prefixed `ffi.Int32` in native typedefs.

### 6. Embedding runtime

Blood `cdylib`/`staticlib` exports require `blood_thread_enter` semantics
for foreign threads. Determine and document how the Dart platform thread
and background Blood tasks register before relying on task spawning from
`RPC`. The generated header (`--emit-header`) declares
`blood_thread_enter/leave` and trap-code accessors; entries return zero on
trap, so check `blood_last_trap_code()` where the C ABI has no error channel.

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
| `csrc/` | vendored godash C glue (`bridge.c`, `dart_api_dl.c`, headers) |
| `dart_api/` | Blood bindings over the C shim (InitializeDartAPI, PostPointerAddress, containers) |
| `rpc/` | dispatch core: Call/CallSink, push, reverse calls, port cancel |
| `pb/` | envelope types + marshal (hand-written, wire-compatible) |
| `hotlayout/` | packed-layout computation shared with generators |
| `web/` | wasm worker entry (last phase; JS host owns postMessage) |
| `cmd/protoc-gen-blood-godash/` | Blood protoc plugin |
| `docs/TODO.md` | phased plan |

## Status

Scaffolding phase. The export ABI was verified end-to-end in a Blood spike
(macOS cdylib / iOS staticlib / Android cdylib export the exact Dart
symbols). See `docs/TODO.md`.
