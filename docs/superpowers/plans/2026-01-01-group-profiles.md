# Group Profiles Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let `microvm run --group <name>` start adhoc VMs from a global `groups:` profile (VPN, egress, base), resolve their Tailscale auth key from the secret store (group → VM → global), show the group in `microvm ls`, and stop host-forward port collisions with a bind-and-hold reservation.

**Architecture:** `groups:` is a `map[string]Spec` on the global `File` only. `Loaded.Merge` applies the group profile (after global + project `defaults`, before the VM spec) whenever the merged VM carries a `Group`, merging `vpn:` per-kind/field-wise instead of wholesale replacement. `stageMounts` resolves `TS_AUTHKEY` from the secret store (group → VM → global → env → deprecated config field) and stages `ts-authkey`. SSH port allocation for the slirp path binds `127.0.0.1:0` and holds the listener until QEMU launches.

**Tech Stack:** Go, Cobra, YAML config (`internal/config`), secret store (`internal/secrets`), VM engine (`internal/vm`).

**Spec:** `docs/superpowers/specs/2026-01-01-group-profiles-design.md`

## Global Constraints

- `groups:` is global-only; project `groups:` is dropped by `sanitizeProjectFile` with a warning (mirroring `profiles`).
- `run --group` applies to new adhoc VMs only; a config-defined VM is an error, an existing adhoc VM warns and ignores the flag.
- Group profiles merge after global + project `defaults` and before the VM spec; explicit CLI flags win over the group.
- Auth-key resolution order at boot: group scope → VM scope → global scope (`TS_AUTHKEY`) → host env `TS_AUTHKEY` → deprecated config `ts_authkey` → workspace `tailscale-authkey` (guest-side fallback, unchanged).
- `ts-authkey` is staged only into the private `hostvpn` share (mode 0600), never into the shared workspace.
- `ls` shows the group in text (`GROUP` column) and structured output (`group` field); empty when unset.
- Port reservation applies only to auto-allocated ports on the slirp path (`EgressSock == ""`); fixed `ssh.port` keeps the `portFree` check; broker VMs bind the SSH port in `setupNetwork`.

## Review Focus

- **Per-kind VPN merge** — a group setting only `tailscale` must not wipe `defaults`' `wg`/`openconnect`, and `--vpn tailscale` must preserve the group's `login_server`. Pinned by Task 1 merge tests.
- **Group profile double-apply** — reconnecting an adhoc VM must not re-apply append-merge fields (`mounts`, `forwards`, `egress_allow`) from the group profile. Pinned by Task 1's persistence test (only `group:` stored).
- **Secret scope order** — a global `TS_AUTHKEY` must never shadow a group-scoped one. Pinned by Task 3 resolution tests.
- **Bind-and-hold release** — a failed launch must close the held listener, or the port leaks for the process lifetime. Pinned by Task 4's failure-path test.
- **`--group` on a config VM** — must error before any VM is created, not silently merge. Pinned by Task 2's CLI test.

---

## File Structure

- Modify: `internal/config/types.go` — `File.Groups map[string]Spec`.
- Modify: `internal/config/sanitize.go` — drop project `groups:`.
- Modify: `internal/config/merge.go` — per-kind `vpn:` merge; group-profile application in `Merge`.
- Modify: `internal/config/*_test.go` — merge/group tests.
- Modify: `cmd/microvm/cmd_run.go` — `--group` validation and group-profile base for adhoc creation.
- Modify: `cmd/microvm/cmd_lifecycle.go` — `injectTsAuthkey` removal for guest login; `ls` GROUP column/field.
- Modify: `internal/vm/engine_start.go` — auth-key resolution + staging; bind-and-hold SSH port reservation in `launchAndWaitQMP`.
- Modify: `internal/vm/engine.go` — `allocLockedPort` unchanged; holder plumbing through `startWork`.
- Test: `internal/vm/engine_test.go`, `internal/secrets/*_test.go` (resolution order).

### Task 0: Commit the design doc

**Files:**
- Commit: `docs/superpowers/specs/2026-01-01-group-profiles-design.md`

**Interfaces:**
- Consumes: nothing.
- Produces: spec committed on `master`.

- [ ] **Step 1: Commit the spec by path**

