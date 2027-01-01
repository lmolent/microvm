# `run --dry-run`: show how a new VM would be assembled

## Intent and why

A user starting a VM from a project directory cannot see what it is
actually made of: which config sources were found, whether a flat
`group:` selected a group profile, which templates/build steps stack,
or what Tailscale/egress values the merge produced. Debugging a
wrong `login_server` or a missing auth key currently means booting
the VM and guessing. `microvm run --dry-run` resolves exactly what a
real `run` would resolve for a **new** VM and prints it, without
starting anything or writing any state.

## Goals

- `microvm run --dry-run [template] [dir] [shell|console] [-- command...]`
  prints, on stdout, the full composition of the VM a real `run`
  with the same arguments would create: config sources, group and
  its source, build steps in order, resolved values, VPN per kind,
  egress, mounts/forwards/SSH, and the session command.
- The plan comes from the same code path as a real creation (adhoc
  spec built, injected into `Loaded.Adhoc`, `Loaded.Merge` validated),
  so it cannot drift from what a real `run` does. Validation errors
  (unknown group, bad VPN kind, invalid merged spec) surface the
  same way, before anything is written.
- Zero side effects: no `spec.yaml`, no state dir, no workspace
  creation (`--create` is reported as "would create"), no kernel /
  image / recipe builds, no SSH key generation, no port allocation.
- Secrets are reported by **presence and winning scope only**
  (`TS_AUTHKEY: found in group:personal (value hidden)`), never by
  value. Env files are listed by path; `--env` is listed by key.

## Non-goals

- Dry-run for existing or config-defined VMs. Those keep their
  persisted/config definition and ignore creation flags, so a plan
  would be misleading. `--dry-run` on an existing VM is an error:
  `--dry-run is only for new VMs: "<name>" already exists`.
- Per-field provenance ("this `cpus` came from the group profile").
  `Merge()` returns final values and ordered `BuildSteps`, not
  per-field origins; tracing origins needs `Merge` instrumentation
  and is a separate change.
- Structured output (`-o json/yaml`). Text only, like
  `template check` / `egress check`.
- Preflight of host runtime dependencies (`qemu-system-x86_64`,
  `qemu-img`) or download/cache state. Dry-run is a config
  resolution preview, not a boot rehearsal.

## Anti-goals

- No `Engine.Start` involvement and no dry-run flag threaded into
  `Start` — it performs side effects from the first step.
- No secret values, SSH key contents, or env-file contents in the
  output, ever.
- No bypassing of the existing flag-conflict validations
  (`--keep`/`--rm`, `-d`/`console`, …): dry-run reports what the
  real run would do, including refusing what it would refuse.

## Constraints

