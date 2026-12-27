# blooder TODO

Blood replacement for `../godash` (Flutter ↔ Go bridge; ~16.9k Go lines
incl. generated protobuf). Dart side and `proto/core.proto` wire format
stay identical — verified by spike: Blood `@export` produces the exact
Dart ABI (`InitializeDartAPI`, `RPC(i64, BytesContainer*)`,
`FreeBytesContainer`, hot `<Service>_<Method>(void*,void*) -> i32`) on
macOS cdylib, iOS staticlib, and Android cdylib.

Strategy: runtime core first (hybrid with the existing godash CLI),
codegen second, CLI rewrite last, web last.

## Phase 0 — Scaffolding

- [x] `package.blood` with pinned `toolchain: "0.0.25"`; copy the
      export-ABI spike shape (BytesContainer `@repr(C)`, four `@export`s)
      as the seed in `main.blood` (package `blooder`). Phase 1 adds the
      shim-internal `RunCore` export (§6) and replaces the stub
      bodies.
- [x] Vendor godash C glue into `csrc/`: `bridge.c`, `dart_api_dl.c`,
      `dart_api_dl.h`, `bridge.h` from `../godash/dart_api/`, plus the
      header closure those files need to compile (`dart_api.h`,
      `dart_native_api.h`, `dart_version.h`,
      `internal/dart_api_dl_impl.h`, `DART_LICENSE`). `bridge.c` is then
      extended (clearly separated from vendored code, Phase 1) with
      blooder's dispatcher-thread and container alloc/copy helpers —
      godash's shim only frees; there is no C-side alloc or copy to vendor.
- [x] wasi env script in-repo (`scripts/wasm-env.sh` →
      `source ~/.local/wasi-sdk-env.sh` + `wasmwrap/clang` from the
      nostr spike pattern). Verified: macOS cdylib and both
      `wasm32-wasip1` / `wasm32-unknown-unknown` cdylib builds pass from
      the seed.

## Phase 1 — Native runtime core (gate: one round-trip)

- [x] `dart_api` + shim core thread: Blood `extern service` over the C
      shim — `Dart_InitializeApiDL` forwarding (`InitializeDartAPI`
      returns its result and starts the core), `PostPointerAddress`,
      `CloseNativePort`, container alloc/free/copy **in C** (allocator
      contract: Dart frees responses through our exported
      `FreeBytesContainer`). The shim (`csrc/bridge.c` extensions) also
      owns threading + the job queue (AGENTS.md §6): `RPC` snapshots the
      request into an unbounded mutex/condvar queue and returns; one
      core pthread (`pthread_once` from `InitializeDartAPI`) does
      `blood_thread_enter()` → shim-internal `@export RunCore` →
      trap-code check on exit; the supervisor consumes jobs via
      `job_peek` (5s timeout doubles as the watchdog tick) / `job_copy`
      / `job_pop`. Supervisor-probe-verified on blood 0.0.25.
- [x] `pb`: envelope types + hand-written marshal/unmarshal,
      byte-compatible with `proto/core.proto` (Init/Cancel/RpcRequest/
      ReverseResponse; Error/Done/Push/RpcResponse). Reuse-buffer
      marshal optimization only after correctness vectors pass
      (`../godash/pb/envelope_test.go`). Malformed input must fail as a
      typed error (→ `Error` + `Done`), never trap: an `@export` trap
      returns zero with no response posted.
- [x] `rpc`: port dispatch semantics from `../godash/rpc/rpc.go`
      (async unary + streams, reverse-call pending map, port cancel,
      slow-RPC watchdog, streaming-path registry; `rpc_test.go` as
      additional vectors) as sans-I/O core with Blood tasks. Keep
      `request_port` stamping web-only. Invocation model (supervisor
      actor, AGENTS.md §6): `RunCore`'s supervisor task owns all core
      state (cancels, reversePending, inflight, streamingPaths, push
      port, handler/entry-point hooks) in an inline `Mutex<CoreState>`
      in its frame — no globals exist in Blood. Per `RpcRequest` job it
      registers inflight/cancel state, forks the handler into its
      never-exiting scope, and learns completion via an internal
      channel (then joins the task and posts `Done`, mirroring godash's
      generated `RPC` export). The unary deadline is a forked
      sleep-and-cancel of the call token (streams exempt, as in
      godash). Reverse responses are routed by the supervisor itself
      (plain channel send) — never behind a pool fork, or blocked
      reverse calls could deadlock the reply path. Phase 1 ships a
      built-in echo handler (Ping/Feed/Push/Ask) as the default hook;
      Phase 3 wiring replaces it with generated registrations.
- [x] **Embedding contract (decided, was the gate)**: spike + probes on
      blood 0.0.25 proved: exports may only `need` extern services
      (`provide { PoolTasks }` inside the export body instead); foreign
      threads auto-register on first allocation, explicit
      `blood_thread_enter/leave` in the shim core thread is
      belt-and-braces; no detached `fork` and no mutable globals exist,
      and `Shared`/`Channel`/`Sink` handles cannot cross the extern
      ABI — hence the single-core-thread + C job-queue supervisor
      design (probe-verified end-to-end). Contract in AGENTS.md §6.
