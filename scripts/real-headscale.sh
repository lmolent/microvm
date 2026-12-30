#!/usr/bin/env bash
# Real (live-guest) headscale/via/gateway scenarios against a private,
# isolated Headscale instance (control 18080, DERP 13478). Isolated
# from the operator's config via scripts/real-common.sh.
#
# Usage: scripts/real-headscale.sh [path-to-microvm-binary]
# Requires: KVM, qemu, ssh, python3, headscale, tailscale.
set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=scripts/real-common.sh
source "$SCRIPT_DIR/real-common.sh" "${1:-$(pwd)/microvm}"

command -v headscale >/dev/null || { echo "FAIL: headscale not on PATH"; exit 1; }
command -v tailscale >/dev/null || { echo "FAIL: tailscale not on PATH"; exit 1; }

preflight_common debian
export TS_CONTROL_URL="http://$(hostname -I | awk '{print $1}'):18080"
HS_DIR="$WORK/headscale"
HS_CFG="$HS_DIR/config.yaml"
HS_PORT=18080
DERP_PORT=13478
HS_URL="http://$(hostname -I | awk '{print $1}'):$HS_PORT"
HOST_IP="$(hostname -I | awk '{print $1}')"

hs_start() {
  mkdir -p "$HS_DIR"
  cat > "$HS_CFG" <<EOF
server_url: $HS_URL
listen_addr: 0.0.0.0:$HS_PORT
unix_socket: $HS_DIR/headscale.sock
prefixes:
  v4: 100.64.0.0/10
  v6: fd7a:115c:a1e0::/48
noise:
  private_key_path: $HS_DIR/noise_private.key
database:
  type: sqlite
  sqlite:
    path: $HS_DIR/db.sqlite
log:
  level: info
derp:
  urls: []
  server:
    enabled: true
    region_id: 998
    region_name: real-scenarios
    listen_addr: 0.0.0.0:$DERP_PORT
    stun_listen_addr: 0.0.0.0:$DERP_PORT
    private_key_path: $HS_DIR/derp.key
dns:
  override_local_dns: false
  nameservers:
    global: []
  magic_dns: true
  base_domain: tailnet.internal
policy:
  mode: file
  path: $HS_DIR/policy.json
tls:
  letsencrypt:
    enabled: false
EOF
  printf '%s' '{"groups":{},"hosts":{},"acls":[{"action":"accept","src":["*"],"dst":["*:*"]}]}' > "$HS_DIR/policy.json"
  [ -f "$HS_DIR/noise_private.key" ] || headscale -c "$HS_CFG" generate private-key 2>/dev/null | grep '^privkey:' > "$HS_DIR/noise_private.key"
  [ -f "$HS_DIR/derp.key" ] || headscale -c "$HS_CFG" generate private-key 2>/dev/null | grep '^privkey:' > "$HS_DIR/derp.key"
  chmod 600 "$HS_DIR/noise_private.key" "$HS_DIR/derp.key"
  nohup headscale -c "$HS_CFG" serve > "$HS_DIR/server.log" 2>&1 &
  echo $! > "$HS_DIR/pid"
  for _ in $(seq 1 30); do curl -fsS --max-time 2 "$HS_URL/health" >/dev/null 2>&1 && break; sleep 1; done
  curl -fsS --max-time 3 "$HS_URL/health" >/dev/null || {
    echo "FAIL: headscale not reachable at $HS_URL"; tail -20 "$HS_DIR/server.log"; return 1; }
  headscale -c "$HS_CFG" users create lm >/dev/null 2>&1 || true
  echo "== headscale up at $HS_URL"
}

hs_stop() {
  if [ -f "$HS_DIR/pid" ]; then
    kill "$(cat "$HS_DIR/pid")" >/dev/null 2>&1 || true
    rm -f "$HS_DIR/pid"
  fi
}

cleanup() {
  cleanup_vms
  hs_stop
  rm -rf "$WORK"
}
trap cleanup EXIT

# hs_key <vm>: fresh reusable preauth key, stored as TS_AUTHKEY.
hs_key() {
  local key
  key=$(headscale -c "$HS_CFG" preauthkeys create --user 1 --reusable --expiration 24h 2>/dev/null | tail -1)
  [ -n "$key" ] || { echo "FAIL: could not create preauth key for $1" >&2; return 1; }
  printf '%s' "$key" | "$BIN" secret set TS_AUTHKEY --vm "$1" >/dev/null
}

