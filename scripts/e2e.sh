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

# Pin the guest kernel to the same LTS the build uses (kernel.version), so the
# runtime resolves the exact kernel build-kernel.sh produced instead of chasing
# whatever kernel.org currently lists as newest longterm.
KVER=$(tr -d '[:space:]' < "$SCRIPT_DIR/../kernel.version" 2>/dev/null || true)

cat > "$WORK/microvm.yaml" <<EOF
version: 1
templates:
  e2etemplate:
    from: debian
    run: echo template-marker > /template-marker
defaults:
  base: debian
  cpus: 2
  mem: 512M
  max_mem: 2G
  init: auto
  kernel:
    version: $KVER
  ssh:
    user: guest
    port: auto
    keys:
      - $WORK/testkey.pub
vms:
  e2e:
    shared: $WORK/work
  e2etmpl:
    from: e2etemplate
  e2etmpl2:
    from: e2etemplate
EOF

cd "$WORK"

echo "== kernel (scripts/build-kernel.sh; LTS pin from kernel.version)"
"$SCRIPT_DIR/build-kernel.sh"

echo "== image (scripts/build-image.sh; keys are injected at boot, not baked)"
"$SCRIPT_DIR/build-image.sh" debian guest "$(id -u)" "$(id -g)"

echo "== start"
T0=$(date +%s%N)
"$BIN" run -d --name e2e . --time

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
$SSH 'test -x /sbin/poweroff && test -x /sbin/reboot && echo PWR_OK' | grep -q PWR_OK \
  || { echo "FAIL: power management wrappers missing"; exit 1; }
echo "OK: sudo works, poweroff/reboot wrappers present"

echo "== mise (dev environment manager baked into the image)"
$SSH 'mise --version' >/dev/null || { echo "FAIL: mise not working"; exit 1; }
$SSH 'test -f /etc/profile.d/microvm-mise.sh' || { echo "FAIL: mise profile.d missing"; exit 1; }
echo "OK: mise installed, shims on PATH for login shells"

echo "== memory (virtio-mem: guest sees ~mem)"
MEMTOTAL_KB=$($SSH 'awk "/MemTotal/{print \$2}" /proc/meminfo')
[ "$MEMTOTAL_KB" -gt 300000 ] || { echo "FAIL: MemTotal too low: ${MEMTOTAL_KB}kB"; exit 1; }
echo "OK: MemTotal=${MEMTOTAL_KB}kB"

echo "== elastic disk TRIM (qcow2 overlay reclaims freed space)"
OVERLAY="$STATE/disk.qcow2"
[ -f "$OVERLAY" ] || { echo "FAIL: no qcow2 overlay at $OVERLAY"; exit 1; }
$SSH 'dd if=/dev/urandom of=/var/tmp/big bs=1M count=200 2>/dev/null; sync' 2>/dev/null
# measure DISK USAGE (du -B1), not apparent size (du -b): hole punching keeps
# st_size but frees blocks — only the block count shows the reclaimed space.
MID=$(du -B1 "$OVERLAY" 2>/dev/null | cut -f1)
$SSH 'rm -f /var/tmp/big; sync; sudo fstrim -v / >/dev/null 2>&1 || busybox fstrim / >/dev/null 2>&1' 2>/dev/null
sleep 1
AFTER=$(du -B1 "$OVERLAY" 2>/dev/null | cut -f1)
[ "$AFTER" -lt "$MID" ] && echo "OK: overlay shrank $MID -> $AFTER after TRIM" \
  || { echo "FAIL: overlay did not shrink after TRIM ($MID -> $AFTER)"; exit 1; }

echo "== persistence across restart"
$SSH 'echo persist-ok > /var/tmp/persist' 2>/dev/null
"$BIN" stop e2e >/dev/null 2>&1
"$BIN" run -d --name e2e . >/dev/null 2>&1
for _ in $(seq 1 400); do grep -q MICROVM_READY "$STATE/serial.log" 2>/dev/null && break; sleep 0.02; done
PORT=$(python3 -c "import json;print(json.load(open('$STATE/state.json'))['ssh_port'])")
SSH2="ssh -i $WORK/testkey -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=15 -o LogLevel=ERROR -p $PORT guest@127.0.0.1"
PMARK=$($SSH2 'cat /var/tmp/persist 2>/dev/null')
[ "$PMARK" = "persist-ok" ] && echo "OK: file persisted across restart" \
  || { echo "FAIL: persistence broken (got '$PMARK')"; exit 1; }

echo "== status"
"$BIN" ls | grep -q "^e2e"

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

wait_ready() { # wait_ready <vm>
  local s="$HOME/.local/state/microvm/$1/serial.log"
  for _ in $(seq 1 400); do grep -q MICROVM_READY "$s" 2>/dev/null && return 0; sleep 0.02; done
  return 1
}
vm_port() { python3 -c "import json;print(json.load(open('$HOME/.local/state/microvm/$1/state.json'))['ssh_port'])"; }
vm_ssh() { ssh -i "$WORK/testkey" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=15 -o LogLevel=ERROR -p "$(vm_port "$1")" "guest@127.0.0.1" "$2"; }

