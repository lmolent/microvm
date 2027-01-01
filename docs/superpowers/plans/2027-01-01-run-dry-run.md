# Run --dry-run Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add `microvm run --dry-run` (new VMs only) that resolves exactly what a real `run` would create and prints it, with zero side effects.

**Architecture:** Intercept inside `runRun`'s existing `!exists` creation branch, after the adhoc spec is built, injected into `Loaded.Adhoc`, and `Merge`-validated, and return before `SaveVMState`/`Start`. A new `cmd_run_dryrun.go` holds the plan printer and its helpers; secrets are reported by winning scope/presence only.

**Tech Stack:** Go 1.27.4, cobra, `internal/config` (`Loaded.Merge`), `internal/secrets`, existing `runRootCapture` test harness.

**Spec:** `docs/superpowers/specs/2027-01-01-run-dry-run-design.md`

## Global Constraints

- `--dry-run` is long-only (`-n` is `--name` on `run`); new VMs only — an existing/config VM is a usage error.
- No side effects: no `spec.yaml`/state dir, no `MkdirAll` under `--create` (report "would create"), no kernel/image/recipe builds, no SSH key generation, no port allocation, no `Engine.Start`.
- Never print secret values, SSH key contents, or env-file contents; presence/scope and env keys only.
- Plan goes to stdout (like `template check`); config warnings stay on stderr.
- Existing flag-conflict validations (`--keep`/`--rm`, `-d`/`console`, …) still apply; dry-run does not bypass them.
- Do not set `globalVerbose`; the plan is printed unconditionally.

## Review Focus

- A `--dry-run` on a name that exists only via a state dir (no `spec.yaml`?) or a stopped config VM must error as "only for new" — `exists` is `vmDefined(e, vmName) || st != nil`; test the stopped-adhoc-spec case.
- `run --dry-run .` in a project with a single defined VM selects that VM (`selectProjectVM`) and must error as existing, not print a plan for it.
- `--dry-run --create` with a missing workspace must not create the directory, and a missing workspace without `--create` must error exactly as a real run.
- A group set only by a template (`use:`) has no flag/defaults source; `groupSource` returns `""` and the plan must still show the merged group value without crashing.
- `TS_AUTHKEY` present only as a workspace file `$WS/tailscale-authkey` must be reported as the guest fallback, not as "not found".

---

### Task 1: Dry-run helpers (presence-only secret reporting, command and group sources)

**Files:**
- Create: `cmd/microvm/cmd_run_dryrun.go`
- Test: `cmd/microvm/cmd_run_dryrun_test.go`

**Interfaces:**
- Produces: `func tsAuthkeySource(v *config.VM) string`, `func secretPresence(name string, v *config.VM) (string, bool)`, `func dryRunCommand(e *vm.Engine, posTemplate, command string, merged *config.VM) string`, `func groupSource(e *vm.Engine, flagSet map[string]bool) string`.

- [ ] **Step 1: Write the failing tests**

In `cmd_run_dryrun_test.go`, using `secrets.Set` with the headless pattern from `internal/secrets/store_test.go` (`HOME`/`XDG_CONFIG_HOME` to temp dirs, `DBUS_SESSION_BUS_ADDRESS` to `unix:path=/nonexistent/microvm-test-bus`):

