# Nested `vpn:` config: per-VPN named sub-blocks

## Intent

Today a VM declares `vpn: [openconnect, tailscale]` and its parameters
live in sibling blocks (`gateway:`, `tailscale:`, `vpn_conf:`) with no
visible link between the list and the blocks, and `tailscale`
advertised routes were silently derived from `gateway.routes`. The
config should be self-explanatory: each VPN's parameters under its own
name, no hidden derivation.

## Current state

- `vpn:` is a list of recipe kinds; order only controls recipe
  stacking (`StackVPN` in `engine_start.go`) and boot order
  (`microvm-net-start.sh`). It carries no priority/exit meaning.
- `gateway:` → openconnect, `tailscale:` → tailscale, `vpn_conf:` →
  wg, `ts_authkey:` → tailscale (deprecated; secret store is the way).
- `gatewayTailscaleSpec` derives `tailscale.advertise_routes` from
  `gateway.routes` when the former is empty.

## New form

`vpn:` becomes a mapping keyed by VPN kind:

```yaml
vpn:
  openconnect:
    protocol: anyconnect
    iface: osk0
    server: vpn03.orange.sk
    user: osk02597
    authgroup: ORANGE-VPN-INTERNAL
    auth: otp
    reconnect_timeout: 7200
    force_dpd: true
    password_stdin: false
    servercert_pins: [...]
    routes: [10.0.0.0/8, 85.237.225.0/24]   # split-include: into tunnel
  tailscale:
    login_server: http://192.168.2.155:8080
    accept_routes: true
    advertise_routes: [10.0.0.0/8, 85.237.225.0/24]  # to the tailnet
    exit_node: ""
    advertise_exit_node: false
    tags: []
  wg:
    vpn_conf: ~/vpn.conf
  ocserv: {}   # server side: no client config
```

- `openconnect` fields = today's `GatewaySpec` (all of them, same
  yaml names). `tailscale` fields = today's `TailscaleSpec`.
  `wg` takes `vpn_conf`. `ocserv` takes no fields (server setup is
  external; the E2E script configures it over SSH).
- Stacking/boot order is canonical, not document order:
  `openconnect`, `wg`, `tailscale`, `ocserv`. `vm.VPN` is derived
  from the present keys in that order. (Tools do not interact; order
  only affects image layers and boot sequence.)
- `ts_authkey:` stays top-level and deprecated, unchanged — the
  secret store is the supported path.
- `gateway:`, `tailscale:`, `vpn_conf:` top-level keys are removed.
  Parsing them produces a clear error naming the new location.
- `advertise_routes` derivation is removed: `tailscale.advertise_routes`
  must be explicit. Validation: when both `openconnect.routes` and
  `tailscale.advertise_routes` are present, every advertised prefix
  must be contained in `openconnect.routes` (a subnet router must not
  announce prefixes the tunnel cannot reach).

## Impact

- `internal/config/types.go`: `VPNList` replaced by an ordered
  `VPNConfig` type decoded from the mapping; `Spec.Gateway`,
  `Spec.Tailscale`, `Spec.VpnConf` removed (fields live on the nested
  specs); `VM.Gateway`/`VM.Tailscale`/`VM.VpnConf` populated in
  `Merge` from the nested specs.
- `internal/config/validate.go` / `load.go`: unknown-kind errors,
  old-key errors, advertise ⊆ routes check; `specKeys()` updated.
- `internal/vm/engine_start.go`: `gatewayTailscaleSpec` deleted;
  staging uses `vm.Tailscale` as-is; `vm.VPN` derived in canonical
  order. `gatewayConnectScript`/`gatewayVPNCScript` unchanged.
- Local configs migrated: `~/.config/microvm/gateway-osk.yaml`,
  `~/.config/microvm/test-gw.yaml`, `scripts/e2e-gateway.sh`
  temp config.
- Tests: nested parsing, canonical order, old-key error,
  advertise ⊆ routes validation, `vpn: [ocserv]` still works.

## Non-goals

- No new VPN kinds, no exit-node UX changes, no `ts_authkey` removal.
- `vpn: none` (single scalar) still means no VPN.
