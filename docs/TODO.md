# blooder TODO

Flutter ↔ native bridge (Blood backend; ~16.9k lines
incl. generated protobuf in the previous Go implementation). Dart side and `proto/core.proto` wire format
stay identical — verified by spike: Blood `@export` produces the exact
Dart ABI (`InitializeDartAPI`, `RPC(i64, BytesContainer*)`,
`FreeBytesContainer`, hot `<Service>_<Method>(void*,void*) -> i32`) on
macOS cdylib, iOS staticlib, and Android cdylib.

Strategy: runtime core first (hybrid with the existing Dart-side tooling),
codegen second, CLI rewrite last, web last.

## Phase 0 — Scaffolding

- [x] `package.blood` with pinned `toolchain: "0.0.25"`; copy the
      export-ABI spike shape (BytesContainer `@repr(C)`, four `@export`s)
      as the seed in `main.blood` (package `blooder`). Phase 1 adds the
      shim-internal `RunCore` export (§6) and replaces the stub
      bodies.
- [x] Vendor the C glue into `csrc/`: `bridge.c`, `dart_api_dl.c`,
      `dart_api_dl.h`, `bridge.h` in `dart_api/`, plus the
      header closure those files need to compile (`dart_api.h`,
      `dart_native_api.h`, `dart_version.h`,
      `internal/dart_api_dl_impl.h`, `DART_LICENSE`). `bridge.c` is then
      extended (clearly separated from vendored code, Phase 1) with
      blooder's dispatcher-thread and container alloc/copy helpers —
      blooder's shim only frees; there is no C-side alloc or copy to vendor.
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
      (the reference envelope tests). Malformed input must fail as a
      typed error (→ `Error` + `Done`), never trap: an `@export` trap
      returns zero with no response posted.
- [x] `rpc`: dispatch semantics (ported)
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
      channel (then joins the task and posts `Done`, mirroring blooder's
      generated `RPC` export). The unary deadline is a forked
      sleep-and-cancel of the call token (streams exempt, as in
      blooder). Reverse responses are routed by the supervisor itself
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

- [x] Port `internal/hotlayout` (scalar eligibility, natural C alignment,
      ascending field order) with its Go tests as vectors
      (`hotlayout/hotlayout.blood`, 7 tests mirroring
      the reference hotlayout tests incl. enum/oneof/
      optional/map rejections; packed `read_*`/`write_*` pointer
      accessors for generated code).
- [x] Generated hot exports: `(void* req, void* resp) -> i32`, sync,
      borrow-only buffers. Gate: the reference native bench —
      hot ~0.5µs mean / envelope ~40–48µs p50 class numbers on arm64;
      publish deltas in `benchmark/RESULTS.md` style notes.
      (`CalcService_Add` implemented in `main.blood` via the packed
      accessors; `benchmark/RESULTS.md` records hot mean 0.15µs /
      envelope p50 38µs on macOS arm64. The bench exposed a Done
      delivery stall — completions now re-enter the shim queue as
      kind=1 done jobs instead of waiting for the 5s tick.)

## Phase 3 — Code generation

- [x] `protoc-gen-blooder`: `<file>.blooder.blood` (handler service
      interface + dispatcher: path routing, stream/unary split,
      streaming-path registration) and `<file>.hot.blood`.
      Reuse the previous Go plugin's logic shape (descriptor
      parsing via Blood `proto` package) and its tests as behavior spec.
      Done as a Go plugin (`cmd/protoc-gen-blooder`, blooder-logic
      shape + vendored hotlayout copy; Blood `proto` package not used —
      interim distribution matches Phase 4). It also generates message
      structs with marshal/unmarshal over `blooder.pb` wire helpers
      (sint/fixed/float bits included). Limitations: client-streaming
      methods skipped (blooder parity), group fields rejected
      with a plugin error (map/oneof support added for Phase 7
      Step 3, see there). Supervisor dispatch goes through the new
      shareable `blooder.rpc.Handler` service + `EntryPoint` service
      (fn-valued hooks hit a blood 0.0.25 lowering bug); blooder's
      built-in echo handler became `EchoHandlerLive`.
