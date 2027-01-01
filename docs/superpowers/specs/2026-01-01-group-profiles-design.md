# Group profiles: groups carry VPN + egress settings

## Intent and why

`--group` today only shares secrets and sets session identity
(`SANDBOX_GROUP`, window title). Starting a customer VM still
needs `--vpn tailscale --egress open` plus a login server and a
key hunted down by hand, and the workspace `tailscale-authkey`
file people reach for is unsafe (shared, committable). A group
should be a reusable run profile: `microvm run --group
zakaznik1 .` picks the VPN, the egress policy, and the right
auth key — the same way it already picks the right secrets.

## Goals

- A `groups:` section in the global config defines named
  profiles (`Spec`): `egress`, `vpn` (incl. `login_server`),
  and any other VM fields (base, cpus, template, …).
- `microvm run --group <name>` applies the group profile as the
  adhoc base (built-in defaults → global `defaults` → group
  profile → CLI flags). Explicit CLI flags win over the group.
- Group profiles are global-only, like `profiles:`: project
  configs may not define `groups:` (sanitize strips them with a
  warning).
- Auth keys resolve from the secret store at boot in scope
  order — group scope first, then VM scope, then global
  (`TS_AUTHKEY`) — and are staged as `hostvpn/ts-authkey`
  (mode 0600, private share), replacing the workspace-file and
  deprecated config-field paths as the primary mechanism.
- A global default `vpn.tailscale.login_server` (via
  `defaults.vpn.tailscale`) applies to every tailscale VM; a
  group profile's `vpn.tailscale.login_server` overrides it.
- Host-forward port collisions no longer fail the start: a
  QEMU hostfwd bind failure re-allocates a port and retries
  the launch (max 3 attempts).

## Non-goals / anti-goals

- No rename of `group` to `tag`, no new secret scope, no
  `--tag` flag. Existing `group:` config, `--group`, and
  `secret set --group` keep working unchanged.
- No secret *values* in config (keys stay in the secret store).
- Anti-goal: staging auth keys into the shared workspace
  (virtiofs/9p mount) at any point. The `ts-authkey` file goes
  only into the private `hostvpn` share.
- Anti-goal: changing `via:` broker key resolution (it already
  uses vm/group/global scopes correctly).
- Groups do not override a config-defined VM: `--group` applies
  to new adhoc VMs only; using it with a config-defined VM is
  an error, not a silent merge.

## Constraints

- `groups:` is global-only (host-facing: VPN and egress policy
  must not be smuggled in by a project config).
- Key resolution happens in `stageMounts` before launch;
  resolution order is group → VM → global for `TS_AUTHKEY`.
  The deprecated config `ts_authkey` field stays as a fallback
  (with a deprecation warning at config load), and the
  workspace `tailscale-authkey` file remains a last-resort
  fallback (documented as unsafe).
- When no key resolves, the VM boots with interactive login
  as today (no error).
- Port retry must release the failed port's claim before
  re-allocating, and must update `w.sshPort` and the SSH
  forward in `w.forwards`; the final `State.SSHPort` reflects
  the port that actually bound.

## Approaches

- **1. `groups:` Spec profiles, global-only (picked).** Group
  becomes a named profile merged as the adhoc base; secrets
  keep using the existing group scope. Reuses template/merge
  machinery, no new secret scope, no rename.
- **2. Separate `tags:` profiles + tag secret scope.** A
  parallel system next to groups. Rejected by the user:
  duplicate functionality, two naming schemes for the same
  idea.
- **3. No profile; flags only.** `--group` stays a secret
  label; VPN/egress are always passed by flag. Rejected: does
  not satisfy "the VM figures out it needs tailscale + open
  policy".

## Design

### Group profiles

Global config gains:

```yaml
groups:
  zakaznik1:
    egress: open
    vpn:
      tailscale:
        login_server: http://192.168.2.155:8080
    base: debian
    cpus: 2
```

`groups:` is a `map[string]Spec` on `File`, global-only.
`sanitizeProjectFile` drops project `groups:` with a warning
(mirroring `profiles`). Merge order for an adhoc `--group`
run: built-in defaults → global `defaults` → group spec → CLI
flags. Only `group:` (and other explicitly-set flag fields)
is persisted into the adhoc `spec.yaml` — the group profile
is re-applied by `Merge` on every start/reconnect, so edits
to the global `groups:` section take effect without a
rebuild, and append-merge fields are never double-applied
because the profile is never baked into the stored spec.
The project config file stays the visible `microvm.yaml`
(discoverable, like `docker-compose.yml`); hiding it as
`.microvm.yaml` would break every existing project config
and the e2e/real scripts, and secrets do not belong in it
anyway (they live in the secret store).

**VPN merging is per-kind, field-wise.** Today `mergeSpec`
replaces the whole `VPNConfig`, so any later layer setting
*any* VPN wipes earlier kinds. Group profiles need
`defaults.vpn.tailscale.login_server` to survive a group
that sets only `vpn.wg`, and `--vpn tailscale` to preserve
the group's `login_server`. `mergeSpec` therefore merges
`VPNConfig` kind by kind (each kind's fields merge
field-wise, not whole-struct replace), and `--vpn <kind>`
sets that kind while preserving the others. `--vpn none`
clears all kinds. This also fixes the same hazard for
templates, which use `mergeSpec`.

