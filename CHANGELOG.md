# Changelog

All notable changes to microvm are documented in this file.
The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html)
(0.x: minor bumps may include breaking CLI changes).

## [0.2.0] - 2027-01-02

### Added

- **k3s preset** (`use: [k3s]`): single-node Kubernetes on the
  busybox-init Debian base — no systemd. `k3s server` is autostarted
  by init (backgrounded, never gates `MICROVM_READY`); API forwarded
  on `127.0.0.1:6443`. Preseed apps with `k3s_manifests:` — YAML
  files from the workspace are staged into k3s's own
  `/var/lib/rancher/k3s/server/manifests` dir at boot and applied by
  k3s as AddOns (no `kubectl` call). Prebuild with
  `microvm template build k3s`. `LoadBalancer` services stay
  `Pending` (`--disable=servicelb`); use `forwards:` instead.
- **Docker Compose preset** (`use: [compose]`): Docker Engine +
  official compose plugin inside the guest; init autostarts
  `dockerd` and runs `docker compose up -d` for the `compose:` file.
- **Egress broker** (host-side, `egress: balanced|deny`): Fake-IP DNS,
  policy allow/deny, selective TLS MITM, secret pipes/placeholders,
  audit log (`microvm egress log`), upstream `HTTPS_PROXY` support,
  `host_services`, per-VM `egress_allow`/`egress_deny`, `egress check`.
- **Gateway routing**: `via:` / `egress_routes:` through a gateway VM
  (`microvm-gateway-proxy` SOCKS5), Tailscale subnet-router gateways,
  `gw` login/connect helpers, `microvm status` VPN health via QEMU
  guest agent.
- **Groups**: `microvm group add/ls/show/rm`, group-scoped secrets
  and profiles (`profiles:`), `--group` on `run`.
- **CLI**: `run --dry-run`, `config check`, snapshot subcommands,
  `exec --keep`, `microvm patch` (merge-patch, incl. RFC 7396 mounts
  and `mode: seed`), `--keep` / `idle_timeout` watchdog,
  filtered SSH agent proxy (`ssh_agent_keys`), `slirp_subnet:` per VM,
  nested `vpn:` mapping (openconnect/wg/tailscale/ocserv) and a
  built-in `ocserv` recipe.
- **Presets**: `claude` and `codex` (with `egress: balanced`);
  global microvm-managed SSH key by default.
- Kernel: container support built in (namespaces, cgroups v2,
  overlayfs, bridge, BPF, VXLAN, CFS bandwidth, netfilter xt
  matches) — required by k3s/Podman inside guests.

### Changed

- `run` is the single entry point: `attach`/`start`/`shell`/`create`
  are removed; `ls`/`stop`/`rm` are parent-list style.
- `run --dry-run` no longer claims unapplied group profiles and
  requires a `via` auth key.
- Default preset uses `egress: balanced` for `opencode`/`agy`.
- Per-VM slirp subnets are derived from `172.16.0.0/12` (was
  `192.168/16`), avoiding gateway-prefix collisions.

### Fixed

- Port reservation is released right before `qemu.Run` (a holder
  blocked the `hostfwd` bind).
- Guest hostname follows the VM name (`microvm.name=` + kernel
  `hostname=`).
- `run` persists the group inherited from defaults in ad-hoc specs;
  shared template steps are reused and pruned correctly.
- Tailscale log upload disabled in guest and broker.
- Guest kernel: netfilter/nftables built in (Tailscale router
  config), VXLAN/CFS bandwidth/xt matches for k3s (see Added).
- Egress broker: TCP window scaling, SYN sequencing, SNI parsing,
  stream framing, ingress key/seq/establishment.

## [0.1.3] - 2026-12-29

- Makefile: `BIN_VERSION` (release builds get the tag version).

## [0.1.2] - 2026-12-29

- See GitHub Releases for details.

## [0.1.1] - 2026-12-29

- See GitHub Releases for details.

## [0.1.0] - 2026-12-29

- First release: QEMU/KVM microVMs from Debian/Ubuntu/Alpine
  templates, custom LTS guest kernel, virtiofs workspaces, SSH/serial
  access.
