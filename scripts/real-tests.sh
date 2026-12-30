#!/usr/bin/env bash
# Real end-to-end tests for microvm: actually boot a VM from the warm
# artifact cache and exercise the CLI against a live guest. No building
# of kernels/images (see scripts/e2e.sh for the from-scratch variant).
#
# Usage: scripts/real-tests.sh [path-to-microvm-binary]
# Requires: KVM, qemu, ssh, cached kernel+image (run `make kernel` /
# `make image` once, or let the first start download prebuilt ones).
set -uo pipefail

BIN="${1:-$(pwd)/microvm}"
case "$BIN" in /*) ;; *) BIN="$(pwd)/$BIN" ;; esac
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PASS=0; FAIL=0; FAILED=()
ok()   { PASS=$((PASS+1)); echo "ok   - $1"; }
bad()  { FAIL=$((FAIL+1)); FAILED+=("$1"); echo "FAIL - $1"; }
check() { # check <desc> <command...>
  local desc="$1"; shift
  if "$@" >/dev/null 2>&1; then ok "$desc"; else bad "$desc"; fi
}
WORK="$(mktemp -d /tmp/microvm-real.XXXXXX)"
VM1="real1-$$"; VM2="real2-$$"
cleanup() {
  "$BIN" stop "$VM1" >/dev/null 2>&1 || true
  "$BIN" stop "$VM2" >/dev/null 2>&1 || true
  "$BIN" rm "$VM1" >/dev/null 2>&1 || true
  "$BIN" rm "$VM2" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT
wait_ready() {
  local s="$HOME/.local/state/microvm/$1/serial.log"
  for _ in $(seq 1 300); do
    grep -q MICROVM_READY "$s" 2>/dev/null && return 0
    sleep 0.2
  done
  return 1
}
port_of() { python3 -c "import json;print(json.load(open('$HOME/.local/state/microvm/$1/state.json'))['ssh_port'])"; }

echo "== build"
check "make build" make -C "$SCRIPT_DIR/.." build || { echo "cannot continue without binary"; exit 1; }

echo "== unit tests"
check "go test ./..." go test ./...

echo "== config / check / template (no VM needed)"
mkdir -p "$WORK/proj"
printf 'defaults:\n  cpus: 2\n  mem: 2G\nvms:\n  cfgvm: {}\n' > "$WORK/proj/microvm.yaml"
check "microvm check (valid config)" bash -c "cd '$WORK/proj' && '$BIN' config check"
check "microvm check -o json" bash -c "cd '$WORK/proj' && '$BIN' config check -o json | grep -q cfgvm"
check "microvm template list" bash -c "'$BIN' template list | grep -q debian"
check "microvm config example" bash -c "'$BIN' config example | grep -q 'version: 1'"
check "microvm df" bash -c "'$BIN' df | grep -q 'disk usage'"

echo "== boot $VM1 (run -d, warm cache)"
mkdir -p "$WORK/ws1"
cd "$WORK/ws1"
"$BIN" run -d --name "$VM1" . >/dev/null 2>&1 || bad "run -d $VM1"
wait_ready "$VM1" && ok "guest ready marker" || bad "guest ready marker"
check "ls shows $VM1 running" bash -c "'$BIN' ls | grep -q '$VM1.*running'"
PORT=$(port_of "$VM1" 2>/dev/null || echo 0)
[ "$PORT" -gt 0 ] && ok "ssh port assigned ($PORT)" || bad "ssh port assigned"

echo "== exec / ssh into guest"
check "exec echo" bash -c "'$BIN' exec $VM1 -- echo hello | grep -q hello"
check "exec exit code propagates (42)" bash -c "'$BIN' exec $VM1 -- sh -c 'exit 42' >/dev/null 2>&1; [ \$? -eq 42 ]"
check "ssh uname -r" bash -c "'$BIN' ssh $VM1 -- uname -r | grep -q '^6\.'"
check "exec reads /proc/meminfo" bash -c "'$BIN' exec $VM1 -- awk '/MemTotal/{print \$2}' /proc/meminfo | grep -qE '^[0-9]+$'"

echo "== shared dir RW"
echo "from-host" > "$WORK/ws1/probe.txt"
# The workspace is mounted at the same host path; exec starts in it.
check "guest sees host file" bash -c "'$BIN' exec $VM1 -- sh -c 'cat probe.txt' | grep -q from-host"
check "guest->host write" bash -c "'$BIN' exec $VM1 -- sh -c 'echo from-guest > from-guest.txt' && grep -q from-guest '$WORK/ws1/from-guest.txt'"

echo "== status"
check "status reports running" bash -c "'$BIN' status $VM1 | grep -qi running"

echo "== stop"
"$BIN" stop "$VM1" >/dev/null 2>&1 && ok "stop $VM1" || bad "stop $VM1"
check "ls no longer shows $VM1 running" bash -c "! '$BIN' ls | grep -q '$VM1.*running'"

echo "== symlink mount regression (auth.json-style)"
mkdir -p "$WORK/ws2" "$WORK/realdir"
printf '{"token":"symlink-target"}\n' > "$WORK/realdir/auth.json"
ln -s "$WORK/realdir/auth.json" "$WORK/ws2/link.json"
cd "$WORK/ws2"
"$BIN" run -d --name "$VM2" --mount "$WORK/ws2/link.json:/home/guest/link.json:copy" . >/dev/null 2>&1 || bad "run -d $VM2 with symlinked --mount"
wait_ready "$VM2" && ok "guest ready with symlinked mount" || bad "guest ready with symlinked mount"
check "symlinked mount staged in guest" bash -c "'$BIN' exec $VM2 -- cat /home/guest/link.json | grep -q symlink-target"

echo "== sensitive guard: project allow_sensitive must not bypass"
mkdir -p "$WORK/evil"
printf 'vms:\n  evil:\n    shared: ~/.ssh\n    allow_sensitive: true\n' > "$WORK/evil/microvm.yaml"
if (cd "$WORK/evil" && timeout 60 "$BIN" start evil >/dev/null 2>&1); then
  bad "start evil (shared ~/.ssh + project allow_sensitive) should be rejected"
else
  ok "start evil rejected (project allow_sensitive stripped / guard held)"
fi

echo
echo "== result: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ] || { printf 'failed: %s\n' "${FAILED[@]}"; exit 1; }
echo "== REAL TESTS PASS"
