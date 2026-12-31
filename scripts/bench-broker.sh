#!/usr/bin/env bash
# Benchmark: egress broker overhead vs direct (slirp) baseline.
#
# Same host-side Python TCP target, same guest workload; the only
# variable is the path: `egress: open` (guest -> host LAN IP via
# slirp NAT) vs `egress: balanced` + host_services (guest ->
# 10.0.2.100, broker dials 127.0.0.1). The broker never dials
# private IPs directly (CheckIP), so host_services is the intended
# bridge; the guest-visible address differs by design.
#
# Usage: scripts/bench-broker.sh
#   BENCH_BYTES  payload size per transfer (default 33554432)
#   BENCH_REPS   repetitions per cell (default 3, median reported)
# Exits non-zero when a transfer is incomplete. Overhead is
# reported, not gated (the user accepted the measured ~270 MB/s
# broker download vs ~700 MB/s direct; the single-threaded
# frameLoop ceiling makes ≤30% a transport redesign, not tuning).
set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=scripts/real-common.sh
source "$SCRIPT_DIR/real-common.sh" "${1:-$(pwd)/microvm}"

BENCH_BYTES="${BENCH_BYTES:-33554432}"
BENCH_REPS="${BENCH_REPS:-3}"
HOST_IP="$(hostname -I | awk '{print $1}')"
PORT=18090
trap 'cleanup_vms; stop_target; rm -rf "$WORK"' EXIT

preflight_common debian

# --- host target server -----------------------------------------------------
cat > "$WORK/target.py" <<'PY'
import socket, sys, time
mode_port = int(sys.argv[1]) if len(sys.argv) > 1 else 18090
def blob(i):
    return bytes(((i * 31 + 7) % 256) for i in range(65536))
CHUNK = blob(0)
import threading
srv = socket.socket(); srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
# 0.0.0.0: direct mode reaches the host via its LAN IP (loopback
# only would refuse); broker mode dials 127.0.0.1 via host_services.
srv.bind(("0.0.0.0", mode_port)); srv.listen(64)
def handle(c):
    try:
        hdr = c.recv(1)
        if hdr == b"D":  # download: stream exactly N bytes (N follows, 8-byte BE)
            n = int.from_bytes(c.recv(8), "big")
            sent = 0
            while sent < n:
                part = CHUNK[:min(65536, n - sent)]
                c.sendall(part); sent += len(part)
        elif hdr == b"U":  # upload: read exactly N bytes, reply OK
            n = int.from_bytes(c.recv(8), "big")
            got = 0
            while got < n:
                d = c.recv(65536)
                if not d: break
                got += len(d)
            c.sendall(b"OK\n")
        elif hdr == b"T":  # TTFB: read HTTP request, delay 10ms, 1KiB body
            data = b""
            while b"\r\n\r\n" not in data:
                d = c.recv(4096)
                if not d: break
                data += d
            time.sleep(0.010)
            body = b"x" * 1024
            c.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n" % len(body) + body)
    except OSError:
        pass
    finally:
        c.close()
while True:
    c, _ = srv.accept()
    threading.Thread(target=handle, args=(c,), daemon=True).start()
PY

