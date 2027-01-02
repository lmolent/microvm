package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"microvm/internal/paths"
	"microvm/internal/qemu"
	"microvm/internal/vm"
)

const fakeStatusIfacesPayload = `[{"name": "eth0", "hardware-address": "52:54:00:12:34:56",` +
	`"ip-addresses": [{"ip-address": "10.0.2.15", "ip-address-type": "ipv4", "prefix": 24}],` +
	`"statistics": {"rx-bytes": 100, "rx-packets": 1, "rx-errs": 0, "rx-dropped": 0,` +
	`"tx-bytes": 100, "tx-packets": 1, "tx-errs": 0, "tx-dropped": 0}},` +
	`{"name": "tailscale0", "hardware-address": "",` +
	`"ip-addresses": [{"ip-address": "100.64.0.5", "ip-address-type": "ipv4", "prefix": 32}],` +
	`"statistics": {"rx-bytes": 2000, "rx-packets": 10, "rx-errs": 0, "rx-dropped": 0,` +
	`"tx-bytes": 500, "tx-packets": 5, "tx-errs": 0, "tx-dropped": 0}}]`

const fakeStatusRoutesPayload = `[{"iface": "eth0", "destination": "0.0.0.0", "metric": 100,` +
	`"gateway": "10.0.2.2", "mask": "0.0.0.0", "mtu": 1500, "version": 4},` +
	`{"iface": "tailscale0", "destination": "100.64.0.0", "metric": 0,` +
	`"mask": "255.255.255.255", "version": 4}]`

// fakeStatusQGA is a controllable QGA server for CLI tests: enabled
// drives guest-info, fail makes a command answer with an error, and
// calls records how many times each command was requested.
type fakeStatusQGA struct {
	enabled map[string]bool
	fail    map[string]bool

	mu    sync.Mutex
	calls map[string]int
}

func (f *fakeStatusQGA) enabledCmd(name string) bool {
	if f.enabled == nil {
		return true
	}
	return f.enabled[name]
}