- `TestTsAuthkeySourceEnv`: `t.Setenv("TS_AUTHKEY", "tskey-…")`, VM `{Name: "okd", Group: "personal"}` → result contains `host env` and does **not** contain the value.
- `TestTsAuthkeySourceGroupScope`: `secrets.Set(secrets.Scope{Kind: "group", Name: "personal"}, "TS_AUTHKEY", "group-key")` → result contains `group:personal`, not `group-key`.
- `TestTsAuthkeySourceNotFound`: isolate the store the same way (temp `HOME`/`XDG_CONFIG_HOME`, `DBUS_SESSION_BUS_ADDRESS` to a nonexistent bus), `t.Setenv("TS_AUTHKEY", "")` (empty counts as unset); VM with `Shared: t.TempDir()` and no file → `not found — interactive login`.
- `TestTsAuthkeySourceWorkspaceFile`: same isolation; write `<Shared>/tailscale-authkey` → result contains `workspace file`.
- `TestSecretPresenceMissingAndEnv`: `secretPresence("NOPE", &config.VM{Name: "okd"})` → `ok == false`; with `t.Setenv("NOPE", "v")` → `ok == true` and result contains `host env`.
- `TestDryRunCommand`: (a) non-empty `command` wins; (b) positional template with `Command` set via a `Loaded` with `Project.Templates["dev"]` wins over `merged.Command`; (c) else `merged.Command`; (d) else `interactive shell`.
- `TestGroupSource`: flag set → `from --group flag`; project `Defaults.Group` → `from project defaults`; global only → `from global defaults`; none → `""`.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/microvm/ -run 'TestTsAuthkeySource|TestSecretPresence|TestDryRunCommand|TestGroupSource' -count=1`
Expected: FAIL — undefined functions.

- [ ] **Step 3: Implement the helpers in `cmd_run_dryrun.go`**

Signatures exactly as in **Interfaces**. `tsAuthkeySource` mirrors `resolveTsAuthkey` (`internal/vm/engine_start.go`): scopes group (if `v.Group != ""`), VM (if `v.Name != ""`), global via `secrets.Lookup("TS_AUTHKEY", scopes)` (require non-empty value), then host env (non-empty), then `v.TsAuthkey` (deprecated config label), then `os.Stat(filepath.Join(v.Shared, "tailscale-authkey"))` when `v.Shared != ""`, else `not found — interactive login`. Every label ends `(value hidden)` except the not-found case. `secretPresence` uses scopes VM → group → global, then host env. `dryRunCommand` checks `command`, then `e.Loaded.FindTemplate(posTemplate)`'s `Command`, then `merged.Command`, else `interactive shell`. `groupSource` checks `flagSet["group"]`, then non-empty `Project.Defaults.Group`, then non-empty `Global.Defaults.Group`. Import `fmt`, `os`, `path/filepath`, `microvm/internal/config`, `microvm/internal/secrets`, `microvm/internal/vm`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./cmd/microvm/ -run 'TestTsAuthkeySource|TestSecretPresence|TestDryRunCommand|TestGroupSource' -count=1`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/microvm/cmd_run_dryrun.go cmd/microvm/cmd_run_dryrun_test.go
git commit -m "run: dry-run helpers for secret presence and sources"
```

---

### Task 2: `--dry-run` flag, guards, and the plan printer

**Files:**
- Modify: `cmd/microvm/cmd_run.go` (flag, `runFlags`, `runRun` guards/intercept)
- Modify: `cmd/microvm/cmd_run_dryrun.go` (add `printDryRunPlan`)
- Test: `cmd/microvm/cmd_run_dryrun_test.go` (add end-to-end tests)

**Interfaces:**
- Consumes: Task 1 helpers.
- Produces: `func printDryRunPlan(e *vm.Engine, vmName string, spec config.Spec, merged *config.VM, rf *runFlags, flagSet map[string]bool, posTemplate, command, mode string, wouldCreate bool) error`, `runFlags.dryRun bool`.

- [ ] **Step 1: Write the failing end-to-end tests**

Using the existing `runRootCapture` harness (`group_cmd_test.go`) and `t.Chdir`:

- `TestRunDryRunNewVM`: global config `groups: personal: {egress: open, vpn: {tailscale: {login_server: https://hs.example, accept_routes: true}}}`; project dir with `microvm.yaml` = `group: personal\n`; `run --dry-run dev` → exit 0; output contains `VM "okd"`, `group: personal`, `from project defaults`, `template:dev`, `group:personal` in the build line, `login_server=https://hs.example`, `TS_AUTHKEY`, `not found — interactive login`; and **no** `spec.yaml` exists under `paths.StateDir()/okd`.
- `TestRunDryRunExistingVM`: pre-write `<StateDir>/okd/spec.yaml` (`shared: <dir>` only) so `Loaded.Adhoc` sees `okd`; `run --dry-run --name okd .` → error contains `only for new VMs`.
- `TestRunDryRunCreateWouldCreate`: `run --dry-run --create --name fresh <missing-dir>` → exit 0, output contains `would create workspace`, and the directory does not exist on disk afterwards.
- `TestRunDryRunMissingWorkspace`: same without `--create` → error contains `does not exist`.
- `TestRunDryRunEgressSecretMissing`: global config defines a group whose profile is unused; project `microvm.yaml` = `egress_secrets: {API_KEY: {hosts: [api.example]}}` (flat) with no secret stored and `API_KEY` unset → error mentions `API_KEY` (real start would refuse). If flat `egress_secrets` alone fails `Merge` validation for an unrelated reason, set the VM via `run --dry-run --name x .` in a project with `vms: {x: {egress_secrets: …}}` is **not** a new VM — instead keep the flat form and verify by running the test; adjust fixture only so that `Merge` succeeds and only the secret check fails.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/microvm/ -run 'TestRunDryRun' -count=1`
Expected: FAIL — unknown flag `--dry-run` / no plan.

- [ ] **Step 3: Register the flag and add the guards in `cmd_run.go`**

- Add `dryRun` to the bool group in `runFlags`.
- `cmd.Flags().BoolVar(&rf.dryRun, "dry-run", false, "show how a new VM would be assembled (groups, templates, VPN, egress) without starting or writing anything")` and add `microvm run --dry-run dev` to the `Example`.
- Workspace check: change the `os.Stat(ws)` error branch to skip `MkdirAll` when `rf.dryRun` (declare `wouldCreate bool` before it; set it when `rf.dryRun && rf.create`).
- After `exists := vmDefined(e, vmName) || st != nil`, add: if `rf.dryRun && exists`, return `usageErr("--dry-run is only for new VMs: %q already exists", vmName)`.
- In the creation branch, capture the merged VM from the existing validation call (`merged, verr := e.Loaded.Merge(vmName)`), and immediately after it, before `SaveVMState`: if `rf.dryRun`, `return printDryRunPlan(e, vmName, spec, merged, rf, flagSet, posTemplate, command, mode, wouldCreate)` (`runRun` already receives `rf *runFlags`).

- [ ] **Step 4: Implement `printDryRunPlan` in `cmd_run_dryrun.go`**

Print with `fmt.Println`/`fmt.Printf` on stdout, in this order:

1. Header: `dry-run: VM %q (new adhoc) — nothing started, nothing written`; then `sources: global <path|none>, project <path|none>` from `e.Loaded.Global/Project.Path`; then `would write: <paths.VMStateDir(vmName)>/spec.yaml`; then `would create workspace: <ws>` only when `wouldCreate` (derive the path from `merged.Shared`).
2. `group: <merged.Group>` plus ` (<groupSource>...)` when non-empty, plus `; profile: global groups.<name>` when `e.Loaded.Global.Groups` contains it; `group: -` when empty.
3. `build: <kind>:<name>, …` from `merged.BuildSteps` (`(none)` when empty); append `template: <merged.Template>` on its own line when set.
4. `resolved: base=… cpus=… mem=<humanBytes>/<humanBytes> init=…` always; then optional lines only when set: `from` (`spec.From`), `image_url`, `machine`, `mem_mode`, `kernel=<version>`; `shared=<merged.Shared> (shared_at_host|at /workspace, <shared_mode>, <share_driver>)`, guest path via `guestWorkspace(merged)`, mounts as `host→to:mode`, forwards as `host:guest/proto`, `ssh: user=<SSH.User>` plus keys (paths, or the default-key note when none), `ephemeral`, `autostart`, `guest_sudo`, `idle_timeout`, `compose`, `gui`.
5. `vpn: <merged.VPN joined by ",">` or `vpn: -`. For each kind in `merged.VPN`: tailscale line with `login_server`, `accept_routes`, `exit_node`, `advertise_routes`, `advertise_exit_node` (`-` when unset/nil) followed by `TS_AUTHKEY: <tsAuthkeySource(merged)>`; wg line with `vpn_conf=<merged.VpnConf>`; openconnect line with `server`, `user`, `protocol`, `iface`, `auth`, `authgroup`, `os`, `routes` from `merged.Gateway`; ocserv presence only. If `merged.Via != ""`, print `via: <Via>` with auth-key presence via `secretPresence("TS_AUTHKEY", merged)` (VM→group→global→env).
6. `egress: <merged.Egress>`; effective allow from `merged.EgressEffectiveAllow()`, `deny:`, `udp:`, `host_services:`. For each `egress_secrets` entry (sorted by name) print `secret <name> -> <hosts joined by ",">: <secretPresence>`; for each `oauth` entry (sorted) print `oauth <name> -> <api_hosts>: <secretPresence of spec.RefreshSecret>`. If any presence check reports missing, collect the names and return `fmt.Errorf("dry-run: missing secret value(s) for: %s (a real run would refuse to start)", …)` after printing the plan.
7. `session: command=<dryRunCommand(e, posTemplate, command, merged)> mode=<mode> detach=<rf.detach>`, plus `--keep`/`--rm` notes when set. Then `env:` line: `--env` keys (split each `rf.envFlags` entry at the first `=`), `env files:` from `merged.EnvFiles` plus any `rf.envFiles` not already present, `template env keys:` from `merged.SessionEnv` (sorted). Keys only, never values.

- [ ] **Step 5: Run tests to verify they pass**

Run: `go test ./cmd/microvm/ -run 'TestRunDryRun|TestTsAuthkeySource|TestSecretPresence|TestDryRunCommand|TestGroupSource' -count=1`
Expected: PASS. Then `gofmt -l cmd internal` (expect no output) and `go vet ./...`.

- [ ] **Step 6: Commit**

```bash
git add cmd/microvm/cmd_run.go cmd/microvm/cmd_run_dryrun.go cmd/microvm/cmd_run_dryrun_test.go
git commit -m "run: --dry-run prints how a new VM would be assembled"
```

---

### Task 3: Full verification

- [ ] **Step 1: Run the whole suite**

Run: `go test -count=1 ./...`
Expected: all packages pass.

- [ ] **Step 2: Manual smoke check against real config (no VM started)**

Run: `go build -o /tmp/opencode/microvm-dryrun ./cmd/microvm && cd /home/lm/tmp/okd && /tmp/opencode/microvm-dryrun run --dry-run dev` and `cd /home/lm/git/microvm && /tmp/opencode/microvm-dryrun run --dry-run dev`. Confirm the first shows `group: personal` + the tailscale `login_server` from the global `groups.personal` profile, and neither creates a state dir for a fresh name. (If `/home/lm/tmp/okd` no longer exists on the executing machine, substitute any directory with a `microvm.yaml` containing `group: <defined group>`.)

- [ ] **Step 3: Commit any fixups from verification** (skip if none).

```bash
git status --short
```
