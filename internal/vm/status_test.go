package vm

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"microvm/internal/config"
	"microvm/internal/paths"
	"microvm/internal/qemu"
)

func iface(name, ip string, rx, tx uint64) qemu.Interface {
	if ip == "" {
		return qemu.Interface{Name: name}
	}
	return qemu.Interface{
		Name:        name,
		IPAddresses: []qemu.IPAddr{{IP: ip, Type: "ipv4", Prefix: 24}},
		Statistics:  &qemu.InterfaceStats{RxBytes: rx, TxBytes: tx},
	}
}

func TestCanonicalIP(t *testing.T) {
	if got := CanonicalIP(qemu.Interface{IPAddresses: []qemu.IPAddr{
		{IP: "fd00::1", Type: "ipv6", Prefix: 64},
		{IP: "100.64.0.5", Type: "ipv4", Prefix: 32},
	}}); got != "100.64.0.5" {
		t.Errorf("CanonicalIP(v6 first, v4 second) = %q, want 100.64.0.5", got)
	}
	if got := CanonicalIP(qemu.Interface{IPAddresses: []qemu.IPAddr{
		{IP: "fd00::1", Type: "ipv6", Prefix: 64},
	}}); got != "fd00::1" {
		t.Errorf("CanonicalIP(v6 only) = %q, want fd00::1", got)
	}
	if got := CanonicalIP(qemu.Interface{}); got != "" {
		t.Errorf("CanonicalIP(no addresses) = %q, want empty", got)
	}
}

