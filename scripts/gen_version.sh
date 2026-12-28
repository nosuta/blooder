#!/bin/sh
# Generates lib/version/version.dart (port of blooder's
# cmd/gen_go_build_version with identical Dart output shape):
#   GoBuildVersion.version = unix timestamp
#   AppVersion.version     = git describe --tags, else pubspec
#                            version (walking up), else "latest"
#
# Usage: scripts/gen_version.sh <output-path.dart> [project-root]
set -eu

OUT="${1:?usage: gen_version.sh <output.dart> [project-root]}"
ROOT="${2:-.}"

mkdir -p "$(dirname "$OUT")"

VERSION=""
if VERSION=$(git -C "$ROOT" describe --tags 2>/dev/null) && [ -n "$VERSION" ]; then
  :
else
  VERSION=""
  DIR=$(CDPATH= cd -- "$ROOT" && pwd)
  while [ "$DIR" != "/" ]; do
    if [ -f "$DIR/pubspec.yaml" ]; then
      # Top-level (column 0) version: line only; normalize
      # 0.2.7+10 / v0.2.7 -> v0.2.7; ignore non-numeric placeholders.
      RAW=$(sed -n 's/^version:[[:space:]]*\([^[:space:]#]*\).*/\1/p' "$DIR/pubspec.yaml" | head -n 1)
      RAW=$(printf '%s' "$RAW" | sed -e 's/^v//' -e 's/+.*//' -e 's/["'\'']//g')
      case "$RAW" in
        [0-9]*) VERSION="v$RAW" ;;
      esac
      break
    fi
    DIR=$(dirname "$DIR")
  done
  if [ -z "$VERSION" ]; then
    VERSION="latest"
  fi
fi

{
  echo "class GoBuildVersion {"
  echo "  static const String version = '$(date +%s)';"
  echo "}"
  echo ""
  echo "class AppVersion {"
  echo "  static const String version = '$VERSION';"
  echo "}"
} > "$OUT"
echo "wrote $OUT (AppVersion=$VERSION)"
