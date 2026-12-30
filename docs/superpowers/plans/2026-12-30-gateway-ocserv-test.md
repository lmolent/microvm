# Gateway ocserv Test Environment Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A one-command local test environment (headscale + tailscale + ocserv AnyConnect server + gateway VM + tailscale client VM) that proves gateway auth, DTLS tunnel, split routes and forwarding end to end.

**Architecture:** `ocserv` runs inside a microVM via a new built-in `vpn: [ocserv]` recipe; the existing gateway VM connects with `openconnect --protocol=anyconnect` through its hostfwd port, advertises `203.0.113.0/24` as a tailscale subnet router, and a `gwtest` tailscale client reaches a test HTTP server on the ocserv VM's `tun0`. `scripts/e2e-gateway.sh` drives everything and asserts each layer.

**Tech Stack:** Go (microvm engine/config/recipe), QEMU/KVM, Debian guest (ocserv 1.3.x, openconnect, tailscale), headscale v0.29.9, bash E2E script.

**Spec:** `docs/superpowers/specs/2026-12-30-gateway-ocserv-test-design.md`

## Global Constraints

- Test prefix `203.0.113.0/24` (TEST-NET-3, RFC 5737); target `203.0.113.1/24` on the ocserv VM's `tun0`.
- ocserv client pool `ipv4-network = 10.99.0.0/24`; `tcp-port = 443`, `udp-port = 443`, `auth = "plain[passwd=/etc/ocserv/ocpasswd]"`, `route = 203.0.113.0/255.255.255.0`, `cisco-client-compat = true`.
- Server exposure: hostfwd `8443->443` for **both** tcp and udp.
- Slirp subnets stay hash-derived `172.16.0.0/12` (`slirpCIDR`); the gateway reaches the server at `<its slirp gateway>:8443` (net base + 2).
- `openconnect` `pin-sha256` is the SHA256 of the certificate **public key**, not the cert DER.
- DTLS is mandatory: the test asserts the DTLS handshake line, never just "tunnel up".
- No real credentials: test user `testuser` / password from a temp file, generated preauth keys, self-signed cert — all created and removed by the script.
- KVM required; headscale via `scripts/headscale-local.sh` at `http://<host-ip>:8080`.

## Review Focus

- openconnect falls back to CSTP silently → DTLS must be asserted from captured `gw login` output (Task 5, step 5).
- `gw login` previously skipped `injectTsAuthkey` → a login-started gateway never registers (Task 4).
- ocserv does not reliably address `tun0` with the target prefix → explicit `ip addr add` + HTTP server startup (Task 5, step 3).
- Duplicate forward check keyed only on host port rejected tcp+udp on 8443 (Task 2).
- Piped password through `ssh -t` (pty) may not reach openconnect's stdin → fallback to direct `vm_ssh` connect (Task 5, step 5).

---

### Task 1: `ocserv` built-in VPN recipe kind

**Files:**
- Modify: `internal/recipe/recipe.go` (`BuiltinVPNRecipe`)
- Modify: `internal/config/load.go` (collectWarnings vpn list), `cmd/microvm/cmd_run.go` (flag help), `internal/recipe/recipe.go` (StackVPN error string)
- Modify: `internal/image/files/microvm-net-start.sh` (new `ocserv)` case)
- Test: `internal/recipe/recipe_test.go`

**Interfaces:**
- Produces: `BuiltinVPNRecipe("ocserv")` returns `Spec{Packages: ["ocserv", "gnutls-bin", "python3", "ca-certificates"]}`.

- [ ] **Step 1: Write the failing test**

Add `"ocserv"` to the kind lists in `TestBuiltinVPNRecipe` and `TestVPNRecipeNames`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/recipe/ -run TestBuiltinVPNRecipe -v`
Expected: FAIL — `BuiltinVPNRecipe("ocserv"): not found`.

- [ ] **Step 3: Implement the recipe kind**

Add the `case "ocserv"` to `BuiltinVPNRecipe`; update the three
`(none|wg|tailscale|openconnect)` strings to include `ocserv`. In
`microvm-net-start.sh`, add after the `openconnect)` case:

```sh
  ocserv)
    echo "[net] ocserv ready (server; set up manually, see e2e-gateway.sh)"
    ;;
