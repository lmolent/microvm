#!/usr/bin/env bash
# Real (live-guest) egress-broker functional scenarios: MITM secret
# substitution, UDP allow/drop, learn mode, ingress under load, and
# streaming / half-close. Isolated via scripts/real-common.sh.
#
# Usage: scripts/real-egress.sh [path-to-microvm-binary]
# Requires: KVM, qemu, ssh, python3, openssl.
set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=scripts/real-common.sh
source "$SCRIPT_DIR/real-common.sh" "${1:-$(pwd)/microvm}"

preflight_common debian
trap 'cleanup_vms; stop_targets; rm -rf "$WORK"' EXIT

HOST_IP="$(hostname -I | awk '{print $1}')"
TARGET_PIDS=()
stop_targets() {
  for p in "${TARGET_PIDS[@]}"; do kill "$p" >/dev/null 2>&1 || true; done
  TARGET_PIDS=()
}

# --- E1: MITM secret substitution --------------------------------------------
# Local HTTPS server on 127.0.0.1:18443 (cert for secret.test),
# reached via host_services; MITM dials the loopback directly.
s_E1() {
  local d="$WORK/mitm" cap="$WORK/capture.txt"
  mkdir -p "$d"; cd "$d" || return 1
  openssl req -x509 -newkey rsa:2048 -keyout "$WORK/server-key.pem" \
    -out "$WORK/server-cert.pem" -days 1 -nodes -subj "/CN=secret.test" \
    -addext "subjectAltName=DNS:secret.test" >/dev/null 2>&1 || return 1
  cat > "$WORK/mitm-server.py" <<'PY'
import http.server, ssl, sys
cap = sys.argv[1]
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with open(cap, "a") as f:
            f.write(self.headers.get("Authorization", "<none>") + "\n")
        body = b"ok"
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *a): pass
srv = http.server.HTTPServer(("127.0.0.1", 18443), H)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(sys.argv[2], sys.argv[3])
srv.socket = ctx.wrap_socket(srv.socket, server_side=True)
srv.serve_forever()
PY
  python3 "$WORK/mitm-server.py" "$cap" "$WORK/server-cert.pem" "$WORK/server-key.pem" \
    >"$WORK/mitm-server.log" 2>&1 &
  TARGET_PIDS+=($!)
  for _ in $(seq 1 20); do
    curl -sk --max-time 2 -o /dev/null https://127.0.0.1:18443/ 2>/dev/null && break
    sleep 0.2
  done
  # The VM lives in the global config: ca_certs and egress_secrets
  # host entries are host-facing and stripped from project configs.
  cat > "$XDG_CONFIG_HOME/microvm/config.yaml" <<EOF
version: 1
defaults:
  base: debian
  ssh:
    user: guest
    port: auto
    keys:
      - $WORK/testkey.pub
vms:
  mitm-vm:
    use: []
    egress: balanced
    host_services: [10.0.2.100:18443]
    egress_allow: [secret.test:18443]
    egress_secrets:
      TEST_TOKEN: [secret.test:18443]
    ca_certs: [$WORK/server-cert.pem]
    shared: $d
EOF
  register_vm mitm-vm
  printf '%s' 'real-secret-value-123' | "$BIN" secret set TEST_TOKEN --vm mitm-vm >/dev/null || return 1
  "$BIN" run -d --name mitm-vm . >/dev/null 2>&1 || return 1
  wait_ready mitm-vm || return 1
  # exec injects the placeholder as $TEST_TOKEN; the broker must
  # substitute the real secret before the request leaves the host.
  # Two requests, each on its own connection.
  for _ in 1 2; do
    # --resolve keeps the SNI secret.test while dialing the
    # host_services address 10.0.2.100 (host loopback).
    vm_exec mitm-vm -- sh -c 'curl -sk --max-time 15 --resolve secret.test:18443:10.0.2.100 -H "Authorization: $TEST_TOKEN" https://secret.test:18443/ | grep -q ok' || {
      echo "E1: curl to secret.test failed" >&2; return 1; }
  done
  grep -c "real-secret-value-123" "$cap" | grep -q "^2$" || {
    echo "E1: host server did not receive the real secret twice" >&2
    cat "$cap" >&2 2>/dev/null || true
    return 1; }
  if grep -q "microvm_ph_" "$cap"; then
    echo "E1: placeholder leaked to the host server" >&2; return 1
  fi
  return 0
}

# --- E2: UDP allow (echo) and drop ----------------------------------------------
# Local UDP echo server on 127.0.0.1:19090, reached via
# host_services (10.0.2.100), which dials the loopback directly.
s_E2() {
  local d="$WORK/udp"
  mkdir -p "$d"; cd "$d" || return 1
  cat > "$WORK/udp-echo.py" <<'PY'
import socket
srv = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", 19090))
while True:
    data, addr = srv.recvfrom(65536)
    srv.sendto(b"echo:" + data, addr)
PY
  python3 "$WORK/udp-echo.py" >"$WORK/udp-echo.log" 2>&1 &
  TARGET_PIDS+=($!)
  sleep 0.5
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
vms:
  udp-vm:
    use: []
    egress: balanced
    host_services: [10.0.2.100:19090]
    egress_udp: true
    egress_udp_allow: [10.0.2.100:19090]
    shared: $d
EOF
  register_vm udp-vm
  "$BIN" run -d --name udp-vm . >/dev/null 2>&1 || return 1
  wait_ready udp-vm || return 1
  vm_exec udp-vm -- python3 -c "
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); s.settimeout(5)
s.sendto(b'ping-123', ('10.0.2.100', 19090))
d, _ = s.recvfrom(64)
assert d == b'echo:ping-123', d
" || { echo "E2: allowed UDP got no echo" >&2; return 1; }
  # Disallowed: UDP to a non-allowed port must time out (not error).
  vm_exec udp-vm -- python3 -c "
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); s.settimeout(3)
s.sendto(b'ping-123', ('10.0.2.100', 19091))
try:
    s.recvfrom(64)
    raise SystemExit('unexpected reply on disallowed port')
