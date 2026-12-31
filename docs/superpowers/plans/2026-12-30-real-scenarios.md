# Real Test Scenarios Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add 20 live-guest real test scenarios — 10 local (`shell`/`opencode`) and 10 headscale/via/gateway — that boot real VMs, assert observable behaviour, and clean up after themselves.

**Architecture:** A shared bash harness (`scripts/real-common.sh`) provides hermetic isolation (temp `HOME`/`XDG_CONFIG_HOME`/`XDG_STATE_HOME`, real `XDG_CACHE_HOME`), a fresh SSH key, preflight, and a per-scenario PASS/FAIL runner. Two suites source it: `scripts/real-local.sh` (no external infra) and `scripts/real-headscale.sh` (private Headscale on 18080/13478, gateway VMs with pinned `slirp_subnet`s). Sequential boots; a failing scenario is recorded and the suite continues.

**Tech Stack:** Bash, QEMU/KVM, Go `microvm` binary, `headscale`/`tailscale` CLI, `python3` HTTP target servers, `ssh`/`curl` from the guest.

**Spec:** `docs/superpowers/specs/2026-12-30-real-scenarios-design.md`

## Global Constraints

- Suites run locally or on a self-hosted KVM runner only (no GitHub-hosted KVM).
- Never read the operator's config, `~/.ssh/*.pub`, or host agent config; never kill processes the suite did not start (no global `pkill headscale`).
- `XDG_CACHE_HOME` is captured from the real `$HOME/.cache` before `HOME` is redirected; image freshness is ensured by invoking `scripts/build-image.sh` per template (cache-hit no-op, rebuild when stale), never by recomputing `SourceHash`.
- Every VM gets a QEMU user-net `net=172.x.y.0/24`; the slirp host is subnet base **+ 2**. `10.0.2.2` is never used as a guest target. Gateways pin `slirp_subnet`s: `gw-a` `172.20.1.0/24`, `gw-b` `172.20.2.0/24`, `gw-stale` `172.20.3.0/24`.
- Gateway VMs are configured with `vpn.openconnect` (which populates `vm.Gateway`) plus `vpn.tailscale`; `gw login` is not performed.
- Tailscale VMs get a fresh reusable preauth key via `headscale preauthkeys create --user 1` and `microvm secret set TS_AUTHKEY --vm <name>`; `TS_CONTROL_URL` is exported for broker tsnet nodes.
- The opencode scenario uses `opencode run -m opencode/big-pickle` with `--allow opencode.ai --allow '*.opencode.ai'`; no seeded `auth.json`.
- A failing scenario must not abort the suite; final summary `== result: N passed, M failed`, non-zero exit when `M > 0`.

## Review Focus

- **Slirp host address** — if a gateway's host address is wrong, every `via` curl silently fails closed. Pinned by H3/H5 (exact markers per gateway).
- **OpenCode model endpoint** — if `opencode/big-pickle` needs a host outside `opencode.ai`, L2 fails on DNS, not on the model. Pinned by L2 (version check first, then model run).
- **Node reuse in H9** — a plain restart reuses `tailscaled.state` and creates no new node, so a naive count check passes vacuously. Pinned by H9 (fresh `gw-stale` name, `stop`+`rm`, delta of exactly 1).
- **Stale image preflight** — booting a pre-QGA cached image makes `status` fail for the wrong reason. Pinned by both suites' `build-image.sh` preflight.
- **Broker netdev clients have no slirp** — egress clients' curl targets must be IPs through the broker, not hostnames. Pinned by H3–H7 using IP targets only.

---

## File Structure

- Create: `scripts/real-common.sh` — isolation, preflight, helpers, scenario runner. No scenario bodies.
- Create: `scripts/real-local.sh` — L1–L10, sources `real-common.sh`.
- Create: `scripts/real-headscale.sh` — Headscale instance management + H1–H10, sources `real-common.sh`.
- Modify: none (existing `real-tests.sh`, `e2e-*.sh` untouched).

### Task 0: Commit prior verified work and the design doc

