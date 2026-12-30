package qemu

import (
	"bufio"
	"encoding/json"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Fixed single-line guest-network-get-interfaces payload (the real agent
// emits one line per response): eth0 with IPv4/IPv6 addresses and
// statistics, tailscale0 without statistics.
const fakeIfacesPayload = `[{"name": "eth0", "hardware-address": "52:54:00:12:34:56",` +
	`"ip-addresses": [` +
	`{"ip-address": "10.0.2.15", "ip-address-type": "ipv4", "prefix": 24},` +
	`{"ip-address": "fe80::a00:27ff:fe19:b2c9", "ip-address-type": "ipv6", "prefix": 64}],` +
	`"statistics": {"rx-bytes": 1000, "rx-packets": 10, "rx-errs": 1, "rx-dropped": 2,` +
	`"tx-bytes": 3000, "tx-packets": 30, "tx-errs": 3, "tx-dropped": 4}},` +
	`{"name": "tailscale0", "hardware-address": "",` +
	`"ip-addresses": [{"ip-address": "100.64.0.5", "ip-address-type": "ipv4", "prefix": 32}],` +
	`"statistics": null}]`

// guest-network-get-route returns a bare array of GuestNetworkRoute (QAPI).
const fakeRoutesPayload = `[{"iface": "eth0", "destination": "0.0.0.0", "metric": 100,` +
	`"gateway": "10.0.2.2", "mask": "0.0.0.0", "mtu": 1500, "version": 4},` +
	`{"iface": "tailscale0", "destination": "100.64.0.0", "metric": 0,` +
	`"mask": "255.255.255.255", "version": 4}]`

// fakeQGAOpts tunes the fake agent. unsupported lists commands that answer
// with a CommandNotFound error (simulating an older agent). disabled lists
// commands guest-info reports with enabled:false.
type fakeQGAOpts struct {
	unsupported map[string]bool
	disabled    map[string]bool
}

// startFakeQGA starts a fake QGA server on a unix socket under t.TempDir and
// returns its path. It mirrors the real agent's wire format: single-line
// JSON responses, only the guest-sync-delimited response prefixed with 0xFF,
// bare-array returns for interfaces and routes, guest-get-host-name returning
// {"host-name": ...}.
func startFakeQGA(t *testing.T, opts fakeQGAOpts) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "qga.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		sc := bufio.NewScanner(conn)
		for sc.Scan() {
			line := sc.Bytes()
			if len(line) > 0 && line[0] == 0xFF {
				line = line[1:] // client may prefix the sync request with 0xFF
			}
			var req fakeQGARequest
			if err := json.Unmarshal(line, &req); err != nil {
				continue
			}
			resp, err := fakeQGAReply(req, opts)
			if err != nil {
				return
			}
			out := make([]byte, 0, len(resp)+2)
			if req.Execute == "guest-sync-delimited" {
				out = append(out, 0xFF) // only the sync response carries the sentinel
			}
			out = append(out, resp...)
			out = append(out, '\n')
			if _, err := conn.Write(out); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return path
}

type fakeQGARequest struct {
	Execute   string `json:"execute"`
	Arguments struct {
		ID *int64 `json:"id"`
	} `json:"arguments"`
}

func fakeQGAReply(req fakeQGARequest, opts fakeQGAOpts) ([]byte, error) {
	if opts.unsupported[req.Execute] {
		return []byte(`{"error": {"class": "CommandNotFound", "desc": "unknown"}}`), nil
	}
	switch req.Execute {
	case "guest-sync-delimited":
		// Real qemu-ga: id is a required integer under "arguments";
		// a top-level id is "Parameter 'id' is missing".
		if req.Arguments.ID == nil {
			return []byte(`{"error": {"class": "GenericError", "desc": "Parameter 'id' is missing"}}`), nil
		}
		return []byte(`{"return": ` + strconv.FormatInt(*req.Arguments.ID, 10) + `}`), nil
	case "guest-info":
		names := []string{"guest-network-get-interfaces", "guest-get-host-name", "guest-network-get-route", "guest-get-load"}
		cmds := make([]map[string]any, 0, len(names))
		for _, name := range names {
			cmds = append(cmds, map[string]any{"name": name, "enabled": !opts.disabled[name], "success-response": true})
		}
		b, _ := json.Marshal(map[string]any{"return": map[string]any{"version": "9.0.0", "supported_commands": cmds}})
		return b, nil
	case "guest-network-get-interfaces":
		return []byte(`{"return": ` + fakeIfacesPayload + `}`), nil
	case "guest-network-get-route":
		return []byte(`{"return": ` + fakeRoutesPayload + `}`), nil
	case "guest-get-host-name":
		return []byte(`{"return": {"host-name": "vm-guest"}}`), nil
	case "guest-get-load":
		return []byte(`{"return": {"load1m": 0.42, "load5m": 0.31, "load15m": 0.25}}`), nil
	}
	return []byte(`{"error": {"class": "CommandNotFound", "desc": "unknown"}}`), nil
}

func TestDialQGAAndInterfaces(t *testing.T) {
	path := startFakeQGA(t, fakeQGAOpts{})
	c, err := DialQGA(path, 3*time.Second)
	if err != nil {
		t.Fatalf("DialQGA: %v", err)
	}
	defer c.Close()

	info, err := c.Info()
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if len(info.SupportedCommands) == 0 || info.SupportedCommands[0].Name != "guest-network-get-interfaces" {
		t.Fatalf("SupportedCommands[0] = %v, want guest-network-get-interfaces", info.SupportedCommands)
	}
	if !info.CommandEnabled("guest-network-get-interfaces") || !info.CommandEnabled("guest-get-host-name") {
		t.Fatalf("CommandEnabled = %v, want interfaces/hostname enabled", info.SupportedCommands)
	}

	ifaces, err := c.NetworkInterfaces()
	if err != nil {
		t.Fatalf("NetworkInterfaces: %v", err)
	}
	if len(ifaces) != 2 {
		t.Fatalf("got %d interfaces, want 2", len(ifaces))
	}
	eth := ifaces[0]
	if eth.Name != "eth0" || eth.HardwareAddress != "52:54:00:12:34:56" {
		t.Fatalf("iface[0] = %+v, want eth0 with MAC", eth)
	}
	if len(eth.IPAddresses) != 2 ||
		eth.IPAddresses[0].IP != "10.0.2.15" || eth.IPAddresses[0].Type != "ipv4" || eth.IPAddresses[0].Prefix != 24 ||
		eth.IPAddresses[1].IP != "fe80::a00:27ff:fe19:b2c9" || eth.IPAddresses[1].Type != "ipv6" || eth.IPAddresses[1].Prefix != 64 {
		t.Fatalf("eth0 ip-addresses = %+v", eth.IPAddresses)
	}
	if eth.Statistics == nil || eth.Statistics.RxBytes != 1000 || eth.Statistics.RxPackets != 10 ||
		eth.Statistics.RxErrs != 1 || eth.Statistics.RxDropped != 2 ||
		eth.Statistics.TxBytes != 3000 || eth.Statistics.TxPackets != 30 ||
		eth.Statistics.TxErrs != 3 || eth.Statistics.TxDropped != 4 {
		t.Fatalf("eth0 statistics = %+v", eth.Statistics)
	}
	ts := ifaces[1]
	if ts.Name != "tailscale0" || len(ts.IPAddresses) != 1 ||
		ts.IPAddresses[0].IP != "100.64.0.5" || ts.IPAddresses[0].Prefix != 32 {
		t.Fatalf("iface[1] = %+v, want tailscale0 100.64.0.5/32", ts)
	}
	if ts.Statistics != nil {
		t.Fatalf("tailscale0 statistics = %+v, want nil", ts.Statistics)
	}
}

func TestInfoDisabledCommands(t *testing.T) {
	path := startFakeQGA(t, fakeQGAOpts{disabled: map[string]bool{
		"guest-network-get-route": true,
		"guest-get-load":          true,
	}})
	c, err := DialQGA(path, 3*time.Second)
	if err != nil {
		t.Fatalf("DialQGA: %v", err)
	}
	defer c.Close()

	info, err := c.Info()
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if !info.CommandEnabled("guest-network-get-interfaces") || !info.CommandEnabled("guest-get-host-name") {
		t.Fatalf("enabled commands lost: %+v", info.SupportedCommands)
	}
	if info.CommandEnabled("guest-network-get-route") || info.CommandEnabled("guest-get-load") {
		t.Fatalf("disabled commands reported enabled: %+v", info.SupportedCommands)
	}
	if info.CommandEnabled("guest-no-such-command") {
		t.Fatal("unknown command reported enabled")
	}
}

func TestQGANetworkRoutes(t *testing.T) {
	path := startFakeQGA(t, fakeQGAOpts{})
	c, err := DialQGA(path, 3*time.Second)
	if err != nil {
		t.Fatalf("DialQGA: %v", err)
	}
	defer c.Close()

	routes, err := c.NetworkRoutes()
	if err != nil {
		t.Fatalf("NetworkRoutes: %v", err)
	}
	if len(routes) != 2 {
		t.Fatalf("got %d routes, want 2", len(routes))
	}
	def := routes[0]
	if def.Iface != "eth0" || def.Destination != "0.0.0.0" || def.Metric != 100 ||
		def.Gateway != "10.0.2.2" || def.Mask != "0.0.0.0" || def.MTU != 1500 || def.Version != 4 {
		t.Fatalf("route[0] = %+v, want default route via eth0", def)
	}
	ts := routes[1]
	if ts.Iface != "tailscale0" || ts.Destination != "100.64.0.0" || ts.Version != 4 {
		t.Fatalf("route[1] = %+v, want tailscale0 route", ts)
	}
}

func TestQGAHostNameAndLoad(t *testing.T) {
	path := startFakeQGA(t, fakeQGAOpts{})
	c, err := DialQGA(path, 3*time.Second)
	if err != nil {
		t.Fatalf("DialQGA: %v", err)
	}
	defer c.Close()

	name, err := c.HostName()
	if err != nil {
		t.Fatalf("HostName: %v", err)
	}
	if name != "vm-guest" {
		t.Fatalf("HostName = %q, want vm-guest", name)
	}

	load, err := c.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if load.Load1m != 0.42 || load.Load5m != 0.31 || load.Load15m != 0.25 {
		t.Fatalf("Load = %+v, want 0.42/0.31/0.25", load)
	}
}

func TestQGAErrorResponse(t *testing.T) {
	path := startFakeQGA(t, fakeQGAOpts{
		unsupported: map[string]bool{"guest-network-get-route": true},
	})
	c, err := DialQGA(path, 3*time.Second)
	if err != nil {
		t.Fatalf("DialQGA: %v", err)
	}
	defer c.Close()

	_, err = c.NetworkRoutes()
	if err == nil {
		t.Fatal("NetworkRoutes: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "CommandNotFound") {
		t.Fatalf("NetworkRoutes error = %q, want it to contain CommandNotFound", err)
	}
}

// TestQGASyncIgnoresStaleReturns checks the stale-stream protocol: unparseable
// lines and parseable returns with a different id must be skipped until the
// echoed id arrives.
func TestQGASyncIgnoresStaleReturns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qga.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		sc := bufio.NewScanner(conn)
		for sc.Scan() {
			line := sc.Bytes()
			if len(line) > 0 && line[0] == 0xFF {
				line = line[1:] // client prefixes the sync request with 0xFF
			}
			var req fakeQGARequest
			if err := json.Unmarshal(line, &req); err != nil {
				continue
			}
			if req.Execute != "guest-sync-delimited" {
				continue
			}
			// Stale junk from a previous client, then a stale integer return,
			// then the real echo (with the 0xFF sentinel).
			conn.Write([]byte("{not json\n"))
			conn.Write([]byte("{\"return\": 12345}\n"))
			if req.Arguments.ID == nil {
				conn.Write([]byte("{\"error\": {\"class\": \"GenericError\", \"desc\": \"Parameter 'id' is missing\"}}\n"))
				continue
			}
			conn.Write([]byte("\xff{\"return\": " + strconv.FormatInt(*req.Arguments.ID, 10) + "}\n"))
		}
	}()
	t.Cleanup(func() { ln.Close() })

	c, err := DialQGA(path, 3*time.Second)
	if err != nil {
		t.Fatalf("DialQGA with stale stream: %v", err)
	}
	c.Close()
}

// TestQGADeadAgentTimeout checks that a socket that accepts but never answers
// (dead guest agent) makes DialQGA fail within roughly the timeout instead of
// hanging forever.
func TestQGADeadAgentTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qga.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	// Accept connections but never reply.
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn // hold it open, say nothing
		}
	}()
	t.Cleanup(func() { ln.Close() })

	start := time.Now()
	_, err = DialQGA(path, 500*time.Millisecond)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("DialQGA against dead agent: expected error, got nil")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("DialQGA took %v, want bounded by ~500ms timeout", elapsed)
	}
	if !strings.Contains(err.Error(), "timeout") && !strings.Contains(err.Error(), "i/o timeout") {
		t.Logf("note: error does not mention timeout: %v", err)
	}
}