**`egress` and `vpn` are a network pair.** If the user
passes `--egress` or `--vpn` explicitly, the group's
`egress`/`vpn` fields are ignored entirely (flags replace
the pair), then normal validation applies — so
`--group zakaznik1 --egress balanced` drops the group's
VPN and validates cleanly, while `--egress balanced
--vpn tailscale` together is still an error.

### `run --group`

- `--group <name>` with an unknown name → error listing the
  available groups (from the global config only), checked
  upfront before any VM selection.
- `--group` with a VM that exists in config → error
  (`--group` applies to new adhoc VMs only).
- `--group` on an existing adhoc VM → warn and ignore, like
  other flags on reconnect (the persisted `spec.yaml` already
  carries the merged group fields).
- `--group` without `--name`: the sandbox name defaults to
  `<group>-<basename>` as today (`defaultVMName` already does
  this); `--name` still wins when given.
- `--group` and `--vpn`/`--egress` flags together: explicit
  flags win over the group profile (e.g. `--group zakaznik1
  --egress balanced` overrides the group's `open`).

### Flat and nested project configs

Group selection must work in both project config shapes:

- Nested (`vms:`): `group: zakaznik1` on a VM spec, or
  `defaults.group`.
- Flat (top-level fields, no `defaults:` wrapper): top-level
  `group: zakaznik1` decodes into `Defaults.Group` today, so
  it selects the group profile the same way.

To cover both, group-profile application happens in `Merge`
(after global + project `defaults` are merged, before the VM
spec), not only in the `--group` flag path: whenever the
merged VM carries a `Group`, the group's profile Spec is
merged underneath the VM spec. A group name that is not in
the global config is an error at `Merge` time, for both
shapes.

### Visibility in `microvm ls`

`microvm ls` (text and JSON/YAML) must show each VM's group:
a `GROUP` column in text output and a `group` field in
structured output, empty when the VM has no group. This is
the discoverability counterpart of the profile: users can
see which profile a running VM came from.

### Auth-key resolution at boot

In `stageMounts`, for `vpn: tailscale` VMs, resolve the auth
key in order:

1. secret store, scopes: group (when the VM has a group),
   then VM, then global — name `TS_AUTHKEY`;
2. host environment `TS_AUTHKEY` (explicit operator intent);
3. deprecated config `ts_authkey` field (fallback);
4. workspace `tailscale-authkey` file — left as the
   guest-side fallback in `microvm-net-start.sh` (it reads
   `$WS/tailscale-authkey` when no staged key exists); the
   host never copies it into the private share.

The first hit is staged as `hostvpn/ts-authkey` (0600), and
`ts-flags` is rendered from the merged `vpn.tailscale` spec
(existing behaviour). The current code stages only when
`vm.TsAuthkey != "" || vm.Tailscale != nil`; the resolution
above runs for every `vpn: tailscale` VM regardless, and an
empty `hostvpn` share is not created when neither a key nor
flags resolve (interactive login as today).

`injectTsAuthkey` (which pre-fills `spec.TsAuthkey` from the
secret store before `Start`) is removed for the guest-login
path: `stageMounts` resolution is the single source, in
group → VM → global order. (`resolveViaAuthKey` for `via:`
broker nodes keeps its own VM → group → global → env order
and is untouched.)

### Port allocation: bind-and-hold reservation

Auto-allocated SSH ports are reserved by binding a real
listener on `127.0.0.1:0` (kernel picks a free port) and
holding it until QEMU has launched; the holder is closed
right after `qemu.Run` returns. This removes the race
between `allocLockedPort`'s claim and QEMU's hostfwd bind
that caused "Could not set up host forwarding rule" failures,
with no error-text matching and no retry loop. The
`.alloc/ports` claim file is still written (for `ls` and
concurrent-start bookkeeping) but the bound listener is the
actual reservation. Fixed `ssh.port` keeps the existing
`portFree` check in `stageMounts` (it binds immediately, so
no window exists). Broker VMs are unaffected: the broker
binds the SSH port in `setupNetwork` before launch, and the
reservation applies to the slirp path only (`EgressSock ==
""`); for broker VMs the holder is unnecessary because the
broker itself holds the bind.

## Left to the builder

- Exact CLI error text for unknown group / `--group` on a
  config VM.
- Whether group profiles also apply to `run --name <existing
  adhoc>` reconnects (no: reconnect uses the persisted
  `spec.yaml`, which already carries the merged group fields).

## Verification

`go vet ./...`, `go test -count=1 ./...`,
`go test -race -count=1 ./internal/egress/ ./internal/vm/ ./internal/config/ ./internal/secrets/`,
`bash scripts/real-local.sh`, `bash scripts/real-headscale.sh`,
`bash scripts/real-egress.sh`, plus a live `--group` run
against a local headscale instance joining with the
group-scoped key.
