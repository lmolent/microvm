# `microvm group` CLI — design

## Intent

Group profiles (`groups:` in the global config, added in the
`group-profiles` work) can only be edited by hand-editing YAML today.
`microvm config` has `init`/`example`/`check` only, and even
`config example` does not document `groups:`. Add a `microvm group`
command so the host owner can create/update/list/remove group
profiles without opening the config file. Scope: Tailscale + egress
+ `via:` only (the network pair a group profile carries).

## Goals

- `microvm group add NAME [--login-server URL] [--accept-routes]
  [--egress open|balanced|deny|learn] [--via headscale:<gateway>]`
  — upsert a group profile in the global config.
- `microvm group ls` (bare `microvm group` too), `microvm group show
  NAME`, `microvm group rm NAME`.
- Writing preserves the rest of the global config file: comments,
  key order, flat style, other sections. Only the touched keys
  change.
- Invalid combinations are rejected before writing:
  `--via` with `--login-server`/`--accept-routes` (VPN + broker
  egress conflict); `--via` with `--egress open` (via requires a
  broker); `--egress` outside the four modes; empty group name.
- Writes are atomic (temp file + rename, mode 0600) and the edited
  document is re-parsed before writing, so a broken file is never
  produced.

## Non-goals / anti-goals

- No other Spec fields (cpus, mem, mounts, wg/openconnect, …) —
  those stay hand-edited YAML. `add` on an existing group preserves
  any hand-added fields in that group.
- No secret handling: `TS_AUTHKEY` stays in
  `microvm secret set --group …` (stdin-only, keyring). `group`
  never accepts or prints key material.
- No project-config writes: groups are global-only by design
  (`sanitizeProjectFile`); `group` commands target the global file
  (or `$MICROVM_CONFIG` when set via `--config`).
- No `group` edit of other sections (`defaults:`, `vms:`,
  `templates:`).

## Constraints (from recon)

- The global config is never written back today (`config init`
  creates; `SaveVMState` writes only adhoc `spec.yaml`). A
  struct load + re-marshal would destroy comments/order and break
  flat configs — ruled out.
- `via:` is `*string` (`headscale:<gateway>`), requires egress
  `balanced|deny|learn` (`internal/config/egress.go`); VPN kinds
  conflict with non-`open` egress. `TailscaleSpec` fields are
  `login_server`, `accept_routes`, `exit_node`,
  `advertise_routes`, `advertise_exit_node` — only the first two
  are in scope.
- `Load()` sets `MICROVM_CONFIG` (from `--config`) as the sole
  config; otherwise `paths.GlobalConfig()`. Write target must be
  the same file `Load` would read (`Loaded.Global.Path`, else
  `paths.GlobalConfig()`).

## Approaches considered

1. **Surgical `yaml.Node` edit (chosen).** Parse the file into a
   node tree, find/insert `groups:` → `NAME`, set/replace only the
   touched keys, marshal back. Preserves comments and everything
   untouched; upsert merges into an existing group node instead of
   replacing it.
2. **Load `File` struct, mutate, re-marshal.** Simple, but destroys
   comments, key order, and flat-config shape.
3. **Textual append/insert.** Fragile with existing `groups:`,
   nested mappings, and comments.

## Decided behaviour

- `add` is an upsert: flags given are set; flags not given leave
  existing values alone. `--accept-routes` is a bool flag (set
  `true` when passed; no `--no-accept-routes` in v1).
- If `--via` is given and `--egress` is not, store `via:` only
  (egress is then validated at VM `Merge` time, like hand-written
  config). If both are given, both are stored.
- `ls`/`show` read through `config.Load` (global only; project
  `groups:` are sanitized away) and support `-o text|json|yaml`
  via the existing `printStructured`/`addOutputFlags` helpers,
  mirroring `template list`.
- `rm` removes the group entry; when the last entry goes, the
  `groups:` key itself is removed. `rm`/`show` of an unknown group
  is an error naming the available groups.
- `add` with no flags at all is an error (nothing to set).

## Left to the builder

- Exact node helpers for find-or-create mapping entry / set scalar.
- Test fixtures: isolated `XDG_CONFIG_HOME` + `--config`-style
  temp files, like the existing `group_cli_test.go` helpers.
- Whether `group ls` shows `via`/`egress`/`login_server` columns
  or a summary string — builder's call, keep text output one line
  per group.
