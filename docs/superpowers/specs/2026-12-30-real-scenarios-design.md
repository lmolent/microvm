# Real test scenarios: 10 local + 10 headscale/via/gateway

## Intent and why

The QGA `microvm status` and via/egress features landed with unit and
fake-server tests, but no live-guest coverage: cached images predated
`qemu-guest-agent`, and the only live suite (`scripts/real-tests.sh`)
boots one default-preset VM. This design adds 20 live scenarios that
boot real VMs from the rebuilt images and exercise the configuration
surface end to end, so regressions in QGA wiring, `via` routing,
gateway health, and config handling are caught by booting, not by
reading code.

## Goals

- 10 local scenarios (`scripts/real-local.sh`) using the `shell` and
  `opencode` templates, hermetically isolated from the operator's
  config and SSH keys; the opencode scenario runs a short
  `opencode run -m opencode/big-pickle` in the guest.
- 10 headscale/via/gateway scenarios (`scripts/real-headscale.sh`)
  against a private, isolated Headscale instance, covering tailscale
  join, QGA VPN status, `via`, `egress_routes`, deny-wins, gateway
  health/`ls`, stale peers, and rx/tx activity.
- Every scenario boots a real VM, asserts observable behaviour
  (guest output, `status`/`ls` output, HTTP markers, file state),
  and leaves no VM, headscale, or temp state behind on exit.
- Failures are reported per scenario (`ok`/`FAIL - <scenario>`) with
  the suite exiting non-zero if any scenario fails; a failing
  scenario does not abort the remaining scenarios.

## Non-goals / anti-goals

- Not a replacement for `scripts/e2e-gateway.sh` (ocserv customer-VPN
  tunnel, `gw login`, route approval) or `scripts/e2e-tags.sh`
  (Headscale tags/grants steering). The headscale suite uses
  slirp-host and gateway targets to exercise tsnet → SOCKS5 → guest
  connect without a customer-VPN tunnel; a real tunnel is already
  covered elsewhere.
- Not a CI gate on GitHub-hosted runners (no KVM). Suites run locally
  or on a self-hosted KVM runner, like `real-tests.sh`.
- Not a test of the operator's real config, keys, or auth: suites
  never read `$HOME/.config/microvm`, never reuse `~/.ssh/*.pub`,
  and never mount host agent config (`~/.config/opencode`, etc.).
- Anti-goal: no scenario may pass by asserting only that a command
  exited 0 when the behaviour under test is observable (markers,
  `status` fields, file presence). Anti-goal: suites must not kill
  any process they did not start (in particular, no global
  `pkill headscale` — the existing `headscale-local.sh start` does
  this and is therefore not reused for the suite instance).

## Constraints

- KVM + QEMU present; `headscale` and `tailscale` binaries on PATH
  for the headscale suite only.
- Guest images are source-hash keyed (`SourceHash` covers the
  generated `Containerfile`, `provision.sh`, `init`,
  `microvm-net-start`, `udhcpc-default.script`, `options`, and
  `ssh-keys.txt` — not `provision.sh` alone, so the suite cannot
  cheaply recompute it). The suites therefore preflight by
  invoking `scripts/build-image.sh` for each template they need
  (debian+ubuntu+alpine for the local suite, debian for the
  headscale suite); a cache hit is a fast no-op and a stale image
  is rebuilt automatically. `XDG_CACHE_HOME` is captured from the
  real `$HOME/.cache` **before** `HOME` is redirected, so the
  build and all boots use the real kernel/image cache.
- Every VM gets a QEMU user-net `net=172.<16..31>.<n>.0/24` subnet
  (`slirpCIDR`, hash-derived, or the `slirp_subnet:` override);
  the slirp host address is the subnet base **+ 2**. `10.0.2.2`
  is not reachable from any guest. Gateway VMs therefore pin
  distinct `slirp_subnet`s (see Headscale suite).
- `opencode` preset sets `egress: balanced`, whose allow list does
  not include `opencode.ai`. The opencode scenario therefore runs
  with explicit `--allow opencode.ai --allow '*.opencode.ai'`
  (builder to confirm the model's endpoint from a first live run;
  if the endpoint differs, extend the allow list and record it).
- `big-pickle` is a free OpenCode model; the scenario assumes no
  auth is needed. If `opencode run` demands auth, that is a finding
  to report, not to paper over with a seeded `auth.json`.
- Sequential boots: one VM at a time per suite (plus the gateway
  VMs the headscale scenarios inherently need running). Parallel
  suites are out of scope.
- Previous uncommitted fixes (gateway-proxy packaging, `DNSAllowed`
  deny, `gatewayAddrFor` ctx, etc.) are part of the tree under test;
  suites run against the working tree via `make build`.

## Approaches

- **A. One `scripts/real-scenarios.sh` with all 20.** Single harness
  and one shared headscale, but the local half cannot run without
  the `headscale` binary, and one ~700-line file mixes two concerns.