Run: `git add -- docs/superpowers/specs/2026-01-01-group-profiles-design.md && git commit -m "docs: design for group profiles" -- docs/superpowers/specs/2026-01-01-group-profiles-design.md`
Expected: one commit containing only the spec file.

### Task 1: `groups:` config + per-kind VPN merge

**Files:**
- Modify: `internal/config/types.go`, `internal/config/sanitize.go`, `internal/config/merge.go`
- Test: `internal/config/merge_test.go` (or the existing merge test file), `internal/config/sanitize_test.go` if present

**Interfaces:**
- Consumes: `Spec`, `VPNConfig`, `mergeSpec`.
- Produces: `File.Groups map[string]Spec` (global-only); `mergeSpec` merges `vpn:` per-kind and field-wise within a kind (`mergeVPNConfig(dst, src *VPNConfig)`); `Loaded.Merge` applies the group profile after `defaults` and before the VM spec when the merged `Group` is set, erroring on an unknown group name.

- [ ] **Step 1: Write failing tests**

Tests: (a) defaults `vpn: {wg}` + group `vpn: {tailscale: {login_server: ...}}` → merged VM has both kinds, login_server present; (b) defaults `tailscale.login_server` + group `tailscale.accept_routes: true` → both fields present; (c) group sets `tailscale` only → `defaults`' `openconnect` preserved; (d) project `groups:` dropped with a warning; (e) unknown group name → `Merge` error.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -count=1 -run 'Group|VPN' ./internal/config/`
Expected: FAIL (no `Groups` field / whole-struct replace).

- [ ] **Step 3: Implement**

Add `Groups map[string]Spec` to `File`; strip `groups:` in `sanitizeProjectFile`; replace `dst.VPN = src.VPN` in `mergeSpec` with per-kind merge (each kind merges field-wise: strings/pointers take src when set, slices take src when non-empty, `*bool` take src when non-nil); in `Merge`, after defaults merging and before VM-spec merging, look up `l.Global.Groups[group]` and `mergeSpec` it (error when missing).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -count=1 ./internal/config/`
Expected: all pass.

- [ ] **Step 5: Commit**

```bash
git add internal/config/
git commit -m "config: groups: profiles + per-kind vpn merge"
```

### Task 2: `run --group` CLI + `ls` GROUP visibility

**Files:**
- Modify: `cmd/microvm/cmd_run.go`, `cmd/microvm/cmd_lifecycle.go`
- Test: `cmd/microvm/main_test.go` or `cmd_lifecycle_test.go`

**Interfaces:**
- Consumes: Task 1's `Merge` group application; existing `--group` flag.
- Produces: `run --group <unknown>` errors listing available groups (checked upfront); `run --group` on a config-defined VM errors; on an existing adhoc VM warns and ignores; `ls` text prints a `GROUP` column and structured output carries `group` (omitted when empty).

- [ ] **Step 1: Write failing tests**

Tests: unknown group error lists available names; `--group` on a config-defined VM errors; `ls` JSON row includes `group` for a grouped VM and omits it otherwise.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -count=1 -run 'Group|List' ./cmd/microvm/`
Expected: FAIL.

- [ ] **Step 3: Implement**

Validate the group against `e.Loaded.Global.Groups` at the top of the run path (before `selectProjectVM`); error when the name exists in `Loaded` config VMs; warn-and-ignore when an adhoc `spec.yaml` state exists. Persist only `group:` into the adhoc spec (existing flag handling already stores it). Add `Group string` to the `ls` row struct and the text header/row format.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -count=1 ./cmd/microvm/`
Expected: all pass.

- [ ] **Step 5: Commit**

```bash
git add cmd/microvm/
git commit -m "cli: run --group validation and ls GROUP column"
```

### Task 3: Auth-key resolution from the secret store

**Files:**
- Modify: `internal/vm/engine_start.go` (staging), `cmd/microvm/cmd_lifecycle.go` (remove `injectTsAuthkey` for guest login), `cmd/microvm/cmd_run.go`, `cmd/microvm/cmd_gateway.go`, `cmd/microvm/cmd_session.go` (call sites)
- Test: `internal/vm/engine_test.go`

**Interfaces:**
- Consumes: `secrets.Lookup(name, []secrets.Scope)`, `Scope{Kind, Name}`.
- Produces: `resolveTsAuthkey(w *startWork) string` in `internal/vm` returning the first hit in group → VM → global → env → config `ts_authkey` order; `stageMounts` stages `hostvpn/ts-authkey` (0600) whenever a key resolves for a `vpn: tailscale` VM, regardless of `vm.Tailscale != nil`.

- [ ] **Step 1: Write failing tests**

Tests: group-scoped key wins over VM and global; VM key wins over global; env beats config field; no key → empty (interactive login path preserved); staging writes `ts-authkey` when only a group secret exists.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -count=1 -run 'TsAuthkey|Authkey' ./internal/vm/`
Expected: FAIL (staging still only uses `vm.TsAuthkey`).

