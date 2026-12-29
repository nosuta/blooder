# AGENTS.md

Guidance for AI coding agents working in the **blooder** repository.

blooder is a Flutter ↔ native bridge core where the application backend
is written in Blood. The Dart side (`lib/bridge`, generated clients) and
the wire format (`proto/core.proto`) are the stable contract; only the
native/web backend implementation language is Blood.

## Ground rules

- **Comments and docs in English**, even if the user writes in another language.
- **Do not commit** unless explicitly asked.
- **Never edit generated files** (`DO NOT EDIT`); change the generator.
  Bridge runtime files shipped to projects are source-of-truth but deliberate
  to change.
- **Performance changes need evidence.** The reference numbers are in
  `benchmark/RESULTS.md` (previous Go implementation: hot path ~0.5µs mean,
  async envelope ~40–48µs p50 on macOS arm64). A port must measure against
  them, not assume.
- **Pre-alpha Blood**: pin the toolchain; Blood crypto/TLS unaudited.
- **Release lockstep**: `package.blood` `version` == git tag
  `v<version>`; never move a published tag (`docs/RELEASING.md`).
- `blood check` / `blood test` must pass for Blood code; Dart side stays
  clean under `flutter analyze` (0 issues).
- Wasm builds need `source ~/.local/wasi-sdk-env.sh` (see `docs/TODO.md`).

## Architecture invariants (inherited — do not break)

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
(`bridge.c` / `dart_api_dl.c` in `dart_api/`) so the C allocator
both allocates and frees. Hot-path buffers: Dart
allocates, native only borrows during the call.

Dispatcher snapshot: Dart frees the request container as soon as `RPC`
returns, but handling happens later on the core thread (§6). The shim
therefore snapshots the container bytes (C `malloc` + `memcpy`) inside the
`RPC` export, before returning, and owns the snapshot in its job queue
until the supervisor has copied it out (`job_pop` frees it). Blood never
retains shim pointers beyond the copy. Note the vendored `bridge.c` only
*frees* — the alloc/copy/queue helpers are blooder additions to the
vendored shim, kept separate from the vendored code.

### 3. Unary calls are async; hot path stays synchronous

All unary RPCs run async (export parses the request, spawns work off the
Dart platform thread, posts responses via the native port). There is no
synchronous unary FFI path — it froze the UI previously and must not return.
The packed hot path is the deliberate exception: synchronous, scalar-only,
`@export`-shaped, a few µs per handler.

Mechanism (§6): the `RPC` export itself must not parse or dispatch — it
snapshots the request bytes into the shim job queue and returns
immediately. Parsing, dispatch, and handler execution all happen on the
core/pool threads, never on the Dart platform thread.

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
- There is **no detached task spawn** and **no mutable global state**
  (top-level values are `const`; `Shared`/`Channel`/`Sink` handles cannot
  cross the extern-service ABI — all probe-verified on blood 0.0.25). So
  an export cannot start a handler and return, and core state cannot live
  in a Blood global. Instead the C shim owns exactly **one core thread**
  (started by `InitializeDartAPI` via `pthread_once`) which calls the
  shim-internal Blood `@export RunCore` once. `RunCore` provides
  `PoolTasks` and runs a supervisor loop inside a scope that never exits:
  the supervisor owns all `rpc` core state in its task frame (inline
  `Mutex<CoreState>`), forks per-call handlers into that scope, and
  learns of completions through a Blood-internal channel.
  - `RPC` (Dart platform thread): thin extern forward — the shim
    snapshots the container into its job queue and returns. No thread is
    created per call; the queue is unbounded, so the platform thread
    never blocks.
  - Jobs cross C→Blood only as scalars + bytes (`job_peek` returns a
    flat `@repr(C)` record; `job_copy` fills a Blood buffer; `job_pop`
    frees the snapshot). The supervisor is the queue's sole consumer.
  - The slow-RPC watchdog scan runs on job-queue timeout (5s), no extra
    thread or `Tick` export needed.
  - `RunCore` is shim-internal; Dart never resolves it.
  - Background loops (added for Sync.Run-class live loops): the one
    sanctioned detour around "no detached spawn" is supervisor-owned —
    a handler calls `blooder.rpc.spawn_background(key, payload)`
    (a plain fn over the Shim extern, not a service: a shareable
    cross-package service need trips `unsigned_dep` in layer
    headers), which enqueues a kind=2 shim job; the supervisor forks
    a loop task running the app's `BackgroundLoop.run(key, payload)`
    (deduped by key) into its never-exiting scope and joins it when
    the loop returns (completion rides the done channel under
    negative synthetic ids, so no envelope Done posts). Loops stop
    by app-side flags, never by supervisor timer. On web there is
    no supervisor and the shim symbol is host-stubbed: spawn is
    inert. Generated wiring provides `NoopBackgroundLoop` unless
    the app entry point implements `BackgroundLoop`, and the Shim
    extern on web too (for `spawn_background` callers).
