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
  local ws="$WORK/l2"
  mkdir -p "$ws"; cd "$ws" || return 1
  # Part 1: the preset's balanced egress, with opencode.ai allowed
  # explicitly (the preset's allow list omits it). Pin the DNS/allow
  # path through the broker without depending on the model backend.
  register_vm "rl2b-$$"
  "$BIN" run -d --name "rl2b-$$" --ssh-key "$WORK/testkey.pub" -t opencode \
    --allow opencode.ai --allow '*.opencode.ai' . >/dev/null 2>&1 || return 1
  wait_ready "rl2b-$$" || return 1
  vm_exec "rl2b-$$" -- opencode --version >/dev/null || {
    echo "L2: opencode --version (balanced) failed" >&2; return 1; }
  vm_exec "rl2b-$$" -- getent hosts opencode.ai >/dev/null || {
    echo "L2: DNS for opencode.ai denied under balanced" >&2; return 1; }
  vm_exec "rl2b-$$" -- curl -fsS --max-time 15 -o /dev/null https://opencode.ai/ \
    || { echo "L2: https://opencode.ai/ unreachable under balanced" >&2; return 1; }
  "$BIN" stop "rl2b-$$" >/dev/null 2>&1 || true
  "$BIN" rm "rl2b-$$" >/dev/null 2>&1 || true
  # Part 2: the model run with --egress open. The balanced broker
  # path intermittently ECONNRESETs Bun's fetch to opencode.ai
  # (curl and python through the same broker are fine; direct
  # egress works), so the PONG assertion runs direct to isolate
  # "opencode + big-pickle works in the guest" from broker
  # flakiness. The free-model backend is also occasionally
  # overloaded, so retry with backoff; a run that never prints
  # PONG is still a failure.
  register_vm "rl2-$$"
  "$BIN" run -d --name "rl2-$$" --ssh-key "$WORK/testkey.pub" -t opencode \
    --egress open . >/dev/null 2>&1 || return 1
  wait_ready "rl2-$$" || return 1
  local attempt
  for attempt in 1 2 3; do
    if vm_exec "rl2-$$" -- timeout 120 opencode run -m opencode/big-pickle \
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

# --- L7: port forwards -------------------------------------------------------
s_L7() {
  local vm="rl7-$$" ws="$WORK/l7"
  mkdir -p "$ws"; cd "$ws" || return 1
  echo "L7-MARKER" > "$ws/marker.txt"
  register_vm "$vm"
  "$BIN" run -d --name "$vm" --ssh-key "$WORK/testkey.pub" -p 18099:18080 . >/dev/null 2>&1 || return 1
  wait_ready "$vm" || return 1
  # Bind 0.0.0.0: the broker's ingress connects to the guest IP
  # (10.0.2.15), not loopback.
  vm_exec "$vm" -- sh -c 'nohup python3 -m http.server 18080 --bind 0.0.0.0 --directory "$PWD" >/tmp/http.log 2>&1 & sleep 1' || return 1
  curl -fsS --max-time 10 http://127.0.0.1:18099/marker.txt | grep -q L7-MARKER || return 1
  return 0
}

# --- L8: clone ---------------------------------------------------------------
s_L8() {
  local vm="rl8-$$" repo="$WORK/l8"
  mkdir -p "$repo"; cd "$repo" || return 1
  git init -q . || return 1
  git config user.email test@test.invalid; git config user.name test
  echo committed > committed.txt
  git add committed.txt; git commit -qm init || return 1
  register_vm "$vm"
  "$BIN" run -d --name "$vm" --ssh-key "$WORK/testkey.pub" --clone . >/dev/null 2>&1 || return 1
  wait_ready "$vm" || return 1
  vm_exec "$vm" -- cat committed.txt | grep -q committed || return 1
  vm_exec "$vm" -- touch guest-only.txt || return 1
  [ ! -e "$repo/guest-only.txt" ] || { echo "guest write leaked to host" >&2; return 1; }
  return 0
}

# --- L9: mounts + env + workdir ----------------------------------------------
s_L9() {
  local vm="rl9-$$" ws="$WORK/l9" ro="$WORK/l9-ro"
  mkdir -p "$ws/sub" "$ro"; cd "$ws" || return 1
  echo ro-content > "$ro/ro.txt"
  echo copy-content > "$WORK/l9-copy.txt"
  register_vm "$vm"
  "$BIN" run -d --name "$vm" --ssh-key "$WORK/testkey.pub" \
    --mount "$ro:/ro:ro" --mount "$WORK/l9-copy.txt:/home/guest/copy.txt:copy" \
    -e TEST_ENV=local-ok -w sub . >/dev/null 2>&1 || return 1
  wait_ready "$vm" || return 1
  # -w/-e are session flags: assert them via exec, not on the -d boot.
  "$BIN" exec "$vm" -w sub -e TEST_ENV=local-ok -- sh -c 'pwd; printenv TEST_ENV' > "$WORK/l9-out" 2>&1 || return 1
  grep -q "/sub" "$WORK/l9-out" || return 1
  grep -q local-ok "$WORK/l9-out" || return 1
  vm_exec "$vm" -- cat /ro/ro.txt | grep -q ro-content || return 1
  if vm_exec "$vm" -- sh -c 'touch /ro/nope' 2>/dev/null; then
    echo "ro mount was writable" >&2; return 1
  fi
  vm_exec "$vm" -- cat /home/guest/copy.txt | grep -q copy-content || return 1
  return 0
}

# --- L10: ephemeral ------------------------------------------------------------
s_L10() {
  local d="$WORK/l10"
  mkdir -p "$d"; cd "$d" || return 1
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
vms:
  eph:
    use: []
    ephemeral: true
    shared: $d
EOF
  register_vm eph
  "$BIN" run -d --name eph . >/dev/null 2>&1 || return 1
  wait_ready eph || return 1
  # Ephemeral discards the guest disk overlay, not the shared
  # workspace: write to the guest's own home on the overlay.
  vm_exec eph -- sh -c 'echo x > /home/guest/eph.txt && test -e /home/guest/eph.txt' || return 1
  "$BIN" stop eph >/dev/null 2>&1 || return 1
  "$BIN" run -d --name eph . >/dev/null 2>&1 || return 1
  wait_ready eph || return 1
  vm_exec eph -- sh -c 'test ! -e /home/guest/eph.txt' || { echo "ephemeral file survived restart" >&2; return 1; }
  "$BIN" stop eph >/dev/null 2>&1 || return 1
  "$BIN" ls | grep -q "^eph .*stopped" || return 1
  return 0
}

run_scenario L1 "shell template + QGA status" s_L1
run_scenario L2 "opencode preset + big-pickle" s_L2
run_scenario L3 "ubuntu base" s_L3
run_scenario L4 "alpine base" s_L4
run_scenario L5 "machine: microvm (no QGA)" s_L5
run_scenario L6 "memory_mode: virtio-mem" s_L6
run_scenario L7 "port forwards" s_L7
run_scenario L8 "clone" s_L8
run_scenario L9 "mounts + env + workdir" s_L9
run_scenario L10 "ephemeral" s_L10

finish
