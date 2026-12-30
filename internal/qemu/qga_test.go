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

// fixed guest-network-get-interfaces payload: one eth0 with IPv4/IPv6
// addresses and statistics, one tailscale0 without statistics. Must be a
// single line, like the real agent's output.
const fakeIfacesPayload = `[{"name": "eth0", "hardware-address": "52:54:00:12:34:56",` +
	`"ip-addresses": [` +
	`{"ip-address": "10.0.2.15", "ip-address-type": "ipv4", "prefix": 24},` +
	`{"ip-address": "fe80::a00:27ff:fe19:b2c9", "ip-address-type": "ipv6", "prefix": 64}],` +
	`"statistics": {"rx-bytes": 1000, "rx-packets": 10, "rx-errs": 1, "rx-dropped": 2,` +
	`"tx-bytes": 3000, "tx-packets": 30, "tx-errs": 3, "tx-dropped": 4}},` +
	`{"name": "tailscale0", "hardware-address": "",` +
	`"ip-addresses": [{"ip-address": "100.64.0.5", "ip-address-type": "ipv4", "prefix": 32}],` +
	`"statistics": null}]`

// startFakeQGA starts a fake QGA server on a unix socket under t.TempDir and
// returns its path. It answers guest-sync-delimited (echoing the id),
// guest-info, and guest-network-get-interfaces with fixed payloads; every
// other command (e.g. guest-network-get-route when unsupported) gets a
// CommandNotFound error. Responses are 0xFF-prefixed like the real agent.
func startFakeQGA(t *testing.T) string {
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
			var req struct {
				Execute string `json:"execute"`
				ID      int64  `json:"id"`
			}
			if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
				continue
			}
			var resp []byte
			switch req.Execute {
			case "guest-sync-delimited":
				resp = []byte(`{"return": ` + strconv.FormatInt(req.ID, 10) + `}`)
			case "guest-info":
				resp = []byte(`{"return": {"version": "9.0.0", "supported_commands": [{"name": "guest-network-get-interfaces", "enabled": true, "success-response": true}]}}`)
			case "guest-network-get-interfaces":
				// Real QGA returns a bare array here (QAPI: guest-network-get-interfaces).
				resp = []byte(`{"return": ` + fakeIfacesPayload + `}`)
			default:
				resp = []byte(`{"error": {"class": "CommandNotFound", "desc": "unknown"}}`)
			}
			if _, err := conn.Write(append(append([]byte{0xFF}, resp...), '\n')); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return path
}

func TestDialQGAAndInterfaces(t *testing.T) {
	path := startFakeQGA(t)
	c, err := DialQGA(path, 3*time.Second)
	if err != nil {
		t.Fatalf("DialQGA: %v", err)
	}
	defer c.Close()

	info, err := c.Info()
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if len(info.SupportedCommands) == 0 || info.SupportedCommands[0] != "guest-network-get-interfaces" {
		t.Fatalf("SupportedCommands[0] = %v, want guest-network-get-interfaces", info.SupportedCommands)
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

func TestQGAErrorResponse(t *testing.T) {
	path := startFakeQGA(t)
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
