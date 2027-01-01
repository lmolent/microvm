#!/usr/bin/env bash
# E2E smoke test for the built-in `compose` preset.
#
# Builds the kernel + Ubuntu base image, prebuilds the compose recipe,
# boots a VM with a nginx compose stack in the shared workspace and checks
# that the autostart hook brings dockerd + `docker compose up -d` up and
# the container is reachable through a host forward.
#
# Usage: scripts/e2e-compose.sh [path-to-microvm-binary]
set -euo pipefail

BIN="${1:-$(pwd)/microvm}"
case "$BIN" in
  /*) ;;
  *) BIN="$(pwd)/$BIN" ;;
esac
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
WORK="$(mktemp -d /tmp/microvm-e2e-compose.XXXXXX)"
trap 'rm -rf "$WORK"' EXIT

echo "== workspace: $WORK"
mkdir -p "$WORK/work"
ssh-keygen -t ed25519 -N '' -f "$WORK/testkey" -q

KVER=$(tr -d '[:space:]' < "$SCRIPT_DIR/../kernel.version" 2>/dev/null || true)

cat > "$WORK/microvm.yaml" <<EOF
version: 1
defaults:
  base: ubuntu
  cpus: 2
  mem: 4G
  init: auto
  kernel:
    version: $KVER
  ssh:
    user: guest
    port: auto
    keys:
      - $WORK/testkey.pub
vms:
  stack:
    use: [compose]
    shared: $WORK/work
    forwards: ["18080:8080"]
EOF

cat > "$WORK/work/compose.yaml" <<'YAML'
services:
  web:
    image: nginx:alpine
    ports:
      - "8080:80"
YAML

cd "$WORK"

echo "== kernel (scripts/build-kernel.sh; LTS pin from kernel.version)"
"$SCRIPT_DIR/build-kernel.sh"

echo "== image (scripts/build-image.sh; keys are injected at boot, not baked)"
"$SCRIPT_DIR/build-image.sh" ubuntu guest "$(id -u)" "$(id -g)"

echo "== prebuild compose recipe"
"$BIN" template build compose --kernel "$KVER" || { echo "FAIL: template build compose"; exit 1; }
echo "OK: compose recipe built (prebuild)"

echo "== start"
"$BIN" run -d --name stack . || { echo "FAIL: start stack"; exit 1; }

STATE="$HOME/.local/state/microvm/stack"
READY=0
for _ in $(seq 1 600); do
  grep -q MICROVM_READY "$STATE/serial.log" 2>/dev/null && { READY=1; break; }
  sleep 0.02
done
[ "$READY" = 1 ] || { echo "FAIL: no MICROVM_READY"; tail -30 "$STATE/serial.log"; exit 1; }
echo "OK: guest booted"

PORT=$(python3 -c "import json;print(json.load(open('$STATE/state.json'))['ssh_port'])")
SSH="ssh -i $WORK/testkey -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=15 -o LogLevel=ERROR -p $PORT guest@127.0.0.1"

echo "== wait for dockerd + compose autostart (first boot pulls nginx:alpine)"
UP=0
for _ in $(seq 1 240); do
  if $SSH 'sudo -n docker info >/dev/null 2>&1 && sudo -n docker compose -f /workspace/compose.yaml ps --status running 2>/dev/null | grep -q web' 2>/dev/null; then
    UP=1; break
  fi
  sleep 2
done
[ "$UP" = 1 ] || { echo "FAIL: compose stack not up"; tail -40 "$STATE/serial.log" 2>/dev/null; $SSH 'sudo -n tail -20 /var/log/dockerd.log' 2>/dev/null || true; exit 1; }
echo "OK: dockerd + docker compose autostart brought the stack up"

echo "== container reachable through host forward"
OK=0
for _ in $(seq 1 30); do
  if curl -fsS --max-time 5 http://127.0.0.1:18080/ 2>/dev/null | grep -qi 'Welcome to nginx'; then
    OK=1; break
  fi
  sleep 2
done
[ "$OK" = 1 ] || { echo "FAIL: http://127.0.0.1:18080 did not serve nginx"; exit 1; }
echo "OK: nginx served through forwards 18080:8080"

echo "== stop"
"$BIN" stop stack
"$BIN" rm stack >/dev/null 2>&1 || true

echo "== E2E COMPOSE PASS"