- [ ] **Step 3: Implement**

Implement `resolveTsAuthkey` using `secrets.Lookup` with scopes built from `w.vm.Group` and `w.name`, then env, then `w.vm.TsAuthkey`. Stage when the resolved key is non-empty. Delete `injectTsAuthkey` and its three call sites (guest login no longer pre-fills `spec.TsAuthkey`).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -count=1 ./internal/vm/ ./internal/secrets/`
Expected: all pass.

- [ ] **Step 5: Commit**

```bash
git add internal/vm/ cmd/microvm/
git commit -m "vm: resolve tailscale auth key from secret store at boot"
```

### Task 4: Bind-and-hold SSH port reservation

**Files:**
- Modify: `internal/vm/engine_start.go` (`launchAndWaitQMP`), `internal/vm/engine.go` (holder plumbing)
- Test: `internal/vm/engine_test.go`

**Interfaces:**
- Consumes: `allocLockedPort` (claim file still written for bookkeeping).
- Produces: `startWork.portHold net.Listener` — bound on `127.0.0.1:0` in `stageMounts` for auto-allocated ports on the slirp path only, closed after `qemu.Run` returns (success or failure).

- [ ] **Step 1: Write failing tests**

Tests: (a) a held listener makes a second `net.Listen` on its port fail; (b) `launchAndWaitQMP` closes the holder on a failed `qemu.Run` (inject a failing launch and assert the port becomes bindable again).

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -count=1 -run 'PortHold|Reserve' ./internal/vm/`
Expected: FAIL (no holder exists).

- [ ] **Step 3: Implement**

In `stageMounts`, for the auto-allocated SSH port when `EgressSock == ""`, bind `net.Listen("tcp", "127.0.0.1:0")` immediately after `allocLockedPort` and store it on `w`; use the listener's port as `sshPort` (the claim file is still written, but the listener is the real reservation — if the kernel-assigned port differs from the claim, prefer the listener's port and write the claim for it). Close the holder right after `qemu.Run` returns in `launchAndWaitQMP`, on both success and error paths.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -count=1 ./internal/vm/`
Expected: all pass.

- [ ] **Step 5: Commit**

```bash
git add internal/vm/
git commit -m "vm: bind-and-hold reservation for auto-allocated SSH ports"
```

### Task 5: Final verification + live `--group` check

**Files:**
- Modify: any file a failing check exposes (fix with a test first).

- [ ] **Step 1: Unit + vet + race**

Run: `gofmt -l cmd internal && go vet ./... && go test -race -count=1 ./internal/egress/ ./internal/vm/ ./internal/config/ ./internal/secrets/ && go test -count=1 ./...`
Expected: clean; all packages `ok`.

- [ ] **Step 2: Live suites**

Run: `bash scripts/real-local.sh && bash scripts/real-headscale.sh && bash scripts/real-egress.sh`
Expected: 10/10, 10/10, 5/5.

- [ ] **Step 3: Live `--group` check against local headscale**

Start `scripts/headscale-local.sh`, create a tagged preauth key, store it with `microvm secret set --group zakaznik1 TS_AUTHKEY`, define `groups.zakaznik1` (tailscale + `login_server`) in the global config, run `microvm run --group zakaznik1 --name zk .` in a temp workspace, and assert `tailscale ip -4` returns a `100.64.` address.
Expected: VM joins unattended with the group-scoped key.

- [ ] **Step 4: Commit any fixes and push**

```bash
git add -u
git commit -m "fix: failures found by final verification"
git push
```
Expected: clean tree on `master`, pushed.
