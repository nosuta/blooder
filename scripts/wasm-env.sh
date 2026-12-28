# Source this before Blood wasm builds (native builds must NOT source it,
# or must unset BLOOD_CC):
#   source scripts/wasm-env.sh
#
# Mirrors the nostr-blood spike pattern: ~/.local/wasi-sdk-env.sh provides
# the wasi clang + wasm-ld (BLOOD_CC / BLOOD_WASM_LD), and wasmwrap/clang
# substitutes the wasip1 triple for wasm32-unknown-unknown C compiles,
# whose objects only need freestanding symbols Blood's runtime provides.

if [ ! -f "$HOME/.local/wasi-sdk-env.sh" ]; then
    echo "error: ~/.local/wasi-sdk-env.sh not found; install wasi-sdk first" >&2
    return 1 2>/dev/null || exit 1
fi

# shellcheck disable=SC1091
. "$HOME/.local/wasi-sdk-env.sh"

blooder_root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
export BLOOD_CC="$blooder_root/wasmwrap/clang"
# wasm-ld wrapper adds --allow-undefined so host_*/native shim
# symbols become JS imports instead of link errors (Phase 5).
export BLOOD_WASM_LD="$blooder_root/wasmwrap/wasm-ld"
unset blooder_root