- [x] Vertical smoke: Dart `Transport.unary` → `RPC` export → snapshot
      → shim queue → supervisor → handler → `SendPointerAddress`
      response → Done, on macOS (`tool/ffi_smoke.dart`, raw `dart:ffi`,
      no Flutter needed). Assert the request container is freed right
      after `RPC` returns while the handler still completes (snapshot
      ownership). Then streams, port cancel, push, reverse call.

## Phase 2 — Hot path

- [ ] Port `internal/hotlayout` (scalar eligibility, natural C alignment,
      ascending field order) with its Go tests as vectors.
- [ ] Generated hot exports: `(void* req, void* resp) -> i32`, sync,
      borrow-only buffers. Gate: `../godash/benchmark` native bench —
      hot ~0.5µs mean / envelope ~40–48µs p50 class numbers on arm64;
      publish deltas in `benchmark/RESULTS.md` style notes.

## Phase 3 — Code generation

- [ ] `protoc-gen-blood-godash`: `<file>.godash.blood` (handler service
      interface + dispatcher: path routing, stream/unary split,
      streaming-path registration) and `<file>.hot.blood`.
      Reuse `../godash/cmd/protoc-gen-go-godash` logic shape (descriptor
      parsing via Blood `proto` package) and its tests as behavior spec.
- [ ] Dart plugin: reuse `../godash/cmd/protoc-gen-dart-godash` output
      unchanged initially (it emits Dart; port to Blood only if plugin
      distribution becomes a problem).
- [ ] Wiring generator: Blood `main` (native exports + `init` entrypoint/
      dispatcher wiring) and `main_js` (web, Phase 5). User handlers are
      Blood services behind `provide` — breaking change vs Go handlers,
      major version bump, migration note.

## Phase 4 — Build pipeline (hybrid interim)

- [ ] Replace `go build -buildmode=c-shared/c-archive` steps with
      `blood build`: macOS `--emit cdylib`, iOS `--emit staticlib`
      (device + simulator slices for xcframework), Android
      `--emit cdylib --target android-arm64`. Keep the existing godash
      CLI/build scripts in `../godash` driving these commands during the
      interim (blooder repo does not need to own the CLI yet).
- [ ] Template: `_template/_go` → `_template/_blood` (Blood handlers for
      echo/stream/hot/counter examples incl. SQLite-backed counter via
      `bsqlite`).
- [ ] `gen_marshal_std` / build-version generators: replace with Blood
      equivalents or fold into the protoc plugin.

## Phase 5 — Web worker

- [ ] JS host replaces `wasm_exec.js`: worker instantiates the Blood
      wasm module (`wasm32-unknown-unknown`, zero imports reported by
      the uri.web-style host pattern), owns `postMessage`
      (transferable envelopes), routes `request_port`, pushes.
- [ ] Blood worker entry mirrors `../godash/web` semantics: startup Done
      (port 0), Init handshake, unary/stream/reverse/cancel over the
      envelope, 10s unary deadline.
- [ ] SharedArrayBuffer ring (opt-in): ring writer side moves to the JS
      host (Atomics available there); Blood produces frames via import
      calls. Keep the `shared_ring_layout.json` contract byte-identical.
- [ ] SQLite on web via nostr-blood-style OPFS JS shim (shared with
      ../concord-blood store work — coordinate, don't duplicate).

## Phase 6 — CLI rewrite (last)

- [ ] Port `cmd/godash` (prepare/proto/lib/clean/reset/upgrade/doctor/
      scaffold) to Blood: subprocess via `std.sys.Process`, files via
      `std.sys.Fs`. Resolve template-asset embedding (godash used
      `go:embed`; find the Blood equivalent or ship assets as package
      data) — this is the main unknown.
- [ ] `godash new` pins the CLI version; preserve resolution order
      (`$GODASH_MODULE_DIR` equivalent for Blood packages) and the
      no-checkout consumption model (pub.dev Dart + tagged Blood package).

## Phase 7 — Consumers & parity

- [ ] Reference app: `../nosuta` GUI backend handlers rewritten in Blood
      (echo/stream + hot + concord-blood engine), Dart side untouched.
- [ ] Parity gates vs godash: wire vectors, ring-layout JSON checks
      (Go+Blood+Dart three-way), benchmark numbers, `flutter analyze`
      clean, web worker protocol tests ported.
- [ ] Tag/release flow mirrors godash (pubspec version = tag; Blood
      package tagged in lockstep; never move a published tag).

## Open questions

- Interim CLI ownership: blooder-repo scripts vs ../godash cmd/godash
  calling `blood build` (recommend the latter until Phase 6).
- Dart protoc plugin: port now or ship the Go plugin as a stopgap?
- Linux/Windows native: godash unsupported them; keep unsupported?