- **B. Extend `scripts/real-tests.sh` in place.** No new surface,
  but mixes local and headscale scenarios and grows the existing
  file into a monolith.
- **C. `scripts/real-common.sh` harness + `scripts/real-local.sh`
  (10) + `scripts/real-headscale.sh` (10).** Each half runs
  independently; the headscale gate applies only to the second.
  **Picked (user, 2026-12-30).** The split matches the requested
  10+10 division; the shared harness keeps isolation, waiting, and
  reporting identical.

## Design

### Harness (`scripts/real-common.sh`, sourced)

- Preflight: `/dev/kvm`, `qemu-system-x86_64`, `python3`, and
  `make build` (both `microvm` and `gateway-proxy`). Headscale
  suite additionally requires `headscale` and `tailscale`.
- Isolation: capture `REAL_CACHE="$HOME/.cache"` and
  `export XDG_CACHE_HOME="$REAL_CACHE"` first, then
  `WORK=$(mktemp -d /tmp/microvm-real-*.XXXXXX)`,
  `export HOME="$WORK/home"`, `XDG_CONFIG_HOME="$WORK/config"`,
  `XDG_STATE_HOME="$WORK/state"` (kernel/image cache reuse under
  the fake home). Fresh ed25519 keypair in
  `$WORK/testkey`; every VM gets `ssh.keys: [$WORK/testkey.pub]`
  or `--ssh-key`. `MICROVM_CONFIG` is set per scenario to a
  generated `$WORK/<scenario>/microvm.yaml`; no scenario reads the
  operator's config.
- Helpers: `ok`/`bad`/`check` (as in `real-tests.sh`, but `check`
  takes a scenario label and records into `FAILED`), `wait_ready`
  (poll `$XDG_STATE_HOME/microvm/<vm>/serial.log` for
  `MICROVM_READY`, 60 s, dump serial tail on timeout),
  `vm_port`, `vm_ssh` (timeout 45, `StrictHostKeyChecking=no`),
  `vm_exec` (`$BIN exec`), `stop_vm`/`rm_vm`, and a `trap cleanup
  EXIT` that stops/removes every VM the suite registered.
- Scenario function shape: `scenario L3 "ubuntu base"` runs a body
  that returns non-zero on the first failed assertion; the harness
  prints `ok - L3 ...` or `FAIL - L3 ...` and continues. Final
  summary: `== result: N passed, M failed` and non-zero exit when
  `M > 0`. No `set -e` across scenario bodies (a failure must not
  kill the suite); `set -uo pipefail` at suite level.

### Local scenarios (`scripts/real-local.sh`)

| # | Scenario | Configuration under test | Assertions |
|---|----------|--------------------------|------------|
| L1 | shell template + QGA status | `run -d shell`, debian, q35 | `exec echo`; `status` text shows `running` and `eth0` with IP; `status -o json` has non-empty `interfaces` and `vpn: []` |
| L2 | opencode preset + big-pickle | `run -d -t opencode --allow opencode.ai --allow '*.opencode.ai'` | `opencode --version`; `timeout 180 opencode run -m opencode/big-pickle 'Reply with exactly: PONG'` prints `PONG` |
| L3 | ubuntu base | `--base ubuntu` | `/etc/os-release` contains `Ubuntu`; `status` running |
| L4 | alpine base | `--base alpine` | `/etc/os-release` contains `alpine`; `exec` works; `status` running |
| L5 | microvm machine (no QGA) | config `machine: microvm` | `exec echo` works; `status` fails with `no guest agent device`; `ls` shows running |
| L6 | virtio-mem | config `memory_mode: virtio-mem`, `mem: 1G`, `max_mem: 4G` | boots; guest `MemTotal` is near 1G (builder picks tolerance) |
| L7 | port forwards | `-p 18099:18080` | guest `python3 -m http.server 18080` serves marker; host `curl 127.0.0.1:18099/` returns it |
| L8 | clone | host git repo with a committed file, `run -d --clone` | guest sees the committed file; a file written in the guest does **not** appear on the host |
| L9 | mounts + env + workdir | `--mount <dir>:ro`, `--mount <file>:copy`-style mount, `-e TEST_ENV=local-ok`, `-w sub` | guest `pwd` is the subdir; `TEST_ENV` visible; ro mount write fails; staged copy content present |
| L10 | ephemeral | config `ephemeral: true` | write file via `exec`, `stop`, `run` again → file absent; `ls` shows stopped after final `stop` |

### Headscale suite (`scripts/real-headscale.sh`)

