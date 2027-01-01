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

# Config-file VMs are only defined from their own config dir, so
# exec must run there (state alone is not enough for `exec`).
declare -A VM_CONFIG=()
vm_exec() {
  local vm="$1"; shift
  local d="${VM_CONFIG[$vm]:-}"
  if [ -n "$d" ]; then
    (cd "$d" && "$BIN" exec "$vm" -- "$@")
  else
    "$BIN" exec "$vm" -- "$@"
  fi
}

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
  stop_targets
  rm -rf "$WORK"
}
trap cleanup EXIT

# Host-side target servers for via/egress_routes scenarios: the
# gateway guest reaches them through its own slirp host address
# (172.20.x.2), i.e. the host itself.
start_targets() {
  mkdir -p "$WORK/target-a" "$WORK/target-b"
  echo "TARGET-A-MARKER" > "$WORK/target-a/marker.txt"
  echo "TARGET-B-MARKER" > "$WORK/target-b/marker.txt"
  (cd "$WORK/target-a" || exit 1; nohup python3 -m http.server 18081 --bind 0.0.0.0 >/dev/null 2>&1 & echo $! > "$WORK/target-a.pid")
  (cd "$WORK/target-b" || exit 1; nohup python3 -m http.server 18082 --bind 0.0.0.0 >/dev/null 2>&1 & echo $! > "$WORK/target-b.pid")
  for _ in $(seq 1 20); do
    curl -fsS --max-time 2 http://127.0.0.1:18081/marker.txt >/dev/null 2>&1 && break
    sleep 0.5
  done
  curl -fsS --max-time 3 http://127.0.0.1:18081/marker.txt >/dev/null \
    || { echo "FAIL: target server A not up"; return 1; }
}

stop_targets() {
  [ -f "$WORK/target-a.pid" ] && kill "$(cat "$WORK/target-a.pid")" >/dev/null 2>&1 || true
  [ -f "$WORK/target-b.pid" ] && kill "$(cat "$WORK/target-b.pid")" >/dev/null 2>&1 || true
  rm -f "$WORK/target-a.pid" "$WORK/target-b.pid"
}

# hs_start_client <name> <extra-yaml>: config-file egress client
# (no tailscaled in the guest; the broker dials via tsnet).
hs_start_client() {
  local name="$1" d="$WORK/client-$1" prev_dir="$PWD"
  mkdir -p "$d"; cd "$d" || return 1
  {
    printf 'version: 1\ndefaults:\n  base: debian\nvms:\n  %s:\n    use: []\n    shared: %s\n' "$name" "$d"
    printf '%s\n' "$2"
  } > microvm.yaml
  register_vm "$name"
  VM_CONFIG[$name]="$d"
  hs_key "$name" || return 1
  if ! "$BIN" run -d --name "$name" . >"$WORK/client-$name.run.log" 2>&1; then
    echo "hs_start_client $name: run failed:" >&2
    cat "$WORK/client-$name.run.log" >&2
    return 1
  fi
  wait_ready "$name" || return 1
  cd "$prev_dir" || return 1
  return 0
}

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
  local name="$1" subnet="$2" host="$3" d="$WORK/gw-$1" prev_dir="$PWD"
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
  VM_CONFIG[$name]="$d"
  hs_key "$name" || return 1
  if ! MICROVM_CONFIG="$d/microvm.yaml" "$BIN" run -d --name "$name" . >"$WORK/gw-$name.run.log" 2>&1; then
    echo "hs_start_gateway $name: run failed:" >&2
    cat "$WORK/gw-$name.run.log" >&2
    return 1
  fi
  wait_ready "$name" || return 1
  # Clients dial the gateway by netmap IP; do not return until the
  # gateway's tailscaled is actually up and registered, or their
  # first dials fall back to a hostname that is not resolvable yet.
  local i
  for i in $(seq 1 30); do
    vm_ssh "$name" 'tailscale status --json 2>/dev/null | grep -q "\"BackendState\": \"Running\""' 2>/dev/null && break
    sleep 2
  done
  # Restore the caller's cwd: later vm_exec calls resolve VM
  # definitions from the config dir they were started from.
  cd "$prev_dir" || return 1
  vm_ssh "$name" 'tailscale status --json 2>/dev/null | grep -q "\"BackendState\": \"Running\""' 2>/dev/null
}

