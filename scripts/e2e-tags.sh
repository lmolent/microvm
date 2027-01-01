#!/usr/bin/env bash
# E2E for Headscale/Tailscale tags + grants `via` steering:
# two gateway VMs (gw-att, gw-osk) and two client VMs (client1, client2).
# Both gateways advertise BOTH subnets and serve both IPs, but Headscale
# grants steer client1 -> 203.0.113.0/24 only via tag:gw-att and
# client2 -> 198.51.100.0/24 only via tag:gw-osk. Negative checks prove
# the other direction is blocked.
#
# Tags come only from the tagged preauth keys (microvm config has no
# `tags:` field; --advertise-tags is rejected on auth-key registration).
#
# Uses an isolated Headscale instance on ports 18080/13478 so a live
# control server on 8080 is untouched.
# Usage: scripts/e2e-tags.sh [path-to-microvm-binary]
set -euo pipefail

BIN="${1:-$(pwd)/microvm}"
case "$BIN" in
  /*) ;;
  *) BIN="$(pwd)/$BIN" ;;
esac
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
WORK="$(mktemp -d /tmp/microvm-e2e-tags.XXXXXX)"
HS_DIR="$WORK/headscale"
HS_CFG="$HS_DIR/config.yaml"
HS_PORT=18080
DERP_PORT=13478
KVER=$(tr -d '[:nonprint]' < "$SCRIPT_DIR/../kernel.version" 2>/dev/null || true)
HOST_IP="$(hostname -I | awk '{print $1}')"
HS_URL="http://$HOST_IP:$HS_PORT"
export MICROVM_CONFIG="$WORK/microvm.yaml"

cleanup() {
  for vm in gw-att gw-osk client1 client2; do
    "$BIN" stop "$vm" >/dev/null 2>&1 || true
    "$BIN" rm "$vm" >/dev/null 2>&1 || true
  done
  if [ -f "$HS_DIR/pid" ]; then kill "$(cat "$HS_DIR/pid")" >/dev/null 2>&1 || true; fi
  rm -rf "$WORK"
}
trap cleanup EXIT

[ -e /dev/kvm ] || { echo "FAIL: /dev/kvm missing"; exit 1; }
command -v headscale >/dev/null || { echo "FAIL: headscale not on PATH"; exit 1; }

(cd "$SCRIPT_DIR/.." && go build -o ./microvm ./cmd/microvm && go build -o ./microvm-gateway-proxy ./cmd/microvm-gateway-proxy) || { echo "FAIL: go build"; exit 1; }

# --- isolated Headscale ------------------------------------------------------
mkdir -p "$HS_DIR" "$WORK/work"
ssh-keygen -t ed25519 -N '' -f "$WORK/testkey" -q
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
    region_name: tags-test
    listen_addr: 0.0.0.0:$DERP_PORT
    stun_listen_addr: 0.0.0.0:$DERP_PORT
    private_key_path: $HS_DIR/derp.key
dns:
  override_local_dns: false
  nameservers:
    global: []
  magic_dns: false
policy:
  mode: file
  path: $HS_DIR/policy.json
tls:
  letsencrypt:
    enabled: false
EOF
cat > "$HS_DIR/policy.json" <<'EOF'
{
  "tagOwners": {
    "tag:gw-att": ["lm@"],
    "tag:gw-osk": ["lm@"],
    "tag:client1": ["lm@"],
    "tag:client2": ["lm@"]
  },
  "autoApprovers": {
    "routes": {
      "203.0.113.0/24": ["tag:gw-att", "tag:gw-osk"],
      "198.51.100.0/24": ["tag:gw-att", "tag:gw-osk"]
    }
  },
  "grants": [
    {
      "src": ["tag:gw-att", "tag:gw-osk", "tag:client1", "tag:client2"],
      "dst": ["tag:gw-att", "tag:gw-osk", "tag:client1", "tag:client2"],
      "ip": ["*"]
    },
    {
      "src": ["tag:client1"],
      "dst": ["203.0.113.0/24"],
      "ip": ["*"],
      "via": ["tag:gw-att"]
    },
    {
      "src": ["tag:client2"],
      "dst": ["198.51.100.0/24"],
      "ip": ["*"],
      "via": ["tag:gw-osk"]
    }
  ]
}
EOF
headscale -c "$HS_CFG" generate private-key 2>/dev/null | grep '^privkey:' > "$HS_DIR/noise_private.key"
headscale -c "$HS_CFG" generate private-key 2>/dev/null | grep '^privkey:' > "$HS_DIR/derp.key"
chmod 600 "$HS_DIR/noise_private.key" "$HS_DIR/derp.key"
nohup headscale -c "$HS_CFG" serve > "$HS_DIR/server.log" 2>&1 &
echo $! > "$HS_DIR/pid"
for _ in $(seq 1 30); do curl -fsS --max-time 2 "$HS_URL/health" >/dev/null 2>&1 && break; sleep 1; done
curl -fsS --max-time 3 "$HS_URL/health" >/dev/null || { echo "FAIL: headscale not reachable"; tail -20 "$HS_DIR/server.log"; exit 1; }
headscale -c "$HS_CFG" users create 'lm@' >/dev/null 2>&1 || true
echo "== headscale up at $HS_URL"

# --- microvm config ----------------------------------------------------------
cat > "$WORK/microvm.yaml" <<EOF
version: 1
defaults:
  base: debian
  cpus: 2
  mem: 1G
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
  gw-att:
    use: []
    vpn:
      # routes: declaration only — validation requires advertise_routes
      # to be contained in openconnect.routes; no tunnel is connected
      # in this test (gw serves the IPs locally on eth0).
      openconnect:
        protocol: anyconnect
        iface: att0
        server: vpn.invalid
        user: testuser
        routes:
          - 203.0.113.0/24
          - 198.51.100.0/24
      tailscale:
        login_server: $HS_URL
        accept_routes: false
        advertise_routes:
          - 203.0.113.0/24
          - 198.51.100.0/24
  gw-osk:
    use: []
    vpn:
      openconnect:
        protocol: anyconnect
        iface: osk0
        server: vpn.invalid
        user: testuser
        routes:
          - 203.0.113.0/24
          - 198.51.100.0/24
      tailscale:
        login_server: $HS_URL
        accept_routes: false
        advertise_routes:
          - 203.0.113.0/24
          - 198.51.100.0/24
  client1:
    use: []
    vpn:
      tailscale:
        login_server: $HS_URL
        accept_routes: true
  client2:
    use: []
    vpn:
      tailscale:
        login_server: $HS_URL
        accept_routes: true
EOF

make_key() { # $1 = tag name (without tag: prefix)
  local key
  key=$(headscale -c "$HS_CFG" preauthkeys create --tags "tag:$1" --reusable -e 24h 2>/dev/null | tail -1)
  case "$key" in hskey-auth-*) printf '%s' "$key" ;; *) echo "FAIL: no tagged key for $1" >&2; exit 1 ;; esac
}
for spec in "gw-att:gw-att" "gw-osk:gw-osk" "client1:client1" "client2:client2"; do
  vm="${spec%%:*}"; tag="${spec##*:}"
  printf '%s' "$(make_key "$tag")" | "$BIN" secret set TS_AUTHKEY --vm "$vm" >/dev/null
done
echo "== tagged keys stored per VM"

# --- helpers -----------------------------------------------------------------
STATE_DIR() { echo "$HOME/.local/state/microvm/$1"; }
wait_ready() {
  local s; s="$(STATE_DIR "$1")"
  for _ in $(seq 1 3000); do grep -q MICROVM_READY "$s/serial.log" 2>/dev/null && return 0; sleep 0.02; done
  echo "FAIL: $1 did not reach MICROVM_READY"; tail -30 "$s/serial.log"; exit 1
}
vm_port() { python3 -c "import json;print(json.load(open('$(STATE_DIR "$1")/state.json'))['ssh_port'])"; }
vm_ssh() { timeout 45 ssh -i "$WORK/testkey" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=10 -o LogLevel=ERROR -p "$(vm_port "$1")" "guest@127.0.0.1" "$2"; }
wait_tailscale() {
  for _ in $(seq 1 30); do vm_ssh "$1" 'tailscale status --json 2>/dev/null | grep -q "\"BackendState\": \"Running\""' && return 0; sleep 2; done
  echo "FAIL: $1 tailscale backend not Running"
  echo "--- serial.log tail ---"; tail -40 "$(STATE_DIR "$1")/serial.log" || true
  echo "--- tailscale status ---"; vm_ssh "$1" 'tailscale status; tailscale debug prefs 2>/dev/null | head -20' || true
  echo "--- headscale nodes ---"; headscale -c "$HS_CFG" nodes list || true
  echo "--- headscale server.log (tags/errors) ---"; grep -i "tag\|error\|register" "$HS_DIR/server.log" | tail -20 || true
  exit 1
}
assert_tag() { # $1 = vm name, $2 = expected tag
  local line
  line=$(headscale -c "$HS_CFG" nodes list 2>/dev/null | grep -w "microvm-$1" || true)
  echo "  node $1: $line"
  case "$line" in
    *"tagged-devices"*"$2"*) ;;
    *) echo "FAIL: $1 missing tagged-devices/$2"; headscale -c "$HS_CFG" nodes list; exit 1 ;;
  esac
}

echo "== kernel + image (cache hit expected)"
"$SCRIPT_DIR/build-kernel.sh" >/dev/null
"$SCRIPT_DIR/build-image.sh" debian guest "$(id -u)" "$(id -g)" >/dev/null

cd "$WORK"
for vm in gw-att gw-osk client1 client2; do
  echo "== start $vm"
  "$BIN" run -d --name "$vm" . >/dev/null
  wait_ready "$vm"
  wait_tailscale "$vm"
done
echo "== all 4 VMs up, tailscale Running"

assert_tag gw-att tag:gw-att
assert_tag gw-osk tag:gw-osk
assert_tag client1 tag:client1
assert_tag client2 tag:client2
echo "OK: tags assigned from preauth keys"

serve_on_gw() { # $1 = vm, $2 = marker
  vm_ssh "$1" "sudo ip addr add 203.0.113.1/24 dev eth0 2>/dev/null || true
sudo ip addr add 198.51.100.1/24 dev eth0 2>/dev/null || true
sudo sysctl -w net.ipv4.ip_forward=1 >/dev/null
mkdir -p /tmp/gwroot && echo $2 > /tmp/gwroot/index.html
sudo nohup python3 -m http.server 80 --bind 0.0.0.0 --directory /tmp/gwroot >/tmp/http.log 2>&1 &
sleep 1
curl -fsS --max-time 5 http://127.0.0.1/ | grep -qx $2"
}
serve_on_gw gw-att GW-ATT
serve_on_gw gw-osk GW-OSK
echo "== gateways serve both advertised IPs"

expect_ok() { # $1 = client, $2 = url, $3 = marker
  local out i
  out=""
  # BackendState Running does not mean the subnet route is installed yet.
  for i in $(seq 1 15); do
    out=$(vm_ssh "$1" "curl -fsS --max-time 8 $2" 2>/dev/null || true)
    [ "$out" = "$3" ] && break
    sleep 2
  done
  if [ "$out" != "$3" ]; then
    echo "FAIL: $1 $2 -> '$out', want $3"
    echo "--- $1: ip route ---"; vm_ssh "$1" 'ip route show table all | grep -E "203.0.113|198.51.100|tailscale0" || true' || true
    echo "--- $1: tailscale status ---"; vm_ssh "$1" 'tailscale status' || true
    echo "--- $1: tailscale netcheck ---"; vm_ssh "$1" 'tailscale netcheck 2>&1 | head -20' || true
    echo "--- headscale nodes list-routes ---"; headscale -c "$HS_CFG" nodes list-routes || true
    echo "--- $1: curl -v ---"; vm_ssh "$1" "curl -v --max-time 8 $2" 2>&1 | head -20 || true
    for gw in gw-att gw-osk; do
      echo "--- $gw: ip addr / route get / ss ---"
      vm_ssh "$gw" 'ip addr show | grep -E "inet (203|198|100|172)"; ip route get 203.0.113.1; ip route get 198.51.100.1; ss -tlnp 2>/dev/null | grep ":80 " || true; curl -fsS --max-time 3 http://203.0.113.1/ || true; curl -fsS --max-time 3 http://198.51.100.1/ || true' || true
    done
    echo "--- headscale server.log (policy/route) ---"; grep -i "route\|policy\|grant" "$HS_DIR/server.log" | tail -20 || true
    exit 1
  fi
  echo "OK: $1 -> $2 = $3"
}
expect_fail() { # $1 = client, $2 = url
  if vm_ssh "$1" "curl -fsS --max-time 8 $2 >/dev/null 2>&1"; then
    echo "FAIL: $1 reached $2 (grant via should block it)"; exit 1
  fi
  echo "OK: $1 blocked from $2"
}
expect_ok client1 http://203.0.113.1/ GW-ATT
expect_ok client2 http://198.51.100.1/ GW-OSK
expect_fail client1 http://198.51.100.1/
expect_fail client2 http://203.0.113.1/
echo "== E2E TAGS PASS"
