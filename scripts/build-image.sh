#!/bin/sh
# build-image.sh — build the microvm guest rootfs image into the local cache.
#
# This is the build side of the guest image; the microvm binary only ever
# *finds* the result (or downloads a prebuilt one). Kept out of the Go binary
# on purpose.
#
# Usage: build-image.sh [TEMPLATE] [VPN] [USER] [UID] [GID] [KEYS_FILE]
#   TEMPLATE   debian | ubuntu | alpine | <custom>   (default debian)
#   VPN        none | wg | tailscale                 (default none)
#   USER       guest user name                       (default guest)
#   UID/GID    host uid/gid the guest user matches   (default: invoking user)
#   KEYS_FILE  optional pubkey file baked into the image (else boot-injected)
#
# Cache layout (matches what the microvm binary computes):
#   ~/.cache/microvm/images/<template>-<vpn>-<user>-<uid>/rootfs.img + meta.json
# Delete that directory to force a rebuild.
set -eu

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)
FILES="$REPO_ROOT/internal/image/files"
TEMPLATES="$REPO_ROOT/templates"
CACHE="${XDG_CACHE_HOME:-$HOME/.cache}/microvm"

TEMPLATE="${1:-debian}"
VPN="${2:-none}"
GUEST_USER="${3:-guest}"
HOST_UID="${4:-$(id -u)}"
HOST_GID="${5:-$(id -g)}"
KEYS="${6:-}"
# GUI=1 builds the gui-profile image variant (GUI packages baked in, separate
# cache entry). Mirrors the `gui: true` VM config and image.Spec.GUI.
GUI="${GUI:-}"

log()  { echo "[build-image] $*"; }
fail() { echo "[build-image] ERROR: $*" >&2; exit 1; }

command -v podman >/dev/null 2>&1 || fail "podman is required to build images"
[ -d "$FILES" ] || fail "missing $FILES"

# --- cache + build context locations ----------------------------------------
san() { printf '%s' "$1" | tr -c 'a-zA-Z0-9._-' '-'; }
NAME_TAG="$(san "$TEMPLATE")-$(san "$VPN")-$(san "$GUEST_USER")-$HOST_UID"
[ -n "$GUI" ] && NAME_TAG="$NAME_TAG-gui"
DIR="$CACHE/images/$NAME_TAG"
META="$DIR/meta.json"
ROOTFS="$DIR/rootfs.tar"
IMG="$DIR/rootfs.img"
CTX="$CACHE/build/$NAME_TAG"
EXTRACT="$DIR-extract"

# --- resolve template (user > system > repo) --------------------------------
TMPL=""
for dir in "${XDG_DATA_HOME:-$HOME/.local/share}/microvm/templates" \
           "/usr/share/microvm/templates" \
           "$TEMPLATES"; do
    if [ -f "$dir/Containerfile.$TEMPLATE" ]; then
        TMPL=$(cat "$dir/Containerfile.$TEMPLATE")
        break
    fi
done
[ -n "$TMPL" ] || fail "unknown template '$TEMPLATE' (available: $(ls "$TEMPLATES" 2>/dev/null | sed 's/Containerfile\.//' | tr '\n' ' '))"

# --- build context -----------------------------------------------------------
rm -rf "$CTX"; mkdir -p "$CTX"
cp "$FILES/provision.sh"          "$CTX/provision.sh"
cp "$FILES/init-busybox.sh"       "$CTX/init"
cp "$FILES/microvm-net-start.sh"  "$CTX/microvm-net-start"
cp "$FILES/udhcpc-default.script" "$CTX/udhcpc-default.script"
chmod 755 "$CTX/provision.sh" "$CTX/init" "$CTX/microvm-net-start" "$CTX/udhcpc-default.script"

if [ -n "$KEYS" ] && [ -f "$KEYS" ]; then
    cp "$KEYS" "$CTX/ssh-keys.txt"
    log "baking ssh key(s) from $KEYS"
else
    : > "$CTX/ssh-keys.txt"
fi

# mise: pinned version from mise.version (repo root); empty = skip
MISE_VERSION=""
if [ -f "$REPO_ROOT/mise.version" ]; then
    MISE_VERSION=$(tr -d '[:space:]' < "$REPO_ROOT/mise.version")
fi

cat > "$CTX/options" <<EOF
TEMPLATE="$TEMPLATE"
VPN="$VPN"
GUEST_USER="$GUEST_USER"
HOST_UID=$HOST_UID
HOST_GID=$HOST_GID
MISE_VERSION="$MISE_VERSION"
GUI="$GUI"
EOF

# --- mise artifact (downloaded + checksum-verified here, on the host) --------
if [ -n "$MISE_VERSION" ]; then
    MARCH=x64
    case "$(uname -m)" in
        x86_64)        MARCH=x64 ;;
        aarch64|arm64) MARCH=arm64 ;;
        *) fail "unsupported host arch for mise: $(uname -m)" ;;
    esac
    case "$TEMPLATE" in alpine) MARCH="$MARCH-musl" ;; esac
    ASSET="mise-v$MISE_VERSION-linux-$MARCH.tar.gz"
    BASE="https://github.com/jdx/mise/releases/download/v$MISE_VERSION"
    command -v curl >/dev/null 2>&1 || fail "curl is required to download mise $MISE_VERSION"
    log "downloading mise $MISE_VERSION ($ASSET)"
    curl -fsSL -o "$CTX/SHASUMS256.txt" "$BASE/SHASUMS256.txt" || fail "could not download SHASUMS256.txt"
    EXPECT=$(grep " \./$ASSET\$" "$CTX/SHASUMS256.txt" | cut -d' ' -f1)
    [ -n "$EXPECT" ] || fail "no checksum for $ASSET in SHASUMS256.txt"
    curl -fsSL -o "$CTX/mise.tar.gz" "$BASE/$ASSET" || fail "could not download $ASSET"
    ACTUAL=$(sha256sum "$CTX/mise.tar.gz" | cut -d' ' -f1)
    [ "$EXPECT" = "$ACTUAL" ] || fail "checksum mismatch for $ASSET (expected $EXPECT, got $ACTUAL)"
    rm -f "$CTX/SHASUMS256.txt"
