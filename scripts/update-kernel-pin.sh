#!/bin/sh
# update-kernel-pin.sh — refresh the pinned SHA-256 of the kernel
# tarball for the version in kernel.version (or $1) in kernel.sha256.
#
# Called by Renovate postUpgradeTasks after a kernel.version bump, and
# usable manually. The tarball is downloaded from kernel.org (the
# official source, same as build-kernel.sh) and hashed; the entry is
# upserted, so re-running is idempotent.
set -eu

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)
VERSION="${1:-$(tr -d '[:space:]' < "$REPO_ROOT/kernel.version")}"
[ -n "$VERSION" ] || { echo "update-kernel-pin: no version given and kernel.version is empty" >&2; exit 1; }
MAJOR=$(printf '%s' "$VERSION" | cut -d. -f1)
URL="https://cdn.kernel.org/pub/linux/kernel/v${MAJOR}.x/linux-${VERSION}.tar.xz"
TMP=$(mktemp)
trap 'rm -f "$TMP"' EXIT
echo "downloading $URL"
curl -fsSL --max-time 600 "$URL" -o "$TMP" || { echo "update-kernel-pin: download failed" >&2; exit 1; }
HASH=$(sha256sum "$TMP" | cut -d' ' -f1)
PIN_FILE="$REPO_ROOT/kernel.sha256"
if [ -f "$PIN_FILE" ]; then
    # Drop any existing entry for this version, keep the rest.
    grep -v " linux-${VERSION}\.tar\.xz\$" "$PIN_FILE" > "$PIN_FILE.tmp" || true
    mv "$PIN_FILE.tmp" "$PIN_FILE"
fi
printf '%s  linux-%s.tar.xz\n' "$HASH" "$VERSION" >> "$PIN_FILE"
# Keep the embedded copy in sync: internal/kernel/kernel.version feeds
# the offline fallback in LatestStable.
printf '%s\n' "$VERSION" > "$REPO_ROOT/internal/kernel/kernel.version"
echo "pinned linux-$VERSION.tar.xz: $HASH"
