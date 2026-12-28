#!/bin/sh
# Regenerates Blood pb code + wiring for an app package (Phase 3/4):
#   protoc --blooder_out=<app>/pb  over <app>/proto/*.proto
#   gen-blood-wiring <app>              (main.blood, rpc/handler.blood)
#
# Usage: scripts/gen_proto.sh <app-dir> [proto-dir]
#   proto-dir         directory holding blooder/options.proto
#                     (default: <repo>/proto)
set -eu

APP="${1:?usage: gen_proto.sh <app-dir> [blooder-proto-dir]}"
REPO=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
PROTO_DIR="${2:-$REPO/proto}"

APP_NAME=$(sed -n 's/^[[:space:]]*name:[[:space:]]*"\([^"]*\)".*/\1/p' "$APP/package.blood" | head -n 1)
if [ -z "$APP_NAME" ]; then
  echo "gen_proto: no package name in $APP/package.blood" >&2
  exit 1
fi

TMPBIN=$(mktemp -d)
trap 'rm -rf "$TMPBIN"' EXIT
# go build (not -C) because older go toolchains in this environment
# accept -C only from newer releases; cd is portable here.
(cd "$REPO/cmd/protoc-gen-blooder" && go build -o "$TMPBIN/protoc-gen-blooder" .)
(cd "$REPO/cmd/gen-blood-wiring" && go build -o "$TMPBIN/gen-blood-wiring" .)

mkdir -p "$APP/pb"
# shellcheck disable=SC2086
protoc -I "$APP/proto" -I "$PROTO_DIR" \
  --plugin=protoc-gen-blooder="$TMPBIN/protoc-gen-blooder" \
  --blooder_out="$APP/pb" \
  --blooder_opt="blood_package=$APP_NAME" \
  "$APP"/proto/*.proto

"$TMPBIN/gen-blood-wiring" "$APP"
echo "gen_proto: regenerated $APP/pb and wiring (package $APP_NAME)"