Own isolated Headscale instance on `18080` (control) and `13478`
(DERP), generated like `e2e-tags.sh` (own `config.yaml`,
`policy.json` accept-all, MagicDNS on), started/stopped by pid file
only. `TS_CONTROL_URL` exported for broker tsnet nodes. Each
tailscale VM gets a fresh reusable preauth key via
`headscale preauthkeys create --user 1` and
`microvm secret set TS_AUTHKEY --vm <name>`. Target servers:
host-side `python3 -m http.server` on `18081`/`18082` serving
distinct markers, reached from a gateway guest via its own
slirp host address (the gateway's own network stack, not a VPN
tunnel). Gateway VMs pin distinct `slirp_subnet`s so each has a
stable host address: `gw-a` → `172.20.1.0/24` (host
`172.20.1.2`), `gw-b` → `172.20.2.0/24` (host `172.20.2.2`),
`gw-stale` → `172.20.3.0/24` (host `172.20.3.2`). Gateway VMs:
`vpn.tailscale` + a `gateway:` block (`protocol: anyconnect`,
dummy server = own slirp host `:9`, `iface: gw0`) so
`gateway-proxy` is staged and starts on the Tailscale IP;
`gw login` is not performed (non-goal above). Client curls and
route matches use the gateway's host address (`172.20.x.2`),
never `10.0.2.2`.

| # | Scenario | Configuration under test | Assertions |
|---|----------|--------------------------|------------|
| H1 | gateway boots, proxy listens | gateway VM (tailscale + gateway block) | tailscale `BackendState: Running`; guest `ss -ltn` shows `:1080` |
| H2 | tailscale join + QGA VPN status | client `vpn.tailscale`, `accept_routes: false` | `status` text: `tailscale … up` with `100.64.` IP; JSON `vpn[0].state == "up"` |
| H3 | via reaches target | client `egress: deny`, `via: headscale:gw-a` | guest `curl http://172.20.1.2:18081/` returns marker A |
| H4 | via fail-closed | same client, gateway stopped | guest curl fails; `ls` shows `gw-a:down` |
| H5 | egress_routes, two gateways | client `egress_routes`: `172.20.1.2:18081 → gw-a`, `172.20.2.2:18082 → gw-b` | marker A via gw-a and marker B via gw-b; stopping gw-a blocks A but not B |
| H6 | deny wins over route | route `172.20.1.2:18081 → gw-a` plus `egress_deny: [172.20.1.2:18081]` | guest curl fails despite the route |
| H7 | catch-all via | client `egress: deny`, `via: headscale:gw-a`, no `egress_routes` | unrouted `172.20.1.2:18081` reaches marker A |
| H8 | ls GW column + health file | after a successful H3-style dial | `ls` row shows `gw-a:ok`; `$XDG_STATE_HOME/microvm/<client>/egress/gw-health.json` has `gw-a` with `"ok": true` |
| H9 | stale peers | dedicated gateway `gw-stale` (fresh name, so no earlier scenario pollutes the count): start, count `microvm-gw-stale` nodes, then `stop` + `rm` (removes the disk overlay, forcing a fresh `tailscaled` node) + `run` | node count for `microvm-gw-stale` increases by exactly 1; a via client for `gw-stale` still reaches marker A (online peer wins over the stale offline one) |
| H10 | rx/tx activity | tailscale client, status twice ≥ 5 s apart with `ping` to gateway's Tailscale IP between | second `status -o json` `vpn[0].activity` is `active` (builder: retry ping/status once if `idle`, fail only on `unknown`) |

## Left to the builder

- Exact tolerances: L6 `MemTotal` window, L2 allow-list if the
  first live run shows a different model endpoint, H10 traffic
  generation (ping count/retries).
- Exact `run` flag vs. config-file placement per scenario
  (prefer config files for VM-level settings, flags for ad-hoc
  `run` cases L1/L7/L8/L9).
- Failure diagnostics: on any `bad`, print the VM's serial tail
  and `microvm egress log <vm>` when the VM is an egress VM.
- Commit hygiene: suites are new files; do not commit the
  pre-existing uncommitted fixes in the same commit as the suites.

## Builder-check outcomes (2026-12-30)

Three questions from the builder check, all answered from the
codebase and folded into this doc (no open questions remain):

1. **Slirp host address** — every VM gets `net=172.x.y.0/24`
   (`slirpCIDR`); the host is base+2, not `10.0.2.2`. Gateways now
   pin `slirp_subnet`s and all route matches/curls use
   `172.20.x.2`.
2. **Image preflight** — `SourceHash` covers more than
   `provision.sh`, so suites invoke `scripts/build-image.sh`
   (cache-hit no-op, rebuild when stale) with `XDG_CACHE_HOME`
   captured from the real home before `HOME` redirection.
3. **H9 stale peers** — node counts are polluted by earlier
   scenarios and a plain restart reuses `tailscaled.state`.
   H9 uses a dedicated `gw-stale` name, asserts a count *delta*
   of exactly 1, and forces a fresh node via `stop` + `rm`.

## Verification

Run after implementation: `bash -n` on all new scripts;
`scripts/real-local.sh` and `scripts/real-headscale.sh` from a
clean shell; then `go vet ./... && go test -count=1 ./...`.
Any failing scenario is investigated and fixed (or, if the design
is wrong, the design doc is amended and the scenario adjusted with
a note), then the suites are re-run green.
