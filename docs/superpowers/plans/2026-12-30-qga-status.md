# microvm status via QEMU Guest Agent Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add `microvm status <vm>` reporting guest IP/hostname/load and VPN up/down + rx/tx activity hint via the stock QEMU Guest Agent over a virtio-serial chardev, with no kernel change, no custom guest agent, and no guest-side cache.

**Architecture:** Host-side only. QEMU gets a `virtserialport` chardev on `q35` (default machine); the guest ships distro `qemu-guest-agent` (busybox init start / systemd unit). A new `internal/qemu` QGA client mirrors the QMP client; `internal/vm` derives VPN state from configured expectations plus QGA interfaces/routes, with host-side per-interface baseline deltas for the rx/tx hint. CLI resolves stopped VMs through the config definition (not `state.json`, which `cleanup()` deletes).

**Tech Stack:** Go (module `microvm`, `go 1.27.4` in `go.mod`), Cobra, QEMU `virtio-serial-pci`/`virtserialport`, distro `qemu-guest-agent`, POSIX shell guest scripts (`provision.sh`, `init-busybox.sh`).

**Spec:** `docs/superpowers/specs/2026-12-30-qga-status-design.md`

## Global Constraints

- No kernel change: `CONFIG_VIRTIO_CONSOLE=y` is already in `internal/kernel/kernel.fragment:11`.
- No custom guest agent, no guest-side cache, no `guest-exec` from `status`, no QEMU fork.
- QGA device only on `q35` (default machine, `internal/config/types.go:33`); `microvm` machine keeps its 8-slot virtio-mmio budget (`internal/qemu/qemu_test.go:79`).
- `guest-network-get-route` (Linux ≥ 9.1) and `guest-get-load` (≥ 10.0) are optional: call only when `guest-info.supported_commands` lists them.
- `MICROVM_READY` must not wait on qemu-ga (boot < 2000 ms invariant).
- Listing output uses the shared `-o text|json|yaml` / `--json` flags (`addOutputFlags`, `outputFormat`, `printStructured` in `cmd/microvm/main.go:359-402`).
- State dir is `0700`, sockets and baseline file `0600`; baseline written via tmp file + rename.
- `up` means interface + IP (+ route when available), never a handshake/`BackendState` proof; `idle` never means "dead".

## Review Focus

- QGA socket exists but the guest agent is dead (old/prebuilt image): dial must time out in ~3 s with a rebuild hint, not hang (`cmd_status` dial-error path, Task 6).
- QGA interface order is unspecified: fallback candidates must be sorted by name, not QGA order (Task 5).
- Dual-stack `ip-addresses` order can flap: canonical IP is the first IPv4 (or first address), and it keys the baseline (Task 5).
- Two concurrent `status` runs: QGA serves one client; the second may fail, but the baseline file must never be corrupted (tmp+rename; Task 5).
- VM stops between `LoadState` and the QGA dial: dial error surfaces as a clean error, no panic, no stale "running" report (Task 6).

---

## File Structure

| File | Responsibility |
|---|---|
| `internal/qemu/qga.go` (new) | QGA JSON client over unix socket |
| `internal/qemu/qga_test.go` (new) | Fake QGA server tests |
| `internal/qemu/qemu.go` | `Launch.QGAPath`, `BuildArgs` virtio-serial device |
| `internal/qemu/qemu_test.go` | `BuildArgs` QGA device tests |
| `internal/vm/engine.go` | `State.QGAPath` + VPN snapshot fields, `cleanup()` |
| `internal/vm/engine_start.go` | `startWork.qgaPath`, q35 gate, snapshot write |
| `internal/vm/status.go` (new) | Expectations → VPN derivation, rx/tx baseline |
| `internal/vm/status_test.go` (new) | Derivation + baseline table tests |
| `internal/image/files/provision.sh` | `qemu-guest-agent` package + systemd enable |
| `internal/image/files/init-busybox.sh` | Start `qemu-ga` in busybox init |
| `internal/vm/init_busybox_test.go` | Grep guard for the qemu-ga start block |
| `cmd/microvm/cmd_status.go` (new) | `status` Cobra command, stopped resolution, output |
| `cmd/microvm/main.go` | Register `newStatusCmd()` |
| `cmd/microvm/main_test.go` | CLI smoke tests |
| `README.md` | Document `status` + QGA/rebuild note |

