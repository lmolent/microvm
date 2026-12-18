#!/usr/bin/env bash
# E2E smoke test for microvm.
#
# The binary never builds anything: it finds/downloads prebuilt artifacts. This
# test therefore produces the artifacts with the build scripts (the same ones
# `make kernel` / `make image` call), then exercises the binary end to end:
# boot, serial ready marker, shared-dir RW, ssh, sudo, virtio-mem, graceful
# stop — and measures guest boot time (target: < 2s).
#
# Usage: scripts/e2e.sh [path-to-microvm-binary]
set -euo pipefail

BIN="${1:-$(pwd)/microvm}"
# resolve to an absolute path: the script cd's into a temp workspace below
case "$BIN" in
  /*) ;;
  *) BIN="$(pwd)/$BIN" ;;
esac
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
WORK="$(mktemp -d /tmp/microvm-e2e.XXXXXX)"
trap 'rm -rf "$WORK"' EXIT

echo "== workspace: $WORK"
mkdir -p "$WORK/work"
ssh-keygen -t ed25519 -N '' -f "$WORK/testkey" -q

cat > "$WORK/microvm.yaml" <<EOF
version: 1
defaults:
  template: debian
  cpus: 2
  mem: 512M
  max_mem: 2G
  init: auto
  ssh:
    user: guest
    port: auto
    keys:
      - $WORK/testkey.pub
vms:
  e2e:
    shared: $WORK/work
EOF

cd "$WORK"

echo "== kernel (scripts/build-kernel.sh; LTS pin from kernel.version)"
"$SCRIPT_DIR/build-kernel.sh"

echo "== image (scripts/build-image.sh; keys are injected at boot, not baked)"
"$SCRIPT_DIR/build-image.sh" debian none guest "$(id -u)" "$(id -g)"

echo "== start"
T0=$(date +%s%N)
"$BIN" start e2e --time

echo "== wait for ready marker in serial log"
STATE="$HOME/.local/state/microvm/e2e"
READY=0
for _ in $(seq 1 600); do
  if grep -q MICROVM_READY "$STATE/serial.log" 2>/dev/null; then READY=1; break; fi
  sleep 0.02
done
[ "$READY" = 1 ] || { echo "FAIL: no MICROVM_READY"; tail -30 "$STATE/serial.log"; exit 1; }
T1=$(date +%s%N)
BOOT_MS=$(( (T1 - T0) / 1000000 ))
echo "OK: guest booted (start -> MICROVM_READY) in ${BOOT_MS}ms"
if [ "$BOOT_MS" -ge 2000 ]; then
  echo "FAIL: boot took ${BOOT_MS}ms (target < 2000ms)"
  exit 1
fi
echo "OK: boot under 2s target"

echo "== shared dir RW (host -> guest -> host)"
echo "hello-from-host" > "$WORK/work/probe.txt"
PORT=$(python3 -c "import json;print(json.load(open('$STATE/state.json'))['ssh_port'])")
SSH="ssh -i $WORK/testkey -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=15 -p $PORT guest@127.0.0.1"
$SSH 'cat /workspace/probe.txt && echo guest-write > /workspace/from-guest.txt'
grep -q guest-write "$WORK/work/from-guest.txt" || { echo "FAIL: guest write not visible on host"; exit 1; }
echo "OK: shared dir RW both ways"

echo "== sudo (NOPASSWD, setuid survived pipeline)"
$SSH 'sudo -n true && echo SUDO_OK' | grep -q SUDO_OK || { echo "FAIL: sudo not working"; exit 1; }
echo "OK: sudo works"

echo "== mise (dev environment manager baked into the image)"
$SSH 'mise --version' >/dev/null || { echo "FAIL: mise not working"; exit 1; }
$SSH 'test -f /etc/profile.d/microvm-mise.sh' || { echo "FAIL: mise profile.d missing"; exit 1; }
echo "OK: mise installed, shims on PATH for login shells"

echo "== memory (virtio-mem: guest sees ~mem)"
MEMTOTAL_KB=$($SSH 'awk "/MemTotal/{print \$2}" /proc/meminfo')
[ "$MEMTOTAL_KB" -gt 300000 ] || { echo "FAIL: MemTotal too low: ${MEMTOTAL_KB}kB"; exit 1; }
echo "OK: MemTotal=${MEMTOTAL_KB}kB"

echo "== status"
"$BIN" status e2e

echo "== stop"
"$BIN" stop e2e
# clean shutdown: the guest must power off via ACPI (acpid), not be killed —
# otherwise uncommitted writes are lost and the journal needs recovery
if grep -q "Power down" "$STATE/serial.log" 2>/dev/null; then
  echo "OK: guest powered off cleanly (ACPI, no journal recovery needed)"
else
  echo "FAIL: guest did not power down cleanly (no 'Power down' in serial log)"
  exit 1
fi
"$BIN" list

echo "== E2E PASS"