# node_count <vm-name>: headscale nodes registered as microvm-<name>.
node_count() {
  headscale -c "$HS_CFG" nodes list -o json 2>/dev/null | python3 -c "
import json, sys
try:
    nodes = json.load(sys.stdin)
except Exception:
    sys.exit(1)
print(sum(1 for n in nodes if n.get('name') == 'microvm-$1'))"
}

# hs_start_gateway <name> <slirp-subnet>: config-file gateway VM
# (vpn.openconnect dummy + vpn.tailscale), started detached.
hs_start_gateway() {
  local name="$1" subnet="$2" host="$3" d="$WORK/gw-$1"
  mkdir -p "$d"; cd "$d" || return 1
  # vpn.openconnect is host-facing: it is stripped from project
  # configs, so the gateway config must be loaded as the sole
  # config via MICROVM_CONFIG (which also replaces the global
  # config, hence ssh keys are repeated here).
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
  ssh:
    user: guest
    port: auto
    keys:
      - $WORK/testkey.pub
vms:
  $name:
    use: []
    slirp_subnet: $subnet
    shared: $d
    vpn:
      openconnect:
        protocol: anyconnect
        iface: gw0
        server: $host:9
        user: test
        auth: otp
        password_stdin: true
      tailscale:
        login_server: $HS_URL
        accept_routes: false
EOF
  register_vm "$name"
  hs_key "$name" || return 1
  MICROVM_CONFIG="$d/microvm.yaml" "$BIN" run -d --name "$name" . >/dev/null 2>&1 || return 1
  wait_ready "$name" || return 1
  return 0
}

# --- H1: gateway boots, gateway-proxy listens -------------------------------
s_H1() {
  hs_start_gateway gw-a 172.20.1.0/24 172.20.1.2 || return 1
  local i
  for i in $(seq 1 30); do
    vm_ssh gw-a 'tailscale status --json 2>/dev/null | grep -q "\"BackendState\": \"Running\""' 2>/dev/null && break
    sleep 2
  done
  if ! vm_ssh gw-a 'tailscale status --json 2>/dev/null | grep -q "\"BackendState\": \"Running\""' 2>/dev/null; then
    echo "H1: tailscale not Running; status:" >&2
    vm_ssh gw-a 'tailscale status 2>&1 | head -10' >&2 || true
    tail -15 "$XDG_STATE_HOME/microvm/gw-a/serial.log" >&2 2>/dev/null || true
    return 1
  fi
  for i in $(seq 1 30); do
    vm_ssh gw-a 'ss -ltn 2>/dev/null | grep -q ":1080"' 2>/dev/null && return 0
    sleep 2
  done
  echo "H1: gateway-proxy not listening on :1080" >&2
  vm_ssh gw-a 'ss -ltn 2>&1 | head -10; ps aux | grep -i gateway | grep -v grep' >&2 || true
  tail -15 "$XDG_STATE_HOME/microvm/gw-a/serial.log" >&2 2>/dev/null || true
  return 1
}

# --- H2: tailscale join + QGA VPN status ------------------------------------
s_H2() {
  local d="$WORK/ts-client"
  mkdir -p "$d"; cd "$d" || return 1
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
vms:
  ts-client:
    use: []
    shared: $d
    vpn:
      tailscale:
        login_server: $HS_URL
        accept_routes: false
EOF
  register_vm ts-client
  hs_key ts-client || return 1
  "$BIN" run -d --name ts-client . >/dev/null 2>&1 || return 1
  wait_ready ts-client || return 1
  local i ip
  for i in $(seq 1 30); do
    ip=$(vm_ssh ts-client 'tailscale ip -4 2>/dev/null' 2>/dev/null || true)
    case "$ip" in 100.64.*) break;; esac
    sleep 2
  done
  case "$ip" in 100.64.*) ;; *) echo "no 100.64 IP (got: $ip)" >&2; return 1;; esac
  "$BIN" status ts-client | grep -q "tailscale.*up" || return 1
  "$BIN" status ts-client | grep -q "100.64\." || return 1
  "$BIN" status ts-client -o json | python3 -c "
import json, sys
r = json.load(sys.stdin)
v = [x for x in r['vpn'] if x['kind'] == 'tailscale']
sys.exit(0 if v and v[0]['state'] == 'up' and v[0].get('ip', '').startswith('100.64.') else 1)" || return 1
  return 0
}

hs_start || exit 1

run_scenario H1 "gateway boots, gateway-proxy listens" s_H1
run_scenario H2 "tailscale join + QGA VPN status" s_H2

finish