---

### Task 1: QGA client over unix socket

**Files:**
- Create: `internal/qemu/qga.go`
- Test: `internal/qemu/qga_test.go`

**Interfaces:**
- Consumes: nothing (new package-level client, mirroring `qmp.go`).
- Produces (exact signatures):
  ```go
  type QGAClient struct{ /* unexported */ }
  func DialQGA(path string, timeout time.Duration) (*QGAClient, error)
  func (c *QGAClient) Close()
  func (c *QGAClient) Info() (AgentInfo, error)
  func (c *QGAClient) NetworkInterfaces() ([]Interface, error)
  func (c *QGAClient) NetworkRoutes() ([]Route, error)
  func (c *QGAClient) HostName() (string, error)
  func (c *QGAClient) Load() (Load, error)
  type AgentInfo struct { Version string; SupportedCommands []string }
  type IPAddr struct { IP string; Type string; Prefix int } // json: ip-address, ip-address-type, prefix
  type InterfaceStats struct { RxBytes, RxPackets, RxErrs, RxDropped, TxBytes, TxPackets, TxErrs, TxDropped uint64 } // json: rx-bytes, ...
  type Interface struct { Name string; HardwareAddress string; IPAddresses []IPAddr; Statistics *InterfaceStats }
  type Route struct { Iface string; Destination string; Metric int; Gateway string; Mask string; MTU int; Version int } // json: iface, destination, metric, gateway, mask, mtu, version
  type Load struct { Load1m, Load5m, Load15m float64 } // json: load1m, load5m, load15m
  ```
  `DialQGA` retries `net.Dial("unix", path)` every 100 ms until the deadline, then sends `guest-sync-delimited` with a random `int64` id and verifies the echo (response may be prefixed with byte `0xFF` — the line reader strips a single leading `0xFF`). All requests are `{"execute": <cmd>}` JSON lines; responses decoded line-wise, async `event` messages skipped, `error` responses returned as errors. `NetworkRoutes`/`Load` do **not** gate on `supported_commands` in this task — gating is Task 6's job via `Info()`.

- [ ] **Step 1: Write the failing test**

  In `internal/qemu/qga_test.go`, start a fake QGA server on a unix socket in `t.TempDir()`: accept one connection, read request lines, reply `{"return": <id>}` (prefixed with `0xFF` byte for `guest-sync-delimited`), `{"return": {"version": "9.0.0", "supported_commands": [{"name": "guest-network-get-interfaces", "enabled": true, "success-response": true}]}}` for `guest-info`, and a fixed interfaces payload for `guest-network-get-interfaces` (one `eth0` with `10.0.2.15/24` and one `tailscale0` with `100.64.0.5/32` plus statistics). Test `TestDialQGAAndInterfaces` asserts `DialQGA` succeeds, `Info().SupportedCommands[0] == "guest-network-get-interfaces"`, and `NetworkInterfaces()` returns the two interfaces with parsed IP and stats. Test `TestQGAErrorResponse` makes the fake reply `{"error": {"class": "CommandNotFound", "desc": "unknown"}}` for `guest-network-get-route` and asserts `NetworkRoutes()` returns an error containing `CommandNotFound`.

- [ ] **Step 2: Run test to verify it fails**

  Run: `go test ./internal/qemu/ -run 'TestDialQGA|TestQGAError' -v`
  Expected: FAIL — `undefined: DialQGA` / `undefined: QGAClient`.

