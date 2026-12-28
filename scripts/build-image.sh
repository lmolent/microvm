#!/bin/sh
# build-image.sh — build the microvm guest rootfs image into the local cache.
#
# This is the build side of the guest image; the microvm binary only ever
# *finds* the result (or downloads a prebuilt one). Kept out of the Go binary
# on purpose.
#
# Usage: build-image.sh [TEMPLATE] [USER] [UID] [GID] [KEYS_FILE]
#   TEMPLATE   debian | ubuntu | alpine | <custom>   (default debian)
#   USER       guest user name                       (default guest)
#   UID/GID    (deprecated, ignored) the image is uid-independent: the guest
#              user is created at a fixed uid 1000 and remapped to the host uid
#              at boot via the microvm.uid= kernel cmdline param.
#   KEYS_FILE  optional pubkey file baked into the image (else boot-injected)
#
# VPN clients are layers stacked on this base at runtime, so the base is
# VPN-free and there is exactly one cache entry per template/user/gui.
#
# Cache layout (matches what the microvm binary computes):
#   ~/.cache/microvm/images/<template>-<user>[-gui]/base-<hash12>.qcow2 + meta.json
# Delete that directory to force a rebuild.
set -eu
# Deterministic build: fixed epoch for extracted file mtimes, fixed
# locale/timezone. Package drift from a fresh apt/apk update is the
# remaining non-determinism (see README); the base image is pinned by
# digest in templates/Containerfile.*.
export LC_ALL=C TZ=UTC SOURCE_DATE_EPOCH=0

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)
FILES="$REPO_ROOT/internal/image/files"
TEMPLATES="$REPO_ROOT/templates"
CACHE="${XDG_CACHE_HOME:-$HOME/.cache}/microvm"

TEMPLATE="${1:-debian}"
GUEST_USER="${2:-guest}"
HOST_UID="${3:-$(id -u)}"
HOST_GID="${4:-$(id -g)}"
KEYS="${5:-}"
# GUI=1 builds the gui-profile image variant (GUI packages baked in, separate
# cache entry). Mirrors the `gui: true` VM config and image.Spec.GUI.
GUI="${GUI:-}"
# Virtual disk size of the base image. The ext4 filesystem is created at this
# size but the qcow2 only allocates the clusters actually used (sparse), so a
# generous ceiling costs nothing on disk. Per-VM `disk:` config can grow the
# overlay further (online resize2fs at boot).
BASE_DISK_SIZE="${BASE_DISK_SIZE:-20G}"

log()  { echo "[build-image] $*"; }
fail() { echo "[build-image] ERROR: $*" >&2; exit 1; }

command -v podman >/dev/null 2>&1 || fail "podman is required to build images"
command -v qemu-img >/dev/null 2>&1 || fail "qemu-img is required to build images (qemu-utils)"
[ -d "$FILES" ] || fail "missing $FILES"

# --- cache + build context locations ----------------------------------------
san() { printf '%s' "$1" | tr -c 'a-zA-Z0-9._-' '-'; }
# UID-independent cache identity: the guest user is created at a fixed uid (1000)
# and remapped to the host uid at boot (microvm.uid= cmdline), so one cached image
# serves every host user. The username stays in the key (it is baked into the image).
NAME_TAG="$(san "$TEMPLATE")-$(san "$GUEST_USER")"
[ -n "$GUI" ] && NAME_TAG="$NAME_TAG-gui"
DIR="$CACHE/images/$NAME_TAG"
META="$DIR/meta.json"
ROOTFS="$DIR/rootfs.tar"          # transient: podman export, deleted after conversion
CTX="$CACHE/build/$NAME_TAG"
EXTRACT="$DIR-extract"

# Parse BASE_DISK_SIZE (e.g. 20G) into bytes for truncate + meta.json.
case "$BASE_DISK_SIZE" in
    *G|*g) VSIZE=$(( ${BASE_DISK_SIZE%[Gg]} * 1024 * 1024 * 1024 )) ;;
    *M|*m) VSIZE=$(( ${BASE_DISK_SIZE%[Mm]} * 1024 * 1024 )) ;;
    *K|*k) VSIZE=$(( ${BASE_DISK_SIZE%[Kk]} * 1024 )) ;;
    *)     VSIZE="$BASE_DISK_SIZE" ;;
esac
[ "$VSIZE" -gt 0 ] 2>/dev/null || fail "invalid BASE_DISK_SIZE '$BASE_DISK_SIZE'"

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
GUEST_USER="$GUEST_USER"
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
    # apt cache mounts speed up rebuilds: persist downloaded .deb archives and
    # package lists across builds (buildah supports --mount=type=cache). apk
    # templates use `apk add --no-cache` (lean images, nothing to cache), so no
    # mount there. dnf is not a current template; left unmounted.
    case "$TEMPLATE" in
        debian|ubuntu)
            printf 'RUN --mount=type=cache,target=/var/cache/apt --mount=type=cache,target=/var/lib/apt/lists /usr/local/sbin/microvm-provision\n'
            ;;
        *)
            printf 'RUN /usr/local/sbin/microvm-provision\n'
            ;;
    esac
    cat <<'EOF'
COPY init /init
COPY microvm-net-start /usr/local/sbin/microvm-net-start
COPY udhcpc-default.script /usr/share/udhcpc/default.script
CMD ["/init"]
EOF
} > "$CTX/Containerfile"