**Files:**
- Commit: all currently modified files (gateway-proxy packaging, `DNSAllowed`, `gatewayAddrFor` ctx, empty-gateway validation, `DeriveVPN`, gofmt).
- Commit: `docs/superpowers/specs/2026-12-30-real-scenarios-design.md`

**Interfaces:**
- Consumes: nothing.
- Produces: clean tree at HEAD with the spec committed; subsequent suite commits are separate.

- [ ] **Step 1: Verify the prior fixes one more time**

Run: `gofmt -l cmd internal && go vet ./... && go test -count=1 ./...`
Expected: no gofmt output, vet silent, all packages `ok`.

- [ ] **Step 2: Commit the prior fixes (working tree only, do not stage untracked)**

Run: `git add -u && git commit -m "fix(review): gateway-proxy shipping, DNSAllowed deny, gatewayAddrFor ctx, empty-gateway, DeriveVPN startedAt"`
Expected: commit created; `git status --short` shows only the new spec doc untracked.

- [ ] **Step 3: Commit the design doc by path**

Run: `git add -- docs/superpowers/specs/2026-12-30-real-scenarios-design.md && git commit -m "docs: design for 20 real test scenarios" -- docs/superpowers/specs/2026-12-30-real-scenarios-design.md`
Expected: commit contains only the spec file.

### Task 1: Harness `scripts/real-common.sh`

**Files:**
- Create: `scripts/real-common.sh`

**Interfaces:**
- Consumes: `$1` = path to `microvm` binary (default `./microvm`, made absolute).
- Produces (sourced by both suites):
  - Vars: `BIN`, `WORK`, `REAL_CACHE`, `SCRIPT_DIR`, `PASS`, `FAIL`, `FAILED` (array).
  - `preflight_common <template>...` — checks `/dev/kvm`, `qemu-system-x86_64`, `python3`; captures `REAL_CACHE="$HOME/.cache"` and `export XDG_CACHE_HOME="$REAL_CACHE"` **before** setting `HOME="$WORK/home"`, `XDG_CONFIG_HOME`, `XDG_STATE_HOME`; runs `make -C "$ROOT" build` (builds `microvm` + `gateway-proxy`); runs `scripts/build-image.sh <tpl> guest "$(id -u)" "$(id -g)"` for each template. On any failure: print and `exit 1`.
  - `ok <desc>`, `bad <desc>` — same contract as `real-tests.sh`.
  - `run_scenario <id> <desc> <fn>` — runs `fn`; on success `ok "$id $desc"`, on failure `bad "$id $desc"` and appends to `FAILED`; always continues.
  - `wait_ready <vm>` — polls `$XDG_STATE_HOME/microvm/<vm>/serial.log` for `MICROVM_READY` up to 60 s; on timeout prints serial tail and returns 1.
  - `vm_port <vm>` — prints `ssh_port` from `$XDG_STATE_HOME/microvm/<vm>/state.json` (python3).
  - `vm_ssh <vm> <cmd>` — `timeout 45 ssh -i "$WORK/testkey" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=10 -o LogLevel=ERROR -p "$(vm_port "$1")" "guest@127.0.0.1" "$2"`.
  - `vm_exec <vm> <cmd...>` — `"$BIN" exec "$1" -- "${@:2}"`.
  - `register_vm <vm>` / `cleanup_vms` — track names; `cleanup_vms` stops and removes each registered VM. Suites `trap 'cleanup_vms; rm -rf "$WORK"' EXIT`.
  - `finish` — prints `== result: $PASS passed, $FAIL failed`; exits 1 listing `FAILED` when `FAIL > 0`, else prints `== REAL SCENARIOS PASS`.

- [ ] **Step 1: Write `scripts/real-common.sh`** implementing the interfaces above. `preflight_common` must capture `REAL_CACHE` before redirecting `HOME` and must set `export XDG_CACHE_HOME` (build-image.sh reads `${XDG_CACHE_HOME:-$HOME/.cache}`).

