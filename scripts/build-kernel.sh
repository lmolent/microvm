#!/bin/sh
# build-kernel.sh — build the microvm guest kernel into the local cache.
#
# This is the build side of the kernel; the microvm binary only ever *finds*
# the result (or downloads a prebuilt one). Kept out of the Go binary on
# purpose.
#
# Usage: build-kernel.sh [VERSION] [EXTRA_FRAGMENT]
#   VERSION        concrete version (6.12.60) or "latest" (default)
#   EXTRA_FRAGMENT optional extra config fragment file
#
# Cache layout (matches what the microvm binary computes):
#   ~/.cache/microvm/kernel-<version>-<hash12>/bzImage + meta.json
#   hash12 = sha256(version + "\n" + kernel.fragment + extra)[0:12]
set -eu

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)
FRAGMENT_FILE="$REPO_ROOT/kernel.fragment"
CACHE="${XDG_CACHE_HOME:-$HOME/.cache}/microvm"

VERSION="${1:-latest}"
EXTRA="${2:-}"

log()  { echo "[build-kernel] $*"; }
fail() { echo "[build-kernel] ERROR: $*" >&2; exit 1; }

[ -f "$FRAGMENT_FILE" ] || fail "missing $FRAGMENT_FILE"
mkdir -p "$CACHE"

# --- resolve "latest" from kernel.org releases.json (cached 12h) ------------
if [ "$VERSION" = "latest" ] || [ -z "$VERSION" ]; then
    log "resolving latest stable version..."
    REL="$CACHE/releases.json"
    if [ ! -f "$REL" ] || [ -z "$(find "$REL" -mmin -720 2>/dev/null)" ]; then
        curl -fsSL --max-time 60 https://www.kernel.org/releases.json -o "$REL.tmp" \
            && mv "$REL.tmp" "$REL" || log "warning: could not fetch releases.json"
    fi
    if [ -f "$REL" ]; then
        VERSION=$(python3 - "$REL" <<'PYEOF'
import json, re, sys
try:
    doc = json.load(open(sys.argv[1]))
except Exception:
    print("6.18.9"); sys.exit(0)
best = None
for inst in doc.get("installments", []):
    for k in inst.get("releases", {}):
        m = re.match(r"^v(\d+)\.(\d+)(?:\.(\d+))?$", k)
        if not m:
            continue
        v = tuple(int(x) if x else 0 for x in m.groups())
        if best is None or v > best[0]:
            best = (v, k[1:])
print(best[1] if best else "6.18.9")
PYEOF
        )
    fi
    [ -n "$VERSION" ] || VERSION="6.18.9"
fi
log "kernel version: $VERSION"

# --- extra fragment content --------------------------------------------------
EXTRA_CONTENT=""
if [ -n "$EXTRA" ]; then
    [ -f "$EXTRA" ] || fail "extra fragment $EXTRA not found"
    EXTRA_CONTENT=$(cat "$EXTRA")
fi

# --- cache hash + path -------------------------------------------------------
HASH=$( { printf '%s\n' "$VERSION"; cat "$FRAGMENT_FILE"; if [ -n "$EXTRA" ]; then cat "$EXTRA"; fi; } \
         | sha256sum | cut -d' ' -f1 )
HASH12=$(printf '%s' "$HASH" | cut -c1-12)
DIR="$CACHE/kernel-$VERSION-$HASH12"
META="$DIR/meta.json"

if [ -f "$META" ] && [ -f "$DIR/bzImage" ]; then
    log "cache hit: $DIR"
    echo "$DIR/bzImage"
    exit 0
fi

# --- build dependencies ------------------------------------------------------
for c in gcc make flex bison bc xz; do
    command -v "$c" >/dev/null 2>&1 || fail "missing build dep '$c' (sudo apt install build-essential flex bison bc xz-utils)"
done
[ -f /usr/include/openssl/ssl.h ] || fail "missing libssl-dev (sudo apt install libssl-dev)"
[ -f /usr/include/gelf.h ]        || fail "missing libelf-dev (sudo apt install libelf-dev)"

# --- source tarball ----------------------------------------------------------
mkdir -p "$CACHE/downloads" "$CACHE/src"
SRC="$CACHE/src/linux-$VERSION"
TARBALL="$CACHE/downloads/linux-$VERSION.tar.xz"
if [ ! -f "$SRC/.microvm-src-ok" ]; then
    if [ ! -f "$TARBALL" ]; then
        MAJOR=$(printf '%s' "$VERSION" | cut -d. -f1)
        URL="https://cdn.kernel.org/pub/linux/kernel/v${MAJOR}.x/linux-${VERSION}.tar.xz"
        log "downloading $URL"
        curl -fsSL --max-time 600 "$URL" -o "$TARBALL.tmp" && mv "$TARBALL.tmp" "$TARBALL" \
            || fail "download failed (you can place the tarball manually at $TARBALL)"
    fi
    log "extracting kernel source..."
    tar -xJf "$TARBALL" -C "$CACHE/src" || fail "extract failed"
    touch "$SRC/.microvm-src-ok"
fi

# --- configure (defconfig + fragment) ---------------------------------------
CFG="$SRC/.config"
FRAG="$SRC/.microvm-fragment"
{ cat "$FRAGMENT_FILE"; if [ -n "$EXTRA" ]; then cat "$EXTRA"; fi; } > "$FRAG"
FRAGHASH=$(sha256sum "$FRAG" | cut -d' ' -f1)
STAMP="$SRC/.microvm-fragment-hash"
if [ ! -f "$CFG" ] || [ "$(cat "$STAMP" 2>/dev/null)" != "$FRAGHASH" ]; then
    log "configuring kernel (defconfig + fragment)..."
    make -C "$SRC" defconfig >/dev/null || fail "make defconfig failed"
    SYMS="$SRC/.microvm-syms"
    grep -E '^CONFIG_.*=[yn]$' "$FRAG" | sort > "$SYMS"
    while IFS= read -r line; do
        name=$(printf '%s' "$line" | cut -d= -f1 | sed 's/^CONFIG_//')
        case "$line" in
            *=n) flag="--disable" ;;
            *)   flag="--enable" ;;
        esac
        ( cd "$SRC" && ./scripts/config --file .config "$flag" "$name" ) \
            || fail "scripts/config $flag $name failed"
    done < "$SYMS"
    make -C "$SRC" olddefconfig >/dev/null || fail "make olddefconfig failed"
    printf '%s' "$FRAGHASH" > "$STAMP"
fi

# --- build -------------------------------------------------------------------
JOBS=$(nproc 2>/dev/null || echo 4)
[ "$JOBS" -gt 64 ] && JOBS=64
[ "$JOBS" -lt 2 ]  && JOBS=2
log "building kernel -j$JOBS (this takes a few minutes)..."
make -C "$SRC" "-j$JOBS" bzImage || fail "kernel build failed"

# --- cache result ------------------------------------------------------------
mkdir -p "$DIR"
cp "$SRC/arch/x86/boot/bzImage" "$DIR/bzImage"
NOW=$(date -u +%Y-%m-%dT%H:%M:%SZ)
cat > "$META" <<EOF
{
  "version": "$VERSION",
  "hash": "$HASH",
  "fragment": "$HASH12",
  "built": "$NOW",
  "bzImage": "$DIR/bzImage"
}
EOF
log "kernel ready: $DIR/bzImage"
echo "$DIR/bzImage"