- [ ] **Step 3: Implement `internal/qemu/qga.go`**

  Mirror `qmp.go`: `net.Dial` retry loop, `bufio.Reader.ReadBytes('\n')` line reader stripping one leading `0xFF`, `{"execute": ..., "id": ...}` request marshal, decode `return` into the typed structs / `error` into a formatted error. Use `math/rand` (or `crypto/rand`) for the sync id; verify `return == id`.

- [ ] **Step 4: Run test to verify it passes**

  Run: `go test ./internal/qemu/ -v`
  Expected: PASS (existing tests still pass).

- [ ] **Step 5: Commit**

  ```bash
  git add internal/qemu/qga.go internal/qemu/qga_test.go
  git commit -m "qemu: add QGA client over unix socket"
  ```

### Task 2: `virtio-serial` device in `BuildArgs`

**Files:**
- Modify: `internal/qemu/qemu.go` (`Launch` struct, `BuildArgs` validation + device section)
- Test: `internal/qemu/qemu_test.go`

**Interfaces:**
- Consumes: nothing new.
- Produces: `Launch.QGAPath string`; when non-empty, `BuildArgs` appends (near the vsock block, after `Launch.VsockCID` handling):
  `-chardev socket,id=qga0,path=<qprop(QGAPath)>,server=on,wait=off`,
  `-device dev("virtio-serial-device", "virtio-serial-pci")`,
  `-device virtserialport,chardev=qga0,name=org.qemu.guest_agent.0`.
  `BuildArgs` rejects NUL/newline in `QGAPath` alongside `QMPPath` (`qemu.go:107-114`).

- [ ] **Step 1: Write the failing test**

  `TestBuildArgsQGAPath`: `Launch{..., Machine: "q35", QGAPath: "/state/vm/qga.sock"}` — joined argv contains `id=qga0,path=/state/vm/qga.sock,server=on,wait=off`, `virtio-serial-pci`, and `virtserialport,chardev=qga0,name=org.qemu.guest_agent.0`. Same `Launch` with `QGAPath: ""` contains none of `qga0`/`virtserialport`. `Launch{..., QGAPath: "/bad\npath"}` returns an error.

- [ ] **Step 2: Run test to verify it fails**

  Run: `go test ./internal/qemu/ -run TestBuildArgsQGAPath -v`
  Expected: FAIL — no `qga0` in argv.

- [ ] **Step 3: Implement in `internal/qemu/qemu.go`**

  Add the `QGAPath` field after `QMPPath`, the NUL/newline validation entry, and the device block gated on `l.QGAPath != ""`. Keep the existing `dev()` helper for the bus form (engine gates to `q35` in Task 3, so the MMIO form is unused for now but keeps the pattern).

- [ ] **Step 4: Run test to verify it passes**

  Run: `go test ./internal/qemu/ -v`
  Expected: PASS, including `TestBuildArgsMicrovmMMIOBudget` (unchanged).

- [ ] **Step 5: Commit**

  ```bash
  git add internal/qemu/qemu.go internal/qemu/qemu_test.go
  git commit -m "qemu: add virtio-serial chardev for guest agent when QGAPath set"
  ```

### Task 3: Engine wiring — socket, `State` snapshot, cleanup

**Files:**
- Modify: `internal/vm/engine.go` (`State` struct, `cleanup()`)
- Modify: `internal/vm/engine_start.go` (`startWork`, `stageMounts`, `launchAndWaitQMP`)
- Test: `internal/vm/engine_test.go`

**Interfaces:**
- Consumes: `Launch.QGAPath` (Task 2).
- Produces:
  ```go
  // State additions:
  QGAPath           string   `json:"qga_path,omitempty"`
  VPN               []string `json:"vpn,omitempty"`                 // boot-time snapshot
  WgConf            bool     `json:"wg_conf,omitempty"`             // vpn_conf was set at boot
  OpenConnectIface  string   `json:"openconnect_iface,omitempty"`   // Gateway.Iface at boot
  func snapshotVPN(vm *config.VM) (vpn []string, wgConf bool, ocIface string)
  ```
  `snapshotVPN` returns `vm.VPN` (copy), `vm.VpnConf != ""`, and `vm.Gateway.Iface` when `vm.Gateway != nil` (else `""`).