# --- cache hit? (source hash: any input change forces a rebuild) -------------
SRC_HASH=$(cat "$CTX/Containerfile" "$CTX/provision.sh" "$CTX/init" \
                "$CTX/microvm-net-start" "$CTX/udhcpc-default.script" "$CTX/options" \
                "$CTX/ssh-keys.txt" \
             | sha256sum | cut -d' ' -f1)
HASH12=$(printf '%s' "$SRC_HASH" | cut -c1-12)
# Content-addressed, immutable base image. Old base-<oldhash>.qcow2 files are
# NEVER overwritten or deleted here: existing VMs keep a disk.qcow2 whose
# backing_file points at them, so a rebuild must not corrupt running/stopped VMs.
BASE="$DIR/base-$HASH12.qcow2"
if [ -f "$META" ] && [ -f "$BASE" ]; then
    OLD_HASH=$(sed -n 's/.*"SourceHash": "\([a-f0-9]*\)".*/\1/p' "$META" 2>/dev/null || true)
    if [ "$OLD_HASH" = "$SRC_HASH" ]; then
        log "cache hit: $BASE"
        echo "$BASE"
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
RAW="$DIR/rootfs-raw.img"   # transient: ext4 before qcow2 conversion
cleanup() {
    podman rm -f "$CNAME" >/dev/null 2>&1 || true
    podman rmi "$TAG" >/dev/null 2>&1 || true
    # extracted files can be owned by uids unmapped on the host; remove them
    # as namespace root so cleanup does not leave permission-denied litter
    podman unshare rm -rf "$EXTRACT" >/dev/null 2>&1 || rm -rf "$EXTRACT" >/dev/null 2>&1 || true
    rm -f "$RAW"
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

# --- ext4 raw image at the virtual ceiling (root-owned via podman unshare) ---
# lazy_itable_init/lazy_journal_init keep mkfs fast on a large sparse image;
# the untouched regions stay zero and compress away in the qcow2 step.
rm -rf "$EXTRACT" 2>/dev/null || true
mkdir -p "$EXTRACT"
log "extracting rootfs..."
podman unshare tar -xf "$ROOTFS" -C "$EXTRACT" || fail "extract rootfs failed"
# Normalize mtimes: podman export stamps files with build-time dates,
# which would make the ext4 (and qcow2) differ on every build.
podman unshare find "$EXTRACT" -exec touch -h -d @0 {} + 2>/dev/null || true
log "creating ext4 raw disk ($(( VSIZE / 1024 / 1024 )) MB virtual)..."
truncate -s "$VSIZE" "$RAW"
# Fixed UUID + hash seed derived from the source hash: mkfs would
# otherwise mint a random UUID and use the wall clock.
FS_UUID=$(printf '%s-%s-%s-%s-%s' "$(printf '%s' "$SRC_HASH" | cut -c1-8)" \
    "$(printf '%s' "$SRC_HASH" | cut -c9-12)" \
    "$(printf '%s' "$SRC_HASH" | cut -c13-16)" \
    "$(printf '%s' "$SRC_HASH" | cut -c17-20)" \
    "$(printf '%s' "$SRC_HASH" | cut -c21-32)")
podman unshare mkfs.ext4 -q -F -U "$FS_UUID" -E lazy_itable_init=1,lazy_journal_init=1,hash_seed="$SRC_HASH" -d "$EXTRACT" -L rootfs "$RAW" \
    || fail "mkfs.ext4 failed"

# --- compress to an immutable zstd qcow2 base --------------------------------
# -c enables cluster compression; compression_type=zstd gives the best ratio
# (a Debian rootfs lands around 5-6x smaller than the raw image). The base is
# marked read-only (0444): VMs write only through their own disk.qcow2 overlay.
log "converting to compressed qcow2 base..."
if [ -f "$BASE" ] && qemu-img check "$BASE" >/dev/null 2>&1; then
    # Complete base from an interrupted build (no meta.json yet): reuse it —
    # layer overlays may already point at it, and a fresh mkfs would change
    # its bytes under them.
    log "reusing complete existing base $BASE"
elif [ -f "$BASE" ]; then
    rm -f "$BASE"  # incomplete/partial convert: qemu-img refuses to overwrite a read-only 0444 file
    qemu-img convert -c -O qcow2 -o compression_type=zstd "$RAW" "$BASE" || fail "qemu-img convert failed"
    chmod 0444 "$BASE"
else
    qemu-img convert -c -O qcow2 -o compression_type=zstd "$RAW" "$BASE" || fail "qemu-img convert failed"
    chmod 0444 "$BASE"
fi
rm -f "$RAW" "$ROOTFS"   # transient artifacts; only the immutable base remains

# --- meta.json (field names match the Go Built struct) ----------------------
cat > "$META" <<EOF
{
  "RootfsTar": "",
  "DiskImg": "$BASE",
  "InitMode": "$INIT_MODE",
  "CacheDir": "$DIR",
  "BaseID": "$HASH12",
  "Template": "$TEMPLATE",
  "SourceHash": "$SRC_HASH",
  "VirtualSize": $VSIZE
}
EOF
log "image ready: $BASE (init=$INIT_MODE, virtual=$(( VSIZE / 1024 / 1024 ))M)"
echo "$BASE"