- Concurrency mirrors the previous goroutine model from the supervisor:
  handling one job never blocks jobs behind it (handlers are forks), so
  long-lived streams cannot starve unary calls. The enqueue path is a
  mutex-protected queue append; revisit only with benchmark evidence at
  the Phase 2 gate.
- Responses may be posted from any Blood pool thread:
  `Dart_PostCObject_DL`/`Dart_CloseNativePort_DL` are dart_native_api
  symbols, documented any-thread safe in `dart_api_dl.h`.
- The Dart platform thread only runs `InitializeDartAPI`/`RPC`/
  `FreeBytesContainer`, which are extern forwards with no Blood-heap
  allocation; it needs no explicit registration. If a future export
  allocates on that thread, the entry wrapper adopts it automatically.
- Web (Phase 5, done): no dispatcher threads — wasm is
  single-threaded (`std.perf.now_ns` frozen at 0, `sleep` immediate,
  cooperative tasks only within one export call; probe-verified).
  The JS host (`web/worker.js`, classic worker — the unchanged Dart
  bridge hardcodes `type: classic`) instantiates the module and
  drives a delivery-driven shell (`web/web_shell.blood`): each
  `gd_deliver` export runs the shared routing core (`handle_job`)
  and the handler synchronously to completion inside the call, with
  shell state in a `std.hot` box threaded as an opaque u64 handle
  (the nostr-blood web pattern). Reverse calls and relay
  WebSockets block on SharedArrayBuffer slots shared with
  the page shim (`web/web-shim.js`): the shim creates the
  SAB, captures the app's Worker via a constructor wrap
  (it must load before the app bootstrap), and posts the
  SAB directly — BroadcastChannel drops SAB-carrying
  messages in Chrome (arrive as null) and OPFS sync access
  handles lock files against shim writes for the whole
  handler (slice 34's OPFS design never completed
  Blood-side; layout now in `web/sab_layout.json`). Pool's
  web branch speaks the message-level
  `nostr.transport.JsWs` extern (`host_ws_*`) when a
  std.sys.Net probe fails ENOSYS. Remaining forced deviations:
  the 10s deadline cannot preempt a running handler
  (`gd_pump` scan is parity-only); stream handlers burst
  their frames. Egress is the
  `blooder.rpc.Transport` service: `DartTransport` natively,
  `WebTransport` on web (stamps `Response.request_port`, pushes
  stamp 0, posts via the `host_post` import). The web store
  does not use bsqlite's file VFS (toolchain wasm-Fs writes
  never reach the host): `concord.store.JsDb` implements
  sql.Db/sql.sqlite.Sqlite over the `host_db_request` JSON
  protocol to worker.js's createJsDb (official sqlite3.js
  OPFS build, downloaded by the CLI web build); app
  store-open sites branch on `host_is_web`. `bridge.c` /
  `dart_api_dl.c` / `host_stub.c` are empty on wasm32
  (`#ifndef __wasm32__`); the linker runs with `--allow-undefined`
  (`wasmwrap/wasm-ld`) so shim symbols become host-stubbed imports
  that are never called. The SharedArrayBuffer ring writer lives
  in the JS host (Atomics there), per-frame envelope fallback
  identical to the reference; `web/shared_ring_layout.json` is the
  single source of truth for the layout.
- Supervisor channel discipline (smoke-verified, easy to get wrong):
  a Blood `Channel` closes when its last `Sink` is released, losing
  later signals — supervisor-held channels keep a keep-alive Sink for
  the process lifetime. Reverse-call registrations are drained from
  the inbox **after** dequeue (Register is sent before the Push, so
  it is already queued when the reply job is dequeued; draining
  before the queue peek races it). Handler completions are
  forwarded back into the C queue as kind=1 done jobs
  (`Blooder_EnqueueDone`, supervisor watcher task): draining the
  done channel only after `job_peek` returns made Done wait up to
  the 5s watchdog tick (measured 5s envelope p50); the tick now
  only drives watchdog/deadline scans. `Channel.is_closed()` blocked in
  the supervisor loop with live sinks — the loop exits on an
  iteration counter instead. Fork jobs cannot move-capture outer
  locals; handler inputs travel through a Channel.

