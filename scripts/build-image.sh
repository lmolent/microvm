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

log()  { echo "[build-image] $*"; }
fail() { echo "[build-image] ERROR: $*" >&2; exit 1; }

command -v podman >/dev/null 2>&1 || fail "podman is required to build images"
[ -d "$FILES" ] || fail "missing $FILES"

# --- cache + build context locations ----------------------------------------
san() { printf '%s' "$1" | tr -c 'a-zA-Z0-9._-' '-'; }
NAME_TAG="$(san "$TEMPLATE")-$(san "$VPN")-$(san "$GUEST_USER")-$HOST_UID"
DIR="$CACHE/images/$NAME_TAG"
META="$DIR/meta.json"
ROOTFS="$DIR/rootfs.tar"
IMG="$DIR/rootfs.img"
CTX="$CACHE/build/$NAME_TAG"
EXTRACT="$DIR-extract"

# --- cache hit? --------------------------------------------------------------
if [ -f "$META" ] && [ -f "$IMG" ]; then
    log "cache hit: $DIR (delete it to force a rebuild)"
    echo "$IMG"
    exit 0
fi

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

cat > "$CTX/options" <<EOF
TEMPLATE="$TEMPLATE"
VPN="$VPN"
GUEST_USER="$GUEST_USER"
HOST_UID=$HOST_UID
HOST_GID=$HOST_GID
EOF

{
    printf '%s\n' "$TMPL"
    cat <<'EOF'
COPY provision.sh /usr/local/sbin/microvm-provision
COPY ssh-keys.txt /etc/microvm/ssh-keys.txt
COPY options /etc/microvm/options
RUN /usr/local/sbin/microvm-provision
COPY init /init
COPY microvm-net-start /usr/local/sbin/microvm-net-start
COPY udhcpc-default.script /usr/share/udhcpc/default.script
CMD ["/init"]
EOF
} > "$CTX/Containerfile"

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
if [ ! -f "$IMG" ]; then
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
fi

# --- meta.json (field names match the Go Built struct) ----------------------
cat > "$META" <<EOF
{
  "RootfsTar": "$ROOTFS",
  "DiskImg": "$IMG",
  "InitMode": "$INIT_MODE",
  "CacheDir": "$DIR",
  "BaseID": "",
  "Template": "$TEMPLATE"
}
EOF
log "image ready: $IMG (init=$INIT_MODE)"
echo "$IMG"
