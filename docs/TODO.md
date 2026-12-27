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

- [ ] `package.blood` with pinned `toolchain:`; copy the export-ABI spike
      shape (BytesContainer `@repr(C)`, four `@export`s) as the seed.
- [ ] Vendor godash C glue into `csrc/`: `bridge.c`, `dart_api_dl.c`,
      `dart_api_dl.h`, `bridge.h` from `../godash/dart_api/`.
- [ ] wasi env script in-repo (`scripts/wasm-env.sh` →
      `source ~/.local/wasi-sdk-env.sh` + `wasmwrap/clang` from the
      nostr spike pattern).

## Phase 1 — Native runtime core (gate: one round-trip)

- [ ] `dart_api`: Blood `extern service` over the C shim —
      `Dart_InitializeApiDL` forwarding, `PostPointerAddress`,
      `CloseNativePort`, container alloc/free **in C** (allocator
      contract: Dart frees responses through our exported
      `FreeBytesContainer`).
- [ ] `pb`: envelope types + hand-written marshal/unmarshal,
      byte-compatible with `proto/core.proto` (Init/Cancel/RpcRequest/
      ReverseResponse; Error/Done/Push/RpcResponse). Reuse-buffer
      marshal optimization only after correctness vectors pass
      (`../godash/pb/envelope_test.go`).
- [ ] `rpc`: port dispatch semantics from `../godash/rpc/rpc.go`
      (async unary + streams, reverse-call pending map, port cancel,
      slow-RPC watchdog, streaming-path registry) as sans-I/O core with
      Blood tasks. Keep `request_port` stamping web-only.
- [ ] **Embedding spike (gate)**: `blood_thread_enter/leave` lifecycle
      when Dart's platform thread calls `RPC` and Blood tasks run on
      runtime threads. Decide where registration happens
      (`InitializeDartAPI` is the natural first call). Document the
      contract in AGENTS.md terms before building on it.
- [ ] Vertical smoke: Dart `Transport.unary` → `RPC` export → handler →
      `SendPointerAddress` response → Done, on macOS. Then streams,
      push, reverse call.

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

- Thread-enter contract (Phase 1 gate) — may force a C-side dispatcher
  thread in the shim.
- Interim CLI ownership: blooder-repo scripts vs ../godash cmd/godash
  calling `blood build` (recommend the latter until Phase 6).
- Dart protoc plugin: port now or ship the Go plugin as a stopgap?
- Linux/Windows native: godash unsupported them; keep unsupported?