## Code generation pipeline (target)

| tool | output |
|---|---|
| `protoc-gen-blooder` | `<file>.blooder.blood` handler/service + dispatcher, `<file>.hot.blood` packed path |
| `protoc-gen-dart` (external) | Dart client generation (external plugin; port last) |
| `gen-blood-wiring` (+ `scripts/gen_proto.sh`) | app `main.blood`, `main_js.blood` (web `gd_*` exports), `rpc/handler.blood`, dispatcher wiring; `scripts/gen_version.sh` for `version.dart` |

Generated Blood handlers replace Go `*_server.go` — this is a breaking
change for backend authors and gets a major version bump. The Dart client
API does not change.

## Build / test (target state)

```sh
blood check && blood test
# Native libraries (the three platforms blooder supports):
source ~/.local/wasi-sdk-env.sh   # only for wasm targets
blood build app.main --emit cdylib    --target macos-arm64   -o libapp.dylib
blood build app.main --emit staticlib --target ios-arm64     -o libapp.a
blood build app.main --emit cdylib    --target android-arm64 -o libapp.so
```

Windows/Linux native were unsupported in blooder and stay out of scope
(Blood can build them, but nothing in the Dart bridge targets them yet).

## Repo map (target layout)

| path | what it is |
|---|---|
| `csrc/` | vendored C glue (`bridge.c`, `dart_api_dl.c`, headers) + blooder dispatcher-thread/alloc extensions to `bridge.c` (§6) |
| `dart_api/` | Blood bindings over the C shim (InitializeDartAPI, PostPointerAddress, containers) |
| `rpc/` | dispatch core: Call/CallSink, push, reverse calls, port cancel |
| `pb/` | envelope types + marshal (hand-written, wire-compatible) |
| `hotlayout/` | packed-layout computation shared with generators |
| `web/` | wasm worker: delivery-driven shell + `gd_*` exports, JS host (`worker.js`, owns postMessage + SAB ring writer), `shared_ring_layout.json` |
| `cmd/protoc-gen-blooder/` | Blood protoc plugin (Go, interim distribution) |
| `cmd/gen-blood-wiring/` | app wiring generator (Go, interim) |
| `cmd/blooder/` | the CLI in Blood (new/prepare/proto/lib/web/android/ios/macos/clean/reset/upgrade/doctor); template embedded via generated `template_data.blood` (`scripts/gen_template_data.sh`) |
| `docs/TODO.md` | phased plan |

## Status

Phase 1 native runtime core is in place: `dart_api` extern bindings,
the C job queue + core thread (`csrc/bridge.c` extensions), hand-written
`pb` envelope codec (byte-identical to the MarshalVT goldens), and
the supervisor `rpc` core with a built-in echo handler. `blood check`
and `blood test` pass (19 tests); `tool/ffi_smoke.dart` passes the full
vertical on macOS (init, unary with snapshot ownership, stream +
cancel, push, reverse call); macOS/iOS/Android libraries build with
the exact Dart symbols.

Phases 2–4 are in place since 2026-12-28: hot path (`hotlayout/`
packed-layout port + pointer accessors, `CalcService_Add`,
`tool/hot_bench.dart`, `benchmark/RESULTS.md` — hot mean 0.15µs,
envelope p50 38µs on macOS arm64; handler completions re-enter the
shim queue as kind=1 done jobs so Done never waits for the 5s tick).
Codegen: Go plugin `cmd/protoc-gen-blooder` (message
marshal/unmarshal via `blooder.pb` helpers, handler services,
dispatchers, reverse callers, push helpers, `<file>.hot.blood`),
wiring generator `cmd/gen-blood-wiring` (`main.blood`,
`rpc/handler.blood`, default `rpc/entrypoint.blood`); dispatch goes
through the shareable `blooder.rpc.Handler` / `EntryPoint` services
(the echo stub is `EchoHandlerLive`). Build pipeline (hybrid):
`scripts/build_native.sh` (macOS/iOS/iOS-sim/Android verified),
`scripts/gen_proto.sh`, `scripts/gen_version.sh` (blooder
`gen_go_build_version` port); template app `_template/_blood`
(echo/stream/hot/counter — counter in-memory, `bsqlite` swap-in
documented) verified end-to-end via `tool/template_smoke.dart` in a
temp workspace.