- [ ] **Step 1: Write the failing test**

  `TestSnapshotVPN` in `internal/vm/engine_test.go`: table cases — VM with `VPN: ["wg"]`, `VpnConf: "/home/u/wg0.conf"` → `["wg"], true, ""`; VM with `VPN: ["openconnect"]`, `Gateway: &config.GatewaySpec{Iface: "osk0"}` → `["openconnect"], false, "osk0"`; bare VM → `nil, false, ""`.

- [ ] **Step 2: Run test to verify it fails**

  Run: `go test ./internal/vm/ -run TestSnapshotVPN -v`
  Expected: FAIL — `undefined: snapshotVPN`.

- [ ] **Step 3: Implement**

  - `engine.go`: add the four `State` fields; `cleanup()` also `os.Remove(filepath.Join(paths.VMStateDir(st.Name), "qga.sock"))` (mirror the `serial.sock` line; the path is fixed, do not rely on `st.QGAPath` for cleanup).
  - `engine_start.go`: add `qgaPath string` to `startWork`; in `stageMounts` set `qgaPath := filepath.Join(stateDir, "qga.sock")` and `os.Remove(qgaPath)` next to `qmpPath` (line 258); assign `w.qgaPath = qgaPath` next to `w.qmpPath` (line 707).
  - In `launchAndWaitQMP`: only when `machine == "q35"` set `launch.QGAPath = qgaPath` and `os.Remove(qgaPath)` next to the `SerialSock` removal; set `st.QGAPath`, `st.VPN`, `st.WgConf`, `st.OpenConnectIface` from `snapshotVPN(vm)` on the `State` literal; `os.Chmod(qgaPath, 0o600)` next to the `qmpPath`/`SerialSock` chmods (guarded by the `q35` gate).

- [ ] **Step 4: Run test to verify it passes**

  Run: `go test ./internal/vm/ ./internal/qemu/ -v`
  Expected: PASS.

- [ ] **Step 5: Commit**

  ```bash
  git add internal/vm/engine.go internal/vm/engine_start.go internal/vm/engine_test.go
  git commit -m "vm: wire QGA socket (q35 only) and snapshot VPN expectations in State"
  ```

### Task 4: Guest image — install and start `qemu-ga`

