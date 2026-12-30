#!/usr/bin/env bash
# E2E verification for the host-side egress broker (P1/P2).
#
# Requires KVM + QEMU >= 7.2 and network access to github.com.
# Usage: scripts/e2e-egress.sh [path-to-microvm-binary]
set -euo pipefail

BIN="${1:-$(pwd)/microvm}"
case "$BIN" in
  /*) ;;
  *) BIN="$(pwd)/$BIN" ;;
esac
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
WORK="$(mktemp -d /tmp/microvm-e2e-egress.XXXXXX)"
trap 'rm -rf "$WORK"' EXIT
KVER=$(tr -d '[:space:]' < "$SCRIPT_DIR/../kernel.version" 2>/dev/null || true)

mkdir -p "$WORK/work"
ssh-keygen -t ed25519 -N '' -f "$WORK/testkey" -q

cat > "$WORK/microvm.yaml" <<EOF
version: 1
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
  denyvm:
    egress: deny
    shared: $WORK/work
  balvm:
    egress: balanced
    shared: $WORK/work
EOF
cd "$WORK"

echo "== kernel (cache hit expected)"
"$SCRIPT_DIR/build-kernel.sh" >/dev/null
echo "== image (cache hit expected)"
"$SCRIPT_DIR/build-image.sh" debian guest "$(id -u)" "$(id -g)" >/dev/null

STATE_DIR() { echo "$HOME/.local/state/microvm/$1"; }
wait_ready() {
  local s
  s=$(STATE_DIR "$1")
  for _ in $(seq 1 2000); do grep -q MICROVM_READY "$s/serial.log" 2>/dev/null && return 0; sleep 0.02; done
  echo "FAIL: $1 did not reach MICROVM_READY"; tail -30 "$s/serial.log"; exit 1
}
vm_port() { python3 -c "import json;print(json.load(open('$(STATE_DIR "$1")/state.json'))['ssh_port'])"; }
vm_ssh() { ssh -i "$WORK/testkey" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=15 -o LogLevel=ERROR -p "$(vm_port "$1")" "guest@127.0.0.1" "$2"; }

echo "== denyvm: boot under egress: deny"
T0=$(date +%s%N)
"$BIN" run -d --name denyvm . --time >/dev/null
wait_ready denyvm
T1=$(date +%s%N)
BOOT_MS=$(( (T1 - T0) / 1000000 ))
echo "OK: denyvm booted in ${BOOT_MS}ms (target < 2000ms)"
[ "$BOOT_MS" -lt 2000 ] || { echo "FAIL: denyvm boot took ${BOOT_MS}ms"; exit 1; }

echo "== denyvm: ssh works through the broker ingress forward"
vm_ssh denyvm 'echo SSH_OK' | grep -q SSH_OK || { echo "FAIL: ssh through broker"; exit 1; }
echo "OK: ssh ingress forward works"

echo "== denyvm: DNS is REFUSED for any host"
vm_ssh denyvm 'python3 -c "import socket; socket.gethostbyname(\"example.com\")" 2>/dev/null && echo DNS_LEAK || echo DNS_REFUSED' | grep -q DNS_REFUSED \
  || { echo "FAIL: DNS unexpectedly resolved under egress: deny"; exit 1; }
echo "OK: DNS refused under deny"

echo "== denyvm: outbound TCP is blocked"
if vm_ssh denyvm 'curl -s --max-time 5 https://example.com >/dev/null 2>&1 && echo LEAK || echo BLOCKED'; then :; fi
vm_ssh denyvm 'curl -s --max-time 5 https://example.com >/dev/null 2>&1 && echo LEAK || echo BLOCKED' | grep -q BLOCKED \
  || { echo "FAIL: outbound TCP unexpectedly succeeded under deny"; exit 1; }
echo "OK: outbound TCP blocked under deny"

echo "== denyvm: broker dies with QEMU (SIGKILL)"
QPID=$(python3 -c "import json;print(json.load(open('$(STATE_DIR denyvm)/state.json'))['pid'])")
BPID=$(cat "$(STATE_DIR denyvm)/egress/broker.pid")
kill -9 "$QPID" 2>/dev/null || true
for _ in $(seq 1 20); do kill -0 "$BPID" 2>/dev/null || break; sleep 0.1; done
kill -0 "$BPID" 2>/dev/null && { echo "FAIL: broker $BPID still alive after QEMU SIGKILL"; exit 1; }
echo "OK: broker exited with QEMU"
"$BIN" rm denyvm >/dev/null 2>&1 || true

echo "== balvm: boot under egress: balanced"
T0=$(date +%s%N)
"$BIN" run -d --name balvm . --time >/dev/null
wait_ready balvm
T1=$(date +%s%N)
BOOT_MS=$(( (T1 - T0) / 1000000 ))
echo "OK: balvm booted in ${BOOT_MS}ms (target < 2000ms)"
[ "$BOOT_MS" -lt 2000 ] || { echo "FAIL: balvm boot took ${BOOT_MS}ms"; exit 1; }

echo "== balvm: unknown host is refused, preset host resolves"
vm_ssh balvm 'python3 -c "import socket; socket.gethostbyname(\"unknown.invalid\")" 2>/dev/null && echo LEAK || echo REFUSED' | grep -q REFUSED \
  || { echo "FAIL: unknown host resolved under balanced"; exit 1; }
vm_ssh balvm 'python3 -c "import socket; print(socket.gethostbyname(\"github.com\"))"' | grep -Eq '^198\.18\.' \
  || { echo "FAIL: github.com did not get a Fake-IP"; exit 1; }
echo "OK: balanced DNS policy (Fake-IP for preset hosts, REFUSED otherwise)"

echo "== balvm: git clone over HTTPS (SNI passthrough, no MITM)"
vm_ssh balvm 'rm -rf /tmp/hello && git clone --depth 1 https://github.com/octocat/Hello-World.git /tmp/hello >/dev/null 2>&1 && test -f /tmp/hello/README' \
  || { echo "FAIL: git clone through broker"; exit 1; }
echo "OK: git clone works through the broker"

echo "== balvm: audit log records allow + deny"
"$BIN" egress log balvm -n 50 | grep -q 'allow.*github.com' || { echo "FAIL: no allow entry for github.com"; exit 1; }
"$BIN" egress log balvm -n 50 --denied-only | grep -q 'deny.*unknown.invalid' || { echo "FAIL: no deny entry for unknown.invalid"; exit 1; }
"$BIN" stop balvm >/dev/null
echo "== E2E EGRESS PASS"
