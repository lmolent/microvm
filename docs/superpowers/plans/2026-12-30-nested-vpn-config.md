# Nested `vpn:` Config Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the `vpn:` list plus sibling `gateway:`/`tailscale:`/`vpn_conf:` blocks with one named `vpn:` mapping whose sub-blocks belong to exactly one VPN kind.

**Architecture:** `VPNConfig` in `internal/config/vpn.go` decodes a YAML mapping keyed by kind into typed specs (`GatewaySpec`, `TailscaleSpec`, `WGSpec`, empty `OCServSpec`), preserves a scalar shorthand (`vpn: none`, `vpn: tailscale`), and yields kinds in canonical stacking order. `Merge` derives the existing `VM` fields (`VPN`, `Gateway`, `Tailscale`, `VpnConf`) from it, so the engine is unchanged apart from dropping the `gateway.routes` → `advertise_routes` derivation.

**Tech Stack:** Go, gopkg.in/yaml.v3, existing config/merge/validate layers.

**Spec:** `docs/superpowers/specs/2026-12-30-nested-vpn-config-design.md`

## Global Constraints

- Canonical stacking/boot order: `openconnect`, `wg`, `tailscale`, `ocserv` — independent of document order.
- `ts_authkey:` stays top-level, deprecated, unchanged.
- Old top-level keys `gateway:`, `tailscale:`, `vpn_conf:` must error (not silently ignore), naming the new location.
- `tailscale.advertise_routes` must be explicit; derivation from `openconnect.routes` is deleted. Validation: every advertised prefix must be contained in `openconnect.routes` when both are present.
- `vpn: none` (scalar) still means no VPN; a single-kind scalar (`vpn: tailscale`) still works as shorthand.
- `ocserv:` takes no fields; presence only.

## Review Focus

- A `vpn:` mapping with an unknown key must error, not be ignored (Task 1).
- `vpn: {}` (empty mapping) and `vpn: none` both mean no VPN (Task 1).
- `advertise_routes` outside `openconnect.routes` must fail validation, including when `openconnect` is absent (Task 2).
- Templates/`defaults:` carrying `vpn:` must merge with replace semantics like today (Task 2).
- `microvm run --vpn` / `--wg-conf` must produce the nested form (Task 3).
- Project configs carrying nested `vpn.openconnect` / `vpn.wg` must be sanitized like the old `gateway:`/`vpn_conf:` (Task 2).

---

### Task 1: `VPNConfig` type and YAML decoding

**Files:**
- Modify: `internal/config/vpn.go` (replace `VPNList`)
- Modify: `internal/config/types.go` (`Spec.VPN` type)
- Test: `internal/config/vpn_test.go` (rewrite)

**Interfaces:**
- Produces: `type VPNConfig struct { OpenConnect *GatewaySpec \`yaml:"openconnect"\`; Tailscale *TailscaleSpec \`yaml:"tailscale"\`; WG *WGSpec \`yaml:"wg"\`; OCServ *OCServSpec \`yaml:"ocserv"\` }`, `type WGSpec struct { VpnConf *string \`yaml:"vpn_conf"\` }`, `type OCServSpec struct{}`.
- `func (v *VPNConfig) UnmarshalYAML(n *yaml.Node) error`, `func (v VPNConfig) MarshalYAML() (any, error)`, `func (v VPNConfig) Kinds() []string`, `func (v VPNConfig) Has(string) bool`, `func (v VPNConfig) String() string`, `func (v VPNConfig) Empty() bool`, `func VPNConfigForKind(kind string) *VPNConfig`.

- [ ] **Step 1: Write the failing tests**