**Files:**
- Modify: `internal/image/files/provision.sh`
- Modify: `internal/image/files/init-busybox.sh`
- Test: `internal/vm/init_busybox_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces: guest images built after this change ship `qemu-ga` on the default virtio-serial path `/dev/virtio-ports/org.qemu.guest_agent.0`. (No Go API.)

- [ ] **Step 1: Write the failing test**

  In `internal/vm/init_busybox_test.go` (existing grep-guard pattern over `../image/files/init-busybox.sh`), add `TestInitBusyboxStartsQemuGa`: the script contains `qemu-ga`, `-m virtio-serial`, `/dev/virtio-ports/org.qemu.guest_agent.0`, a `command -v qemu-ga` guard, and the start appears before the `MICROVM_READY` echo.

- [ ] **Step 2: Run test to verify it fails**

  Run: `go test ./internal/vm/ -run TestInitBusyboxStartsQemuGa -v`
  Expected: FAIL — `init-busybox.sh` has no `qemu-ga`.

- [ ] **Step 3: Implement**

  - `provision.sh`: append `qemu-guest-agent` to all three `install_pkgs` lines (apt/apk/dnf, lines 78–82). In the systemd branch (lines 327–332) add `systemctl enable qemu-guest-agent 2>/dev/null || true` next to the `ssh`/`sshd` enables.
  - `init-busybox.sh`: after the `sshd` block and before the VPN autostart / `MICROVM_READY`, add a guarded background start:
    ```sh
    if command -v qemu-ga >/dev/null 2>&1; then
      qemu-ga -r -m virtio-serial -p /dev/virtio-ports/org.qemu.guest_agent.0 >/dev/console 2>&1 &
      echo "[init] qemu-ga started"
    fi
    ```
    (`-r` = retry-path; never gate `MICROVM_READY` on it.)

- [ ] **Step 4: Run test to verify it passes**

  Run: `go test ./internal/vm/ -run TestInitBusybox -v`
  Expected: PASS.

- [ ] **Step 5: Commit**

  ```bash
  git add internal/image/files/provision.sh internal/image/files/init-busybox.sh internal/vm/init_busybox_test.go
  git commit -m "image: install and start qemu-guest-agent in guest images"
  ```

### Task 5: Status derivation and rx/tx baseline

**Files:**
- Create: `internal/vm/status.go`
- Test: `internal/vm/status_test.go`

**Interfaces:**
- Consumes: `qemu.Interface`, `qemu.Route`, `qemu.Load` (Task 1); `State` snapshot fields (Task 3).
- Produces (exact signatures):
  ```go
  type Activity string
  const (ActivityUnknown Activity = "unknown"; ActivityActive Activity = "active"; ActivityIdle Activity = "idle")
  type VPNStatus struct {
      Kind string `json:"kind" yaml:"kind"`
      Iface string `json:"iface,omitempty" yaml:"iface,omitempty"`
      Source string `json:"source,omitempty" yaml:"source,omitempty"` // configured | fallback
      State string `json:"state" yaml:"state"` // up | down
      IP string `json:"ip,omitempty" yaml:"ip,omitempty"`
      Route bool `json:"route" yaml:"route"`
      Candidates []string `json:"candidates,omitempty" yaml:"candidates,omitempty"`
      Activity Activity `json:"activity" yaml:"activity"`
      RxRate float64 `json:"rx_rate,omitempty" yaml:"rx_rate,omitempty"` // bytes/sec
      TxRate float64 `json:"tx_rate,omitempty" yaml:"tx_rate,omitempty"`
  }
  type StatusExpectations struct { VPN []string; WgConf bool; OpenConnectIface string }
  type BaselineEntry struct { IP string `json:"ip"`; RxBytes, TxBytes uint64; At time.Time `json:"at"` }
  type Baseline struct { StartedAt time.Time `json:"started_at"`; Ifaces map[string]BaselineEntry `json:"ifaces"` }
  func DeriveVPN(expects StatusExpectations, ifaces []qemu.Interface, routes []qemu.Route, prev Baseline, now time.Time) ([]VPNStatus, Baseline)
  func CanonicalIP(iface qemu.Interface) string // first IPv4, else first address, else ""
  func LoadBaseline(name string) Baseline
  func SaveBaseline(name string, b Baseline)
  func ExpectationsFromState(st *State) StatusExpectations
  func ExpectationsFromVM(vm *config.VM) StatusExpectations
  ```
  Rules: `tailscale` → `tailscale0`/`configured`; `wg` with `WgConf` → `wg0`/`configured`, else all `wg*` with IP sorted by name; `openconnect` → `OpenConnectIface`/`configured`, else all `tun*` with IP sorted, else interfaces with IP outside `{lo, eth0}` and outside every other kind's candidates, sorted. First candidate with IP decides `Iface`/`IP`/`State`; `State == "up"` iff a candidate has an IP. `Route` = any route with `Iface == Iface`. `ocserv` and unknown kinds are skipped. Baseline delta per iface: only when `prev.StartedAt == startedAt` (pass `startedAt` via `DeriveVPN`'s caller? — no: `DeriveVPN` takes `prev Baseline` and `now`; the started-at check is done by the caller comparing `prev.StartedAt` with `State.StartedAt` before calling, and passing a zero `Baseline` when they differ). Delta requires `Δt ≥ 5s`, same canonical IP, and non-decreasing counters; else `unknown`. `DeriveVPN` always returns a fresh `Baseline` containing every interface seen (with IP), so the caller can `SaveBaseline` it. Baseline path: `filepath.Join(paths.VMStateDir(name), "qga-baseline.json")`, written via `qga-baseline.json.tmp` + `os.Rename`, mode `0600`; corrupt/missing file → zero `Baseline`.

- [ ] **Step 1: Write the failing test**

  Table-driven `TestDeriveVPN` in `internal/vm/status_test.go` (construct `qemu.Interface` values directly; `now` fixed):
  - `tailscale` up: `tailscale0` with `100.64.0.5/32` + route `iface: tailscale0` → `up`, `IP 100.64.0.5`, `Route true`, first run `ActivityUnknown`.
  - `wg` with `WgConf`: only `wg0` is considered (a stray `wg9` is ignored).
  - `wg` without `WgConf`: `wg2` and `wg1` present → both in `Candidates` sorted `[wg1 wg2]`, `Iface wg1`.
  - `openconnect` configured `osk0` → `configured`; unconfigured with `tun0` → `fallback`; unconfigured with only `eth0`+`tailscale0` → `down`, no candidates; unconfigured with extra `veth0` (no other VPN kinds) → `fallback` candidate.
  - Activity: prev baseline `tailscale0` rx=1000, tx=500, at `now-10s` → current rx=2000, tx=500 → `active`, `RxRate 100`, `TxRate 0`. Same counters, `now-10s` → `idle`. `now-2s` → `unknown`. Counter decrease → `unknown`. IP change → `unknown`.
  - `TestCanonicalIP`: IPv6 listed first, IPv4 second → returns IPv4; only IPv6 → returns IPv6; no addresses → `""`.
  - `TestLoadSaveBaseline`: save a baseline under `t.Setenv("XDG_STATE_HOME", t.TempDir())`, load it back equal; corrupt file → zero baseline.

- [ ] **Step 2: Run test to verify it fails**

  Run: `go test ./internal/vm/ -run 'TestDeriveVPN|TestCanonicalIP|TestLoadSaveBaseline' -v`
  Expected: FAIL — `undefined: DeriveVPN`.

- [ ] **Step 3: Implement `internal/vm/status.go`**

  Implement exactly the signatures and rules above. Keep `DeriveVPN` pure (no file I/O); file I/O only in `LoadBaseline`/`SaveBaseline`. `ExpectationsFromState` maps snapshot fields; `ExpectationsFromVM` maps `vm.VPN`, `vm.VpnConf != ""`, `vm.Gateway.Iface`.

- [ ] **Step 4: Run test to verify it passes**

  Run: `go test ./internal/vm/ -v`
  Expected: PASS.

- [ ] **Step 5: Commit**

  ```bash
  git add internal/vm/status.go internal/vm/status_test.go
  git commit -m "vm: derive VPN status and rx/tx activity from QGA interfaces"
  ```

### Task 6: `microvm status` CLI

**Files:**
- Create: `cmd/microvm/cmd_status.go`
- Modify: `cmd/microvm/main.go` (register `newStatusCmd()`)
- Test: `cmd/microvm/main_test.go`

**Interfaces:**
- Consumes: `qemu.DialQGA` (Task 1), `vm.LoadState`, `vm.DeriveVPN`, `vm.LoadBaseline`/`SaveBaseline`, `vm.ExpectationsFromState`/`ExpectationsFromVM`, `vm.StatusExpectations`, `vm.VPNStatus` (Task 5), `vmDefined`, `newEngine`, `addOutputFlags`/`outputFormat`/`printStructured`.
- Produces:
  ```go
  func newStatusCmd() *cobra.Command // Use: "status <vm>", Args: cobra.ExactArgs(1), -o/--output + --json via addOutputFlags
  func runStatus(name string, jsonFlag bool, outFmt string) error
  ```
  Flow: `validateName` → `newEngine` → `st := vm.LoadState(name)`. If `st != nil && st.Running()`: require `st.QGAPath != ""` (else error: VM has no QGA device — `machine: microvm` or image predating QGA support); `DialQGA(st.QGAPath, 3*time.Second)` (error → wrap: `guest agent not responding: rebuild the guest image (make image)`); `Info()` → gate `NetworkRoutes`/`Load` on `supported_commands`; `NetworkInterfaces()`; expectations from state snapshot, falling back to `e.Loaded.Merge(name)` when the snapshot is empty (old `state.json`); if `st.StartedAt` differs from `prev.StartedAt`, discard `prev`; `DeriveVPN` → `SaveBaseline`; build report (name, running, hostname, load, interfaces, vpn) and print text or `printStructured`. If not running: known = `vmDefined` → `e.Loaded.Merge(name)` (error → return it) and stopped report via `ExpectationsFromVM`; else state dir has `disk.qcow2` → stopped report with `VPN` empty; else error `VM %q: no such VM`. Stopped text prints `name  stopped` plus configured VPN kinds; structured output has `running: false` and `vpn` entries with `state: "down"`, `activity: "unknown"`. Exit 0 for stopped.

- [ ] **Step 1: Write the failing test**

  In `cmd/microvm/main_test.go`: `TestStatusUnknownVM` — run `newRootCmd()` with args `["status", "definitely-not-a-vm-xyz"]` and assert a non-nil error. `TestStatusRegistered` — `--help` output contains `status`.

- [ ] **Step 2: Run test to verify it fails**

  Run: `go test ./cmd/microvm/ -run 'TestStatus' -v`
  Expected: FAIL — `status` is an unknown command.

- [ ] **Step 3: Implement `cmd/microvm/cmd_status.go` and register it**

  Follow `runList` (`cmd_lifecycle.go:360`) for the text/structured split and `newListCmd` for flag wiring. Register `root.AddCommand(newStatusCmd())` next to `newListCmd()` in `main.go:154`.

- [ ] **Step 4: Run test to verify it passes**

  Run: `go test ./... -v`
  Expected: PASS.

- [ ] **Step 5: Commit**

  ```bash
  git add cmd/microvm/cmd_status.go cmd/microvm/main.go cmd/microvm/main_test.go
  git commit -m "cli: add microvm status via QEMU guest agent"
  ```

### Task 7: Documentation and full verification

**Files:**
- Modify: `README.md`

- [ ] **Step 1: Document `status`**

  In `README.md`'s Lifecycle and helpers block (after `microvm ls` lines) add:
  ```bash
  microvm status devbox        # guest IP/hostname/load + VPN up/down (via qemu-ga)
  microvm status devbox -o json
  ```
  Add one short paragraph: status talks to the guest agent over virtio-serial (needs a `q35` VM on an image built with `qemu-guest-agent`; rebuild with `make image` / next artifacts release), reports `up` as interface+IP (+route), and rx/tx rates are a hint from repeated runs, not a handshake proof.

- [ ] **Step 2: Verify**

  Run: `go vet ./... && go test ./...`
  Expected: PASS, no vet findings.

- [ ] **Step 3: Commit**

  ```bash
  git add README.md
  git commit -m "docs: document microvm status via QEMU guest agent"
  ```

## Self-Review Notes

- Spec coverage: QGA client (T1), device (T2), engine/socket/snapshot/cleanup (T3), guest install/start (T4), derivation + baseline (T5), CLI stopped/running/output (T6), docs (T7). Non-goals (no kernel/agent/fork/guest-exec) are enforced by absence of tasks; `ocserv` skip and `machine: microvm` error are covered in T5/T6.
- Type consistency: `qemu.Interface`/`Route`/`Load` defined once in T1, consumed in T5/T6; `vm.VPNStatus`/`StatusExpectations`/`Baseline` defined once in T5; `State` fields defined in T3 and read in T5/T6.
- Review Focus items map to tests: dial timeout → T6 error handling (dial against a missing socket path in a manual check + code path); sorted candidates → T5; canonical IPv4 → T5; concurrent baseline → T5 tmp+rename (unit-level; live concurrency is inherently racy and only required to be non-corrupting); stop-between-checks → T6 dial-error path.