# --- H1: gateway boots, microvm-gateway-proxy listens -------------------------------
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
  echo "H1: microvm-gateway-proxy not listening on :1080" >&2
  vm_ssh gw-a 'ss -ltn 2>&1 | head -10; ps aux | grep -i gateway | grep -v grep' >&2 || true
  tail -15 "$XDG_STATE_HOME/microvm/gw-a/serial.log" >&2 2>/dev/null || true
  return 1
}

# --- H2: tailscale join + QGA VPN status ------------------------------------
s_H2() {
  local d="$WORK/ts-client" prev_dir="$PWD"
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
  cd "$prev_dir" || return 1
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

# --- H3: via reaches target -------------------------------------------------
s_H3() {
  hs_start_client via-client '    egress: deny
    via: headscale:gw-a' || return 1
  local i
  for i in $(seq 1 30); do
    vm_exec via-client -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt 2>/dev/null \
      | grep -q TARGET-A-MARKER && return 0
    sleep 2
  done
  return 1
}

# --- H4: via fail-closed -----------------------------------------------------
s_H4() {
  "$BIN" stop gw-a >/dev/null 2>&1 || return 1
  local i
  for i in $(seq 1 20); do
    if ! vm_exec via-client -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt >/dev/null 2>&1; then
      break
    fi
    sleep 2
  done
  vm_exec via-client -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt >/dev/null 2>&1 \
    && { echo "H4: curl succeeded with gateway down" >&2; return 1; }
  for i in $(seq 1 20); do
    (cd "${VM_CONFIG[via-client]}" && "$BIN" ls 2>/dev/null) | grep "^via-client" | grep -q "gw-a:down" && return 0
    sleep 2
  done
  return 1
}

# --- H5: egress_routes, two gateways -----------------------------------------
s_H5() {
  hs_start_gateway gw-b 172.20.2.0/24 172.20.2.2 || return 1
  hs_start_client routes-client '    egress: deny
    egress_routes:
      - { match: 172.20.1.2:18081, via: headscale:gw-a }
      - { match: 172.20.2.2:18082, via: headscale:gw-b }' || return 1
  local i
  for i in $(seq 1 30); do
    vm_exec routes-client -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt 2>/dev/null \
      | grep -q TARGET-A-MARKER && break
    sleep 2
  done
  vm_exec routes-client -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt 2>/dev/null \
    | grep -q TARGET-A-MARKER || { echo "H5: route A (gw-a) never reached marker" >&2; return 1; }
  for i in $(seq 1 30); do
    vm_exec routes-client -- curl -fsS --max-time 30 http://172.20.2.2:18082/marker.txt 2>/dev/null \
      | grep -q TARGET-B-MARKER && break
    sleep 2
  done
  vm_exec routes-client -- curl -fsS --max-time 30 http://172.20.2.2:18082/marker.txt 2>/dev/null \
    | grep -q TARGET-B-MARKER || { echo "H5: route B (gw-b) never reached marker" >&2; return 1; }
  "$BIN" stop gw-a >/dev/null 2>&1 || return 1
  for i in $(seq 1 15); do
    if ! vm_exec routes-client -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt >/dev/null 2>&1; then
      break
    fi
    sleep 2
  done
  vm_exec routes-client -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt >/dev/null 2>&1 \
    && { echo "H5: route A still worked with gw-a down" >&2; return 1; }
  vm_exec routes-client -- curl -fsS --max-time 30 http://172.20.2.2:18082/marker.txt 2>/dev/null \
    | grep -q TARGET-B-MARKER || { echo "H5: route B broke when gw-a stopped" >&2; return 1; }
  hs_start_gateway gw-a 172.20.1.0/24 172.20.1.2 || return 1
  return 0
}

# --- H6: deny wins over route -------------------------------------------------
s_H6() {
  # Positive control first: the same route without the deny must work,
  # so the deny assertion below is not vacuous.
  hs_start_client h6-ok '    egress: deny
    egress_routes:
      - { match: 172.20.1.2:18081, via: headscale:gw-a }' || return 1
  local i
  for i in $(seq 1 20); do
    vm_exec h6-ok -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt 2>/dev/null \
      | grep -q TARGET-A-MARKER && break
    sleep 2
  done
  vm_exec h6-ok -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt 2>/dev/null \
    | grep -q TARGET-A-MARKER || { echo "H6: positive control failed" >&2; return 1; }
  hs_start_client deny-client '    egress: deny
    egress_deny: [172.20.1.2:18081]
    egress_routes:
      - { match: 172.20.1.2:18081, via: headscale:gw-a }' || return 1
  vm_exec deny-client -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt >/dev/null 2>&1 \
    && { echo "H6: denied destination reachable via route" >&2; return 1; }
  return 0
}

# --- H7: catch-all via ---------------------------------------------------------
s_H7() {
  hs_start_client catch-client '    egress: deny
    via: headscale:gw-a' || return 1
  local i
  for i in $(seq 1 30); do
    vm_exec catch-client -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt 2>/dev/null \
      | grep -q TARGET-A-MARKER && return 0
    sleep 2
  done
  return 1
}

# --- H8: ls GW column + health file --------------------------------------------
s_H8() {
  # Fresh client: a broker whose tsnet node predates a gateway
  # restart can hold a stale netmap (old gateway IP); that reuse
  # case is H9's job, not H8's.
  hs_start_client h8-client '    egress: deny
    via: headscale:gw-a' || return 1
  local i
  for i in $(seq 1 20); do
    vm_exec h8-client -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt 2>/dev/null \
      | grep -q TARGET-A-MARKER && break
    sleep 2
  done
  vm_exec h8-client -- curl -fsS --max-time 30 http://172.20.1.2:18081/marker.txt 2>/dev/null \
    | grep -q TARGET-A-MARKER || {
      echo "H8: h8-client curl failed; egress log:" >&2
      "$BIN" egress log h8-client -n 12 >&2 2>/dev/null || true
      return 1; }
  for i in $(seq 1 15); do
    (cd "${VM_CONFIG[h8-client]}" && "$BIN" ls 2>/dev/null) | grep "^h8-client" | grep -q "gw-a:ok" && break
    sleep 2
  done
  if ! (cd "${VM_CONFIG[h8-client]}" && "$BIN" ls 2>/dev/null) | grep "^h8-client" | grep -q "gw-a:ok"; then
    echo "H8: ls does not show gw-a:ok" >&2
    (cd "${VM_CONFIG[h8-client]}" && "$BIN" ls 2>&1) | grep "^h8-client" >&2 || true
    return 1
  fi
  if ! python3 -c "
import json, sys
h = json.load(open('$XDG_STATE_HOME/microvm/h8-client/egress/gw-health.json'))
sys.exit(0 if h.get('gw-a', {}).get('ok') is True else 1)"; then
    echo "H8: health file missing or gw-a not ok" >&2
    cat "$XDG_STATE_HOME/microvm/h8-client/egress/gw-health.json" >&2 2>/dev/null || echo "(no health file)" >&2
    return 1
  fi
  return 0
}

hs_start || exit 1
start_targets || exit 1

run_scenario H1 "gateway boots, microvm-gateway-proxy listens" s_H1
run_scenario H2 "tailscale join + QGA VPN status" s_H2
run_scenario H3 "via reaches target" s_H3
run_scenario H4 "via fail-closed" s_H4
# H4 leaves gw-a stopped: restart it for the remaining scenarios.
hs_start_gateway gw-a 172.20.1.0/24 172.20.1.2 || { echo "FAIL: gw-a restart after H4"; exit 1; }
run_scenario H5 "egress_routes, two gateways" s_H5
run_scenario H6 "deny wins over route" s_H6
run_scenario H7 "catch-all via" s_H7
# --- H9: stale peers ---------------------------------------------------------
s_H9() {
  hs_start_gateway gw-stale 172.20.3.0/24 172.20.3.2 || return 1
  local before after i
  before=$(node_count gw-stale) || return 1
  [ "$before" -ge 1 ] || { echo "H9: gateway node not registered (count=$before)" >&2; return 1; }
  hs_start_client stale-client '    egress: deny
    via: headscale:gw-stale' || return 1
  for i in $(seq 1 20); do
    vm_exec stale-client -- curl -fsS --max-time 30 http://172.20.3.2:18081/marker.txt 2>/dev/null \
      | grep -q TARGET-A-MARKER && break
    sleep 2
  done
  vm_exec stale-client -- curl -fsS --max-time 30 http://172.20.3.2:18081/marker.txt 2>/dev/null \
    | grep -q TARGET-A-MARKER || { echo "H9: initial via dial failed" >&2; return 1; }
  # Fresh disk (rm drops the overlay, hence tailscaled.state) forces a
  # new node with the same hostname; the old offline peer stays behind.
  "$BIN" stop gw-stale >/dev/null 2>&1 || return 1
  "$BIN" rm gw-stale >/dev/null 2>&1 || return 1
  hs_start_gateway gw-stale 172.20.3.0/24 172.20.3.2 || return 1
  for i in $(seq 1 30); do
    after=$(node_count gw-stale) || return 1
    [ "$after" -eq $((before + 1)) ] && break
    sleep 2
  done
  [ "${after:-0}" -eq $((before + 1)) ] \
    || { echo "H9: node count $before -> ${after:-?}, want exactly +1" >&2; return 1; }
  for i in $(seq 1 30); do
    vm_exec stale-client -- curl -fsS --max-time 30 http://172.20.3.2:18081/marker.txt 2>/dev/null \
      | grep -q TARGET-A-MARKER && return 0
    sleep 2
  done
  return 1
}

# --- H10: rx/tx activity ------------------------------------------------------
s_H10() {
  local d="$WORK/act-client" prev_dir="$PWD"
  mkdir -p "$d"; cd "$d" || return 1
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
vms:
  act-client:
    use: []
    shared: $d
    vpn:
      tailscale:
        login_server: $HS_URL
        accept_routes: false
EOF
  register_vm act-client
  hs_key act-client || return 1
  "$BIN" run -d --name act-client . >/dev/null 2>&1 || return 1
  wait_ready act-client || return 1
  cd "$prev_dir" || return 1
  local i ip gwip attempt
  for i in $(seq 1 30); do
    ip=$(vm_ssh act-client 'tailscale ip -4 2>/dev/null' 2>/dev/null || true)
    case "$ip" in 100.64.*) break;; esac
    sleep 2
  done
  case "$ip" in 100.64.*) ;; *) return 1;; esac
  gwip=$(vm_ssh gw-a 'tailscale ip -4 2>/dev/null' 2>/dev/null | head -1)
  case "$gwip" in 100.64.*) ;; *) echo "H10: no gw-a IP ($gwip)" >&2; return 1;; esac
  "$BIN" status act-client -o json >/dev/null || return 1 # baseline
  for attempt in 1 2; do
    vm_ssh act-client "ping -c 20 -i 0.2 $gwip" >/dev/null 2>&1 || true
    sleep 6
    if "$BIN" status act-client -o json | python3 -c "
import json, sys
r = json.load(sys.stdin)
v = [x for x in r['vpn'] if x['kind'] == 'tailscale']
sys.exit(0 if v and v[0].get('activity') == 'active' else 1)"; then
      return 0
    fi
  done
  return 1
}

run_scenario H8 "ls GW column + health file" s_H8
run_scenario H9 "stale peers" s_H9
run_scenario H10 "rx/tx activity" s_H10

finish
