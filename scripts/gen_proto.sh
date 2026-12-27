#!/bin/sh
# Regenerates Blood pb code + wiring for an app package (Phase 3/4):
#   protoc --blood-godash_out=<app>/pb  over <app>/proto/*.proto
#   gen-blood-wiring <app>              (main.blood, rpc/handler.blood)
#
# Usage: scripts/gen_proto.sh <app-dir> [godash-proto-dir]
#   godash-proto-dir  directory holding godash/options.proto
#                     (default: ../godash/proto relative to this repo;
#                     override when godash is vendored elsewhere)
set -eu

APP="${1:?usage: gen_proto.sh <app-dir> [godash-proto-dir]}"
REPO=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
GODASH_PROTO="${2:-$REPO/../godash/proto}"

APP_NAME=$(sed -n 's/^[[:space:]]*name:[[:space:]]*"\([^"]*\)".*/\1/p' "$APP/package.blood" | head -n 1)
if [ -z "$APP_NAME" ]; then
  echo "gen_proto: no package name in $APP/package.blood" >&2
  exit 1
fi

TMPBIN=$(mktemp -d)
trap 'rm -rf "$TMPBIN"' EXIT
# go build (not -C) because older go toolchains in this environment
# accept -C only from newer releases; cd is portable here.
(cd "$REPO/cmd/protoc-gen-blood-godash" && go build -o "$TMPBIN/protoc-gen-blood-godash" .)
(cd "$REPO/cmd/gen-blood-wiring" && go build -o "$TMPBIN/gen-blood-wiring" .)

mkdir -p "$APP/pb"
# shellcheck disable=SC2086
protoc -I "$APP/proto" -I "$GODASH_PROTO" \
  --plugin=protoc-gen-blood-godash="$TMPBIN/protoc-gen-blood-godash" \
  --blood-godash_out="$APP/pb" \
  --blood-godash_opt="blood_package=$APP_NAME" \
  "$APP"/proto/*.proto

"$TMPBIN/gen-blood-wiring" "$APP"
echo "gen_proto: regenerated $APP/pb and wiring (package $APP_NAME)"
