#!/bin/sh
# Build the blooder web worker wasm module (Phase 5):
# `blood build --target wasm32-unknown-unknown --emit cdylib` with the
# wasi env sourced (wasmwrap clang + wasm-ld --allow-undefined), then
# verify the import surface: host_post/host_now_ms are satisfied by
# web/worker.js; the native shim symbols (Blooder_*/GoDart_*) are
# stubbed by the host and never called on web. Any other import
# (e.g. a pthread symbol leaking in) fails the build loudly.
#
# Usage: scripts/build_web.sh [--entry ENTRY] [--out FILE]
#   ENTRY  blood entry the host boots from (default:
#          blooder.web.gd_init — the bare-runtime echo entry; app
#          packages use <app>.gd_init from gen-blood-wiring)
#   OUT    output wasm path (default: build/web/worker.wasm)
#
# Also copies web/worker.js beside the wasm (the deployable pair the
# Dart bridge's Worker URL points at).
set -eu

ENTRY="blooder.web.gd_init"
OUT="build/web/worker.wasm"

while [ $# -gt 0 ]; do
  case "$1" in
    --entry) ENTRY="$2"; shift 2 ;;
    --out) OUT="$2"; shift 2 ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
done

REPO=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
# shellcheck disable=SC1091
. "$REPO/scripts/wasm-env.sh"

mkdir -p "$(dirname "$OUT")"
blood build "$ENTRY" --target wasm32-unknown-unknown --emit cdylib -o "$OUT"

OUT_ABS=$(CDPATH= cd -- "$(dirname "$OUT")" && pwd)/$(basename "$OUT")
node -e '
const { readFileSync } = require("fs");
const file = process.argv[1];
WebAssembly.compile(readFileSync(file)).then((mod) => {
  const allowed = new Set([
    "host_post", "host_now_ms", "host_db_request", "host_is_web", "host_reverse_wait", "host_state_get", "host_state_set", "host_ws_connect", "host_ws_send", "host_ws_recv", "host_ws_ping", "host_ws_close",
    "Dart_InitializeApiDL", "GoDart_PostPointerAddress", "GoDart_CloseNativePort",
    "Blooder_FreeBytesContainer", "Blooder_AllocContainer", "Blooder_RpcEnqueue",
    "Blooder_EnqueueDone", "Blooder_EnqueueSpawn", "Blooder_JobPeek", "Blooder_JobCopy", "Blooder_JobPop",
    "Blooder_StartCore",
  ]);
  const imports = WebAssembly.Module.imports(mod);
  let bad = 0;
  for (const imp of imports) {
    if (imp.module !== "env" || !allowed.has(imp.name)) {
      console.error("unexpected wasm import:", imp.module + "." + imp.name);
      bad = 1;
    }
  }
  if (!imports.some((i) => i.name === "host_post")) {
    console.error("missing host_post import (web entry not linked?)");
    bad = 1;
  }
  for (const need of ["gd_init", "gd_deliver"]) {
    if (!WebAssembly.Module.exports(mod).some((e) => e.name === need)) {
      console.error("missing wasm export:", need);
      bad = 1;
    }
  }
  if (bad) process.exit(1);
  console.log("imports ok:", imports.map((i) => i.name).sort().join(", "));
});
' "$OUT_ABS"

cp "$REPO/web/worker.js" "$(dirname "$OUT")/worker.js"
echo "done: $OUT (+ worker.js beside it)"