- `--dry-run` is long-only: `-n` is already `--name` on `run`
  (other commands' `--dry-run -n` convention does not apply).
- The plan is printed on stdout (like `template check`); config
  warnings stay on stderr via `newEngine`. `statusf`/`logf2` are
  not used for the plan.
- `--verbose` is not set as a side effect; the plan itself is the
  verbose view and is printed unconditionally. The dry-run path
  never reaches `Start`, so there is no `logf2` activity to gate.
- TS_AUTHKEY resolution must mirror `resolveTsAuthkey` in
  `internal/vm/engine_start.go`: secret store scopes
  group → VM → global, then host env, then the deprecated config
  `ts_authkey` field; the guest-side `$WS/tailscale-authkey`
  fallback (see `internal/image/files/microvm-net-start.sh`) is
  reported as file presence only.
- Missing `TS_AUTHKEY` is informational only (real runs boot with
  interactive login). Missing `egress_secrets` / `oauth` values
  are an error, matching `setupEgress`, which refuses the start.

## Approaches

1. **Intercept inside `runRun` (picked).** In the `!exists`
   creation branch, after the adhoc spec is built, injected into
   `Loaded.Adhoc`, and `Merge`-validated, print the plan and return
   before `SaveVMState`. A new `cmd_run_dryrun.go` holds the
   printer and its helpers. Zero refactor of the creation path.
2. Extract spec-building into `buildRunSpec()`. Cleaner, but moves
   ~270 lines of precedence-sensitive code (env vars, flag
   defaults, group baking) for no behavioral gain.
3. Thread a dry-run flag into `Engine.Start`. Rejected: `Start`
   downloads, builds, generates keys, and allocates ports before
   any point where "dry" could safely stop.

## Design

### Flag and placement

- `runFlags.dryRun`, registered as `--dry-run` in `newRunCmd`.
- `runRun` checks `rf.dryRun && exists` right after `exists` is
  computed and returns the "only for new VMs" usage error.
- The workspace existence check gains a dry-run branch: missing
  dir without `--create` errors as today; with `--create` it
  records `wouldCreate` instead of calling `MkdirAll`, and the
  plan header notes it.
- After the `Merge` validation in the creation branch:

  ```go
  if rf.dryRun {
      return printDryRunPlan(e, vmName, spec, merged, rf, flagSet, posTemplate, command, wouldCreate)
  }
  ```

  The in-memory `Loaded.Adhoc` injection is discarded with the
  process; nothing is written. `printDryRunPlan` returns an error
  only for missing `egress_secrets`/`oauth` values (see above).

### Output

One header line, then sections, each omitted when it has nothing
to show (except the always-shown core):

```
dry-run: VM "okd" (new adhoc) — nothing started, nothing written
sources: global ~/.config/microvm/config.yaml, project /home/lm/tmp/okd/microvm.yaml
would write: <state dir>/okd/spec.yaml
would create workspace: /home/lm/tmp/okd        (only with --create on a missing dir)
group: personal (from project defaults; profile: global groups.personal)
build: template:dev, group:personal, global, project
resolved: base=debian cpus=2 mem=2G/4G init=auto machine=... mem_mode=...
          shared=/home/lm/tmp/okd (shared_at_host, rw) mounts=... forwards=...
vpn: tailscale
  tailscale: login_server=https://… accept_routes=true exit_node=- advertise_routes=-
  TS_AUTHKEY: found in group:personal (value hidden)
egress: open
  allow: … (EgressEffectiveAllow)  deny: …  udp: false  via: -
session: command=dev mode=shell detach=false
  env: --env keys: FOO; env files: …; template env keys: …
```

- `group`: value from the merged VM; source is `--group` flag,
  project defaults, or global defaults (in that order); "profile:"
  is shown only when the name is defined in `Global.Groups`
  (guaranteed by the preceding `Merge` validation).
- `build`: `merged.BuildSteps` as `kind:name` in order, or
  `(none)`; `template:` is shown when `merged.Template` is set.
- `resolved`: core fields always (`base`, `cpus`, `mem`, `max_mem`,
  `init`, `shared`); optional fields (`from`, `image_url`,
  `machine`, `mem_mode`, `kernel`, `ephemeral`, `autostart`,
  `guest_sudo`, `idle_timeout`, `compose`, `gui`, SSH user/keys)
  only when set. Mounts render `host→to:mode`; forwards
  `host:guest/proto`. Zero SSH keys render as the default-key note
  (microvm global key + `~/.ssh/*.pub`, resolved at start).
- `vpn`: one line per kind in `merged.VPN` order.
  - tailscale: `login_server`, `accept_routes`, `exit_node`,
    `advertise_routes`, `advertise_exit_node` (`-` when unset),
    then the `TS_AUTHKEY` presence line from the helper below.
  - wg: `vpn_conf` path from `merged.VpnConf`.
  - openconnect: `server`, `user`, `protocol`, `iface`, `auth`,
    `authgroup`, `os`, `routes` from `merged.Gateway`.
  - ocserv: presence only (no client config exists).
  - `via:` (when set) is shown in the egress section with
    auth-key presence over scopes VM → group → global → env.
- `egress`: mode, effective allow (`EgressEffectiveAllow()`),
  deny, UDP flag, `host_services`; `egress_secrets` and `oauth`
  entries as name → hosts/secret name with presence
  (`found in <scope>` / `missing` — missing is the error case).
- `session`: command resolved exactly as the real run resolves
  it after `Start`: `--` args, then positional tokens, then the
  positional template's `command`, then `merged.Command`, else
  interactive shell. Plus mode (`shell`/`console`), `-d`,
  `--keep`/`--rm` notes, and env keys only.

### Helpers (in `cmd_run_dryrun.go`)

- `tsAuthkeySource(vm *config.VM) string` — first hit in
  `resolveTsAuthkey` order, then `$WS/tailscale-authkey`
  existence; returns a human label, never a value.
- `secretPresence(name string, vm *config.VM) (string, bool)` —
  VM → group → global store lookup, then host env; used for
  `egress_secrets`, `oauth`, and `via` auth keys.
- `dryRunCommand(e, posTemplate, command, merged) string` —
  mirrors the post-`Start` command resolution.
- `groupSource(e, flagSet) string` — flag / project defaults /
  global defaults label.

## Tests

- End-to-end via the existing `runRootCapture` harness:
  isolated HOME/XDG, global config with `groups.personal`
  (tailscale), project `microvm.yaml` with flat `group: personal`,
  `t.Chdir` into the project, `run --dry-run dev`:
  asserts group, build steps, tailscale values, TS_AUTHKEY
  "not found", exit 0, and **no `spec.yaml` created** under the
  state dir.
- `--dry-run` on an existing adhoc VM returns the
  only-for-new error and creates nothing.
- `--dry-run --group <unknown>` errors via the existing
  `checkGroupFlag` path.
- Unit: `tsAuthkeySource` — env fallback, secret-file (group
  scope) hit, and not-found cases; `secretPresence` missing case.
- `--create` on a missing workspace: plan notes "would create",
  directory is not created on disk.

## What's left to the builder

- Exact section wording/order and `-` placeholders (follow the
  sketch above; keep it scannable, not a YAML dump).
- Whether `resolved` shows `image_source`/`source` policy — include
  only if trivially available on the merged VM.