echo "== lifecycle (snapshot save/restore, reset, rm)"
"$BIN" snapshot create e2e snap1 >/dev/null 2>&1 || { echo "FAIL: snapshot save"; exit 1; }
"$BIN" snapshot list e2e 2>&1 | grep -q snap1 || { echo "FAIL: snapshot list"; exit 1; }
# dirty the guest, then restore the snapshot: the change must vanish
"$BIN" run -d --name e2e . >/dev/null 2>&1
wait_ready e2e || { echo "FAIL: e2e boot after snapshot save"; exit 1; }
vm_ssh e2e 'echo modified > /var/tmp/snaptest' 2>/dev/null
"$BIN" stop e2e >/dev/null 2>&1
"$BIN" snapshot restore e2e snap1 >/dev/null 2>&1 || { echo "FAIL: snapshot restore"; exit 1; }
"$BIN" run -d --name e2e . >/dev/null 2>&1
wait_ready e2e || { echo "FAIL: e2e boot after restore"; exit 1; }
vm_ssh e2e 'test ! -e /var/tmp/snaptest && test -e /var/tmp/persist && echo RESTORE_OK' 2>/dev/null | grep -q RESTORE_OK \
  || { echo "FAIL: snapshot restore did not revert guest state"; exit 1; }
echo "OK: snapshot save/restore reverts guest state"
"$BIN" stop e2e >/dev/null 2>&1
# reset discards the overlay: the persistence marker from above must be gone
"$BIN" reset e2e >/dev/null 2>&1 || { echo "FAIL: reset"; exit 1; }
"$BIN" run -d --name e2e . >/dev/null 2>&1
wait_ready e2e || { echo "FAIL: e2e boot after reset"; exit 1; }
vm_ssh e2e 'test ! -e /var/tmp/persist && echo RESET_OK' 2>/dev/null | grep -q RESET_OK \
  || { echo "FAIL: reset did not discard the overlay"; exit 1; }
echo "OK: reset discards the overlay (fresh guest state)"
"$BIN" stop e2e >/dev/null 2>&1
"$BIN" rm e2e >/dev/null 2>&1 || { echo "FAIL: rm"; exit 1; }
[ ! -d "$STATE" ] || { echo "FAIL: rm left state behind"; exit 1; }
echo "OK: rm removes all VM state"

echo "== templates (stacked recipes: build, Merkle cache hit, concurrent VMs on one recipe)"
"$BIN" template build e2etemplate --kernel "$KVER" >/dev/null 2>&1 || { echo "FAIL: template build"; exit 1; }
RECIPE=$(ls "$HOME/.cache/microvm/templates/"template-e2etemplate-*.qcow2 2>/dev/null | head -1)
[ -n "$RECIPE" ] || { echo "FAIL: no recipe artifact"; exit 1; }
[ "$(stat -c %a "$RECIPE")" = "444" ] || { echo "FAIL: recipe artifact not immutable (0444)"; exit 1; }
# Capture to a file first: piping into `grep -q` exits grep on the first
# "cache hit" (kernel/image) and the writer gets SIGPIPE, which fails the
# pipeline under `set -o pipefail` even though the recipe hit the cache.
"$BIN" template build e2etemplate --kernel "$KVER" --verbose > "$WORK/recipe-rebuild.log" 2>&1 \
  || { echo "FAIL: recipe rebuild"; exit 1; }
grep -qE "(template|recipe) cache hit" "$WORK/recipe-rebuild.log" \
  || { echo "FAIL: recipe rebuild was not a Merkle cache hit"; exit 1; }
echo "OK: recipe built (immutable $(basename "$RECIPE")) + cache hit"
# two VMs run concurrently on the same recipe chain (shared read-only backing,
# independent overlays). Started sequentially: concurrent `run -d` invocations
# race on auto-assigned host ports (check-then-bind across processes) — a known
# limitation; the invariant under test is concurrent *running*, not racing starts.
"$BIN" run -d --name e2etmpl . >/dev/null 2>&1 || { echo "FAIL: start e2etmpl"; exit 1; }
wait_ready e2etmpl || { echo "FAIL: e2etmpl did not boot"; exit 1; }
"$BIN" run -d --name e2etmpl2 . >/dev/null 2>&1 || { echo "FAIL: start e2etmpl2"; exit 1; }
wait_ready e2etmpl2 || { echo "FAIL: e2etmpl2 did not boot"; exit 1; }
echo "OK: 2 VMs running concurrently on the same recipe"
# the recipe's `run:` marker is baked into the recipe image
vm_ssh e2etmpl 'test "$(cat /template-marker)" = "template-marker" && echo TEMPLATE_OK' 2>/dev/null | grep -q TEMPLATE_OK \
  || { echo "FAIL: template marker missing in guest"; exit 1; }
echo "OK: recipe (run:) landed in the guest"
# overlays are independent: same recipe, separate writes
vm_ssh e2etmpl 'echo id-a > /var/tmp/id' 2>/dev/null
vm_ssh e2etmpl2 'echo id-b > /var/tmp/id' 2>/dev/null
A=$(vm_ssh e2etmpl 'cat /var/tmp/id' 2>/dev/null)
B=$(vm_ssh e2etmpl2 'cat /var/tmp/id' 2>/dev/null)
[ "$A" = "id-a" ] && [ "$B" = "id-b" ] || { echo "FAIL: overlays not independent ($A/$B)"; exit 1; }
echo "OK: per-VM overlays independent on a shared recipe"
"$BIN" stop e2etmpl >/dev/null 2>&1
"$BIN" stop e2etmpl2 >/dev/null 2>&1
"$BIN" rm e2etmpl >/dev/null 2>&1
"$BIN" rm e2etmpl2 >/dev/null 2>&1

"$BIN" list

echo "== E2E PASS"