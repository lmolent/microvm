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
# MITM is 443-only (validation and upstream dial both pin 443), and
# the host cannot bind 443 unprivileged, so the secret-bound host is
# httpbin.org (echoes request headers as JSON).
s_E1() {
  local d="$WORK/mitm"
  mkdir -p "$d"; cd "$d" || return 1
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
vms:
  mitm-vm:
    use: []
    egress: balanced
    egress_allow: [httpbin.org]
    egress_secrets:
      TEST_TOKEN: [httpbin.org]
    shared: $d
EOF
  register_vm mitm-vm
  printf '%s' 'real-secret-value-123' | "$BIN" secret set TEST_TOKEN --vm mitm-vm >/dev/null || return 1
  "$BIN" run -d --name mitm-vm . >/dev/null 2>&1 || return 1
  wait_ready mitm-vm || return 1
  # exec injects the placeholder as $TEST_TOKEN; the broker must
  # substitute the real secret before the request leaves the host.
  local out
  out=$(vm_exec mitm-vm -- sh -c 'curl -sk --max-time 20 -H "Authorization: $TEST_TOKEN" https://httpbin.org/headers' 2>/dev/null) || {
    echo "E1: curl to httpbin failed" >&2; return 1; }
  echo "$out" | grep -q "real-secret-value-123" || {
    echo "E1: httpbin did not echo the real secret" >&2
    echo "$out" >&2 | head -12
    return 1; }
  if echo "$out" | grep -q "microvm_ph_"; then
    echo "E1: placeholder leaked to httpbin" >&2; return 1
  fi
  return 0
}

# --- E2: UDP allow (NTP) and drop ----------------------------------------------
s_E2() {
  local d="$WORK/udp"
  mkdir -p "$d"; cd "$d" || return 1
  cat > microvm.yaml <<EOF
version: 1
defaults:
  base: debian
vms:
  udp-vm:
    use: []
    egress: balanced
    # DNSAllowed consults egress_allow, so the name must be listed
    # there for the guest to resolve it at all.
    egress_allow: [pool.ntp.org]
    egress_udp: true
    egress_udp_allow: [pool.ntp.org:123]
    shared: $d
EOF
  register_vm udp-vm
  "$BIN" run -d --name udp-vm . >/dev/null 2>&1 || return 1
  wait_ready udp-vm || return 1
  # Allowed: NTP request to pool.ntp.org:123 must get a 48-byte reply.
  vm_exec udp-vm -- python3 -c "
import socket, time
pkt = bytes([0x23]) + bytes(47)
for _ in range(3):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); s.settimeout(5)
    s.sendto(pkt, ('pool.ntp.org', 123))
    try:
        d, _ = s.recvfrom(64)
        assert len(d) == 48, len(d)
        s.close(); break
    except Exception:
        s.close(); time.sleep(1)
else:
    raise SystemExit('no NTP reply')
" || { echo "E2: allowed UDP (NTP) got no reply" >&2; return 1; }
  # Disallowed: UDP to a non-allowed port must get no reply.
  if vm_exec udp-vm -- timeout 4 python3 -c "
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); s.settimeout(3)
s.sendto(bytes(48), ('pool.ntp.org', 9999))
s.recvfrom(64)
" 2>/dev/null; then
    echo "E2: disallowed UDP port got a reply" >&2; return 1
  fi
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
  register_vm "$vm"
  "$BIN" run -d --name "$vm" --ssh-key "$WORK/testkey.pub" -p 18099:18080 . >/dev/null 2>&1 || return 1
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
  register_vm "$vm"
  # Direct (slirp) mode: the stream server is on the host LAN IP,
  # which the broker's fail-closed IP table would block.
  "$BIN" run -d --name "$vm" --ssh-key "$WORK/testkey.pub" --egress open . >/dev/null 2>&1 || return 1
  wait_ready "$vm" || return 1
  # Guest sends the request, half-closes its write side, and must
  # still receive all 10 chunks in order.
  vm_exec "$vm" -- python3 -c "
import socket
s = socket.create_connection(('$HOST_IP', 18095), timeout=20)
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
