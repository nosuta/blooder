#!/bin/sh
# Build blooder native libraries with `blood build` (Phase 4 hybrid
# pipeline: the blooder CLI shell scripts can call this, or it can be
# driven directly during the interim).
#
# Usage: scripts/build_native.sh [--entry ENTRY] [--outdir DIR] [--targets LIST]
#   ENTRY    blood entry symbol (default: blooder.initialize_dart_api)
#   OUTDIR   output directory (default: build/native)
#   LIST     comma-separated subset of: macos,ios,ios-sim,android
#            (default: macos,ios,ios-sim,android)
#
# Outputs:
#   macos     $OUTDIR/macos/libblooder.dylib
#   ios       $OUTDIR/ios/libblooder.a
#   ios-sim   $OUTDIR/ios-sim/libblooder.a
#   android   $OUTDIR/android/libblooder.so
set -eu

ENTRY="blooder.initialize_dart_api"
OUTDIR="build/native"
TARGETS="macos,ios,ios-sim,android"

while [ $# -gt 0 ]; do
  case "$1" in
    --entry) ENTRY="$2"; shift 2 ;;
    --outdir) OUTDIR="$2"; shift 2 ;;
    --targets) TARGETS="$2"; shift 2 ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
done

case ",$TARGETS," in
  *,macos,*) mkdir -p "$OUTDIR/macos"
    blood build "$ENTRY" --emit cdylib --emit-header "$OUTDIR/macos/libblooder.h" -o "$OUTDIR/macos/libblooder.dylib" ;;
esac
case ",$TARGETS," in
  *,ios,*) mkdir -p "$OUTDIR/ios"
    blood build "$ENTRY" --emit staticlib --target ios-arm64 -o "$OUTDIR/ios/libblooder.a" ;;
esac
case ",$TARGETS," in
  *,ios-sim,*) mkdir -p "$OUTDIR/ios-sim"
    blood build "$ENTRY" --emit staticlib --target ios-sim-arm64 -o "$OUTDIR/ios-sim/libblooder.a" ;;
esac
case ",$TARGETS," in
  *,android,*) mkdir -p "$OUTDIR/android"
    blood build "$ENTRY" --emit cdylib --target android-arm64 -o "$OUTDIR/android/libblooder.so" ;;
esac

echo "done: $OUTDIR"
