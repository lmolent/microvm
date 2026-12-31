# Egress broker: 100% functional, ≤30% overhead vs host

## Intent and why

The egress broker is the guest's only network path whenever
`egress: balanced|deny|learn` is set. Recent live debugging found
three correctness bugs in its hand-rolled TCP stack (window/MTU
handling, missing guest ACKs, ECH rejection) that made Bun fetch
fail and large transfers collapse to ~15 KB/s. Those are fixed, but
the broker has never been measured: it is a single-threaded
`frameLoop` with per-packet allocations and checksums, and
"functional" has only been proven by small requests. This work
makes the broker measurably correct and measurably fast.

## Goals

- **Performance criterion (user, 2026-12-31): overhead ≤ 30% vs
  host.** `overhead = (throughput_direct − throughput_broker) /
  throughput_direct ≤ 0.30`, measured with the same guest workload
  against the same host-side target, median of 3 runs. Applies to
  download and upload, single-stream and 4 parallel streams.
- **Latency:** small-request TTFB through the broker within 30% of
  the direct baseline (same measurement setup).
- **100% functional:** every broker path exercised live and in
  unit tests — egress modes `open`/`balanced`/`deny`/`learn`,
  UDP allow, DNS (Fake-IP, AAAA, deny), MITM secret substitution,
  `via`/`egress_routes`, ingress forwards, long-lived streaming
  connections, parallel connections, and clean teardown
  (FIN/RST, half-close). No stalls, no lost data, no duplicate
  upstream writes.
- Fixes are driven by measurement: benchmark first, fix the
  measured bottleneck, re-measure. No speculative rewrites.

## Non-goals / anti-goals

- No transport change (no vsock, no gVisor netstack) unless the
  measured bottleneck cannot be fixed inside the current design —
  that decision needs a fresh design, not a drive-by.
- No change to egress policy semantics (allow/deny/DNS rules,
  ECH handling, secret substitution rules) except where a bug is
  proven by a failing test.
- Anti-goal: "fast" by weakening flow control (ignoring the guest
  window, oversized segments, or skipping ACKs). Correctness
  first; throughput within the protocol's constraints.
- Anti-goal: benchmarks that only use curl to an external host
  (WAN variance swamps the 30% criterion). External downloads are
  a sanity check only.

## Constraints

- Baseline ("host"): same VM, same guest workload, `egress: open`
  (slirp NAT, no broker). Same host-side TCP target for both runs
  so the only variable is the broker path.
- Target server runs on the host (`python3` raw TCP server bound
  to `127.0.0.1:18090`: sends a fixed 32 MiB blob for download,
  reads 32 MiB for upload). Guest client is `python3` (stdlib) —
  no package installs in the guest.
- **Addressing (builder-check finding, verified in code):** the
  broker ignores `slirp_subnet` (stream netdev, hardcoded
  `10.0.2.x` DHCP) and `CheckIP` blocks every RFC1918/CGNAT range,
  so the broker can never dial a host-side private IP directly.
  The intended bridge is `host_services`: guest connects to
  `10.0.2.100:18090` and the broker dials `127.0.0.1:18090` with
  the IP check skipped. Slirp does **not** map `10.0.2.100` to
  the host (verified live: connection times out), so the direct
  baseline addresses the server by the host's LAN IP
  (`hostname -I`), which slirp NAT reaches. Same server, same
  bytes, same guest client — only the guest-visible address
  differs, because the broker's fail-closed IP table forbids
  private-IP dialing by design. The broker VM configures
  `host_services: [10.0.2.100:18090]`; `via` is not involved.
- **Window scaling is in scope (builder-check finding).** The
  broker ignores TCP options today and advertises a raw 64 KiB
  window, capping throughput at ~64 KiB/RTT (~3 MB/s at 20 ms
  WAN RTT) while the host kernel scales. The local benchmark
  (sub-ms RTT) would not catch this, so scaling gets unit tests
  plus a live negotiation check: broker must offer window
  scaling in its SYN-ACK when the guest offers it, and scale
  both directions thereafter.
- Sequential runs on a KVM host; median of 3 per measurement;
  results recorded in the benchmark script's output table.