func (f *fakeStatusQGA) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func startFakeStatusQGA(t *testing.T, fake *fakeStatusQGA) string {
	t.Helper()
	fake.calls = map[string]int{}
	path := filepath.Join(t.TempDir(), "qga.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			handleFakeStatusQGAConn(conn, fake)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return path
}

func handleFakeStatusQGAConn(conn net.Conn, fake *fakeStatusQGA) {
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) > 0 && line[0] == 0xFF {
			line = line[1:]
		}
		var req struct {
			Execute   string `json:"execute"`
			Arguments struct {
				ID *int64 `json:"id"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			continue
		}
		fake.mu.Lock()
		fake.calls[req.Execute]++
		fake.mu.Unlock()

		var resp []byte
		if req.Execute != "guest-sync-delimited" && fake.fail[req.Execute] {
			resp = []byte(`{"error": {"class": "CommandNotFound", "desc": "boom"}}`)
		} else {
			switch req.Execute {
			case "guest-sync-delimited":
				if req.Arguments.ID == nil {
					resp = []byte(`{"error": {"class": "GenericError", "desc": "Parameter 'id' is missing"}}`)
					break
				}
				resp = []byte(`{"return": ` + strconv.FormatInt(*req.Arguments.ID, 10) + `}`)
			case "guest-info":
				names := []string{"guest-network-get-interfaces", "guest-get-host-name", "guest-network-get-route", "guest-get-load"}
				cmds := make([]map[string]any, 0, len(names))
				for _, name := range names {
					cmds = append(cmds, map[string]any{"name": name, "enabled": fake.enabledCmd(name), "success-response": true})
				}
				b, _ := json.Marshal(map[string]any{"return": map[string]any{"version": "10.0.0", "supported_commands": cmds}})
				resp = b
			case "guest-network-get-interfaces":
				resp = []byte(`{"return": ` + fakeStatusIfacesPayload + `}`)
			case "guest-network-get-route":
				resp = []byte(`{"return": ` + fakeStatusRoutesPayload + `}`)
			case "guest-get-host-name":
				resp = []byte(`{"return": {"host-name": "vm-guest"}}`)
			case "guest-get-load":
				resp = []byte(`{"return": {"load1m": 0.42, "load5m": 0.31, "load15m": 0.25}}`)
			default:
				resp = []byte(`{"error": {"class": "CommandNotFound", "desc": "unknown"}}`)
			}
		}
		out := make([]byte, 0, len(resp)+2)
		if req.Execute == "guest-sync-delimited" {
			out = append(out, 0xFF)
		}
		out = append(out, resp...)
		out = append(out, '\n')
		if _, err := conn.Write(out); err != nil {
			return
		}
	}
}

// installFakeDialer redirects dialQGA at the fake socket, ignoring the
// QGAPath carried by the fabricated state.
func installFakeDialer(t *testing.T, fakePath string) {
	t.Helper()
	orig := dialQGA
	dialQGA = func(_ string, timeout time.Duration) (*qemu.QGAClient, error) {
		return qemu.DialQGA(fakePath, timeout)
	}
	t.Cleanup(func() { dialQGA = orig })
}

type statusRunningReport struct {
	Name       string          `json:"name"`
	Running    bool            `json:"running"`
	Hostname   string          `json:"hostname,omitempty"`
	Load       json.RawMessage `json:"load,omitempty"`
	Interfaces []any           `json:"interfaces"`
	VPN        []struct {
		Kind     string `json:"kind"`
		Iface    string `json:"iface,omitempty"`
		State    string `json:"state"`
		Route    bool   `json:"route"`
		Activity string `json:"activity"`
	} `json:"vpn"`
}

func parseRunningReport(t *testing.T, out string) statusRunningReport {
	t.Helper()
	var report statusRunningReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("status JSON: %v\noutput: %s", err, out)
	}
	return report
}

func TestRunStatusRunningGatingAndBaseline(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fake := &fakeStatusQGA{enabled: map[string]bool{
		"guest-network-get-interfaces": true,
		"guest-get-host-name":          true,
		"guest-network-get-route":      true,
		"guest-get-load":               false, // listed but disabled
	}}
	installFakeDialer(t, startFakeStatusQGA(t, fake))

	started := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st := &vm.State{Name: "runvm", QGAPath: "/ignored/qga.sock", StartedAt: started, VPN: []string{"tailscale"}}
	out, err := captureStdout(t, func() error {
		return runStatusRunning("runvm", &vm.Engine{}, st, "json")
	})
	if err != nil {
		t.Fatalf("runStatusRunning: %v", err)
	}
	report := parseRunningReport(t, out)
	if !report.Running || report.Name != "runvm" || report.Hostname != "vm-guest" {
		t.Fatalf("report = %+v, want running runvm/vm-guest", report)
	}
	if len(report.Load) != 0 {
		t.Fatalf("report.load = %s, want omitted for disabled guest-get-load", report.Load)
	}
	if len(report.Interfaces) != 2 {
		t.Fatalf("report.interfaces = %d, want 2", len(report.Interfaces))
	}
	if len(report.VPN) != 1 || report.VPN[0].Kind != "tailscale" || report.VPN[0].Iface != "tailscale0" ||
		report.VPN[0].State != "up" || !report.VPN[0].Route || report.VPN[0].Activity != "unknown" {
		t.Fatalf("report.vpn = %+v, want tailscale up with route, unknown activity", report.VPN)
	}
	if fake.count("guest-get-load") != 0 {
		t.Fatalf("guest-get-load called %d times, want 0 (disabled)", fake.count("guest-get-load"))
	}
	if fake.count("guest-network-get-route") != 1 {
		t.Fatalf("guest-network-get-route called %d times, want 1", fake.count("guest-network-get-route"))
	}
	// The saved baseline must be stamped with this boot's StartedAt.
	base := vm.LoadBaseline("runvm")
	if !base.StartedAt.Equal(started) {
		t.Fatalf("baseline StartedAt = %v, want %v", base.StartedAt, started)
	}
	entry, ok := base.Ifaces["tailscale0"]
	if !ok || entry.RxBytes != 2000 || entry.TxBytes != 500 || !entry.HasStats || entry.IP != "100.64.0.5" {
		t.Fatalf("baseline tailscale0 = %+v (present=%v), want 2000/500 HasStats 100.64.0.5", entry, ok)
	}
}

func TestRunStatusRunningOptionalFailuresBestEffort(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fake := &fakeStatusQGA{fail: map[string]bool{
		"guest-network-get-route": true,
		"guest-get-load":          true,
	}}
	installFakeDialer(t, startFakeStatusQGA(t, fake))

	started := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st := &vm.State{Name: "runvm", QGAPath: "/ignored/qga.sock", StartedAt: started, VPN: []string{"tailscale"}}
	out, err := captureStdout(t, func() error {
		return runStatusRunning("runvm", &vm.Engine{}, st, "json")
	})
	if err != nil {
		t.Fatalf("runStatusRunning with failing optional commands: %v", err)
	}
	report := parseRunningReport(t, out)
	if len(report.Load) != 0 {
		t.Fatalf("report.load = %s, want omitted on load failure", report.Load)
	}
	if len(report.VPN) != 1 || report.VPN[0].State != "up" || report.VPN[0].Route {
		t.Fatalf("report.vpn = %+v, want tailscale up with route false on route failure", report.VPN)
	}
	if fake.count("guest-network-get-route") != 1 || fake.count("guest-get-load") != 1 {
		t.Fatalf("optional commands attempted = route %d load %d, want 1 each", fake.count("guest-network-get-route"), fake.count("guest-get-load"))
	}
	if base := vm.LoadBaseline("runvm"); !base.StartedAt.Equal(started) {
		t.Fatalf("baseline StartedAt = %v, want %v (baseline must survive optional failures)", base.StartedAt, started)
	}
}

func TestStatusStoppedStateSnapshotPreferredOverDiskOnly(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MICROVM_CONFIG", writeStatusTestConfig(t, "vms: {}\n"))
	dir := paths.VMStateDir("statevm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "disk.qcow2"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	state := `{"name": "statevm", "started_at": "2026-12-30T12:00:00Z", "vpn": ["tailscale"]}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error {
		root := newRootCmd()
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs([]string{"status", "statevm", "--json"})
		return root.Execute()
	})
	if err != nil {
		t.Fatalf("status statevm: %v", err)
	}
	var report struct {
		Running bool `json:"running"`
		VPN     []struct {
			Kind  string `json:"kind"`
			State string `json:"state"`
		} `json:"vpn"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("status JSON: %v\noutput: %s", err, out)
	}
	if report.Running || len(report.VPN) != 1 || report.VPN[0].Kind != "tailscale" || report.VPN[0].State != "down" {
		t.Fatalf("report = %+v, want stopped with snapshot tailscale down (not disk-only empty)", report)
	}
}