- [x] Dart plugin: reuse the external Dart protoc plugin output
      unchanged initially (it emits Dart; port to Blood only if plugin
      distribution becomes a problem). (Unchanged: `scripts/gen_proto.sh`
      handles only the Blood side; Dart pb stays on the blooder flow.)
- [x] Wiring generator: Blood `main` (native exports + `init` entrypoint/
      dispatcher wiring) and `main_js` (web, Phase 5). User handlers are
      Blood services behind `provide` — breaking change vs Go handlers,
      major version bump, migration note.
      (`cmd/gen-blood-wiring` scans `pb/*.blooder.blood` +
      `*.hot.blood` markers and emits `main.blood` +
      `rpc/handler.blood`, plus a default `rpc/entrypoint.blood`
      only when missing; `main_js` deferred to Phase 5.)

## Phase 4 — Build pipeline (hybrid interim)

- [x] Replace `go build -buildmode=c-shared/c-archive` steps with
      `blood build`: macOS `--emit cdylib`, iOS `--emit staticlib`
      (device + simulator slices for xcframework), Android
      `--emit cdylib --target android-arm64`. Keep the existing
      CLI/build scripts driving these commands during the interim
      (blooder repo does not need to own the CLI yet).
      (`scripts/build_native.sh`; macOS/iOS/iOS-sim/Android artifacts
      verified. blooder CLI still drives project builds — blooder-side
      scripts are the interim entry points.)
- [x] Template: `_template/_go` → `_template/_blood` (Blood handlers for
      echo/stream/hot/counter examples incl. SQLite-backed counter via
      `bsqlite`).
      (Template builds and passes `tool/template_smoke.dart` in a
      temp workspace; counter is in-memory Mutex-backed — the
      `bsqlite` swap-in is documented in `_template/_blood/README.md`
      and remains the one open sub-item here.)
- [x] `gen_marshal_std` / build-version generators: replace with Blood
      equivalents or fold into the protoc plugin.
      (Marshal code is generated by the plugin itself;
      `scripts/gen_version.sh` ports `gen_go_build_version` with
      identical Dart output.)

## Phase 5 — Web worker

- [x] JS host replaces `wasm_exec.js`: worker instantiates the Blood
      wasm module (`wasm32-unknown-unknown`, zero imports reported by
      the uri.web-style host pattern), owns `postMessage`
      (transferable envelopes), routes `request_port`, pushes.
      (`web/worker.js` is the classic-worker host — the Dart bridge
      hardcodes `type: classic`, so it cannot be an ES module; the
      node smoke loads it in a vm context. Imports are `host_post`
      plus inert stubs for the native-only shim symbols, which the
      host fills by enumerating `Module.imports` and never calls.
      `scripts/build_web.sh` builds + asserts the import surface.)
- [x] Blood worker entry follows the reference web semantics: startup Done
      (port 0), Init handshake, unary/stream/reverse/cancel over the
      envelope, 10s unary deadline.
      (`web/web_shell.blood` is delivery-driven (AGENTS.md §6): each
      `gd_deliver` runs the shared `rpc.handle_job` routing and the
      handler synchronously to completion — blocking waits cannot
      exist on single-threaded wasm. Forced deviations, all asserted
      in `tool/web_smoke.mjs` + web shell tests: reverse calls post
      the Push and fail instead of blocking for the reply; the 10s
      deadline cannot preempt a running handler (`gd_pump` scan kept
      for parity); `sleep` is immediate so stream frames burst.
      Egress goes through the new `blooder.rpc.Transport` service
      (DartTransport native / WebTransport web, which stamps
      `request_port`); posted via `host_post` import.)