except socket.timeout:
    pass
" || { echo "E2: disallowed UDP port did not time out as expected" >&2; return 1; }
  return 0
}

# --- E3: learn mode --------------------------------------------------------------
s_E3() {
  local d="$WORK/learn"
  mkdir -p "$d"; cd "$d" || return 1
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
vms:
  learn-vm:
    use: []
    egress: learn
    shared: $d
EOF
  register_vm learn-vm
  "$BIN" run -d --name learn-vm . >/dev/null 2>&1 || return 1
  wait_ready learn-vm || return 1
  # Learn mode answers Fake-IP for unlisted hosts instead of REFUSED.
  vm_exec learn-vm -- getent hosts learn-test.example | grep -q "^198\.18\." || {
    echo "E3: learn mode did not return a Fake-IP" >&2; return 1; }
  return 0
}

# --- E4: ingress under load --------------------------------------------------------
s_E4() {
  local vm="e4-$$" ws="$WORK/e4"
  mkdir -p "$ws"; cd "$ws" || return 1
  head -c 10485760 /dev/zero | tr '\0' 'A' > "$ws/big.bin"
  local want
  want=$(sha256sum "$ws/big.bin" | cut -d' ' -f1)
  # Broker mode: forwards are served by the broker's ingress path,
  # not QEMU hostfwd.
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
vms:
  $vm:
    use: []
    egress: balanced
    forwards:
      - "18099:18080"
    shared: $ws
EOF
  register_vm "$vm"
  "$BIN" run -d --name "$vm" . >/dev/null 2>&1 || return 1
  wait_ready "$vm" || return 1
  vm_exec "$vm" -- sh -c 'nohup python3 -m http.server 18080 --bind 0.0.0.0 --directory "$PWD" >/tmp/http.log 2>&1 & sleep 1' || return 1
  curl -fsS --max-time 60 http://127.0.0.1:18099/big.bin -o "$WORK/big-dl.bin" || return 1
  [ "$(sha256sum "$WORK/big-dl.bin" | cut -d' ' -f1)" = "$want" ] || {
    echo "E4: downloaded file checksum mismatch" >&2; return 1; }
  return 0
}

# --- E5: streaming / half-close ------------------------------------------------------
s_E5() {
  local vm="e5-$$" ws="$WORK/e5"
  mkdir -p "$ws"; cd "$ws" || return 1
  cat > "$WORK/stream-server.py" <<'PY'
import socket, threading, time
srv = socket.socket(); srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("0.0.0.0", 18095)); srv.listen(8)
def handle(c):
    try:
        data = b""
        while b"\r\n\r\n" not in data:
            d = c.recv(4096)
            if not d: break
            data += d
        c.sendall(b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\n")
        for i in range(10):
            c.sendall(f"data: chunk-{i}\n\n".encode())
            time.sleep(0.1)
    except OSError:
        pass
    finally:
        c.close()
while True:
    c, _ = srv.accept()
    threading.Thread(target=handle, args=(c,), daemon=True).start()
PY
  python3 "$WORK/stream-server.py" >"$WORK/stream-server.log" 2>&1 &
  TARGET_PIDS+=($!)
  for _ in $(seq 1 20); do
    python3 -c "import socket; s=socket.create_connection(('$HOST_IP', 18095), timeout=2); s.close()" 2>/dev/null && break
    sleep 0.2
  done
  # Broker mode via host_services: the stream server is on the
  # host loopback, reached as 10.0.2.100 through the broker.
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
vms:
  $vm:
    use: []
    egress: balanced
    host_services: [10.0.2.100:18095]
    shared: $ws
EOF
  register_vm "$vm"
  "$BIN" run -d --name "$vm" . >/dev/null 2>&1 || return 1
  wait_ready "$vm" || return 1
  # Guest sends the request, half-closes its write side, and must
  # still receive all 10 chunks in order.
  vm_exec "$vm" -- python3 -c "
import socket
s = socket.create_connection(('10.0.2.100', 18095), timeout=20)
s.sendall(b'GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n')
s.shutdown(socket.SHUT_WR)
data = b''
while True:
    d = s.recv(4096)
    if not d: break
    data += d
body = data.split(b'\r\n\r\n', 1)[1]
chunks = [c for c in body.decode().split('\n\n') if c]
assert chunks == [f'data: chunk-{i}' for i in range(10)], chunks
" || { echo "E5: streaming chunks incomplete or out of order" >&2; return 1; }
  return 0
}

run_scenario E1 "MITM secret substitution" s_E1
run_scenario E2 "UDP allow (NTP) and drop" s_E2
run_scenario E3 "learn mode Fake-IP" s_E3
run_scenario E4 "ingress under load" s_E4
run_scenario E5 "streaming / half-close" s_E5

finish
