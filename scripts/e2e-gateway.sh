#!/usr/bin/env bash
# E2E for the gateway subnet router against a local ocserv AnyConnect
# server. All three VMs (ocserv server, gateway, tailscale client)
# run in microVMs; headscale runs on the host.
#
# Requires KVM + QEMU >= 7.2 and a working headscale (scripts/
# headscale-local.sh). Usage: scripts/e2e-gateway.sh [path-to-microvm-binary]
set -euo pipefail

BIN="${1:-$(pwd)/microvm}"
case "$BIN" in
  /*) ;;
  *) BIN="$(pwd)/$BIN" ;;
esac
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
WORK="$(mktemp -d /tmp/microvm-e2e-gateway.XXXXXX)"
KVER=$(tr -d '[:space:]' < "$SCRIPT_DIR/../kernel.version" 2>/dev/null || true)
HOST_IP="$(hostname -I | awk '{print $1}')"
HS_URL="http://$HOST_IP:8080"
# Broker tsnet nodes (egress via:) need the Headscale control URL;
# egress VMs have no vpn.tailscale, so it cannot come from config.
export TS_CONTROL_URL="$HS_URL"
HS_CFG="/tmp/opencode/headscale/config.yaml"
PASS="test-pw-123"
export MICROVM_CONFIG="$WORK/microvm.yaml"

cleanup() {
  "$BIN" stop ocserv-srv >/dev/null 2>&1 || true
  "$BIN" stop gw-osk >/dev/null 2>&1 || true
  "$BIN" stop gwtest >/dev/null 2>&1 || true
  "$BIN" stop gwvia >/dev/null 2>&1 || true
  "$BIN" rm ocserv-srv >/dev/null 2>&1 || true
  "$BIN" rm gw-osk >/dev/null 2>&1 || true
  "$BIN" rm gwtest >/dev/null 2>&1 || true
  "$BIN" rm gwvia >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

mkdir -p "$WORK/work"
ssh-keygen -t ed25519 -N '' -f "$WORK/testkey" -q

# slirpCIDR("gw-osk") in Go: 172.<16+fnv%16>.<fnv/16%256>.0/24
SLIRP_GW="$(python3 - <<'PY'
h = 2166136261
for b in b"gw-osk":
    h ^= b; h = (h * 16777619) & 0xffffffff
print(f"172.{16 + h % 16}.{(h // 16) % 256}.2")
PY
)"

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
  ocserv-srv:
    use: []
    vpn:
      ocserv: {}
    forwards:
      - "8443:443/tcp"
      - "8443:443/udp"
  gw-osk:
    use: []
    vpn:
      openconnect:
        protocol: anyconnect
        iface: osk0
        server: $SLIRP_GW:8443
        user: testuser
        auth: otp
        password_stdin: true
        reconnect_timeout: 300
        force_dpd: true
        routes:
          - 203.0.113.0/24
      tailscale:
        login_server: $HS_URL
        accept_routes: false
        advertise_routes:
          - 203.0.113.0/24
  gwtest:
    use: []
    vpn:
      tailscale:
        login_server: $HS_URL
        accept_routes: true
  # Egress-broker VM: no tailscaled in the guest. Traffic matching
  # the route goes broker -> tsnet -> gw-osk:1080 (SOCKS5); the
  # route alone permits the destination (no egress_allow needed).
  gwvia:
    use: []
    egress: deny
    via: headscale:gw-osk
EOF

STATE_DIR() { echo "$HOME/.local/state/microvm/$1"; }
wait_ready() {
  local s
  s=$(STATE_DIR "$1")
  for _ in $(seq 1 2000); do grep -q MICROVM_READY "$s/serial.log" 2>/dev/null && return 0; sleep 0.02; done
  echo "FAIL: $1 did not reach MICROVM_READY"; tail -30 "$s/serial.log"; exit 1
}
vm_port() { python3 -c "import json;print(json.load(open('$(STATE_DIR "$1")/state.json'))['ssh_port'])"; }
vm_ssh() { timeout 45 ssh -i "$WORK/testkey" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=10 -o LogLevel=ERROR -p "$(vm_port "$1")" "guest@127.0.0.1" "$2"; }

echo "== preflight: KVM + headscale"
[ -e /dev/kvm ] || { echo "FAIL: /dev/kvm missing"; exit 1; }
# Always test the current tree, never a stale ./microvm.
(cd "$SCRIPT_DIR/.." && go build -o ./microvm ./cmd/microvm && go build -o ./microvm-gateway-proxy ./cmd/microvm-gateway-proxy) || { echo "FAIL: go build"; exit 1; }
# Always (re)start: headscale-local.sh kills any existing instance, so
# config changes (e.g. magic_dns for broker tsnet dialing) take effect.
"$SCRIPT_DIR/headscale-local.sh" start >/dev/null
sleep 3
curl -fsS --max-time 5 "$HS_URL/health" >/dev/null || { echo "FAIL: headscale not reachable at $HS_URL"; exit 1; }

for vm in gw-osk gwtest gwvia; do
  KEY=$(headscale -c "$HS_CFG" preauthkeys create --user 1 --reusable --expiration 24h 2>/dev/null | tail -1)
  printf '%s' "$KEY" | "$BIN" secret set TS_AUTHKEY --vm "$vm" >/dev/null
done

cd "$WORK"
echo "== kernel + image (cache hit expected)"
"$SCRIPT_DIR/build-kernel.sh" >/dev/null
"$SCRIPT_DIR/build-image.sh" debian guest "$(id -u)" "$(id -g)" >/dev/null

echo "== ocserv-srv: boot"
"$BIN" run -d --name ocserv-srv . >/dev/null
wait_ready ocserv-srv

echo "== ocserv-srv: set up server"
vm_ssh ocserv-srv 'set -e
sudo mkdir -p /etc/ocserv /srv/test
echo "E2E-GATEWAY-MARKER" | sudo tee /srv/test/index.html >/dev/null
sudo certtool --generate-privkey --outfile /etc/ocserv/server-key.pem
printf "cn = vpn.test\nexpiration_days = 365\nsigning_key\nencryption_key\ntls_www_server\n" | sudo tee /etc/ocserv/server.tmpl >/dev/null
sudo certtool --generate-self-signed --load-privkey /etc/ocserv/server-key.pem --template /etc/ocserv/server.tmpl --outfile /etc/ocserv/server-cert.pem
printf "%s\n" "'"$PASS"'" | sudo ocpasswd -c /etc/ocserv/ocpasswd testuser
sudo tee /etc/ocserv/ocserv.conf >/dev/null <<CONF
auth = "plain[passwd=/etc/ocserv/ocpasswd]"
tcp-port = 443
udp-port = 443
server-cert = /etc/ocserv/server-cert.pem
server-key = /etc/ocserv/server-key.pem
ipv4-network = 10.99.0.0
ipv4-netmask = 255.255.255.0
dns = 1.1.1.1
route = 203.0.113.0/255.255.255.0
cisco-client-compat = true
max-clients = 4
device = tun0
socket-file = /run/ocserv.sock
pid-file = /run/ocserv.pid
CONF
sudo ip tuntap add mode tun dev tun0
T0=$(date +%s); sudo ocserv --config /etc/ocserv/ocserv.conf; echo "ocserv returned after $(($(date +%s)-T0))s"
for _ in $(seq 1 200); do sudo ss -ltn 2>/dev/null | grep -q ":443 " && break; sleep 0.2; done
sudo ss -ltn 2>/dev/null | grep -q ":443 " || { echo "FAIL: ocserv not listening on 443 after $(($(date +%s)-T0))s"; sudo ss -ltnp | head -5; ps aux | grep ocserv | grep -v grep; exit 1; }
echo "ocserv listening after $(($(date +%s)-T0))s"'

echo "== compute server pubkey pin (from served cert)"
PIN=$(timeout 15 openssl s_client -connect 127.0.0.1:8443 -servername vpn.test </dev/null 2>/dev/null \
  | sed -n '/BEGIN CERTIFICATE/,/END CERTIFICATE/p' \
  | openssl x509 -pubkey -noout 2>/dev/null \
  | openssl pkey -pubin -outform DER 2>/dev/null \
  | openssl dgst -sha256 -binary | base64 -w0)
[ -n "$PIN" ] || { echo "FAIL: could not compute server pin"; exit 1; }
python3 - "$PIN" <<'PY'
import sys
p = sys.argv[1]
path = "microvm.yaml"
s = open(path).read()
s = s.replace("        routes:\n", "        servercert_pins:\n          - %s\n        routes:\n" % p)
open(path, "w").write(s)
PY

echo "== gwtest: start (no route yet, curl must fail)"
"$BIN" run -d --name gwtest . >/dev/null
wait_ready gwtest
for _ in $(seq 1 50); do vm_ssh gwtest 'tailscale status --json 2>/dev/null | grep -q "\"BackendState\": \"Running\""' && break; sleep 1; done
vm_ssh gwtest 'curl -fsS --max-time 5 http://203.0.113.1/ >/dev/null 2>&1 && echo UNEXPECTED-OK || echo EXPECTED-FAIL' \
  | grep -q EXPECTED-FAIL || { echo "FAIL: curl reached target before tunnel/route"; exit 1; }
echo "OK: target unreachable before gateway connects"

echo "== gwvia: start (gateway down, curl must fail closed)"
"$BIN" run -d --name gwvia . >/dev/null
wait_ready gwvia
vm_ssh gwvia 'curl -fsS --max-time 10 http://203.0.113.1/ >/dev/null 2>&1 && echo UNEXPECTED-OK || echo EXPECTED-BLOCKED' \
  | grep -q EXPECTED-BLOCKED || { echo "FAIL: gwvia reached target without gateway (fallback leak?)"; exit 1; }
echo "OK: gwvia blocked while gateway is down"

echo "== gw-osk: gw login (non-interactive)"
# gw login may exit non-zero when DTLS falls back to CSTP (slirp UDP
# hostfwd does not deliver to ocserv's UDP socket), while the CSTP
# tunnel still comes up. Assert tunnel state, not the exit code.
timeout 90 bash -c "printf '%s\n' \"$PASS\" | \"$BIN\" gw login gw-osk" >"$WORK/login.log" 2>&1 || true
grep -q "CSTP connected" "$WORK/login.log" || { cat "$WORK/login.log"; echo "FAIL: no CSTP"; exit 1; }
grep -q "Configured as" "$WORK/login.log" || { echo "FAIL: no tunnel address"; exit 1; }
if grep -q "Established DTLS connection" "$WORK/login.log"; then
  echo "OK: DTLS + CSTP tunnel up"
else
  echo "WARN: DTLS handshake fell back to CSTP (known slirp/ocserv UDP issue)"
fi
vm_ssh gw-osk 'ip addr show osk0 | grep -q "inet " && ip route | grep -q "^203.0.113.0/24 dev osk0" && ip route | grep -q "^default via .* dev eth0" && echo ROUTES-OK' \
  | grep -q ROUTES-OK || { echo "FAIL: tunnel routes wrong"; vm_ssh gw-osk 'ip addr; ip route'; exit 1; }
echo "OK: split route via osk0, default stays on eth0"

echo "== ocserv-srv: address the client tun device + start target HTTP"
vm_ssh ocserv-srv 'set -e
for _ in $(seq 1 50); do DEV=$(ip -o link show | grep -oE "tun[0-9]+" | head -1); [ -n "$DEV" ] && break; sleep 0.2; done
[ -n "${DEV:-}" ] || { echo "FAIL: no tun device after client connect"; ip link; exit 1; }
sudo ip addr add 203.0.113.1/24 dev "$DEV"
sudo nohup python3 -m http.server 80 --bind 203.0.113.1 --directory /srv/test >/tmp/http.log 2>&1 &
sleep 1
curl -fsS http://203.0.113.1/ | grep -q E2E-GATEWAY-MARKER || { echo "FAIL: target HTTP server not ready"; exit 1; }'

echo "== approve subnet route on headscale"
for _ in $(seq 1 50); do
  NODE_ID=$(headscale -c "$HS_CFG" nodes list -o json 2>/dev/null | python3 -c "import json,sys; m=[n['id'] for n in json.load(sys.stdin) if n.get('name')=='microvm-gw-osk']; print(m[-1] if m else '')" 2>/dev/null || true)
  [ -n "$NODE_ID" ] && break
  sleep 1
done
[ -n "${NODE_ID:-}" ] || { echo "FAIL: gateway node not registered"; exit 1; }
headscale -c "$HS_CFG" nodes approve-routes -i "$NODE_ID" -r 203.0.113.0/24 >/dev/null
headscale -c "$HS_CFG" nodes list-routes 2>/dev/null | grep -q "203.0.113.0/24" || { echo "FAIL: route not approved"; exit 1; }
echo "OK: route approved for node $NODE_ID"

echo "== gwtest: forwarding through gateway"
for _ in $(seq 1 30); do
  vm_ssh gwtest 'curl -fsS --max-time 5 http://203.0.113.1/' 2>/dev/null | grep -q E2E-GATEWAY-MARKER && break
  sleep 1
done
vm_ssh gwtest 'curl -fsS --max-time 5 http://203.0.113.1/' | grep -q E2E-GATEWAY-MARKER \
  || { echo "FAIL: target not reachable via gateway"; vm_ssh gwtest 'ip route show table all | grep 203.0.113'; exit 1; }
echo "OK: gwtest reaches target via gw-osk subnet router"

echo "== gwvia: forwarding through gateway SOCKS5 (broker -> tsnet -> gw-osk:1080)"
for _ in $(seq 1 30); do
  vm_ssh gwvia 'curl -fsS --max-time 10 http://203.0.113.1/' 2>/dev/null | grep -q E2E-GATEWAY-MARKER && break
  sleep 1
done
vm_ssh gwvia 'curl -fsS --max-time 10 http://203.0.113.1/' | grep -q E2E-GATEWAY-MARKER \
  || { echo "FAIL: gwvia target not reachable via gateway SOCKS5"; "$BIN" egress log gwvia -n 20 || true; exit 1; }
echo "OK: gwvia reaches target via gw-osk SOCKS5"

echo "== gwvia: ls shows gateway health"
for _ in $(seq 1 15); do
  "$BIN" ls | grep "^gwvia" | grep -q "gw-osk:ok" && break
  sleep 1
done
"$BIN" ls | grep "^gwvia" | grep -q "gw-osk:ok" \
  || { echo "FAIL: ls does not show gw-osk:ok for gwvia"; "$BIN" ls; exit 1; }
echo "OK: ls shows gw-osk:ok"

echo "== usability: status / ls / wrong password / logout"
"$BIN" gw status gw-osk | grep -q "proto=anyconnect" || { echo "FAIL: gw status"; exit 1; }
"$BIN" ls | grep -q "gw-osk" && "$BIN" ls | grep -q "gwtest" && "$BIN" ls | grep -q "ocserv-srv" \
  || { echo "FAIL: ls missing a VM"; exit 1; }
timeout 60 bash -c "printf 'wrong-password\n' | \"$BIN\" gw login gw-osk" >"$WORK/login-bad.log" 2>&1 \
  && { echo "FAIL: wrong password accepted"; exit 1; } || true
"$BIN" gw logout gw-osk >/dev/null
"$BIN" ls | grep "gw-osk" | grep -q stopped || { echo "FAIL: gw logout did not stop"; exit 1; }
echo "OK: status, ls, wrong-password rejection, logout"

echo "== gwvia: fail-closed after gateway logout"
for _ in $(seq 1 15); do
  vm_ssh gwvia 'curl -fsS --max-time 10 http://203.0.113.1/ >/dev/null 2>&1 && echo UNEXPECTED-OK || echo BLOCKED' 2>/dev/null | grep -q BLOCKED && break
  sleep 1
done
vm_ssh gwvia 'curl -fsS --max-time 10 http://203.0.113.1/ >/dev/null 2>&1 && echo UNEXPECTED-OK || echo BLOCKED' \
  | grep -q BLOCKED || { echo "FAIL: gwvia reached target after gateway logout"; exit 1; }
for _ in $(seq 1 15); do
  "$BIN" ls | grep "^gwvia" | grep -q "gw-osk:down" && break
  sleep 1
done
"$BIN" ls | grep "^gwvia" | grep -q "gw-osk:down" \
  || { echo "FAIL: ls does not show gw-osk:down for gwvia"; "$BIN" ls; exit 1; }
echo "OK: gwvia fail-closed after logout, ls shows gw-osk:down"

echo "== E2E GATEWAY PASS"
