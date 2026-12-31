# Egress Broker Performance Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make the egress broker measurably correct and fast: overhead ≤ 30% vs the direct (slirp) baseline on download, upload, parallel streams, and TTFB, with all broker paths covered by live tests.

**Architecture:** Benchmark harness first (`scripts/bench-broker.sh` with a host-side Python TCP target and guest Python clients, direct vs `host_services` broker mode), then fixes driven by measurement — TCP window scaling in the frame-level stack, hot-path work only where profiling shows cost — plus a new live functional suite (`scripts/real-egress.sh`) for MITM, UDP, `learn`, ingress under load, and streaming/half-close.

**Tech Stack:** Bash, Go (`internal/egress`), Python 3 (stdlib, host target + guest clients), QEMU/KVM.

**Spec:** `docs/superpowers/specs/2026-12-31-egress-broker-performance-design.md`

## Global Constraints

- Overhead criterion: `overhead = (throughput_direct − throughput_broker) / throughput_direct ≤ 0.30`, median of 3 runs, for download and upload at 1 and 4 parallel streams; TTFB within 30% of direct. Any overhead cell above 30% or incomplete transfer fails `scripts/bench-broker.sh`.
- Baseline is the same guest workload against the same host-side target, `egress: open` (slirp) vs `egress: balanced` + `host_services` (`10.0.2.100:18090` → host `127.0.0.1:18090`). The broker never dials RFC1918 IPs directly (`CheckIP`); do not exempt private ranges from `CheckIP`.
- No policy-semantics changes (allow/deny/DNS/ECH/secret rules) except where a failing test proves a bug.
- No transport change (no vsock/netstack) unless Task 3 plateaus above 30% — that needs a fresh design.
- Work continues on branch `real-scenarios` (PR #38). Do not commit the plan workspace (`.superpowers/`) or the built binaries.

## Review Focus

- **Window scaling correctness** — a wrong shift applied in one direction only silently caps or over-advertises the window. Pinned by Task 2 unit tests (both directions, no-option fallback, shift clamp to 7).
- **Benchmark validity** — if the broker target is reached through a different path than the direct one (e.g. `host_services` vs LAN IP), the 30% number measures plumbing, not the broker. Pinned by Task 1's identical server/workload and the explicit address-difference note in the script.
- **Hot-path regression** — allocation/buffer work must not break the window/ACK invariants fixed earlier (retransmit, FIN draining). Pinned by re-running `TestBrokerTCPRespectsGuestWindow`, `TestBrokerIngressHostDataBeforeSynAck`, and the full egress suite with `-race` in every fix task.
- **MITM keep-alive** — per-request upstream dials are acceptable only if measured; a naive connection-reuse change can leak secret substitution between requests. Pinned by Task 4's MITM scenario asserting the substituted value per request.
- **UDP `udpSem` backpressure** — a flooded UDP path must drop, not block `frameLoop` for TCP. Pinned by Task 4's UDP scenario and the existing `handleUDPEgress` unit tests.

---

## File Structure

### Task 0: Commit the spec and this plan

**Files:**
- Commit: `docs/superpowers/specs/2026-12-31-egress-broker-performance-design.md`, `docs/superpowers/plans/2026-12-31-egress-broker-performance.md`

**Interfaces:**
- Consumes: nothing.
- Produces: clean tree on `real-scenarios` with spec and plan committed.

- [ ] **Step 1: Commit spec and plan by path**

Run: `git add -- docs/superpowers/specs/2026-12-31-egress-broker-performance-design.md docs/superpowers/plans/2026-12-31-egress-broker-performance.md && git commit -m "docs: design + plan for egress broker performance" -- docs/superpowers/specs/2026-12-31-egress-broker-performance-design.md docs/superpowers/plans/2026-12-31-egress-broker-performance.md`
Expected: one commit containing only the two doc files; `git status --short` empty.

## File Structure

- Create: `scripts/bench-broker.sh` — benchmark harness (host target, guest clients, direct vs broker, median table, 30% gate).
- Create: `scripts/real-egress.sh` — live functional suite (MITM, UDP, `learn`, ingress load, streaming/half-close), sourcing `scripts/real-common.sh`.
- Modify: `internal/egress/frames.go` — TCP option parsing (window scale, MSS) and option-emitting builder.
- Modify: `internal/egress/broker.go` — window-scale negotiation in `onSYN`, scaled `guestWin` in `onGuestAck`, hot-path fixes from Task 3 profiling.
- Modify: `internal/egress/broker_test.go`, `internal/egress/frames_test.go` (create if absent) — window-scale and hot-path regression tests.

### Task 0: Commit the design doc

**Files:**
- Commit: `docs/superpowers/specs/2026-12-31-egress-broker-performance-design.md`

**Interfaces:**
- Consumes: nothing.
- Produces: spec committed on `real-scenarios`.

- [ ] **Step 1: Commit the spec by path**

Run: `git add -- docs/superpowers/specs/2026-12-31-egress-broker-performance-design.md && git commit -m "docs: design for egress broker performance (≤30% overhead)" -- docs/superpowers/specs/2026-12-31-egress-broker-performance-design.md`
Expected: commit contains only the spec file; `git status --short` shows only this plan file untracked.

### Task 1: Benchmark harness

**Files:**
- Create: `scripts/bench-broker.sh`

**Interfaces:**
- Consumes: `scripts/real-common.sh` helpers (`preflight_common`, `register_vm`, `vm_exec`, `vm_ssh`, `wait_ready`, `cleanup_vms`, `finish`).
- Produces: `bash scripts/bench-broker.sh` — boots one direct VM and one broker VM, runs download/upload (1 and 4 streams) and TTFB against a host `python3` TCP target on `127.0.0.1:18090`, prints a median table, exits non-zero when any overhead cell exceeds 30% or a transfer is incomplete. `BENCH_BYTES` (default `33554432`) and `BENCH_REPS` (default `3`) env overrides for smoke runs.

- [ ] **Step 1: Write `scripts/bench-broker.sh`**

Structure: `set -uo pipefail`; source `real-common.sh`; `preflight_common debian`; trap `cleanup_vms; rm -rf "$WORK"`. Host target: heredoc `python3` server script written to `$WORK/target.py` and started with `nohup`, pid file, readiness check (`curl` from host). Guest client: heredoc `python3` script (`download`/`upload`/`ttfb` modes, `--addr`, `--bytes`, `--streams`, `--reps`) run via `vm_exec`. Direct VM: `run -d --name bench-direct --egress open` in a temp workspace, client address = `$(hostname -I | awk '{print $1}')`. Broker VM: config-file VM in `$WORK/bench-broker/` with `egress: balanced` and `host_services: [10.0.2.100:18090]` (verify the exact `host_services` config field name with `grep -n HostServices internal/config/types.go` before writing), client address `10.0.2.100`. Compute medians with `python3` (sorted middle value), overhead `=(direct-broker)/direct`, TTFB ratio. The script must not `set -e` across measurement cells; a failed cell is reported and the suite continues, then exits non-zero.

- [ ] **Step 2: Smoke the harness with small payloads**

Run: `BENCH_BYTES=1048576 BENCH_REPS=1 bash scripts/bench-broker.sh`
Expected: table printed for all 6 cells (down/up × 1/4 streams + TTFB) with both modes booting and transfers completing (overhead may exceed 30% at this stage — that is the baseline to fix, not a harness failure; the script may exit non-zero on overhead, which is acceptable for this step).

- [ ] **Step 3: Record the baseline**

Run: `bash scripts/bench-broker.sh` (full 32 MiB, 3 reps) and save the table output to the task log.
Expected: a complete table; note the worst overhead cell for Task 3.

- [ ] **Step 4: Commit**

```bash
git add scripts/bench-broker.sh
git commit -m "test: bench-broker harness (direct vs broker overhead gate)"
```

### Task 2: TCP window scaling

**Files:**
- Modify: `internal/egress/frames.go` (`parseTCP`, `buildTCP`)
- Modify: `internal/egress/broker.go` (`guestConn`, `onSYN`, `onGuestAck`, `sendTCP` callers)
- Test: `internal/egress/frames_test.go` (create), `internal/egress/broker_test.go`

**Interfaces:**
- Consumes: `tcpSegment` (add `WinShift uint8`, `HasWinShift bool`, `MSS int`), `guestConn.guestWin` (now the *scaled* window).
- Produces: `parseTCP` extracts window-scale and MSS options; `buildTCP` gains a sibling `buildTCPWithOpts(..., winShift uint8, hasWinShift bool)` that appends a window-scale option when `hasWinShift`; `onSYN` negotiates `shift = min(guest offer, 7)` stored as `guestConn.winShift`; SYN-ACK advertises the shift; `onGuestAck` computes `guestWin = uint32(seg.Window) << winShift`.

- [ ] **Step 1: Write failing tests**

In `frames_test.go`: `TestParseTCPWindowScaleOption` — a SYN with a window-scale option (shift 7) and MSS option parses to `HasWinShift=true, WinShift=7, MSS=1460`; a SYN without options parses to `HasWinShift=false`. In `broker_test.go`: `TestBrokerWindowScalingNegotiated` — guest SYN offers shift 7; the broker SYN-ACK must carry a window-scale option with shift 7 (and clamp an offer of 14 to 7); subsequent guest ACKs with raw window 1024 must be treated as 1024<<7 by `flushOutLocked` (a 2000-byte upstream burst must arrive in segments ≤ 1460 but without stalling at 64 KiB total). Also `TestBrokerNoWindowScalingFallback` — guest SYN without options → no option in SYN-ACK, raw window behaviour unchanged.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -count=1 -run 'WindowScale|WindowScaling' ./internal/egress/`
Expected: FAIL (fields/option absent).

- [ ] **Step 3: Implement option parsing and negotiation**

Parse options in `parseTCP` after the header fields (walk `hlen-20` bytes, kinds 8 and 2). Add `buildTCPWithOpts` used by `onSYN` for SYN-ACK (and retransmitted SYN); keep `buildTCP`/`sendTCP` for non-SYN segments (advertised window stays the raw 65535 field, which the peer scales by the negotiated shift). Store `winShift` on `guestConn`; scale in `onGuestAck`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race -count=1 ./internal/egress/`
Expected: all pass, including the new scaling tests and the pre-existing window/ingress tests.

- [ ] **Step 5: Commit**

```bash
git add internal/egress/frames.go internal/egress/broker.go internal/egress/frames_test.go internal/egress/broker_test.go
git commit -m "fix(egress): negotiate TCP window scaling"
```

### Task 3: Hot-path fixes from the baseline

**Files:**
- Modify: `internal/egress/broker.go`, `internal/egress/frames.go` (as profiling dictates)
- Test: `internal/egress/broker_test.go` / `internal/egress/frames_test.go` (regression tests for whatever is changed)

**Interfaces:**
- Consumes: Task 1 benchmark table and `go test -bench` hot-path measurements.
- Produces: benchmark overhead ≤ 30% in all cells, with a regression test per changed invariant.

- [ ] **Step 1: Profile the baseline**

Run: `go test -bench . -run '^$' -benchtime 200ms ./internal/egress/` (add `BenchmarkChecksum` and `BenchmarkBuildTCP` first if absent, covering a 1460-byte payload) and re-run `bash scripts/bench-broker.sh`. Record the worst cell and whether the frame loop or allocations dominate (allocs/op from the benchmark output).

- [ ] **Step 2: Fix the dominant cost, one change at a time**

Candidates, in order of expected value: (a) avoid per-frame `make([]byte, n)` and header rebuilds where a reusable buffer is safe (frame loop, `buildIPv4`/`buildTCP`); (b) stack-allocate the checksum pseudo-header instead of `make([]byte, 12)` per packet; (c) only if the frame loop saturates, split `handleTCP` dispatch or `writeMu` contention. Each change gets a unit/benchmark test first (RED→GREEN) and must keep `TestBrokerTCPRespectsGuestWindow`, `TestBrokerIngressHostDataBeforeSynAck`, and the full egress suite green under `-race`.

- [ ] **Step 3: Re-measure**

Run: `bash scripts/bench-broker.sh`
Expected: exit 0 — every overhead cell ≤ 30% and every transfer complete. If a cell still exceeds 30% after the hot-path fix, stop and report the remaining gap with measurements (do not start a transport redesign in this task).

- [ ] **Step 4: Commit**

```bash
git add internal/egress/
git commit -m "perf(egress): hot-path fixes to meet ≤30% overhead"
```

### Task 4: Live functional suite `scripts/real-egress.sh`

**Files:**
- Create: `scripts/real-egress.sh`

**Interfaces:**
- Consumes: `scripts/real-common.sh` helpers.
- Produces: `bash scripts/real-egress.sh` — 5 live scenarios, each booting a real VM: MITM secret substitution, UDP allow/drop, `learn` mode, ingress under load, streaming/half-close. Uses the same PASS/FAIL + cleanup contract as the other suites.

- [ ] **Step 1: Write the MITM scenario**

Config-file VM with `egress: balanced`, `egress_secrets` binding a placeholder for a host served by a host-side TLS server (generate a self-signed cert for `secret.test` on `127.0.0.1:18443` via `host_services: [secret.test:18443]`? No — MITM binds by host name through DNS: use `egress_allow: [secret.test]` and a host-side HTTPS server bound to the host LAN IP, with the guest trusting the broker CA staged for the VM). Guest `curl` POSTs the placeholder; assert the host server received the real secret and the placeholder never appears in the audit log. Verify the exact `egress_secrets` config shape from `internal/config/egress.go` before writing.

- [ ] **Step 2: Write the UDP and `learn` scenarios**

UDP: host UDP echo server on `127.0.0.1:19090`; VM with `egress_udp_allow: [10.0.2.100:19090]` via `host_services` (or the LAN IP in a second VM) — guest sends a UDP datagram and receives the echo; a datagram to an unallowed port is dropped (no reply within 3 s). `learn`: VM with `egress: learn` resolves an unlisted hostname and gets a Fake-IP (DNS answer, no REFUSED).

- [ ] **Step 3: Write the ingress-under-load and streaming scenarios**

Ingress: VM with `-p 18099:18080`, guest serves a 10 MiB file; host `curl` downloads it and verifies size + checksum. Streaming: guest `curl` to a host-side HTTP server that responds with chunked SSE-style trickle (10 chunks, 100 ms apart) and the guest half-closes after sending the request; assert all chunks arrive in order.

- [ ] **Step 4: Run the suite**

Run: `bash scripts/real-egress.sh`
Expected: 5 passed, 0 failed; no leftover VMs or target servers.

- [ ] **Step 5: Commit**

```bash
git add scripts/real-egress.sh
git commit -m "test: real-egress live suite (MITM, UDP, learn, ingress, streaming)"
```

### Task 5: Final verification

**Files:**
- Modify: any file a failing check exposes (fix with a test first).

- [ ] **Step 1: Unit + vet + race**

Run: `gofmt -l cmd internal && go vet ./... && go test -race -count=1 ./internal/egress/ && go test -count=1 ./...`
Expected: clean; all packages `ok`.

- [ ] **Step 2: Live suites and benchmark**

Run: `bash scripts/real-local.sh && bash scripts/real-headscale.sh && bash scripts/real-egress.sh && bash scripts/bench-broker.sh`
Expected: 10/10, 10/10, 5/5, and every benchmark overhead cell ≤ 30% with all transfers complete.

- [ ] **Step 3: Commit any fixes and push**

```bash
git add -u
git commit -m "fix: failures found by final verification"
git push
```
Expected: clean tree on `real-scenarios`, pushed to PR #38.