- [x] SharedArrayBuffer ring (opt-in): ring writer side moves to the JS
      host (Atomics available there); Blood produces frames via import
      calls. Keep the `shared_ring_layout.json` contract byte-identical.
      (Ring writer in `web/worker.js` `SharedRingWriter`, per-frame
      envelope fallback identical to the reference implementation;
      `web/shared_ring_layout.json` copied byte-identical and locked
      by the node smoke.)
- [x] SQLite on web via nostr-blood-style OPFS JS shim (shared with
      ../concord-blood store work — coordinate, don't duplicate).
      (Coordinated deferral: concord-blood owns the OPFS store shim
      — its TODO "Web persistence (later, with blooder)" — as a
      separate import set composed through `worker.js`'s
      `options.env` extension point, per the nostr-blood web host
      contract. No blooder-side OPFS code until concord lands it;
      app EntryPoint layers must not open a database on web yet.)
      Update (slice 26, 2026-12-29): ownership decided the other
      way — the blooder web host owns the FS surface.
      `web/worker.js` now satisfies the wasi-libc FS imports
      (open/openat/pread/pwrite/fstat/...) from an in-memory
      store persisted as one OPFS image file (sync access
      handle, flushed on fsync/writable close; in-memory where
      OPFS is unavailable). Verified by FS unit checks in the
      node smoke. Remaining blocker is inside the toolchain:
      Blood 0.0.25's wasm Fs write path never reaches the host
      (spike-verified: writes are dropped, sql.sqlite Open
      fails after create+stat with no further syscalls), so
      web Init still fails closed until a toolchain fix. The
      host side needs no further change when that lands.
      Update (0.0.26 spike, 2026-12-29): Blood 0.0.26 (installed
      alongside the 0.0.25 pin) does not fix it. Re-spiked with a
      minimal wasm probe against worker.js's traced FS env:
      the native control passes (write+read rc=3), but on wasm
      Fs.write_text returns ok while the file stays 0B and no
      write/pwrite import is ever called (the module imports no
      `write` at all — libc write is a runtime-internal stub on
      wasm32-unknown-unknown); Fs.write_all fails before any host
      write syscall; sql.sqlite Open fails the same way. The
      host env implements write/pwrite correctly (smoke unit
      checks), so the blocker is still toolchain-side. A pin
      bump to 0.0.26 is a separate migration (silent pattern
      change, `var`/`let mut` removals, stricter provide wiring)
      and would not by itself unblock web Init.

## Phase 6 — CLI rewrite (last)

- [x] Port `cmd/blooder` (prepare/proto/lib/clean/reset/upgrade/doctor/
      scaffold) to Blood: subprocess via `std.sys.Process`, files via
      `std.sys.Fs`. Resolve template-asset embedding (blooder used
      `go:embed`; find the Blood equivalent or ship assets as package
      data) — this is the main unknown.
      (`cmd/blooder/` Blood package, entry `blooder.main`. Template
      embedding resolved by codegen: Blood 0.0.25 has no embed
      facility, so `scripts/gen_template_data.sh` emits
      `template_data.blood` string constants from `_template/_blood`
      + `web/worker.js`; the binary is self-contained. Deviations
      from blooder's Go CLI: argv subprocesses instead of generated
      shell scripts (sh only for find/rm/wasm-env), no spinner, no
      go-licenses step, Android arm64-only (no Blood android-x64
      target), macOS staticlib best-effort (Blood 0.0.25 hardcodes
      the MacOSX15.sdk sysroot; dylib always builds). Verified:
      8 unit tests; doctor all-green on this machine; scaffold
      end-to-end in a temp workspace (flags + piped prompts +
      version pin), proto idempotent, lib macos/ios/web built,
      template smoke on the scaffolded dylib, node check on the
      scaffolded web wasm, clean removes artifacts + generated pb.)
- [x] `blooder new` pins the CLI version; preserve resolution order
      (`$BLOODER_MODULE_DIR` equivalent for Blood packages) and the
      no-checkout consumption model (pub.dev Dart + tagged Blood package).
      (`new <version>` rewrites the template's `.Path` blooder dep
      to `.Git { url: "https://github.com/nosuta/blooder", tag:
      "v<version>" }` and records it in `.blooder-template`;
      without a version the path dep is kept for local dev.
      Resolution order: $BLOODER_MODULE_DIR > custom.mk
      BLOODER_PATH > ../blooder > Blood package cache. `upgrade`
      pulls path checkouts (auto-provisioning clone unless
      BLOODER_NO_PROVISION=1) or `blood pkg update` for git deps,
      then prepare + auto-commit.)

## Phase 7 — Consumers & parity

- [ ] Reference app: `../nosuta` GUI backend handlers rewritten in Blood
      (echo/stream + hot + concord-blood engine), Dart side untouched.
      (Step 1 inventory done 2026-12-28: `../nosuta/docs/blooder-inventory.md`
      on its `blood` branch — 19 services/146 RPCs, entrypoint.go is
      3.3k lines, hot path unused, concord-blood `client` facade is
      still scaffold-only so Step 3 sequences after concord-blood's
      own client port; web NIP-07 reverse decision pending.
      Step 2 slice done 2026-12-28: root Blood package in nosuta
      (pb subset message/emoji/pins — plugin oneof/map gap blocks
      discover/event/invite), EntryPointLive opens+migrates the real
      concord store, Emoji/Pins ported against StubEngine, Message
      501 stub; native smoke + web node check + flutter analyze all
      pass. Web Init fails closed until the OPFS store lands.)
      (Step 3 prerequisite done 2026-12-28: concord-blood `client`
      facade has landed, and the plugin now supports map fields
      (`Map<K, V>`; sorted-key marshal; entry key/value written
      unconditionally like Go) and oneofs (payload enum field with
      `.None`; set members marshal even at proto3 defaults), plus
      keyword-method escaping (`Move` → `move_`) and the
      reverse-caller `needs`/`fails` clause-order fix — the full
      nosuta surface exposed both. nosuta `pb/` regenerated for all
      19 protos (`*.blooder.blood` replaces `*.godash.blood`),
      501 stub layers for the 15 unported services in
      `rpc/stubs.blood`; native smoke (incl. Account/Invite 501 +
      Discover stream Done), web node check, `flutter analyze`
      and blooder `scripts/parity.sh` core all pass. Step 3
      slice 1 also landed: `EntryPointLive` implements `DmEngine`
      over the real `concord.client.Client` (layer-state
      `Mutex<EngineState>`; store re-opened per call for now) and
      DmServer's read side is ported (Send still 501 pending
      pool/signer wiring). Slice 2: account restore (Go-compatible
      AEAD-sealed keyring; empty account resolves to active) and
      AccountServer's local half against AccountEngine; the
      wiring generator now adds `nostr.Shim` provides for
      nostr-dependent apps. Slice 3: pool/signer wiring —
      EmojiServer, ProfileServer and DmServer.Send are real
      (relays still empty until settings persistence; profile
      community fetch and session-bound calls wait). Slice 4:
      settings persistence (Go JSON shape, client config built
      from settings at open) and AppServer's settings/last-view
      half. Slice 5: session resolution (restore+fold) and
      PinsServer for real. Slice 6: Sync (differential pass,
      status) and Inbox (invites/mentions/system-read) for real.
      Slice 7: ReferenceServer (invite/nevent/naddr cards).
      Slice 8: InviteServer (all 8 RPCs via InviteEngine).
      Slice 9: DiscoverServer (stream + publish/unlist).
      Slice 10: MessageServer (send/history/reactions real;
      AllHistory/ThreadReplies/RawEvent 501 pending concord.client reads).
      Slice 11: ChannelServer (CRUD/categories/security subset).
      Slice 12: AdminServer (all 18 RPCs via AdminEngine).
      Slice 13: CommunityServer (all 10 RPCs via
      CommunityEngine: rail fold with read-marker unread,
      create/genesis, join-link, leave/move, members,
      media get/upload/set-media; inline Community List
      republish and 3s Leave/Move budgets instead of Go's
      background publish and 20s/10s ctx budgets).
      Slice 14: JoinServer (all 9 RPCs via JoinEngine:
      public cards, join requests, inbox list/decide/resend,
      one-shot Watch snapshot; Inbox JoinInvite now real via
      InboxEngine).
      Slice 15: VoiceServer (all 11 RPCs via VoiceEngine:
      directives/can-moderate, room/sender-key derivation,
      rendezvous, broker grant, participants; one-shot
      JoinCall announce + Presence snapshot burst instead
      of Go's heartbeat goroutine and bus subscription).
      Slice 16: EventServer (Subscribe via EventEngine bus
      poll with Go's filter/batch semantics; last stub layer
      deleted. Blooder gained a `Ctx.is_web` accessor so web
      stream handlers can burst-and-return instead of
      looping on the single delivery thread.)
      Slice 17: App read markers + thread subscriptions
      real (Initialize returns them, forward-only advances
      persist immediately instead of Go's debounce; Channel
      List marks the community read like Go).
      Slice 18: Account Delete/Logout real (shared
      remove_account: delete retires memberships best-effort
      via concord.client forget_account under Go's 8s budget,
      both drop sealed secret + index and fix the active
      account; logout keeps community data for re-import).
      Slice 19: App dev signer real (test-only NIP-07 fake:
      EngineState gate flag, per-call secret, std.json signable
      parse + nostr-blood Event.sign, nip44 via conversation
      keys; signed JSON is Event.to_json field order).
      Slice 20: LoginBunker real (add_bunker_account over a
      transient pool, Go-shaped sealed bunker-accounts blob,
      device-key reuse per target, offline keyer restore at
      open, delete/logout drop the record; account lists now
      include bunker accounts).
      Slice 21: Message AllHistory real (RecentMessages
      composed in nosuta over per-channel history reads:
      newest-limit per channel, rumor dedupe, ascending
      (at,id) merge). Channel writers ledger stays 501 —
      concord.client lacks the session ops and the
      writers-send path is a future concord-blood slice.
      Slice 22: Message ThreadReplies + RawEvent real
      (thread scan composed over query_scopes cached-rumor
      rows with delete/expiry filtering; RawEvent via the
      store RumorLookup index).
      Slice 23: Sync Run/Stop real — blooder gained
      supervisor-owned background loops (kind=2 spawn jobs
      via Blooder_EnqueueSpawn, key-deduped supervisor forks
      running the app's BackgroundLoop.run, negative-id done
      joins; spawn is a plain fn over the Shim extern, not a
      service — shareable cross-package needs trip
      unsigned_dep in layer headers). Nosuta's loop owns a
      persistent Session+Pool, polls run_poll, publishes to
      the bus, stops on EngineState flags. Local accounts
      only (no author key for bunker/external).
      Slice 24: Channel writers ledger real — concord-blood
      first (client/writers.blood restrict/stop/open/read +
      build_chat_rumor writer sealing), then nosuta wiring
      (restrict/open/stop/list).
      Slice 25: writers fan-out in concord-blood backfill
      (per-recipient certificates minted with the held
      certifier, secret+cert delivered over the access
      plane; nosuta BackfillAccess routes here unchanged).
      Slice 26: web host WASI-FS (worker.js satisfies the
      libc FS imports from an in-memory store persisted as
      one OPFS image; spike-verified that Blood 0.0.25 wasm
      Fs writes/sqlite Open are broken toolchain-side, so
      web Init still fails closed — host side is ready).
      Slices 27-31 (2026-12-29, concord-blood + nosuta call
      sites): rekey/refound adoption hardening (Go rekey_read
      suite ported, live second-walk adoption test + fixes,
      offline rotate-key gates), CLI invite refresh/prune
      landed concord-side (call dropped per Phase 7 decision),
      and sync-entry catch-up (Sync/SyncState/SyncChannel
      adopt missed refoundings at entry; nosuta call sites
      updated, no behavior change).
      Slice 32 (2026-12-29): LoginNip07 real — the last 501.
      Blooder gained Transport.stored_reverse_ctx (the
      supervisor and web shell stash a share of the
      process-lifetime Ctx into the Transport layers'
      ReverseCtxSlot — channel pair + keep-alive sinks,
      first stash wins) and reverse_call_bounded (fresh
      CancelSource cancelled by a sleeper at the timeout, so
      a missing Dart handler fails the op instead of hanging
      the handler task; native registers no Nip07 signer).
      nostr-blood gained the nostr.ReverseSigner service
      (Unavailable default layer) and the KeySigner.Reverse
      variant (Go nip07Keyer semantics: signable JSON out,
      signed fields installed only after pubkey match +
      ID/signature verification, empty-reply checks);
      concord-blood took the needs ripple (777 tests).
      Nosuta: Nip07ReverseSigner bridge layer
      (rpc/nip07.blood; gen-blood-wiring now detects a
      nostr.ReverseSigner layer in rpc/ and provides it in
      both mains), the externals blob (sorted JSON hexes,
      Go-shaped) with open/login/remove wiring, and
      AccountEngine list/delete/logout 3-tuples carrying
      external_accounts. Verified: blooder parity --full
      PASS, nosuta blood test 847, native smoke (LoginNip07,
      list/active, export 400, logout clears), web node
      check (Init still 500 fail-closed). No honest 501s
      remain.
      Slice 33 (2026-12-29): web store unblocked via JS
      SQLite (the godash approach), bypassing the toolchain
      wasm-Fs bug for the store. `web/worker.js` gained
      createJsDb: the official SQLite JS/Wasm build
      (sqlite3.js/sqlite3.wasm, OPFS VFS — downloaded and
      OPFS-quota-patched by `blooder lib web` / `prepare`,
      mirroring godash's asset handling) behind the
      `host_db_request` JSON protocol plus `host_is_web`.
      concord-blood gained `concord.store.JsDb` (sql.Db +
      sql.sqlite.Sqlite over that protocol; weak native stubs
      in pkg/store/csrc). Nosuta's 220 store-open sites now
      branch on `store_web_mode()`: web provides JsDb,
      native keeps sql.sqlite.Open (branching at the sites
      because the store services are non-shareable and local
      provides must supply them per call; a shared Db layer
      cannot hold the bsqlite pool across platforms).
      A C-shim interposition spike (owning libc
      write/stdio over host pwrite) fixed Blood SystemFs
      writes on wasm but bsqlite's file VFS still fails at
      Open, so it was not productionized. Verified: blooder
      parity --full, concord-blood tests (JsDb fake-host
      protocol tests), nosuta blood test 850, native smoke,
      and a real-Chrome CDP check (Init + migrate +
      ListAccounts over OPFS through the JS host, in a
      throwaway harness; node checks still fail closed
      without JS assets/importScripts). Remaining web gap:
      delivery-driven dispatch cannot complete a reverse
      round-trip (signing ops post the Push and fail on
      web, as with the echo Ask deviation); direct Fs
      writes from Blood code remain toolchain-broken.
      Slice 34 (2026-12-29): web reverse calls complete —
      NIP-07 signing works on web. `reverse_call`'s web
      branch now posts the Push and blocks the delivery
      thread in `Transport.reverse_wait` (new service op,
      default `-1` native) → `host_reverse_wait`: worker.js
      writes `{nonce, type, payloadB64}` to an OPFS request
      file and polls the matching reply file (sync access
      handles, 10ms Atomics.wait slices; layout in
      `web/reverse_wait_layout.json`, slots keyed by reverse
      id modulo 4, the id doubles as the nonce so a
      grown-buffer retry never re-signs — `-2` keeps the
      reply file). The page-side companion
      `web/nip07-shim.js` (shipped by `blooder prepare` /
      `lib web`, embedded via gen_template_data) polls the
      request files and answers through `window.nostr`
      (SignEvent/Nip44Encrypt/Nip44Decrypt, minimal protobuf
      both ways); no Dart bridge is involved, and nosuta's
      Dart signer install was removed so the extension is
      never prompted twice. (SharedArrayBuffer slots via
      BroadcastChannel were tried first; Chrome does not
      deliver SAB-carrying channel messages worker↔page —
      OPFS is shared per origin and sync-accessible from
      the worker. Diagnosed empirically in the CDP harness:
      messages arrived as null/empty objects.) Also landed:
      `host_state_get/set` session KV in worker.js (native
      stubs miss/no-op) — nosuta's EnginePortable rediscovers
      its std.hot box handle through it, since handles are
      huge incrementing values a 1..256 scan cannot find.
      Verified: blooder blood test 850 + `scripts/parity.sh
      --full` (template_data diff-clean gate green post-
      commit), nosuta blood check/test 850, native smoke,
      flutter analyze clean, `tool/web_smoke.mjs` PASS
      (waiter layout lockstep + unavailable-fails-fast; node
      has no OPFS sync handles). Real-Chrome CDP check:
      Init/AppInit/LoginNip07 over OPFS, then
      Emoji/SetPackFavorite reached the extension signer
      (sign counter 1, valid BIP-340 signature verified
      offline) — the call then fails at publish because the
      wasm Net stack cannot reach the test relay (host
      stub), not at signing. Remaining web gaps: direct Fs
      writes from Blood code (toolchain), wasm Net/TLS to
      real relays.
      Slice 35 (2026-12-29): web relay transport works —
      and a correction to slice 34. The slice-34 OPFS
      mechanism never actually completed Blood-side:
      the worker's sync access handles lock OPFS files
      against the shim's async writes for the whole
      handler, so reverse replies never landed (the shim
      reached the extension, but `host_reverse_wait`
      timed out; slice 34 verified only the shim half).
      Both bridges (reverse signer + relay WebSockets)
      now run over a SharedArrayBuffer the shim creates
      and posts DIRECTLY to the captured app worker
      (constructor wrap in `web/web-shim.js`, renamed
      from nip07-shim.js; Chrome drops SAB-carrying
      BroadcastChannel messages — they arrive as null —
      but MessagePort delivery works, probe-verified).
      Layout in `web/sab_layout.json`: reverse slots
      (id = nonce), one ws cmd/resp slot pair, 16 inbox
      slots of 1MiB; `host_reverse_wait` and the new
      `host_ws_*` imports Atomics.wait on slot states.
      nostr-blood's Pool gained a web branch: when a
      std.sys.Net probe fails ENOSYS (wasm), Pool speaks
      message-level `nostr.transport.JsWs` (new extern
      service; native C stubs fail closed) instead of
      http.WsConn — headers/TLS are the browser's. The
      needs ripple added JsWs across concord-blood
      (~90 files) and nosuta's entrypoint. The shim also
      gained modern `nostr.nip44.encrypt/decrypt`
      preference (legacy fallback). Verified:
      tool/web_smoke.mjs now protocol-tests both bridges
      against a simulated shim thread; real-Chrome CDP
      end-to-end — Emoji SetPackFavorite (fetch EOSE →
      sign → publish kind 10030 → OK → RPC success) and
      DmService/Send (fetch kind-10050 lists → 2×NIP44 +
      2×sign → publish 2× kind 1059 → RPC success);
      blooder parity --full, nosuta 850 tests + native
      smoke + flutter analyze. Remaining web gaps:
      Blood Fs writes (toolchain), HTTP (non-WS) flows
      like blossom upload, live Sync streams (inert
      background loops, as before), real-extension
      testing (fake signer only).
      Slice 36 (2026-12-29): nosuta standalone build.
      Attempted to make nosuta consume blooder/concord/
      nostr as .Git deps (tags cut: blooder v0.2.0,
      concord v0.2.1/v0.2.2, nostr v0.1.0; concord's
      submodule removed in favour of a .Git nostr dep).
      Concord+nostr fetch-build natively, but blooder
      cannot be consumed fetched on Blood 0.0.25:
      external packages may not hold std.Unsafe needs
      (hotlayout/dispatcher raw-pointer access), may not
      wire std.tasks.PoolTasks in their own mains/tests
      (checked graph-wide), and their C sources refuse
      wasi-sdk headers outside the package root at wasm
      link. Nosuta therefore vendors all three repos
      under third_party/ with a committed root
      workspace.blood (single clone builds standalone;
      sync procedure in nosuta's third_party/README.md).
      Fetched consumption needs blooder restructured
      (Unsafe-free accessors via generated inline code,
      PoolTasks-free library surface) — future work if
      tag-pinned template apps become a goal.
      Slice 37 (2026-12-29): CLI stashes Flutter's build/
      around blood builds. Blood's loader refuses the
      symlinked dirs in build/ (SourcePackages artifacts),
      which broke every `blooder web run` once pub get had
      run. build_web_wasm's shell script and the native
      blood_build helpers now move build/ aside during
      the build and merge it back without clobbering fresh
      outputs. Manual `blood build` in a Flutter project
      still needs build/ moved aside by hand.
      Remaining Step 3: per-service handler
      ports against `concord.client`, account restore + the full
      entrypoint port, and the still-open web decisions
      (OPFS store, NIP-07 reverse). Note the generator registers
      all 4 streaming paths (incl. Discover, which Go did not).)
- [x] Parity gates vs blooder: wire vectors, ring-layout JSON checks
      (Go+Blood+Dart three-way), benchmark numbers, `flutter analyze`
      clean, web worker protocol tests ported.
      (Step 0 done 2026-12-28: `scripts/parity.sh` core+full PASS
      locally — blood check/test ×2, Go plugin vet/test,
      template_data regen diff, ring JSON cmp vs blooder, web build +
      node smoke; --full adds ffi smoke, bench rerun (hot 0.145µs /
      envelope p50 34µs, recorded in benchmark/RESULTS.md) and the
      template smoke. CI (`.github/workflows/test.yml`: Go job
      ubuntu+macOS, parity core on macOS) first went green
      2026-12-29 (run 52453676392, attempt 2 — attempt 1 died
      in the macOS runner queue). Getting there took three
      workflow fixes: PATH must be set inside the install
      step itself, the pinned toolchain must be selected
      explicitly (BLOOD_TOOLCHAIN=0.0.25; the installer's
      newer default refuses the pin), and wasmwrap/clang
      delegates -print-targets probes to the wasi clang
      (CI's Apple clang omits wasm32 from its target list).
      Re-verified 2026-12-29: `scripts/parity.sh --full` PASS
      locally (bench rerun in class: envelope p50 34µs) and
      `flutter analyze` clean in nosuta; the three-way wire
      vectors are the pb MarshalVT goldens in `blood test`, the
      ring JSON is cmp'd in parity, and the web protocol tests
      are `tool/web_smoke.mjs`.)
- [x] Tag/release flow mirrors blooder (pubspec version = tag; Blood
      package tagged in lockstep; never move a published tag).
      (Done 2026-12-29: `version: "0.1.0"` added to
      `package.blood` as the SemVer source of truth (the Dart
      half lives in the godash repo with its own versioning,
      so lockstep here is Blood-package version == git tag),
      `docs/RELEASING.md` written (bump → parity --full →
      commit → annotated tag → push; published tags never
      move), first tag `v0.1.0` cut on the slice-32 commits and
      pushed 2026-12-29, branch and tag.)

## Open questions

- Interim CLI ownership: blooder-repo scripts call `blood build`
  (the previous Go CLI is gone; Phase 6 replaced it).
- Dart protoc plugin: port now or ship the Go plugin as a stopgap?
- Linux/Windows native: the previous implementation unsupported them; keep unsupported?