Rewrite `TestVPNListUnmarshal` as `TestVPNConfigUnmarshal` covering: mapping with `openconnect` + `tailscale` (fields decoded, `Kinds()` canonical order regardless of document order), `vpn: none` → empty, `vpn: tailscale` scalar → only Tailscale present, `wg` with `vpn_conf`, `ocserv: {}` present, unknown key → error, empty mapping → empty. Add `TestVPNConfigMarshalRoundTrip`: marshal a config with openconnect+tailscale, unmarshal again, kinds and fields equal.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/config/ -run TestVPNConfig -v`
Expected: FAIL — `VPNConfig` undefined.

- [ ] **Step 3: Implement `VPNConfig`**

Decode the mapping node by key into the four typed specs (unknown key → error `vpn: unknown kind %q (openconnect|wg|tailscale|ocserv)`). Scalar: `"none"` → empty config; a known kind → that spec as empty struct; anything else → error. `Kinds()` walks the canonical order. `MarshalYAML` emits a mapping of present kinds in canonical order (`none` scalar when empty).

- [ ] **Step 4: Run tests**

Run: `go test ./internal/config/ -run TestVPNConfig -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/config/vpn.go internal/config/types.go internal/config/vpn_test.go
git commit -m "feat(config): nested VPNConfig type for vpn: mapping"
```

### Task 2: Merge, validate and sanitize on the nested form

**Files:**
- Modify: `internal/config/types.go` (remove `Spec.Tailscale`, `Spec.VpnConf`, `Spec.Gateway`)
- Modify: `internal/config/merge.go` (derive `VM.Gateway`/`VM.Tailscale`/`VM.VpnConf` from `spec.VPN`; `mergeSpec` copies `VPN` only)
- Modify: `internal/config/validate.go` (advertise ⊆ routes; old keys already rejected at decode)
- Modify: `internal/config/load.go` (`specKeys()` removes `gateway`/`tailscale`/`vpn_conf`; drop the two vpn warning loops)
- Modify: `internal/config/sanitize.go` (drop `vpn.openconnect` and `vpn.wg` from project files)
- Test: `internal/config/vpn_test.go`, `internal/config/config_template_test.go`

**Interfaces:**
- Consumes: `VPNConfig` from Task 1.
- Produces: `VM.VPN []string` (canonical kinds), `VM.Gateway *GatewaySpec`, `VM.Tailscale *TailscaleSpec`, `VM.VpnConf string` — unchanged shapes for the engine.

- [ ] **Step 1: Write the failing tests**

In `vpn_test.go`: `TestMergeNestedVPN` — a VM with nested `openconnect`+`tailscale` merges to `VM.VPN == [openconnect tailscale]`, `VM.Gateway.Server` and `VM.Tailscale.LoginServer` set. `TestValidateAdvertiseSubset` — advertised prefix outside `openconnect.routes` → error; advertised with no `openconnect` block → error; subset → OK. `TestOldVPNKeysRejected` — `gateway:`, `tailscale:`, `vpn_conf:` top-level → `Merge` error.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/config/ -run 'TestMergeNestedVPN|TestValidateAdvertiseSubset|TestOldVPNKeysRejected' -v`
Expected: FAIL (compile errors on removed fields / missing behavior).

- [ ] **Step 3: Implement**

Remove the three `Spec` fields; in `Merge`, after `validate`, set
`vm.Gateway = spec.VPN.OpenConnect`, `vm.Tailscale = spec.VPN.Tailscale`,
`vm.VpnConf` from `spec.VPN.WG.VpnConf`, `vm.VPN = spec.VPN.Kinds()`
(replace `spec.VPN.Active()`). `mergeSpec` keeps only the `VPN` copy.
`validate` adds the advertise ⊆ routes check. `sanitizeProjectFile`'s
`drop` clears `spec.VPN.OpenConnect` and `spec.VPN.WG` with warnings
`vpn.openconnect` / `vpn.wg` (host-facing); `ts_authkey` handling stays.
Update `specKeys()` and remove the vpn warning loops in `load.go`.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/config/`
Expected: PASS. Fix any remaining references (e.g. `config_template_test.go` host-facing field checks now use `spec.VPN.WG`).

- [ ] **Step 5: Commit**

```bash
git add internal/config/
git commit -m "feat(config): nested vpn: blocks, drop sibling gateway/tailscale/vpn_conf"
```

### Task 3: Engine, CLI and templates on the nested form

**Files:**
- Modify: `internal/vm/engine_start.go` (delete `gatewayTailscaleSpec`; use `vm.Tailscale` directly)
- Modify: `cmd/microvm/cmd_run.go` (`--vpn` / `--wg-conf` build a `VPNConfig`)
- Modify: `cmd/microvm/cmd_template.go` (`put("vpn", ...)` uses `VPNConfig.String()`)
- Modify: `internal/config/egress.go` (conflict message uses kinds)
- Test: `internal/vm/engine_test.go` (remove `TestGatewayTailscaleSpecDerivesRoutes`, add `TestGatewayTailscaleFlagsExplicit` asserting `TailscaleFlags` passes `advertise_routes` through)

- [ ] **Step 1: Write the failing test**

`TestGatewayTailscaleFlagsExplicit`: `gatewayTailscaleSpec` must not
exist — assert `TailscaleFlags()` on a spec with
`AdvertiseRoutes: [203.0.113.0/24]` includes
`--advertise-routes=203.0.113.0/24`, and a spec without it produces no
advertise flag.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/vm/ -run TestGatewayTailscaleFlagsExplicit -v`
Expected: FAIL — test references removed helper or flag missing.