func TestDeriveVPN(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	tsPrev := Baseline{
		StartedAt: now.Add(-time.Hour),
		Ifaces: map[string]BaselineEntry{
			"tailscale0": {IP: "100.64.0.5", RxBytes: 1000, TxBytes: 500, HasStats: true, At: now.Add(-10 * time.Second)},
		},
	}

	cases := []struct {
		name    string
		expects StatusExpectations
		ifaces  []qemu.Interface
		routes  []qemu.Route
		prev    Baseline
		want    []VPNStatus
		checkNB func(t *testing.T, next Baseline)
	}{
		{
			name:    "tailscale up, first run",
			expects: StatusExpectations{VPN: []string{"tailscale"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.5", 2000, 500), iface("eth0", "10.0.2.15", 1, 1)},
			routes:  []qemu.Route{{Iface: "tailscale0", Destination: "0.0.0.0"}},
			want: []VPNStatus{{
				Kind: "tailscale", Iface: "tailscale0", Source: "configured",
				State: "up", IP: "100.64.0.5", Route: true,
				Candidates: []string{"tailscale0"}, Activity: ActivityUnknown,
			}},
			checkNB: func(t *testing.T, next Baseline) {
				if next.Ifaces["tailscale0"].RxBytes != 2000 || next.Ifaces["tailscale0"].TxBytes != 500 || !next.Ifaces["tailscale0"].HasStats {
					t.Errorf("next baseline tailscale0 = %+v, want rx 2000 tx 500 with HasStats", next.Ifaces["tailscale0"])
				}
				if _, ok := next.Ifaces["eth0"]; !ok {
					t.Errorf("next baseline missing eth0 (every interface with IP must be recorded): %+v", next.Ifaces)
				}
				if !next.Ifaces["tailscale0"].At.Equal(now) {
					t.Errorf("next baseline tailscale0 at = %v, want %v", next.Ifaces["tailscale0"].At, now)
				}
			},
		},
		{
			name:    "tailscale missing is down",
			expects: StatusExpectations{VPN: []string{"tailscale"}},
			ifaces:  []qemu.Interface{iface("eth0", "10.0.2.15", 1, 1)},
			want: []VPNStatus{{
				Kind: "tailscale", Source: "configured", State: "down",
				Candidates: []string{"tailscale0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "wg configured ignores stray wg9",
			expects: StatusExpectations{VPN: []string{"wg"}, WgConf: true},
			ifaces:  []qemu.Interface{iface("wg9", "10.9.0.9", 9, 9), iface("wg0", "10.6.0.2", 10, 20)},
			want: []VPNStatus{{
				Kind: "wg", Iface: "wg0", Source: "configured", State: "up",
				IP: "10.6.0.2", Candidates: []string{"wg0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "wg configured down when wg0 absent despite wg9",
			expects: StatusExpectations{VPN: []string{"wg"}, WgConf: true},
			ifaces:  []qemu.Interface{iface("wg9", "10.9.0.9", 9, 9)},
			want: []VPNStatus{{
				Kind: "wg", Source: "configured", State: "down",
				Candidates: []string{"wg0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "wg fallback sorted, first with IP wins",
			expects: StatusExpectations{VPN: []string{"wg"}},
			ifaces:  []qemu.Interface{iface("wg2", "10.6.0.3", 0, 0), iface("wg1", "10.6.0.2", 0, 0)},
			want: []VPNStatus{{
				Kind: "wg", Iface: "wg1", Source: "fallback", State: "up",
				IP: "10.6.0.2", Candidates: []string{"wg1", "wg2"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "wg fallback skips interfaces without IP",
			expects: StatusExpectations{VPN: []string{"wg"}},
			ifaces:  []qemu.Interface{iface("wg1", "", 0, 0), iface("wg2", "10.6.0.3", 0, 0)},
			want: []VPNStatus{{
				Kind: "wg", Iface: "wg2", Source: "fallback", State: "up",
				IP: "10.6.0.3", Candidates: []string{"wg2"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "openconnect configured",
			expects: StatusExpectations{VPN: []string{"openconnect"}, OpenConnectIface: "osk0"},
			ifaces:  []qemu.Interface{iface("osk0", "172.16.0.2", 0, 0)},
			want: []VPNStatus{{
				Kind: "openconnect", Iface: "osk0", Source: "configured", State: "up",
				IP: "172.16.0.2", Candidates: []string{"osk0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "openconnect fallback tun",
			expects: StatusExpectations{VPN: []string{"openconnect"}},
			ifaces:  []qemu.Interface{iface("tun1", "10.1.0.2", 0, 0), iface("tun0", "10.1.0.1", 0, 0)},
			want: []VPNStatus{{
				Kind: "openconnect", Iface: "tun0", Source: "fallback", State: "up",
				IP: "10.1.0.1", Candidates: []string{"tun0", "tun1"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "openconnect fallback excludes other kinds and lo/eth0",
			expects: StatusExpectations{VPN: []string{"tailscale", "openconnect"}},
			ifaces: []qemu.Interface{
				iface("tailscale0", "100.64.0.5", 0, 0), iface("eth0", "10.0.2.15", 0, 0),
				iface("lo", "127.0.0.1", 0, 0), iface("veth0", "10.7.0.2", 0, 0),
			},
			want: []VPNStatus{
				{
					Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
					IP: "100.64.0.5", Candidates: []string{"tailscale0"}, Activity: ActivityUnknown,
				},
				{
					Kind: "openconnect", Iface: "veth0", Source: "fallback", State: "up",
					IP: "10.7.0.2", Candidates: []string{"veth0"}, Activity: ActivityUnknown,
				},
			},
		},
		{
			name:    "openconnect fallback down with only eth0 and tailscale0",
			expects: StatusExpectations{VPN: []string{"tailscale", "openconnect"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.5", 0, 0), iface("eth0", "10.0.2.15", 0, 0)},
			want: []VPNStatus{
				{
					Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
					IP: "100.64.0.5", Candidates: []string{"tailscale0"}, Activity: ActivityUnknown,
				},
				{Kind: "openconnect", Source: "fallback", State: "down", Activity: ActivityUnknown},
			},
		},
		{
			name:    "openconnect fallback prefers tun over leftover",
			expects: StatusExpectations{VPN: []string{"openconnect"}},
			ifaces:  []qemu.Interface{iface("veth0", "10.7.0.2", 0, 0), iface("tun0", "10.1.0.1", 0, 0)},
			want: []VPNStatus{{
				Kind: "openconnect", Iface: "tun0", Source: "fallback", State: "up",
				IP: "10.1.0.1", Candidates: []string{"tun0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "ocserv and unknown kinds skipped, order preserved",
			expects: StatusExpectations{VPN: []string{"ocserv", "bogus", "tailscale"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.5", 0, 0)},
			want: []VPNStatus{{
				Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
				IP: "100.64.0.5", Candidates: []string{"tailscale0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "activity active",
			expects: StatusExpectations{VPN: []string{"tailscale"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.5", 2000, 500)},
			prev:    tsPrev,
			want: []VPNStatus{{
				Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
				IP: "100.64.0.5", Candidates: []string{"tailscale0"},
				Activity: ActivityActive, RxRate: 100, TxRate: 0,
			}},
			checkNB: func(t *testing.T, next Baseline) {
				if !next.StartedAt.Equal(tsPrev.StartedAt) {
					t.Errorf("next.StartedAt = %v, want preserved %v", next.StartedAt, tsPrev.StartedAt)
				}
			},
		},
		{
			name:    "activity idle",
			expects: StatusExpectations{VPN: []string{"tailscale"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.5", 1000, 500)},
			prev:    tsPrev,
			want: []VPNStatus{{
				Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
				IP: "100.64.0.5", Candidates: []string{"tailscale0"}, Activity: ActivityIdle,
			}},
		},
		{
			name:    "activity active at exactly 5s boundary",
			expects: StatusExpectations{VPN: []string{"tailscale"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.5", 2000, 500)},
			prev: Baseline{Ifaces: map[string]BaselineEntry{
				"tailscale0": {IP: "100.64.0.5", RxBytes: 1000, TxBytes: 500, HasStats: true, At: now.Add(-5 * time.Second)},
			}},
			want: []VPNStatus{{
				Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
				IP: "100.64.0.5", Candidates: []string{"tailscale0"},
				Activity: ActivityActive, RxRate: 200, TxRate: 0,
			}},
		},
		{
			name:    "activity unknown on tx-only counter decrease",
			expects: StatusExpectations{VPN: []string{"tailscale"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.5", 2000, 499)},
			prev:    tsPrev,
			want: []VPNStatus{{
				Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
				IP: "100.64.0.5", Candidates: []string{"tailscale0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "activity unknown when previous entry has no stats",
			expects: StatusExpectations{VPN: []string{"tailscale"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.5", 2000, 500)},
			prev: Baseline{Ifaces: map[string]BaselineEntry{
				"tailscale0": {IP: "100.64.0.5", RxBytes: 0, TxBytes: 0, At: now.Add(-10 * time.Second)},
			}},
			want: []VPNStatus{{
				Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
				IP: "100.64.0.5", Candidates: []string{"tailscale0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "activity unknown when delta under 5s",
			expects: StatusExpectations{VPN: []string{"tailscale"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.5", 2000, 500)},
			prev: Baseline{Ifaces: map[string]BaselineEntry{
				"tailscale0": {IP: "100.64.0.5", RxBytes: 1000, TxBytes: 500, HasStats: true, At: now.Add(-2 * time.Second)},
			}},
			want: []VPNStatus{{
				Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
				IP: "100.64.0.5", Candidates: []string{"tailscale0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "activity unknown on counter decrease",
			expects: StatusExpectations{VPN: []string{"tailscale"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.5", 999, 600)},
			prev:    tsPrev,
			want: []VPNStatus{{
				Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
				IP: "100.64.0.5", Candidates: []string{"tailscale0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "activity unknown on IP change",
			expects: StatusExpectations{VPN: []string{"tailscale"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.6", 2000, 500)},
			prev:    tsPrev,
			want: []VPNStatus{{
				Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
				IP: "100.64.0.6", Candidates: []string{"tailscale0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "route false when no matching route",
			expects: StatusExpectations{VPN: []string{"tailscale"}},
			ifaces:  []qemu.Interface{iface("tailscale0", "100.64.0.5", 0, 0)},
			routes:  []qemu.Route{{Iface: "eth0", Destination: "0.0.0.0"}},
			want: []VPNStatus{{
				Kind: "tailscale", Iface: "tailscale0", Source: "configured", State: "up",
				IP: "100.64.0.5", Route: false, Candidates: []string{"tailscale0"}, Activity: ActivityUnknown,
			}},
		},
		{
			name:    "no expectations",
			expects: StatusExpectations{},
			ifaces:  []qemu.Interface{iface("eth0", "10.0.2.15", 1, 1)},
			want:    nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, next := DeriveVPN(tc.expects, tc.ifaces, tc.routes, tc.prev, now.Add(-time.Hour), now)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("DeriveVPN() =\n  %+v\nwant\n  %+v", got, tc.want)
			}
			if tc.checkNB != nil {
				tc.checkNB(t, next)
			}
		})
	}
}

// A first run without statistics must not baseline zero counters: the
// next run with real counters would otherwise report a spurious active
// with an inflated rate.
func TestDeriveVPNNoStatsThenStatsUnknown(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	expects := StatusExpectations{VPN: []string{"tailscale"}}
	noStats := qemu.Interface{
		Name:        "tailscale0",
		IPAddresses: []qemu.IPAddr{{IP: "100.64.0.5", Type: "ipv4", Prefix: 32}},
	}
	startedAt := now.Add(-time.Hour)
	_, next := DeriveVPN(expects, []qemu.Interface{noStats}, nil, Baseline{}, startedAt, now)
	if !next.StartedAt.Equal(startedAt) {
		t.Fatalf("next.StartedAt = %v, want %v", next.StartedAt, startedAt)
	}
	entry, ok := next.Ifaces["tailscale0"]
	if !ok || entry.HasStats {
		t.Fatalf("no-statistics baseline entry = %+v (present=%v), want present with HasStats false", entry, ok)
	}
	got, _ := DeriveVPN(expects, []qemu.Interface{iface("tailscale0", "100.64.0.5", 5000, 4000)}, nil, next, startedAt, now.Add(10*time.Second))
	if len(got) != 1 || got[0].Activity != ActivityUnknown {
		t.Fatalf("DeriveVPN after no-stats baseline = %+v, want unknown activity", got)
	}
}

func TestExpectations(t *testing.T) {
	st := &State{VPN: []string{"wg", "tailscale"}, WgConf: true, OpenConnectIface: "osk0"}
	if got, want := ExpectationsFromState(st), (StatusExpectations{VPN: []string{"wg", "tailscale"}, WgConf: true, OpenConnectIface: "osk0"}); !reflect.DeepEqual(got, want) {
		t.Errorf("ExpectationsFromState() = %+v, want %+v", got, want)
	}
	if got := ExpectationsFromState(nil); !reflect.DeepEqual(got, StatusExpectations{}) {
		t.Errorf("ExpectationsFromState(nil) = %+v, want zero", got)
	}

	vm := &config.VM{VPN: []string{"openconnect"}, VpnConf: "/home/u/wg0.conf", Gateway: &config.GatewaySpec{Iface: "osk0"}}
	if got, want := ExpectationsFromVM(vm), (StatusExpectations{VPN: []string{"openconnect"}, WgConf: true, OpenConnectIface: "osk0"}); !reflect.DeepEqual(got, want) {
		t.Errorf("ExpectationsFromVM() = %+v, want %+v", got, want)
	}
	if got := ExpectationsFromVM(&config.VM{VPN: []string{"tailscale"}}); got.WgConf || got.OpenConnectIface != "" {
		t.Errorf("ExpectationsFromVM(no wg conf, no gateway) = %+v, want WgConf false and empty iface", got)
	}
	if got := ExpectationsFromVM(nil); !reflect.DeepEqual(got, StatusExpectations{}) {
		t.Errorf("ExpectationsFromVM(nil) = %+v, want zero", got)
	}
}

func TestLoadSaveBaseline(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	want := Baseline{
		StartedAt: now.Add(-time.Hour),
		Ifaces: map[string]BaselineEntry{
			"tailscale0": {IP: "100.64.0.5", RxBytes: 2000, TxBytes: 500, HasStats: true, At: now},
			"wg0":        {IP: "10.6.0.2", RxBytes: 10, TxBytes: 20, HasStats: true, At: now},
		},
	}
	SaveBaseline("vm1", want)
	if got := LoadBaseline("vm1"); !reflect.DeepEqual(got, want) {
		t.Errorf("LoadBaseline() = %+v, want %+v", got, want)
	}
	if info, err := os.Stat(filepath.Join(paths.VMStateDir("vm1"), "qga-baseline.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("baseline file mode = %v, err = %v; want 0600", info.Mode().Perm(), err)
	}
	if got := LoadBaseline("missing"); !reflect.DeepEqual(got, Baseline{}) {
		t.Errorf("LoadBaseline(missing) = %+v, want zero Baseline", got)
	}

	dir := paths.VMStateDir("corrupt")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "qga-baseline.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LoadBaseline("corrupt"); !reflect.DeepEqual(got, Baseline{}) {
		t.Errorf("LoadBaseline(corrupt) = %+v, want zero Baseline", got)
	}
}