```

- [ ] **Step 4: Run tests**

Run: `go test ./internal/recipe/ ./internal/config/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/recipe/recipe.go internal/recipe/recipe_test.go internal/config/load.go cmd/microvm/cmd_run.go internal/image/files/microvm-net-start.sh
git commit -m "feat(recipe): ocserv built-in VPN recipe kind"
```

### Task 2: Allow tcp+udp forwards on the same host port

**Files:**
- Modify: `internal/vm/engine_start.go` (forward dedup loop)
- Test: `internal/vm/engine_test.go`

**Interfaces:**
- Produces: `forwardKey(proto string, host int) string` — key `proto + ":" + host`, defaulting empty proto to `"tcp"`.

- [ ] **Step 1: Write the failing test**

```go
func TestForwardKeyDistinguishesProto(t *testing.T) {
	if forwardKey("tcp", 8443) == forwardKey("udp", 8443) {
		t.Fatal("tcp and udp forwards on the same host port must not collide")
	}
	if forwardKey("", 8443) != forwardKey("tcp", 8443) {
		t.Fatal("empty proto must default to tcp")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/vm/ -run TestForwardKeyDistinguishesProto -v`
Expected: FAIL — `forwardKey` undefined.

- [ ] **Step 3: Implement**

Replace the `usedPorts map[int]bool` dedup in the forwards loop with
`usedForwards map[string]bool` keyed by `forwardKey(proto, f.Host)`
(proto normalized to `"tcp"` when empty, before the range check).
Keep the error message shape: `duplicate forward host port %d`.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/vm/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/vm/engine_start.go internal/vm/engine_test.go
git commit -m "fix(vm): allow tcp+udp forwards on the same host port"
```

### Task 3: `gateway.password_stdin` for non-interactive login

**Files:**
- Modify: `internal/config/gateway.go` (`GatewaySpec`)
- Modify: `internal/vm/engine_start.go` (`gatewayConnectScript`)
- Test: `internal/vm/engine_test.go` (`TestGatewayConnectScript`)

**Interfaces:**
- Produces: `GatewaySpec.PasswordStdin bool` (`yaml:"password_stdin"`); when true the generated script contains `--passwd-on-stdin`.

- [ ] **Step 1: Write the failing test**

Extend `TestGatewayConnectScript` with a `PasswordStdin: true` variant
asserting `--passwd-on-stdin` is present, and assert it is absent
in the existing case.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/vm/ -run TestGatewayConnectScript -v`
Expected: FAIL — flag missing.

- [ ] **Step 3: Implement**

Add the field; in `gatewayConnectScript`, after the `--no-deflate`
base args, append `--passwd-on-stdin` when `g.PasswordStdin`.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/vm/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/config/gateway.go internal/vm/engine_start.go internal/vm/engine_test.go
git commit -m "feat(gateway): password_stdin option for non-interactive login"
```

### Task 4: `gw login` injects the TS_AUTHKEY before starting

**Files:**
- Modify: `cmd/microvm/cmd_gateway.go` (`login` RunE)

**Interfaces:**
- Consumes: `injectTsAuthkey(e *vm.Engine, name string)` from `cmd_lifecycle.go`.

- [ ] **Step 1: Implement**

Call `injectTsAuthkey(e, args[0])` immediately after `newEngine()`,
before the `LoadState`/`Start` branch — mirroring `runStart`.

- [ ] **Step 2: Verify**

Run: `go build ./... && go vet ./...`
Expected: clean. (Behavior is verified by Task 5 step 5: the
`gw login`-started gateway registers on headscale without a
separate `start`.)

- [ ] **Step 3: Commit**

```bash
git add cmd/microvm/cmd_gateway.go
git commit -m "fix(gw): inject TS_AUTHKEY in gw login before Start"
```

### Task 5: `scripts/e2e-gateway.sh`

**Files:**
- Create: `scripts/e2e-gateway.sh`

**Interfaces:**
- Consumes: `BuiltinVPNRecipe("ocserv")` (Task 1), tcp+udp forwards
  (Task 2), `password_stdin` (Task 3), `gw login` authkey injection
  (Task 4), `scripts/headscale-local.sh`, `microvm secret set`.
- Produces: `scripts/e2e-gateway.sh [path-to-microvm-binary]`; exit 0 + `E2E GATEWAY PASS` only when every assertion holds.

- [ ] **Step 1: Write the script skeleton**

Temp dir + test SSH key + `trap` cleanup (stop/remove all three VMs).
Helpers mirroring `e2e-egress.sh`: `STATE_DIR`, `wait_ready`,
`vm_port`, `vm_ssh`. Preflight: `grep -q /dev/kvm`, headscale up
(`scripts/headscale-local.sh start` if the port is closed), fresh
preauth key stored with `microvm secret set TS_AUTHKEY --vm <name>`
for both tailscale VMs.

- [ ] **Step 2: Server VM config + boot**

Config (temp `microvm.yaml`): `ocserv-srv` with `vpn: [ocserv]`,
`forwards: ["8443:443/tcp", "8443:443/udp"]`. Start, `wait_ready`.

- [ ] **Step 3: Set up ocserv inside the server VM**

Over `vm_ssh`: create `/etc/ocserv` with a self-signed cert via
`certtool`, `ocpasswd` user `testuser` with the test password, a
minimal `ocserv.conf` (Global Constraints values), start the daemon
(`sudo nohup ocserv --config /etc/ocserv/ocserv.conf &`), then:

```sh
sudo ip addr add 203.0.113.1/24 dev tun0
sudo nohup python3 -m http.server 80 --bind 203.0.113.1 --directory /srv/test &
curl -fsS http://203.0.113.1/   # readiness probe, inside the server VM
```

Wait for `ip link show tun0` and TCP 443 from inside the VM.
Compute the pubkey pin from the served cert:
`openssl x509 -pubkey -noout | openssl pkey -pubin -outform DER | openssl dgst -sha256 -binary | base64 -w0`.

- [ ] **Step 4: Gateway + client VM configs**

`osk-gw`: `vpn: [openconnect, tailscale]`, `gateway:` protocol
`anyconnect`, `server: <slirp-gateway>:8443` where the slirp
gateway is the `net=` base from the QEMU cmdline plus 2 (parse
`pgrep -af microvm-osk-gw` for `net=172.<a>.<b>.0/24` and use
`172.<a>.<b>.2`), `user: testuser`,
`password_stdin: true`, `servercert_pins: [<pubkey pin>]`,
`routes: [203.0.113.0/24]`, `tailscale:` login_server + the stored
secret. `gwtest`: `vpn: [tailscale]`, `accept_routes: true`.

- [ ] **Step 5: Connect and assert the tunnel**

`printf '<pw>\n' | "$BIN" gw login osk-gw >"$WORK/login.log" 2>&1` and
assert the log contains `Established DTLS connection`, `CSTP
connected`, and `Configured as`. If piped stdin does not reach
openconnect through `ssh -t`, fall back to `vm_ssh osk-gw
"printf '<pw>\n' | sudo /usr/local/sbin/microvm-gw-connect"` and
record that as a known limitation. Then assert from `osk-gw`:
`ip addr show osk0` up, `ip route` contains `203.0.113.0/24 dev
osk0`, and the default route still uses `eth0`. Negative: wrong
password must fail `gw login`.

- [ ] **Step 6: Approve routes and assert forwarding**

Discover the gateway node id from
`headscale nodes list -o json` by hostname `microvm-osk-gw`;
`headscale nodes approve-routes -i <id> -r 203.0.113.0/24`.
Start `gwtest`, wait for `tailscale status` Running, then
`curl -fsS http://203.0.113.1/` from `gwtest` must return 200 with
the marker file content. Before step 5 (tunnel down), the same curl
must fail.

- [ ] **Step 7: Usability checks**

`microvm gw status osk-gw` shows `proto=anyconnect` and
`running=true`; `microvm ls` lists all three VMs; `gw logout osk-gw`
stops the gateway; `microvm rm` removes each test VM.

- [ ] **Step 8: Run it**

Run: `./scripts/build-kernel.sh && ./scripts/build-image.sh debian guest "$(id -u)" "$(id -g)" && scripts/e2e-gateway.sh`
Expected: `E2E GATEWAY PASS`. Fix whatever fails; do not weaken
assertions (no `|| true` on tunnel/DTLS/curl checks).

- [ ] **Step 9: Commit**

```bash
git add scripts/e2e-gateway.sh
git commit -m "test(gateway): full ocserv + headscale E2E"
```

### Task 6: Full verification

- [ ] **Step 1: Run the whole suite**

Run: `go test ./... && go vet ./... && gofmt -l .`
Expected: all green, no gofmt output.

- [ ] **Step 2: Re-run existing E2Es**

Run: `scripts/e2e.sh && scripts/e2e-egress.sh`
Expected: PASS (warm cache; boot-time gate < 2000ms).

- [ ] **Step 3: Re-run the new E2E twice**

Run: `scripts/e2e-gateway.sh && scripts/e2e-gateway.sh`
Expected: `E2E GATEWAY PASS` both times (idempotent: no leftover
state, ports, or headscale nodes blocking a second run).

- [ ] **Step 4: Commit any fixes found in verification**

One commit per fix, with a message naming the failure it fixes.