- [ ] **Step 3: Implement**

Delete `gatewayTailscaleSpec` and its staging call site (use
`vm.Tailscale.TailscaleFlags()` directly). `cmd_run`: replace
`&config.VPNList{rf.vpn}` with `config.VPNConfigForKind(rf.vpn)` and
set `cfg.WG = &config.WGSpec{VpnConf: strPtr(rf.wgConf)}` when
`--wg-conf` is given (error when `--wg-conf` is used without
`--vpn wg`). `cmd_template` `put("vpn", ...)` switches to the
`VPNConfig` rendering.

- [ ] **Step 4: Run tests**

Run: `go test ./... && go vet ./...`
Expected: all green.

- [ ] **Step 5: Commit**

```bash
git add internal/vm/ cmd/microvm/ internal/config/egress.go
git commit -m "feat(vm): engine and CLI on nested vpn: form"
```

### Task 4: Migrate configs and verify end to end

**Files:**
- Modify: `scripts/e2e-gateway.sh` (temp config uses nested `vpn:`)
- Modify: `~/.config/microvm/gateway-osk.yaml`, `~/.config/microvm/test-gw.yaml` (outside git; migrate in place)
- Modify: `internal/vm/engine_test.go` (`TestGatewayConnectScript` fixture keeps using `GatewaySpec` directly — unchanged)

- [ ] **Step 1: Migrate the E2E temp config**

Rewrite the three VMs in `scripts/e2e-gateway.sh`: `ocserv-srv`
`vpn: { ocserv: {} }`; `osk-gw` `vpn: { openconnect: {...}, tailscale: { login_server, accept_routes: false, advertise_routes: [203.0.113.0/24] } }`;
`gwtest` `vpn: { tailscale: { login_server, accept_routes: true } }`.
The pin-injection python step inserts under `openconnect:` instead of
before `routes:`.

- [ ] **Step 2: Run the gateway E2E**

Run: `scripts/e2e-gateway.sh`
Expected: `E2E GATEWAY PASS` (DTLS may warn, CSTP + forwarding must pass).

- [ ] **Step 3: Migrate local configs**

Rewrite `~/.config/microvm/gateway-osk.yaml` and
`~/.config/microvm/test-gw.yaml` into nested form (explicit
`advertise_routes` on osk-gw, matching `openconnect.routes`).
Verify: `microvm --config ~/.config/microvm/gateway-osk.yaml check`
and `... test-gw.yaml check` pass, and `microvm ls` shows both VMs.

- [ ] **Step 4: Run the full verification**

Run: `go test ./... && go vet ./... && gofmt -l . && scripts/e2e.sh && scripts/e2e-egress.sh && scripts/e2e-gateway.sh`
Expected: all green / PASS (warm cache).

- [ ] **Step 5: Commit**

```bash
git add scripts/e2e-gateway.sh
git commit -m "test(gateway): migrate E2E config to nested vpn:"
```