Phase 5 (web) is in place since 2026-12-28: delivery-driven web
shell (`web/web_shell.blood`, `gd_init/gd_deliver/gd_pump` exports,
bare-runtime echo entry + generated `main_js.blood` for apps),
`blooder.rpc.Transport` egress abstraction (DartTransport /
WebTransport with request_port stamping), classic-worker JS host
(`web/worker.js`) owning postMessage routing + the SharedArrayBuffer
ring writer, and `scripts/build_web.sh`. Verified by 8 new native
web-shell tests (host_stub log), `tool/web_smoke.mjs` against the
bare wasm (envelope protocol + ring + fallback), and a template-app
wasm build + node check (Init/Echo/ServerStream). Known web
deviations: reverse calls fail after posting the Push, the 10s
deadline cannot preempt, stream frames burst (see §6). The
web store bypasses bsqlite's file VFS (whose writes never
reach the host — toolchain wasm-Fs bug, still present in
0.0.26) via the JS-host SQLite: worker.js createJsDb loads
the official sqlite3.js/sqlite3.wasm OPFS build (downloaded
by the CLI web build, godash-style + OPFS quota patch) and
concord.store.JsDb implements sql.Db over host_db_request;
nosuta's store-open sites branch on host_is_web (see §6).

Phase 6 (CLI rewrite) is in place since 2026-12-28: `cmd/blooder/`
is a Blood CLI package (entry `blooder.main`) implementing
new/prepare/proto/lib/web/android/ios/macos/clean/reset/upgrade/
doctor over `std.sys.Process`/`std.sys.Fs`. Template assets are
embedded by codegen (`scripts/gen_template_data.sh` →
`template_data.blood`; Blood 0.0.25 has no embed facility).
`new <version>` pins the blooder dep to a tagged `.Git` package;
resolution order `$BLOODER_MODULE_DIR` > custom.mk `BLOODER_PATH`
> `../blooder` > Blood package cache. The Go codegen plugins are
built on demand into `<project>/.blooder/bin` (interim hybrid).
Verified: 8 CLI unit tests, doctor all-green, scaffold end-to-end
in a temp workspace (flags/piped prompts/version pin), proto
idempotency, lib macos (dylib; staticlib best-effort — Blood
0.0.25 hardcodes the MacOSX15.sdk sysroot)/ios (xcframework)/web
builds, template smoke on the scaffolded dylib, node check on
the scaffolded web wasm, clean. Android is arm64-only (no Blood
android-x64 target).

Phase 7 in progress since 2026-12-28: Step 0 parity gates are
scripted (`scripts/parity.sh`, core+full PASS locally; CI draft in
`.github/workflows/test.yml`, not yet run on GitHub) and Step 1
inventory is written (`../nosuta/docs/blooder-inventory.md` on the
nosuta `blood` branch: 19 services/146 RPCs, entrypoint 3.3k lines,
hot unused, concord-blood `client` facade still scaffold-only so
the full reference-app port sequences after it; web NIP-07 reverse
needs a product decision). Step 2 vertical slice is in place since
2026-12-28: nosuta root Blood package (`blood` branch) with
pb subset (message/emoji/pins; plugin oneof/map gap blocks
discover/event/invite), EntryPointLive opening+migrating the real
concord store, Emoji/Pins ported against StubEngine, Message 501
stub — native smoke, web node check and `flutter analyze` all pass
(web Init fails closed until the OPFS store). Step 3 prerequisite
landed since 2026-12-28: the plugin now generates map fields
(`Map<K, V>`, sorted-key marshal, unconditional entry fields) and
oneofs (payload enum + `.None`, presence-correct marshal), plus
keyword-method escaping (`Move` → `move_`) and the reverse-caller
`needs`/`fails` ordering fix; concord-blood's `client` facade has
landed. nosuta pb is regenerated for all 19 protos with 501 stub
layers for the 15 unported services (native smoke + web node
check + `flutter analyze` + parity all pass). The per-service
handler ports against `concord.client` then landed in nosuta
Step 3 slices 1-33 (LoginNip07 included via the
Transport stored-ctx + bounded reverse bridge; web store
unblocked via JS-host SQLite bypassing the toolchain
wasm-Fs bug, browser-verified Init+migrate over OPFS;
no 501s remain). Slice 35: web relay transport works —
Pool's web branch speaks JsWs message links over the
page shim's SharedArrayBuffer slots (the slice-34 OPFS
reverse-wait never completed Blood-side: OPFS sync
handles lock against shim writes; SAB must be posted
directly to the captured Worker, not via
BroadcastChannel), browser-verified end-to-end (Emoji
publish + DM giftwrap publish against a local relay with
a fake extension signer). Parity gates are
checked off (scripts/parity.sh --full PASS, CI green). See
`docs/TODO.md`.
