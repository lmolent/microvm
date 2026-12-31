#!/usr/bin/env bash
# Shared harness for the real (live-guest) scenario suites:
# scripts/real-local.sh and scripts/real-headscale.sh.
#
# Isolation: suites run under a throwaway HOME/XDG_CONFIG_HOME/
# XDG_STATE_HOME with a fresh SSH key, so the operator's config,
# keys, and agent state are never read or mounted. XDG_CACHE_HOME
# is captured from the real ~/.cache BEFORE HOME is redirected, so
# the kernel/image cache is reused.
#
# Usage (from a suite):  source "$SCRIPT_DIR/real-common.sh" "$BIN"
# then preflight_common <template>..., run_scenario calls, finish.
# shellcheck shell=bash

BIN="${1:-$(pwd)/microvm}"
case "$BIN" in /*) ;; *) BIN="$(pwd)/$BIN" ;; esac
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
PASS=0; FAIL=0; FAILED=()
RUN_VMS=()

ok()   { PASS=$((PASS+1)); echo "ok   - $1"; }
bad()  { FAIL=$((FAIL+1)); FAILED+=("$1"); echo "FAIL - $1"; }

# run_scenario <id> <desc> <fn>: run fn; record ok/FAIL and continue.
run_scenario() {
  local id="$1" desc="$2" fn="$3"
  echo "== $id: $desc"
  if "$fn"; then
    ok "$id $desc"
  else
    bad "$id $desc"
  fi
}

# preflight_common <template>...: KVM/qemu/python checks, hermetic
# environment, fresh key, build, and per-template image freshness
# via build-image.sh (cache-hit no-op, rebuild when stale).
preflight_common() {
  [ -e /dev/kvm ] || { echo "FAIL: /dev/kvm missing"; exit 1; }
  command -v qemu-system-x86_64 >/dev/null || { echo "FAIL: qemu-system-x86_64 not on PATH"; exit 1; }
  command -v python3 >/dev/null || { echo "FAIL: python3 not on PATH"; exit 1; }

  # Capture the real cache and Go caches BEFORE redirecting HOME, so
  # make build neither re-downloads the toolchain nor pollutes WORK
  # with read-only module files that cleanup cannot remove. The
  # build and image builds run with the real HOME: podman would
  # otherwise create root-owned container storage under the fake
  # home that cleanup cannot remove.
  REAL_CACHE="${XDG_CACHE_HOME:-$HOME/.cache}"
  REAL_GOCACHE="${GOCACHE:-$HOME/.cache/go-build}"
  REAL_GOPATH="${GOPATH:-$HOME/go}"
  export XDG_CACHE_HOME="$REAL_CACHE"
  export GOCACHE="$REAL_GOCACHE" GOPATH="$REAL_GOPATH"
  echo "== build"
  make -C "$ROOT" build >/dev/null || { echo "FAIL: make build"; exit 1; }
  for tpl in "$@"; do
    echo "== image: $tpl"
    "$SCRIPT_DIR/build-image.sh" "$tpl" guest "$(id -u)" "$(id -g)" >/dev/null \
      || { echo "FAIL: build-image.sh $tpl"; exit 1; }
  done
  [ -x "$ROOT/microvm" ] || { echo "FAIL: ./microvm not built"; exit 1; }
  BIN="$ROOT/microvm"

  WORK="$(mktemp -d /tmp/microvm-real.XXXXXX)"
  export HOME="$WORK/home"
  export XDG_CONFIG_HOME="$WORK/config"
  export XDG_STATE_HOME="$WORK/state"
  mkdir -p "$HOME" "$XDG_CONFIG_HOME" "$XDG_STATE_HOME"
  ssh-keygen -t ed25519 -N '' -f "$WORK/testkey" -q
  # Global config carries the test SSH key: ssh.keys is a host-facing
  # field that project configs may not set (it is stripped there).
  mkdir -p "$XDG_CONFIG_HOME/microvm"
  cat > "$XDG_CONFIG_HOME/microvm/config.yaml" <<EOF
version: 1
defaults:
  ssh:
    user: guest
    port: auto
    keys:
      - $WORK/testkey.pub
EOF

}

register_vm() { RUN_VMS+=("$1"); }

cleanup_vms() {
  local vm
  for vm in "${RUN_VMS[@]}"; do
    "$BIN" stop "$vm" >/dev/null 2>&1 || true
    "$BIN" rm "$vm" >/dev/null 2>&1 || true
  done
  RUN_VMS=()
}

wait_ready() {
  local s="$XDG_STATE_HOME/microvm/$1/serial.log"
  for _ in $(seq 1 300); do
    grep -q MICROVM_READY "$s" 2>/dev/null && return 0
    sleep 0.2
  done
  echo "FAIL: $1 did not reach MICROVM_READY" >&2
  tail -30 "$s" >&2 2>/dev/null || true
  return 1
}

vm_port() {
  python3 -c "import json;print(json.load(open('$XDG_STATE_HOME/microvm/$1/state.json'))['ssh_port'])"
}

vm_ssh() {
  timeout 45 ssh -i "$WORK/testkey" -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile=/dev/null -o ConnectTimeout=10 -o LogLevel=ERROR \
    -p "$(vm_port "$1")" "guest@127.0.0.1" "$2"
}

vm_exec() {
  local vm="$1"; shift
  "$BIN" exec "$vm" -- "$@"
}

finish() {
  echo
  echo "== result: $PASS passed, $FAIL failed"
  if [ "$FAIL" -ne 0 ]; then
    printf 'failed: %s\n' "${FAILED[@]}"
    exit 1
  fi
  echo "== REAL SCENARIOS PASS"
}