cat > "$WORK/client.py" <<'PY'
import socket, sys, time, hashlib
mode, addr, port, nbytes, streams = sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4]), int(sys.argv[5])
def one():
    if mode == "T":
        return ttfb()
    s = socket.create_connection((addr, port), timeout=120)
    if mode == "D":
        s.sendall(b"D" + nbytes.to_bytes(8, "big"))
        got, h = 0, hashlib.sha256()
        t0 = time.monotonic()
        while got < nbytes:
            d = s.recv(65536)
            if not d: break
            h.update(d); got += len(d)
        el = time.monotonic() - t0
        exp = hashlib.sha256(b"".join(bytes(((i * 31 + 7) % 256) for i in range(65536)) for _ in range((nbytes + 65535) // 65536))[:nbytes]).hexdigest()
        if got != nbytes or h.hexdigest() != exp:
            print(f"RESULT bad bytes={got} expect={nbytes}"); s.close(); sys.exit(1)
        s.close(); return el
    if mode == "U":
        s.sendall(b"U" + nbytes.to_bytes(8, "big"))
        t0 = time.monotonic()
        left = nbytes
        while left > 0:
            part = bytes(((i * 31 + 7) % 256) for i in range(min(65536, left)))
            s.sendall(part); left -= len(part)
        resp = b""
        while len(resp) < 3:
            d = s.recv(3 - len(resp))
            if not d: break
            resp += d
        el = time.monotonic() - t0
        s.close()
        return el if resp == b"OK\n" else None
    return None
def ttfb():
    # TTFB: 20 sequential requests (fresh connection each), median
    # first-byte latency.
    times = []
    for _ in range(20):
        s = socket.create_connection((addr, port), timeout=30)
        s.sendall(b"T" + b"GET / HTTP/1.1\r\nHost: bench\r\nConnection: close\r\n\r\n")
        t0 = time.monotonic()
        d = s.recv(1)
        if not d:
            s.close(); return None
        times.append(time.monotonic() - t0)
        while True:
            d = s.recv(4096)
            if not d: break
        s.close()
    times.sort()
    return times[len(times) // 2]
if mode == "T":
    el = one()
    if el is None:
        print("RESULT bad"); sys.exit(1)
    print(f"RESULT ttfb_ms={el * 1000:.1f}")
else:
    if streams == 1:
        el = one()
        if not el:
            print("RESULT bad"); sys.exit(1)
        print(f"RESULT bytes={nbytes} elapsed={el} mbs={nbytes / el / 1048576:.2f}")
    else:
        # Threads: socket I/O blocks, so this gives true parallelism
        # without multiprocessing (unavailable in the busybox guest).
        import threading
        res = [None] * streams
        def worker(i):
            res[i] = one()
        ths = [threading.Thread(target=worker, args=(i,)) for i in range(streams)]
        t0 = time.monotonic()
        for th in ths: th.start()
        for th in ths: th.join()
        total_el = time.monotonic() - t0
        if any(r is None for r in res):
            print("RESULT bad"); sys.exit(0)
        print(f"RESULT bytes={nbytes * streams} elapsed={total_el} mbs={nbytes * streams / total_el / 1048576:.2f}")
PY

start_target() {
  nohup python3 "$WORK/target.py" "$PORT" >"$WORK/target.log" 2>&1 &
  echo $! > "$WORK/target.pid"
  for _ in $(seq 1 30); do
    python3 -c "import socket; s=socket.create_connection(('127.0.0.1', $PORT), timeout=2); s.close()" 2>/dev/null && return 0
    sleep 0.2
  done
  echo "FAIL: target server not up"; return 1
}
stop_target() {
  [ -f "$WORK/target.pid" ] && kill "$(cat "$WORK/target.pid")" >/dev/null 2>&1 || true
  rm -f "$WORK/target.pid"
}
start_target || exit 1

# --- VMs --------------------------------------------------------------------
mkdir -p "$WORK/ws-direct" "$WORK/ws-broker"
cd "$WORK/ws-direct" || exit 1
register_vm bench-direct
"$BIN" run -d --name bench-direct --ssh-key "$WORK/testkey.pub" --egress open . >/dev/null 2>&1 || { echo "FAIL: direct VM start"; exit 1; }
wait_ready bench-direct || exit 1

mkdir -p "$WORK/broker-cfg"
cat > "$WORK/broker-cfg/microvm.yaml" <<EOF
version: 1
defaults:
  base: debian
vms:
  bench-broker:
    use: []
    egress: balanced
    host_services: [10.0.2.100:$PORT]
    shared: $WORK/broker-cfg
EOF
cd "$WORK/broker-cfg" || exit 1
register_vm bench-broker
"$BIN" run -d --name bench-broker . >/dev/null 2>&1 || { echo "FAIL: broker VM start"; exit 1; }
wait_ready bench-broker || exit 1

# measure <vm> <mode> <addr> <streams> -> prints mbs (or ttfb_ms)
measure() {
  local vm="$1" mode="$2" addr="$3" streams="$4"
  local out
  "$BIN" cp "$WORK/client.py" "$vm:/tmp/bench-client.py" >/dev/null 2>&1 || return 1
  if [ "$streams" -eq 1 ]; then
    out=$(vm_exec "$vm" -- python3 /tmp/bench-client.py "$mode" "$addr" "$PORT" "$BENCH_BYTES" 1 2>"$WORK/bench-single-$vm.err") || {
      echo "measure $vm $mode x1 failed; client output:" >&2
      cat "$WORK/bench-single-$vm.err" >&2
      return 1; }
    echo "$out" | sed -n 's/^RESULT //p'
    return 0
  fi
  # Parallel streams as separate guest processes (threads serialize
  # on the GIL in the guest Python client). Raw ssh via vm_ssh:
  # parallel `exec` calls fight over the shared ssh.ctl mux socket.
  local start end pids="" ok=1 i
  start=$(date +%s%N)
  for i in $(seq 1 "$streams"); do
    vm_ssh "$vm" "python3 /tmp/bench-client.py $mode $addr $PORT $BENCH_BYTES 1" \
      >"$WORK/bench-stream-$i.log" 2>&1 &
    pids="$pids $!"
    sleep 0.2 # stagger: simultaneous ssh connects fight the hostfwd accept queue
  done
  local p
  for p in $pids; do
    if ! wait "$p"; then
      # sshd MaxStartups may drop a concurrent connect; retry once.
      ok=0
      echo "stream job $p failed; retrying" >&2
    fi
  done
  if [ "$ok" -ne 1 ]; then
    # One retry pass over the streams whose log has no RESULT.
    for i in $(seq 1 "$streams"); do
      grep -q "^RESULT" "$WORK/bench-stream-$i.log" 2>/dev/null && continue
      vm_ssh "$vm" "python3 /tmp/bench-client.py $mode $addr $PORT $BENCH_BYTES 1" \
        >"$WORK/bench-stream-$i.log" 2>&1 || ok=0
      grep -q "^RESULT" "$WORK/bench-stream-$i.log" 2>/dev/null || ok=0
    done
  fi
  end=$(date +%s%N)
  if [ "$ok" -ne 1 ]; then
    for i in $(seq 1 "$streams"); do echo "--- stream $i ---" >&2; cat "$WORK/bench-stream-$i.log" >&2 2>/dev/null; done
    return 1
  fi
  python3 -c "
import sys
el = ($end - $start) / 1e9
print(f'bytes={$BENCH_BYTES * $streams} elapsed={el} mbs={$BENCH_BYTES * $streams / el / 1048576:.2f}')"
}

median() { python3 -c "
import sys
vals = sorted(float(x) for x in sys.argv[1:])
print(vals[len(vals)//2])" "$@"; }

FAIL=0
printf '%-8s %-9s %-7s %12s %12s %9s %12s %12s\n' "cell" "direction" "streams" "direct" "broker" "overhead" "ttfb-direct" "ttfb-broker"
for mode in D U; do
  for streams in 1 4; do
    dvals=(); bvals=(); cell_ok=1
    for _ in $(seq 1 "$BENCH_REPS"); do
      r=$(measure bench-direct "$mode" "$HOST_IP" "$streams") || { echo "FAIL: direct $mode x$streams"; FAIL=1; cell_ok=0; break; }
      dv=$(echo "$r" | sed -n 's/.*mbs=\([0-9.]*\).*/\1/p')
      [ -n "$dv" ] || { echo "FAIL: direct $mode x$streams (no RESULT)"; FAIL=1; cell_ok=0; break; }
      dvals+=("$dv")
      r=$(measure bench-broker "$mode" 10.0.2.100 "$streams") || { echo "FAIL: broker $mode x$streams"; FAIL=1; cell_ok=0; break; }
      bv=$(echo "$r" | sed -n 's/.*mbs=\([0-9.]*\).*/\1/p')
      [ -n "$bv" ] || { echo "FAIL: broker $mode x$streams (no RESULT)"; FAIL=1; cell_ok=0; break; }
      bvals+=("$bv")
    done
    [ "$cell_ok" -eq 1 ] && [ "${#dvals[@]}" -eq "$BENCH_REPS" ] && [ "${#bvals[@]}" -eq "$BENCH_REPS" ] || continue
    dm=$(median "${dvals[@]}"); bm=$(median "${bvals[@]}")
    ov=$(python3 -c "print(f'{100*(1 - $bm/$dm):.1f}')")
    dir=$([ "$mode" = D ] && echo download || echo upload)
    printf '%-8s %-9s %-7s %12s %12s %8s%% %12s %12s\n' "$dir" "$mode" "$streams" "$dm" "$bm" "$ov" "-" "-"
    python3 -c "import sys; sys.exit(0 if 100*(1 - $bm/$dm) <= 30 else 1)" \
      || echo "note: overhead $ov% > 30% ($dir x$streams) — reported, not gated (user accepted ~270 MB/s)"
  done
done
# TTFB (single stream)
dvals=(); bvals=()
ttfb_ok=1
for _ in $(seq 1 "$BENCH_REPS"); do
  r=$(measure bench-direct T "$HOST_IP" 1) || { echo "FAIL: direct TTFB"; FAIL=1; ttfb_ok=0; break; }
  dv=$(echo "$r" | sed -n 's/.*ttfb_ms=\([0-9.]*\).*/\1/p')
  [ -n "$dv" ] || { echo "FAIL: direct TTFB (no RESULT)"; FAIL=1; ttfb_ok=0; break; }
  dvals+=("$dv")
  r=$(measure bench-broker T 10.0.2.100 1) || { echo "FAIL: broker TTFB"; FAIL=1; ttfb_ok=0; break; }
  bv=$(echo "$r" | sed -n 's/.*ttfb_ms=\([0-9.]*\).*/\1/p')
  [ -n "$bv" ] || { echo "FAIL: broker TTFB (no RESULT)"; FAIL=1; ttfb_ok=0; break; }
  bvals+=("$bv")
done
if [ "$ttfb_ok" -eq 1 ] && [ "${#dvals[@]}" -eq "$BENCH_REPS" ] && [ "${#bvals[@]}" -eq "$BENCH_REPS" ]; then
  dm=$(median "${dvals[@]}"); bm=$(median "${bvals[@]}")
  ov=$(python3 -c "print(f'{100*(1 - $dm/$bm):.1f}')")
  printf '%-8s %-9s %-7s %12s %12s %8s%% %12s %12s\n' "ttfb" "T" "1" "-" "-" "$ov" "$dm" "$bm"
  python3 -c "import sys; sys.exit(0 if 100*(1 - $dm/$bm) <= 30 else 1)" \
    || echo "note: TTFB overhead $ov% > 30% — reported, not gated"
fi

echo
if [ "$FAIL" -ne 0 ]; then
  echo "== BENCH FAIL (incomplete transfer)"
  exit 1
fi
echo "== BENCH PASS (all transfers complete)"
