# Gateway test environment: ocserv server + tailscale clients

## Intent

`gw login` and the gateway subnet router are currently verified only
against the real Orange FortiGate (manual, OTP-gated). Build a fully
local, reproducible test environment — headscale, tailscale, anyconnect
and multiple VMs — so gateway functionality and usability can be
tested end to end without real credentials.

## Goals

- `scripts/e2e-gateway.sh`: one command boots the whole environment
  and asserts auth, tunnel, split routes and forwarding.
- A real AnyConnect-protocol server (`ocserv`) runs inside a microVM,
  not on the host.
- The existing gateway VM (`osk-gw` shape) connects non-interactively
  and advertises its routes as a tailscale subnet router.
- A second tailscale client (`gwtest`) reaches a target service only
  through the gateway's VPN tunnel.

## Non-goals

- Real Cisco AnyConnect (ASA) or FortiGate behavior: `+webvpn+`,
  `logincheck`, OTP/SAML, CSD. `ocserv` is protocol-compatible with
  `openconnect --protocol=anyconnect`, nothing more.
- IPv6, DTLS-only, exit nodes, multi-user auth (one test user).

## Constraints

- `ocserv` is available as a Debian package (1.3.0) and needs the
  kernel TUN device (already `CONFIG_TUN=y`).
- QEMU user-net VMs cannot reach each other directly (separate slirp
  namespaces); the server is reached via its hostfwd port through the
  client's slirp gateway (e.g. `172.<n>.0.2:8443`).
- Slirp subnets are per-VM and hash-derived (`slirpCIDR`), outside
  `10.0.0.0/8` and `100.64.0.0/10` so accepted tailscale routes never
  hijack replies to the slirp gateway.
- The gateway connect script is interactive by default; the test
  needs a non-interactive password path without weakening the default.

## Approaches

- **A) All-in-VM (chosen).** Headscale on the host (existing
  `scripts/headscale-local.sh`), `ocserv` server VM, `osk-gw` gateway
  VM, `gwtest` tailscale client VM. Proves auth, CSTP/DTLS, split
  routes, forwarding and subnet routing. Most work.
- **B) `ocserv` on the host.** Faster setup, but proves neither the
  server VM, hostfwd, nor guest-side cert handling.
- **C) Mock HTTP endpoint only.** Proves auth forms only; no tunnel,
  no routes. Rejected: too little coverage.

## Design

### Topology

```
host: headscale (127.0.0.1:8080, embedded DERP, region 999)
  ocserv VM (vpn: [ocserv])        --hostfwd 8443->443 (tcp + udp)
    tun0: 203.0.113.1/24, python http.server on 203.0.113.1:80
  osk-gw (vpn: [openconnect, tailscale])
    gateway: anyconnect -> 172.<n>.0.2:8443, routes: [203.0.113.0/24]
    tailscale: login_server=headscale, advertise 203.0.113.0/24
  gwtest (vpn: [tailscale], accept_routes: true)
    curl http://203.0.113.1/  (only via osk-gw -> ocserv tun0)
```

`203.0.113.0/24` is TEST-NET-3 (RFC 5737): it can never collide with
a real network. The ocserv client pool is `10.99.0.0/24`.

### Product changes (minimal)

1. Built-in VPN recipe kind `ocserv` (`internal/recipe/recipe.go`):
   packages `ocserv, gnutls-bin, python3, ca-certificates`. Add the
   kind to the validation/help strings (`load.go`, `cmd_run.go`).
   `microvm-net-start.sh` gains an `ocserv)` case that only reports
   readiness — setup is explicit, like `openconnect`.
2. `GatewaySpec.PasswordStdin bool` (`yaml: password_stdin`):
   `gatewayConnectScript` adds `--passwd-on-stdin` when set. Default
   (interactive prompt) is unchanged.
3. Duplicate forward check (`engine_start.go`, `usedPorts`) keys on
   `proto`+host, not host alone — the ocserv VM needs tcp+udp on
   8443. DTLS is mandatory: the test asserts the DTLS handshake
   line, not just "tunnel up" (openconnect falls back to CSTP
   silently).
4. `gw login` calls `injectTsAuthkey` before `Start` (as `runStart`
   does) — a `gw login`-started gateway must register on headscale
   so its routes can be approved. A single `gw login` then suffices.
5. No new config for the server: `ocserv` is set up by the test script
   over SSH (self-signed cert via `certtool`, `ocpasswd` user,
   minimal `ocserv.conf`, daemon started with `nohup`). The daemon
   does **not** reliably address `tun0` with the target prefix, so
   the script explicitly runs `ip addr add 203.0.113.1/24 dev tun0`
   and starts `python3 -m http.server` bound to `203.0.113.1`,
   probing readiness from inside the server VM.

### Test script: `scripts/e2e-gateway.sh`

Mirrors `scripts/e2e-egress.sh` (temp config, test SSH key, trap
cleanup, `MICROVM_READY` wait):

1. Preflight: KVM, headscale up (start via `headscale-local.sh` if
   absent), fresh preauth keys stored with `microvm secret set`.
2. Start the `ocserv` VM; SSH setup: cert, `ocpasswd`, config,
   start daemon; wait for `tun0` + TCP/UDP 443; add
   `203.0.113.1/24` to `tun0`, start the HTTP server, probe it
   from inside the server VM.
3. Write the gateway config with the server's pubkey pin (computed
   from the cert the server actually serves) and `password_stdin`.
4. `printf '<pw>\n' | microvm gw login osk-gw` (starts the VM);
   capture output and assert the DTLS handshake line, `osk0` up,
   and `203.0.113.0/24 dev osk0` while the default route stays on
   `eth0`.
5. Approve `203.0.113.0/24` for the gateway node via
   `headscale nodes approve-routes`; start `gwtest`.
6. From `gwtest`: `curl -fsS http://203.0.113.1/` returns 200.
   Negative: wrong password fails `gw login`; `curl` fails before
   the gateway connects.
7. Usability: `microvm gw status`, `microvm ls` lists both VMs,
   `gw logout` stops the gateway.
8. Cleanup: stop/remove all test VMs; print PASS/FAIL.

### Risks / builder calls

- `ocserv` config for 1.3.x: `auth = "plain[passwd=...]"`,
  `server-cert`/`server-key`, `ipv4-network = 10.99.0.0/24`,
  `route = 203.0.113.0/255.255.255.0`, `tcp-port = 443`,
  `udp-port = 443`, `cisco-client-compat = true`.
- If `gw login` with piped stdin misbehaves under `ssh -t`, fall back
  to connecting via `vm_ssh` with `--passwd-on-stdin` and keep the
  `gw login` path covered by the manual smoke step.
- The test uses the local headscale at `http://<host-ip>:8080` like
  the existing tsnet real test.
