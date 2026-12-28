#!/bin/sh
# Parity gates (Phase 7 Step 0): the rerunnable checks that
# blooder stays correct.
#
# Core (default):
#   - blood check + test (runtime package and cmd/blooder CLI)
#   - go vet + test (protoc-gen-blooder, gen-blood-wiring)
#   - template_data.blood regeneration is diff-clean
#   - web worker: build_web.sh + node smoke (envelope protocol,
#     SAB ring write/fallback, layout lockstep)
#
# --full additionally:
#   - native bench rerun (hot + envelope; compare with
#     benchmark/RESULTS.md)
#   - ffi_smoke (native vertical)
#   - template smoke in a temp workspace (scaffold-shaped app)
#
# Requires on PATH: blood (pinned 0.0.25), go, protoc, node, dart
# (--full), wasi-sdk via scripts/wasm-env.sh (see docs/TODO.md).
# Exit code is nonzero iff any gate failed; sections keep running
# after a failure so one run shows the whole picture.
set -u

ROOT=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
FULL=0
case "${1:-}" in
  --full) FULL=1 ;;
  --core|"") ;;
  *) echo "usage: scripts/parity.sh [--core|--full]" >&2; exit 2 ;;
esac

FAILED=""
step() {
  label="$1"; shift
  printf '== %s\n' "$label"
  if "$@"; then
    printf '   ok\n'
  else
    printf '   FAILED\n'
    FAILED="$FAILED $label"
  fi
}

cd "$ROOT" || exit 2

step "blood check (runtime)" blood check
step "blood test (runtime)" blood test
step "blood check (cmd/blooder)" sh -c 'cd cmd/blooder && blood check'
step "blood test (cmd/blooder)" sh -c 'cd cmd/blooder && blood test'
step "go vet+test protoc-gen-blooder" sh -c 'cd cmd/protoc-gen-blooder && go vet ./... && go test ./...'
step "go vet+test gen-blood-wiring" sh -c 'cd cmd/gen-blood-wiring && go vet ./... && go test ./...'

step "template_data regen diff-clean" sh -c \
  './scripts/gen_template_data.sh >/dev/null && git diff --exit-code -- cmd/blooder/template_data.blood >/dev/null'

step "web worker build" ./scripts/build_web.sh
step "web worker node smoke" node tool/web_smoke.mjs build/web/worker.wasm

if [ "$FULL" = 1 ]; then
  TMP=$(mktemp -d)
  trap 'rm -rf "$TMP"' EXIT INT TERM
  step "native dylib build" \
    blood build blooder.initialize_dart_api --emit cdylib -o "$TMP/libblooder.dylib"
  step "ffi smoke" dart tool/ffi_smoke.dart "$TMP/libblooder.dylib"
  step "bench hot" dart tool/hot_bench.dart "$TMP/libblooder.dylib" --mode hot --n 20000
  step "bench envelope" dart tool/hot_bench.dart "$TMP/libblooder.dylib" --mode envelope --n 5000

  # Template smoke in a temp workspace (mirrors the Phase 4/6
  # verification setup: blooder + blooderapp copies, workspace pin
  # hoisted to the workspace root).
  step "template smoke" sh -c '
    set -eu
    WS="$1/ws"; mkdir -p "$WS"
    cp -R _template/_blood "$WS/blooderapp"
    rsync -a --exclude .git --exclude build ./ "$WS/blooder/"
    printf "Workspace {\n    members: [\"blooder\", \"blooderapp\"]\n    toolchain: \"0.0.25\"\n}\n" > "$WS/workspace.blood"
    python3 - "$WS" <<PYEOF
import pathlib, sys
ws = pathlib.Path(sys.argv[1])
for rel in ["blooder/package.blood", "blooderapp/package.blood"]:
    p = ws / rel
    p.write_text(p.read_text().replace("    toolchain: \"0.0.25\"\n", ""))
PYEOF
    cd "$WS/blooderapp"
    blood check >/dev/null
    blood build blooderapp.initialize_dart_api --emit cdylib -o "$WS/libblooderapp.dylib" >/dev/null
    dart tool/template_smoke.dart "$WS/libblooderapp.dylib"
  ' sh "$TMP"
fi

echo
if [ -n "$FAILED" ]; then
  echo "PARITY FAILED:$FAILED"
  exit 1
fi
echo "PARITY PASS"
