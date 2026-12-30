#!/usr/bin/env bash
# Real (live-guest) local scenarios: shell/opencode templates and the
# core config options, with no external infrastructure. Isolated from
# the operator's config via scripts/real-common.sh.
#
# Usage: scripts/real-local.sh [path-to-microvm-binary]
# Requires: KVM, qemu, ssh, python3.
set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=scripts/real-common.sh
source "$SCRIPT_DIR/real-common.sh" "${1:-$(pwd)/microvm}"

preflight_common debian ubuntu alpine
trap 'cleanup_vms; rm -rf "$WORK"' EXIT

# --- L1: shell template + QGA status ---------------------------------------
s_L1() {
  local vm="rl1-$$" ws="$WORK/l1"
  mkdir -p "$ws"; cd "$ws" || return 1
  register_vm "$vm"
  "$BIN" run -d --name "$vm" --ssh-key "$WORK/testkey.pub" shell . >/dev/null 2>&1 || return 1
  wait_ready "$vm" || return 1
  vm_exec "$vm" -- echo hello | grep -q hello || return 1
  "$BIN" status "$vm" | grep -q "running" || return 1
  "$BIN" status "$vm" | grep -q "eth0" || return 1
  "$BIN" status "$vm" -o json | grep -q '"interfaces": \[' || return 1
  "$BIN" status "$vm" -o json | grep -q '"vpn": \[\]' || return 1
  return 0
}

# --- L2: opencode preset + big-pickle (short, free model) -------------------
s_L2() {
  local vm="rl2-$$" ws="$WORK/l2"
  mkdir -p "$ws"; cd "$ws" || return 1
  register_vm "$vm"
  # --egress open: the opencode preset's balanced broker path
  # intermittently ECONNRESETs Bun's fetch to opencode.ai (curl and
  # python through the same broker are fine; direct egress works),
  # so L2 isolates "opencode + big-pickle works in the guest" from
  # broker flakiness. Balanced-egress coverage lives in the
  # headscale suite. The free-model backend is also occasionally
  # overloaded, so retry with backoff; a run that never prints
  # PONG is still a failure.
  "$BIN" run -d --name "$vm" --ssh-key "$WORK/testkey.pub" -t opencode \
    --egress open . >/dev/null 2>&1 || return 1
  wait_ready "$vm" || return 1
  vm_exec "$vm" -- opencode --version >/dev/null || {
    echo "L2: opencode --version failed" >&2; return 1; }
  local attempt
  for attempt in 1 2 3; do
    if vm_exec "$vm" -- timeout 120 opencode run -m opencode/big-pickle \
        'Reply with exactly: PONG' 2>/dev/null | grep -q PONG; then
      return 0
    fi
    echo "L2: big-pickle attempt $attempt did not print PONG" >&2
    sleep $((attempt * 10))
  done
  return 1
}

# --- L3: ubuntu base --------------------------------------------------------
s_L3() {
  local vm="rl3-$$" ws="$WORK/l3"
  mkdir -p "$ws"; cd "$ws" || return 1
  register_vm "$vm"
  "$BIN" run -d --name "$vm" --ssh-key "$WORK/testkey.pub" --base ubuntu . >/dev/null 2>&1 || return 1
  wait_ready "$vm" || return 1
  vm_exec "$vm" -- grep -q Ubuntu /etc/os-release || return 1
  "$BIN" status "$vm" | grep -q "running" || return 1
  return 0
}

# --- L4: alpine base --------------------------------------------------------
s_L4() {
  local vm="rl4-$$" ws="$WORK/l4"
  mkdir -p "$ws"; cd "$ws" || return 1
  register_vm "$vm"
  "$BIN" run -d --name "$vm" --ssh-key "$WORK/testkey.pub" --base alpine . >/dev/null 2>&1 || return 1
  wait_ready "$vm" || return 1
  vm_exec "$vm" -- grep -qi alpine /etc/os-release || return 1
  "$BIN" status "$vm" | grep -q "running" || return 1
  return 0
}

# --- L5: machine: microvm (no QGA) ------------------------------------------
s_L5() {
  local d="$WORK/l5"
  mkdir -p "$d"; cd "$d" || return 1
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
vms:
  mvm:
    use: []
    machine: microvm
    shared: $d
EOF
  register_vm mvm
  "$BIN" run -d --name mvm . >/dev/null 2>&1 || return 1
  wait_ready mvm || return 1
  vm_exec mvm -- echo hello | grep -q hello || return 1
  if "$BIN" status mvm 2>"$WORK/l5-status.err"; then return 1; fi
  grep -q "no guest agent device" "$WORK/l5-status.err" || return 1
  "$BIN" ls | grep -q "^mvm .*running" || return 1
  return 0
}

# --- L6: memory_mode: virtio-mem --------------------------------------------
s_L6() {
  local d="$WORK/l6"
  mkdir -p "$d"; cd "$d" || return 1
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
vms:
  vmem:
    use: []
    memory_mode: virtio-mem
    mem: 1G
    max_mem: 4G
    shared: $d
EOF
  register_vm vmem
  "$BIN" run -d --name vmem . >/dev/null 2>&1 || return 1
  wait_ready vmem || return 1
  local kb
  kb=$(vm_exec vmem -- awk '/MemTotal/{print $2}' /proc/meminfo) || return 1
  [ "$kb" -ge 900000 ] && [ "$kb" -le 1100000 ] || { echo "MemTotal=$kb, want ~1G" >&2; return 1; }
  return 0
}

run_scenario L1 "shell template + QGA status" s_L1
run_scenario L2 "opencode preset + big-pickle" s_L2
run_scenario L3 "ubuntu base" s_L3
run_scenario L4 "alpine base" s_L4
run_scenario L5 "machine: microvm (no QGA)" s_L5
run_scenario L6 "memory_mode: virtio-mem" s_L6

finish