- [ ] **Step 2: Syntax-check**

Run: `bash -n scripts/real-common.sh`
Expected: exit 0, no output.

- [ ] **Step 3: Smoke the harness with a throwaway suite**

Run a one-off: `printf '#!/usr/bin/env bash\nsource "$(dirname "$0")/real-common.sh"\npreflight_common debian\nrun_scenario T1 "harness smoke" true\nfinish\n' > /tmp/opencode/smoke.sh && bash /tmp/opencode/smoke.sh`
Expected: `ok - T1 harness smoke`, `== REAL SCENARIOS PASS`. (Confirms isolation, build, and image preflight work; takes a few minutes on first run.)

- [ ] **Step 4: Commit**

```bash
git add scripts/real-common.sh
git commit -m "test: real-scenarios harness (isolated XDG, preflight, scenario runner)"
```

### Task 2: Local suite — boot/config scenarios L1, L3–L6

**Files:**
- Create: `scripts/real-local.sh` (skeleton + L1, L3, L4, L5, L6; Tasks 3–4 append L2, L7–L10)

**Interfaces:**
- Consumes: all `real-common.sh` helpers. Scenario bodies are functions `s_L1`, `s_L3`, … each returning non-zero on the first failed assertion (use `|| return 1` / `grep -q ... || return 1`).
- Produces: `scripts/real-local.sh [BIN]` runnable end to end; L1/L3/L4/L5/L6 registered in order.

- [ ] **Step 1: Write the skeleton and L1**

Skeleton: `set -uo pipefail`, source `real-common.sh`, `preflight_common debian ubuntu alpine`, trap cleanup, then scenario functions and `run_scenario` calls, then `finish`. L1: `"$BIN" run -d --name "$VM" shell .` from a fresh workspace dir (register VM); `wait_ready`; `vm_exec "$VM" -- echo hello` greps `hello`; `"$BIN" status "$VM"` greps `running` and `eth0`; `"$BIN" status "$VM" -o json` greps `"interfaces": [` and `"vpn": []`.

- [ ] **Step 2: Add L3 (ubuntu), L4 (alpine)**

Each: fresh workspace, `run -d --name <vm> --base ubuntu .` / `--base alpine`, `wait_ready`, `vm_exec ... -- grep -q Ubuntu /etc/os-release` / `grep -qi alpine /etc/os-release`, `status` shows `running`.

- [ ] **Step 3: Add L5 (microvm machine)**

