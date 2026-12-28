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
# Deterministic build: no build timestamps, fixed user/host in the
# kernel banner, locale-independent tooling. Same version + fragment +
# toolchain then produces the same bzImage on every machine.
export LC_ALL=C TZ=UTC
export SOURCE_DATE_EPOCH=0 KBUILD_BUILD_USER=microvm KBUILD_BUILD_HOST=microvm

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)
FRAGMENT_FILE="$REPO_ROOT/internal/kernel/kernel.fragment"
CACHE="${XDG_CACHE_HOME:-$HOME/.cache}/microvm"

VERSION="${1:-latest}"
EXTRA="${2:-}"

log()  { echo "[build-kernel] $*"; }
fail() { echo "[build-kernel] ERROR: $*" >&2; exit 1; }

[ -f "$FRAGMENT_FILE" ] || fail "missing $FRAGMENT_FILE"
mkdir -p "$CACHE"

# --- kernel version: LTS pin first, else newest longterm from kernel.org -----
# We deliberately track an LTS (longterm maintenance) kernel, not "whatever is
# newest". The pin in kernel.version is the single source of truth and is kept
# current by Renovate (see renovate.json); it takes precedence so builds are
# reproducible. Only when no pin exists do we fall back to resolving the newest
# non-EOL longterm release from kernel.org releases.json (cached 12h).
PIN_FILE="$REPO_ROOT/kernel.version"
if { [ "$VERSION" = "latest" ] || [ -z "$VERSION" ]; } && [ -f "$PIN_FILE" ]; then
    VERSION=$(tr -d '[:space:]' < "$PIN_FILE")
    log "using LTS pin from kernel.version: $VERSION"
fi
if [ "$VERSION" = "latest" ] || [ -z "$VERSION" ]; then
    log "resolving newest longterm (LTS) version from kernel.org..."
    REL="$CACHE/releases.json"
    if [ ! -f "$REL" ] || [ -z "$(find "$REL" -mmin -720 2>/dev/null)" ]; then
        curl -fsSL --max-time 60 https://www.kernel.org/releases.json -o "$REL.tmp" \
            && mv "$REL.tmp" "$REL" || log "warning: could not fetch releases.json"
    fi
    if [ -f "$REL" ]; then
        VERSION=$(python3 - "$REL" <<'PYEOF'
import json, sys
try:
    doc = json.load(open(sys.argv[1]))
except Exception:
    print(""); sys.exit(0)
best = None
for r in doc.get("releases", []):
    if r.get("moniker") != "longterm" or r.get("iseol"):
        continue
    try:
        key = tuple(int(x) for x in r["version"].split("."))
    except (KeyError, ValueError):
        continue
    if best is None or key > best[0]:
        best = (key, r["version"])
print(best[1] if best else "")
PYEOF
        )
    fi
fi
[ -n "$VERSION" ] || VERSION="6.18.68"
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
    # Pinned tarball digest (kernel.sha256 in the repo): a download that
    # does not match the pin is not trusted. Without a pin, warn only.
    if [ -f "$REPO_ROOT/kernel.sha256" ]; then
        PIN=$(awk -v v="$VERSION" '$2 == "linux-" v ".tar.xz" || $2 == "linux-" v ".tar.xz" {print $1}' "$REPO_ROOT/kernel.sha256" | head -1)
        [ -n "$PIN" ] || fail "kernel.sha256 has no pin for $VERSION (add it before building)"
        ACTUAL=$(sha256sum "$TARBALL" | cut -d' ' -f1)
        [ "$ACTUAL" = "$PIN" ] || fail "kernel tarball checksum mismatch for $VERSION (pinned $PIN, got $ACTUAL)"
        log "kernel tarball checksum OK ($PIN)"
    else
        log "warning: no kernel.sha256 pin; tarball checksum not verified"
    fi
    log "extracting kernel source..."
    tar -xJf "$TARBALL" -C "$CACHE/src" || fail "extract failed"
    touch "$SRC/.microvm-src-ok"
fi

# --- configure (defconfig + fragment) ---------------------------------------
# Always reconfigure from the fragment. It costs seconds next to the compile,
# and trusting a stamp alone once reused a stale .config that never had the
# fragment applied — silently producing an untrimmed kernel.
CFG="$SRC/.config"
FRAG="$SRC/.microvm-fragment"
{ cat "$FRAGMENT_FILE"; if [ -n "$EXTRA" ]; then cat "$EXTRA"; fi; } > "$FRAG"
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

# --- build -------------------------------------------------------------------
JOBS=$(nproc 2>/dev/null || echo 4)
[ "$JOBS" -gt 64 ] && JOBS=64
[ "$JOBS" -lt 2 ]  && JOBS=2
log "building kernel -j$JOBS (this takes a few minutes)..."
# The build counter (.version) persists in a reused source tree and
# changes the kernel banner (Kernel: ... (#N)); reset it so every
# build of the same inputs is numbered #1 and byte-identical.
rm -f "$SRC/.version"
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