- Previous work is on branch `real-scenarios` (PR #38). This work
  continues on the same branch.

## Approaches

- **1. Measure → fix → re-measure (picked).** Benchmark harness
  first, audit against measured hot spots, fix one bottleneck at
  a time with a regression test, re-run the benchmark. The 30%
  criterion is verifiable.
- **2. Correctness audit only.** No performance measurement; the
  30% criterion would be unprovable.
- **3. Change the transport (vsock / netstack).** Bigger redesign
  with wire-format and QEMU changes; only justified if approach 1
  plateaus above 30%.

## Design

### Benchmark harness (`scripts/bench-broker.sh`)

- Hermetic like the real suites: temp `HOME`/XDG, fresh SSH key,
  `make build` + `build-image.sh debian` preflight (reuse
  `scripts/real-common.sh` helpers where they fit; the bench
  script sources it).
- Host target: `python3` TCP server on `18090` serving a
  deterministic 32 MiB blob on download connections and counting
  bytes on upload connections; also a small-response mode for
  TTFB (10 ms delay, 1 KiB body).
- Guest client: `python3` script (download: read and checksum;
  upload: write 32 MiB; TTFB: 20 sequential small GETs).
- Runs: direct (`egress: open`, guest → host LAN IP) and broker
  (`egress: balanced` + `host_services`, guest → `10.0.2.100`),
  download/upload, 1 and 4 parallel streams, TTFB. Each cell:
  3 repetitions, median reported. Output table:
  `mode, direction, streams, median MB/s (direct), median MB/s
  (broker), overhead %, TTFB ms (direct/broker)`. Exit non-zero
  when any overhead cell exceeds 30% or any transfer is incomplete.

### Audit areas (measure first, fix what the data shows)

1. **frameLoop serialization** — one goroutine parses and
   dispatches every frame; `relayUpstream`/`queueOut` already run
   per-connection, but `handleTCP`/`handleFrame` and `sendIP`
   share `b.mu`/`writeMu`. Measure whether the frame loop
   saturates on large transfers.
2. **TCP window scaling** — `parseTCP`/`buildTCP` ignore options
   and the window is a raw `uint16` (64 KiB cap). Implement
   window-scale negotiation (SYN option parsing, per-connection
   shift, scaled `guestWin` and advertised window), unit-tested
   for both directions and the no-option fallback.
3. **Per-packet allocations** — `make([]byte, n)` per frame,
   `buildIPv4`/`buildTCP`/`buildUDP` rebuild headers, `checksum`
   allocates a pseudo-header per packet. Candidate: reuse
   buffers / stack-allocated headers. Only if profiling shows
   allocation/GC pressure.
4. **Send path** — `queueOut`/`flushOutLocked` now respect the
   guest window and 1460-byte cap; verify no head-of-line stall
   when the window is 0 (zero-window probe) and that FIN is sent
   only after the buffer drains.
5. **Guest→host path** — `onData` writes directly to the upstream
   socket (kernel flow control applies); verify no unbounded
   growth of `pending` before verification completes.
6. **MITM** — upstream dial per HTTP request; verify secret
   substitution, header handling, and that response streaming
   does not stall on large bodies. Keep-alive reuse is out of
   scope unless measured as a bottleneck.
7. **DNS** — `Answer` allocates a new `dns.Msg` per query; verify
   A/AAAA/deny behaviour and no upstream resolver contact.
8. **UDP** — `handleUDPEgress` flow, `udpSem` limits, DNS vs.
   allowed UDP (e.g. NTP) behaviour.
9. **Ingress** — `startIngress` relay now uses `queueOut`; verify
   forwards under load (L7 covers the small case).
10. **Connection lifecycle** — `tcpSem` (512) limits, idle
    connections, FIN/RST propagation both ways, `closeConn`
    idempotence under double-close.

### Live functional coverage (`scripts/real-egress.sh`)

New live scenarios for paths the existing suites do not cover
(existing 10/10 suites stay the gate for the rest):

- **MITM secret substitution:** guest POSTs to a secret-bound
  host with a placeholder; host-side capture proves the real
  secret arrived and the placeholder never left the guest.
- **UDP allow:** NTP-style UDP exchange to an allowed port
  succeeds; a disallowed UDP port is dropped.
- **`learn` mode:** guest DNS/TCP to an unlisted host gets a
  Fake-IP (learn) instead of a refusal.
- **Ingress under load:** forward a 10 MiB download from host to
  guest through a port forward and verify byte count.
- **Streaming / half-close:** guest sends a request, half-closes
  its write side, and still receives the full response.

### Fix strategy

- One bottleneck at a time: failing benchmark or unit test first,
  minimal fix, `go test -race ./internal/egress/`, then re-run
  `scripts/bench-broker.sh` for the affected cell.
- Keep the public broker interface (`RunBroker`, `Policy`,
  `Forward`, `BrokerOpts`) stable; internal refactors only.
- Any policy-semantics change requires its own failing test and
  a note in the final report.

## Left to the builder

- Exact benchmark parameters if the host shows noise (warm-up
  run, discard first repetition, fixed CPU pinning if available).
- Whether `queueOut` needs a larger read buffer than 64 KiB
  (measure first).
- Profiling tooling (`go test -bench` for `checksum`/`buildTCP`
  hot paths if allocation work is justified).

## Builder-check outcomes (2026-12-31)

All three questions answered from the codebase (no open
questions remain):

1. **Host target addressing** — verified: the broker ignores
   `slirp_subnet`, `CheckIP` blocks all RFC1918/CGNAT/loopback,
   and slirp does not map `10.0.2.100` to the host (tested live).
   The bench uses `host_services` (`10.0.2.100`) in broker mode
   and the host LAN IP in direct mode, with the same server and
   guest workload.
2. **Window scaling** — in scope: the 64 KiB cap makes WAN
   throughput ~64 KiB/RTT regardless of hot-path tuning, so
   negotiation is required for "100% functional".
3. **Functional gate** — new live coverage in
   `scripts/real-egress.sh` for MITM, UDP, `learn`, ingress
   under load, and streaming/half-close; the existing suites
   remain the gate for everything else.

## Verification

`go vet ./...`, `go test -count=1 ./...`,
`go test -race -count=1 ./internal/egress/`,
`bash scripts/real-local.sh`, `bash scripts/real-headscale.sh`
and `bash scripts/real-egress.sh` (all green), and
`bash scripts/bench-broker.sh` with all overhead cells ≤ 30%
and all transfers complete.