Config-file VM in a scenario dir: `defaults: {base: debian, ssh: {user: guest, port: auto, keys: [$WORK/testkey.pub]}}`, `vms: {mvm: {machine: microvm, use: []}}`. `"$BIN" --config <cfg> run -d --name mvm .` — verify the flag/config precedence from `cmd_run.go` during implementation (prefer `--config` + `run -d --name mvm .` in the config dir, matching `real-tests.sh`'s `cd` pattern). Assert `vm_exec` echo works, `status` exits non-zero and its stderr matches `no guest agent device`, `ls` shows `running`.

- [ ] **Step 4: Add L6 (virtio-mem)**

Config-file VM: `memory_mode: virtio-mem`, `mem: 1G`, `max_mem: 4G`. Assert boot, then `vm_exec -- awk '/MemTotal/{print $2}' /proc/meminfo` is within 900000–1100000 KB (builder tolerance recorded in a comment).

- [ ] **Step 5: Run the suite**

Run: `bash scripts/real-local.sh`
Expected: `L1`, `L3`, `L4`, `L5`, `L6` all `ok`; summary `5 passed, 0 failed`. Investigate any failure before continuing (do not skip to Task 3 with a red suite).

- [ ] **Step 6: Commit**

```bash
git add scripts/real-local.sh
git commit -m "test: real-local L1/L3-L6 (shell+QGA, ubuntu, alpine, microvm, virtio-mem)"
```

### Task 3: Local L2 — opencode preset with `opencode/big-pickle`

**Files:**
- Modify: `scripts/real-local.sh`

**Interfaces:**
- Consumes: `run_scenario`, `vm_exec`, `wait_ready`. Registers `s_L2` between L1 and L3.

- [ ] **Step 1: Write `s_L2`**

Fresh workspace; `"$BIN" run -d --name "$VM" -t opencode --allow opencode.ai --allow '*.opencode.ai' --ssh-key "$WORK/testkey.pub" .` (verify `-t opencode` composes the preset; the preset's `mise: [opencode]` install uses github releases, which the balanced preset already allows). `wait_ready`; assert `vm_exec "$VM" -- opencode --version` exits 0; then `vm_exec "$VM" -- timeout 180 opencode run -m opencode/big-pickle 'Reply with exactly: PONG'` greps `PONG`. On model failure, print `"$BIN" egress log "$VM" -n 20` output for diagnosis.

- [ ] **Step 2: Run only L2**

Run: `bash scripts/real-local.sh` (full suite; acceptable) — or temporarily run with a filter if implemented. Expected: L2 `ok`.
If the model endpoint is not `opencode.ai`: add the observed host to the `--allow` list, record the correction in a comment, re-run L2. If `opencode run` demands auth: stop, report it as a finding (do not seed `auth.json`).

- [ ] **Step 3: Commit**

```bash
git add scripts/real-local.sh
git commit -m "test: real-local L2 opencode/big-pickle short run"
```

### Task 4: Local L7–L10 — forwards, clone, mounts, ephemeral

**Files:**
- Modify: `scripts/real-local.sh`

**Interfaces:**
- Consumes: harness helpers. Adds `s_L7`–`s_L10` after L6.

- [ ] **Step 1: Write `s_L7` (forwards)**

`run -d --name "$VM" -p 18099:18080 .`; `vm_exec -- sh -c 'nohup python3 -m http.server 18080 --bind 127.0.0.1 >/tmp/http.log 2>&1 & sleep 1'`; host `curl -fsS --max-time 10 127.0.0.1:18099/` must return the directory listing marker (assert HTTP 200 and a known filename planted in the workspace, e.g. `marker.txt`).

- [ ] **Step 2: Write `s_L8` (clone)**

Host: `git init` a repo with `committed.txt`, commit it. `run -d --name "$VM" --clone .` in the repo dir; assert guest `cat committed.txt` works and guest `touch guest-only.txt` succeeds; assert host `$WORK/repo/guest-only.txt` does **not** exist.

- [ ] **Step 3: Write `s_L9` (mounts, env, workdir)**

Create `$WORK/ro` (file `ro.txt`), `$WORK/copy.txt`, workspace with `sub/`. `run -d --name "$VM" --mount "$WORK/ro:/ro:ro" --mount "$WORK/copy.txt:/home/guest/copy.txt:copy" -e TEST_ENV=local-ok -w sub .`; assert guest `pwd` ends in `/sub`, `printenv TEST_ENV` is `local-ok`, guest `cat /ro/ro.txt` works, guest `touch /ro/nope` fails, guest `cat /home/guest/copy.txt` matches.

- [ ] **Step 4: Write `s_L10` (ephemeral)**

Config-file VM `ephemeral: true`. Start, `vm_exec -- sh -c 'echo x > "$PWD/eph.txt"'` (workspace path; use `exec` from the workspace dir), assert host file present (workspace is shared), `stop`, start again, assert `vm_exec -- test ! -e eph.txt` succeeds. Final `stop`; `ls` shows stopped.

- [ ] **Step 5: Run the full local suite**

Run: `bash scripts/real-local.sh`
Expected: 10 passed, 0 failed. Fix product bugs found here (TDD: add/adjust a Go test where the bug is in Go code, then re-run both the Go test and the scenario).

- [ ] **Step 6: Commit**

```bash
git add scripts/real-local.sh
git commit -m "test: real-local L7-L10 (forwards, clone, mounts/env, ephemeral)"
```

### Task 5: Headscale suite — instance, H1, H2

**Files:**
- Create: `scripts/real-headscale.sh`

**Interfaces:**
- Consumes: `real-common.sh` helpers. Produces:
  - `HS_DIR="$WORK/headscale"`, `HS_PORT=18080`, `DERP_PORT=13478`, `HS_URL="http://$(hostname -I | awk '{print $1}'):$HS_PORT"`, `export TS_CONTROL_URL="$HS_URL"`.
  - `hs_start` — generate `config.yaml` (mirroring `e2e-tags.sh`: sqlite, `noise`/`derp` keys, embedded DERP region 999, `magic_dns: true`, accept-all `policy.json`), start `headscale -c "$HS_CFG" serve` with pid file, wait for `curl -fsS $HS_URL/health`, `headscale users create lm` (tolerate exists).
  - `hs_stop` — kill only the pid-file process.
  - `hs_key <vm>` — `headscale -c "$HS_CFG" preauthkeys create --user 1 --reusable --expiration 24h | tail -1` piped to `"$BIN" secret set TS_AUTHKEY --vm "$1"`.
  - `node_count <hostname>` — count `headscale -c "$HS_CFG" nodes list -o json` entries whose `name` equals `microvm-<hostname>`.
  - `hs_start_gateway <name> <subnet>` — write a config-file VM with `vpn.openconnect: {protocol: anyconnect, iface: gw0, server: <subnet-host>:9, user: test, auth: otp, password_stdin: true}` and `vpn.tailscale: {login_server: $HS_URL}`, `slirp_subnet: <subnet>`; `hs_key` then `run -d`.

- [ ] **Step 1: Write the suite skeleton, `hs_start`, `hs_stop`, and H1**

H1: start `gw-a` (`172.20.1.0/24`); assert `vm_ssh gw-a 'tailscale status --json | grep -q "\"BackendState\": \"Running\""'` and `vm_ssh gw-a 'ss -ltn | grep -q ":1080"'` (poll up to 60 s for both).

- [ ] **Step 2: Write H2**

Config-file client `ts-client` with `vpn.tailscale: {login_server: $HS_URL, accept_routes: false}`; `hs_key`, `run -d`. Poll `vm_ssh 'tailscale ip -4'` for a `100.64.` address. Assert `"$BIN" status ts-client` text matches `tailscale .* up` and a `100.64.` IP; `status -o json` parsed by python3 has `vpn[0].kind == "tailscale"` and `state == "up"`.

- [ ] **Step 3: Run the suite**

Run: `bash scripts/real-headscale.sh`
Expected: H1, H2 `ok`; headscale stopped and `WORK` removed afterwards (`pgrep -af "headscale -c $WORK" ` empty; `ls -d /tmp/microvm-real-*` shows no leftover).

- [ ] **Step 4: Commit**

```bash
git add scripts/real-headscale.sh
git commit -m "test: real-headscale H1/H2 (gateway proxy, tailscale join + QGA status)"
```

### Task 6: Headscale H3–H8 — via, egress_routes, deny, health

**Files:**
- Modify: `scripts/real-headscale.sh`

**Interfaces:**
- Consumes: Task 5 helpers. Host target servers: `python3 -m http.server 18081` (marker A) and `18082` (marker B) started from `hs_start`-adjacent setup and killed in cleanup; servers write distinct marker files into their serve dirs.

- [ ] **Step 1: Write `s_H3` and `s_H4`**

H3: client `via-client` (`egress: deny`, `via: headscale:gw-a`); assert guest `curl -fsS --max-time 10 http://172.20.1.2:18081/` returns marker A. H4 (separate scenario function): `stop gw-a`, poll until guest curl fails and `"$BIN" ls` row for `via-client` shows `gw-a:down`; then `run -d` gw-a again for later scenarios.

- [ ] **Step 2: Write `s_H5`**

Start `gw-b` (`172.20.2.0/24`). Client `routes-client` with `egress: deny` and `egress_routes: [{match: 172.20.1.2:18081, via: headscale:gw-a}, {match: 172.20.2.2:18082, via: headscale:gw-b}]`. Assert marker A via `:18081` and marker B via `:18082`; `stop gw-a` → A fails, B still works; restart gw-a.

- [ ] **Step 3: Write `s_H6` and `s_H7`**

H6: client with route `172.20.1.2:18081 → gw-a` and `egress_deny: [172.20.1.2:18081]`; guest curl fails. H7: client `egress: deny`, `via: headscale:gw-a`, no routes; guest curl to `172.20.1.2:18081` returns marker A.

- [ ] **Step 4: Write `s_H8`**

After a successful H3-style dial on `via-client`, assert `"$BIN" ls` row contains `gw-a:ok` and python3 parses `$XDG_STATE_HOME/microvm/via-client/egress/gw-health.json` with `health["gw-a"]["ok"] is True`.

- [ ] **Step 5: Run the suite**

Run: `bash scripts/real-headscale.sh`
Expected: H1–H8 `ok`. Fix product bugs found here (especially `via`/`egress_routes` handling) with Go tests first where applicable.

- [ ] **Step 6: Commit**

```bash
git add scripts/real-headscale.sh
git commit -m "test: real-headscale H3-H8 (via, egress_routes, deny, health)"
```

### Task 7: Headscale H9 (stale peers) and H10 (rx/tx activity)

**Files:**
- Modify: `scripts/real-headscale.sh`

**Interfaces:**
- Consumes: Task 5/6 helpers, `node_count`.

- [ ] **Step 1: Write `s_H9`**

`hs_start_gateway gw-stale 172.20.3.0/24`; record `before=$(node_count gw-stale)` (must be ≥ 1). Create via client `stale-client` (`via: headscale:gw-stale`); assert marker A reachable at `172.20.3.2:18081`. Then `stop gw-stale`, `"$BIN" rm gw-stale`, `run -d` gw-stale again; poll until `node_count gw-stale == before+1`; assert via client still reaches marker A.

- [ ] **Step 2: Write `s_H10`**

Tailscale client `act-client` (`accept_routes: false`). First `"$BIN" status act-client -o json` (baseline). Get gateway Tailscale IP via `vm_ssh gw-a 'tailscale ip -4'`; `vm_ssh act-client "ping -c 20 -i 0.2 $GW_IP"`. Wait ≥ 5 s, run `status -o json` again; assert `vpn[0].activity == "active"` (retry the ping+status pair once if `idle`; fail only on `unknown`).

- [ ] **Step 3: Run the suite**

Run: `bash scripts/real-headscale.sh`
Expected: 10 passed, 0 failed.

- [ ] **Step 4: Commit**

```bash
git add scripts/real-headscale.sh
git commit -m "test: real-headscale H9/H10 (stale peers, rx/tx activity)"
```

### Task 8: Full verification and final commit

**Files:**
- Modify: any file a failing scenario exposed as buggy (fix, with a Go test where the bug is in Go code).

- [ ] **Step 1: Syntax + unit tests**

Run: `bash -n scripts/real-common.sh scripts/real-local.sh scripts/real-headscale.sh && gofmt -l cmd internal && go vet ./... && go test -count=1 ./...`
Expected: all clean, all packages `ok`.

- [ ] **Step 2: Run both suites from a clean shell**

Run: `bash scripts/real-local.sh && bash scripts/real-headscale.sh`
Expected: `10 passed, 0 failed` in each; no leftover VMs (`"$BIN" ls` empty under the suite `XDG_STATE_HOME` — i.e. no `/tmp/microvm-real-*` dirs remain), no leftover headscale process.

- [ ] **Step 3: Commit any fixes**

```bash
git add -u
git commit -m "fix: bugs found by real scenarios"
```
Expected: no-op if the suites found nothing; otherwise a commit listing each fix.

- [ ] **Step 4: Report**

Summarize: suite results (counts), bugs found and fixed (with the scenario that exposed each), and anything that could not be verified live (e.g. L2 if the model endpoint needed a new allow rule). Do not claim success for any scenario not actually run green.
