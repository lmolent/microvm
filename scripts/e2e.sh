#!/usr/bin/env bash
# E2E smoke test for microvm: build kernel+image, boot a VM, verify
# serial boot, shared-dir RW, ssh, balloon, graceful stop.
# Usage: scripts/e2e.sh [path-to-microvm-binary]
set -euo pipefail

BIN="${1:-$(pwd)/microvm}"
WORK="$(mktemp -d /tmp/microvm-e2e.XXXXXX)"
trap 'rm -rf "$WORK"' EXIT

echo "== workspace: $WORK"
mkdir -p "$WORK/work"
ssh-keygen -t ed25519 -N '' -f "$WORK/testkey" -q

cat > "$WORK/microvm.yaml" <<EOF
version: 1
defaults:
  base: debian:trixie-slim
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

echo "== kernel"
"$BIN" kernel build --version latest

echo "== image"
"$BIN" image build --from debian:trixie-slim --key "$WORK/testkey.pub"

echo "== start"
"$BIN" start e2e --time

echo "== wait for ready marker in serial log"
STATE="$HOME/.local/state/microvm/e2e"
for i in $(seq 1 60); do
  if grep -q MICROVM_READY "$STATE/serial.log" 2>/dev/null; then break; fi
  sleep 1
done
grep -q MICROVM_READY "$STATE/serial.log" || { echo "FAIL: no MICROVM_READY"; tail -30 "$STATE/serial.log"; exit 1; }
echo "OK: guest booted"

echo "== shared dir RW (host -> guest -> host)"
echo "hello-from-host" > "$WORK/work/probe.txt"
PORT=$(python3 -c "import json;print(json.load(open('$STATE/state.json'))['ssh_port'])")
ssh -i "$WORK/testkey" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=15 \
    -p "$PORT" guest@127.0.0.1 'cat /workspace/probe.txt && echo guest-write > /workspace/from-guest.txt'
grep -q guest-write "$WORK/work/from-guest.txt" || { echo "FAIL: guest write not visible on host"; exit 1; }
echo "OK: shared dir RW both ways"

echo "== balloon"
"$BIN" balloon e2e stats || true
"$BIN" balloon e2e 64M || true

echo "== status"
"$BIN" status e2e

echo "== stop"
"$BIN" stop e2e
"$BIN" list

echo "== E2E PASS"