fi

{
    printf '%s\n' "$TMPL"
    cat <<'EOF'
COPY provision.sh /usr/local/sbin/microvm-provision
COPY ssh-keys.txt /etc/microvm/ssh-keys.txt
COPY options /etc/microvm/options
EOF
    if [ -n "$MISE_VERSION" ]; then
        printf 'COPY mise.tar.gz /tmp/microvm-mise.tar.gz\n'
    fi
    cat <<'EOF'
RUN /usr/local/sbin/microvm-provision
COPY init /init
COPY microvm-net-start /usr/local/sbin/microvm-net-start
COPY udhcpc-default.script /usr/share/udhcpc/default.script
CMD ["/init"]
EOF
} > "$CTX/Containerfile"

# --- cache hit? (source hash: any input change forces a rebuild) -------------
SRC_HASH=$(cat "$CTX/Containerfile" "$CTX/provision.sh" "$CTX/init" \
                "$CTX/microvm-net-start" "$CTX/udhcpc-default.script" "$CTX/options" \
             | sha256sum | cut -d' ' -f1)
if [ -f "$META" ] && [ -f "$IMG" ]; then
    OLD_HASH=$(sed -n 's/.*"SourceHash": "\([a-f0-9]*\)".*/\1/p' "$META" 2>/dev/null || true)
    if [ "$OLD_HASH" = "$SRC_HASH" ]; then
        log "cache hit: $DIR"
        echo "$IMG"
        exit 0
    fi
    log "source changed ($OLD_HASH -> $SRC_HASH), rebuilding"
fi

# --- podman build ------------------------------------------------------------
TAG="microvm-build:$NAME_TAG"
log "building image from template '$TEMPLATE'..."
podman build -t "$TAG" -f "$CTX/Containerfile" "$CTX" || fail "podman build failed"

# --- create + export (never started) ----------------------------------------
mkdir -p "$DIR"
CNAME="microvm-exp-$$"
cleanup() {
    podman rm -f "$CNAME" >/dev/null 2>&1 || true
    podman rmi "$TAG" >/dev/null 2>&1 || true
    # extracted files can be owned by uids unmapped on the host; remove them
    # as namespace root so cleanup does not leave permission-denied litter
    podman unshare rm -rf "$EXTRACT" >/dev/null 2>&1 || rm -rf "$EXTRACT" >/dev/null 2>&1 || true
}
trap cleanup EXIT

log "exporting rootfs..."
podman create --name "$CNAME" "$TAG" >/dev/null || fail "podman create failed"
podman export -o "$ROOTFS" "$CNAME" || fail "podman export failed"

# --- init mode (recorded by provision) --------------------------------------
INIT_MODE=$(tar -xf "$ROOTFS" -O etc/microvm/init-mode 2>/dev/null \
         || tar -xf "$ROOTFS" -O ./etc/microvm/init-mode 2>/dev/null \
         || echo busybox)
INIT_MODE=$(printf '%s' "$INIT_MODE" | tr -d '[:space:]')
[ -n "$INIT_MODE" ] || INIT_MODE=busybox

# --- ext4 disk image (root-owned via podman unshare) ------------------------
# Always rebuilt: we only get here on a cache miss or a source change, and a
# stale rootfs.img from a previous build must never survive into the new one.
rm -f "$IMG"
rm -rf "$EXTRACT" 2>/dev/null || true
mkdir -p "$EXTRACT"
log "extracting rootfs..."
podman unshare tar -xf "$ROOTFS" -C "$EXTRACT" || fail "extract rootfs failed"
# size: 1.5x used + 256M, min 512M, rounded to MiB (du may warn on a few
# container-uid files it cannot stat; the estimate has ample headroom)
USED=$(du -sb "$EXTRACT" 2>/dev/null | cut -f1 || echo 0)
SIZE=$(( USED + USED / 2 + 256 * 1024 * 1024 ))
[ "$SIZE" -lt $(( 512 * 1024 * 1024 )) ] && SIZE=$(( 512 * 1024 * 1024 ))
SIZE=$(( (SIZE + (1 << 20) - 1) / (1 << 20) * (1 << 20) ))
log "creating ext4 disk ($(( SIZE / 1024 / 1024 )) MB)..."
truncate -s "$SIZE" "$IMG"
podman unshare mkfs.ext4 -q -F -d "$EXTRACT" -L rootfs "$IMG" || fail "mkfs.ext4 failed"

# --- meta.json (field names match the Go Built struct) ----------------------
cat > "$META" <<EOF
{
  "RootfsTar": "$ROOTFS",
  "DiskImg": "$IMG",
  "InitMode": "$INIT_MODE",
  "CacheDir": "$DIR",
  "BaseID": "",
  "Template": "$TEMPLATE",
  "SourceHash": "$SRC_HASH"
}
EOF
log "image ready: $IMG (init=$INIT_MODE)"
echo "$IMG"
