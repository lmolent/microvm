package vm

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"path/filepath"

	"microvm/internal/config"
	"microvm/internal/paths"
	"microvm/internal/secrets"
	"net"
)

func TestBootstrapKeyContentsPreservesStagedKeys(t *testing.T) {
	boot := t.TempDir()
	if err := os.WriteFile(filepath.Join(boot, "cli-1700000000.pub"), []byte("ssh-ed25519 STAGED\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(boot, "key0.pub"), []byte("ssh-ed25519 DUP\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := bootstrapKeyContents(boot, []string{"ssh-ed25519 CONFIGURED", "ssh-ed25519 DUP"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ssh-ed25519 CONFIGURED", "ssh-ed25519 DUP", "ssh-ed25519 STAGED"}
	if !slices.Equal(got, want) {
		t.Errorf("bootstrapKeyContents = %v, want %v", got, want)
	}
}

func TestBootstrapKeyContentsNoStagedDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	got, err := bootstrapKeyContents(missing, []string{"ssh-ed25519 ONLY"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"ssh-ed25519 ONLY"}) {
		t.Errorf("bootstrapKeyContents = %v, want only configured keys", got)
	}
}

func TestResolveTsAuthkeyScopeOrder(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TS_AUTHKEY", "")
	// Keyring state is process-global; clear TS_AUTHKEY from every
	// scope so a previous test's entries cannot leak in.
	clearKeys := func() {
		for _, sc := range []secrets.Scope{{Kind: "group", Name: "zakaznik1"}, {Kind: "vm", Name: "work"}, {Kind: "vm", Name: "other"}, {}} {
			if err := secrets.Delete(sc, "TS_AUTHKEY"); err != nil && !strings.Contains(err.Error(), "not found") {
				t.Fatalf("clear TS_AUTHKEY in scope %+v: %v", sc, err)
			}
		}
		if _, _, ok := secrets.Lookup("TS_AUTHKEY", []secrets.Scope{{Kind: "group", Name: "zakaznik1"}, {Kind: "vm", Name: "work"}, {Kind: "vm", Name: "other"}, {}}); ok {
			t.Fatal("TS_AUTHKEY still resolvable after clear")
		}
	}
	clearKeys()
	t.Cleanup(clearKeys)
	if err := secrets.Set(secrets.Scope{Kind: "group", Name: "zakaznik1"}, "TS_AUTHKEY", "group-key"); err != nil {
		t.Fatal(err)
	}
	if err := secrets.Set(secrets.Scope{Kind: "vm", Name: "work"}, "TS_AUTHKEY", "vm-key"); err != nil {
		t.Fatal(err)
	}
	if err := secrets.Set(secrets.Scope{}, "TS_AUTHKEY", "global-key"); err != nil {
		t.Fatal(err)
	}
	// VM scope wins over group and global (consistent vm > group > global).
	w := &startWork{name: "work", vm: &config.VM{Group: "zakaznik1"}}
	if got := resolveTsAuthkey(w); got != "vm-key" {
		t.Fatalf("group+vm+global: resolveTsAuthkey = %q, want vm-key", got)
	}
	// Without a group, VM scope wins over global.
	w = &startWork{name: "work", vm: &config.VM{}}
	if got := resolveTsAuthkey(w); got != "vm-key" {
		t.Fatalf("vm+global: resolveTsAuthkey = %q, want vm-key", got)
	}
	// Host env beats the deprecated config field (isolated store:
	// the secrets above would otherwise win, incl. keyring entries
	// that survive an XDG_CONFIG_HOME change).
	clearKeys()
	t.Setenv("TS_AUTHKEY", "env-key")
	w = &startWork{name: "other", vm: &config.VM{TsAuthkey: "config-key"}}
	if got := resolveTsAuthkey(w); got != "env-key" {
		t.Fatalf("env+config: resolveTsAuthkey = %q, want env-key", got)
	}
	// Config field is the last fallback.
	t.Setenv("TS_AUTHKEY", "")
	w = &startWork{name: "other", vm: &config.VM{TsAuthkey: "config-key"}}
	if got := resolveTsAuthkey(w); got != "config-key" {
		t.Fatalf("config only: resolveTsAuthkey = %q, want config-key", got)
	}
}

func TestStageMountsWGAndTailscaleBothStaged(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TS_AUTHKEY", "env-test-key")
	conf := filepath.Join(t.TempDir(), "wg0.conf")
	if err := os.WriteFile(conf, []byte("[Interface]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := &startWork{
		name: "combo",
		vm: &config.VM{
			VPN:       []string{"wg", "tailscale"},
			VpnConf:   conf,
			Egress:    "open",
			Tailscale: &config.TailscaleSpec{LoginServer: "http://192.168.2.155:8080"},
			SSH:       config.SSHSpec{User: "guest"},
		},
		logf: func(string, ...any) {},
	}
	if err := (&Engine{}).stageMounts(w); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if w.portHold != nil {
			_ = w.portHold.Close()
		}
	}()
	vpnDir := filepath.Join(paths.VMStateDir("combo"), "vpn")
	for _, f := range []string{"wg0.conf", "ts-authkey", "ts-flags"} {
		if _, err := os.Stat(filepath.Join(vpnDir, f)); err != nil {
			t.Fatalf("expected staged %s in %s: %v", f, vpnDir, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(vpnDir, "ts-authkey")); string(b) != "env-test-key" {
		t.Fatalf("ts-authkey = %q, want env-test-key", b)
	}
	found := false
	for _, s := range w.shares {
		if s.Tag == "hostvpn" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no hostvpn share in %v", w.shares)
	}
}

func TestStageMountsFailureReleasesPortHold(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	w := &startWork{
		name: "holdleak",
		vm: &config.VM{
			VPN:    []string{},
			Egress: "open",
			Shared: filepath.Join(t.TempDir(), "does-not-exist"),
			SSH:    config.SSHSpec{User: "guest"},
		},
		logf: func(string, ...any) {},
	}
	// Shared-dir re-check fails after the slirp port reservation:
	// the held listener must be released, not leak.
	if err := (&Engine{}).stageMounts(w); err == nil {
		t.Fatal("stageMounts with missing shared dir must fail")
	}
	if w.portHold != nil {
		t.Fatal("portHold still set after failed stageMounts")
	}
	// A fresh reservation must be able to take the same start range.
	ln, _, err := reserveSSHPort("holdleak2", 2200, nil)
	if err != nil {
		t.Fatalf("reserve after failed stageMounts: %v", err)
	}
	ln.Close()
}

func TestReserveSSHPortHoldsPort(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ln, port, err := reserveSSHPort("hold-test", 23000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if port < 23000 || port >= 23200 {
		t.Fatalf("reserved port %d outside 23000-23200", port)
	}
	// The held listener must block a second bind on the same port.
	if l2, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
		l2.Close()
		t.Fatal("second bind on reserved port succeeded, want failure")
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	// After release, the port is bindable again.
	l2, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("bind after release failed: %v", err)
	}
	l2.Close()
}

func TestQEMUInstName(t *testing.T) {
	if got := qemuInstName("devbox"); got != "microvm-devbox" {
		t.Fatalf("qemuInstName(%q) = %q, want %q", "devbox", got, "microvm-devbox")
	}
}

func TestGatewayConnectScript(t *testing.T) {
	forceDPD := true
	g := &config.GatewaySpec{
		Protocol: "fortinet", Iface: "osk0", Server: "vpn03.orange.sk",
		User: "osk02597", AuthGroup: "ORANGE-VPN-INTERNAL",
		ReconnectTimeout: 7200, ForceDPD: &forceDPD,
		ServerCertPins: []string{"sLAEKSBlsWNtpOGEU8N/8o9GEiUH1lUCzMahL7Rhzjk="},
	}
	got := gatewayConnectScript(g)
	for _, want := range []string{
		"--protocol=fortinet",
		"--reconnect-timeout 7200",
		"--force-dpd=9",
		"-u osk02597",
		"--authgroup=ORANGE-VPN-INTERNAL",
		"--servercert pin-sha256:sLAEKSBlsWNtpOGEU8N/8o9GEiUH1lUCzMahL7Rhzjk=",
		"-i osk0 -s /usr/local/sbin/microvm-vpnc-script -b vpn03.orange.sk",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("gatewayConnectScript missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "--passwd-on-stdin") {
		t.Errorf("interactive connect script must not use --passwd-on-stdin:\n%s", got)
	}
	g.PasswordStdin = true
	if got := gatewayConnectScript(g); !strings.Contains(got, "--passwd-on-stdin") {
		t.Errorf("password_stdin connect script missing --passwd-on-stdin:\n%s", got)
	}
}

func TestSlirpCIDR(t *testing.T) {
	a, b := slirpCIDR("osk-gw"), slirpCIDR("osk-gw")
	if a != b {
		t.Fatalf("slirpCIDR not deterministic: %q vs %q", a, b)
	}
	if slirpCIDR("osk-gw") == slirpCIDR("gwtest") {
		t.Fatal("osk-gw and gwtest share a slirp subnet")
	}
	for _, name := range []string{"a", "balvm", "devbox", "microvm-egress-test", "x"} {
		cidr := slirpCIDR(name)
		parts := strings.Split(cidr, ".")
		second, _ := strconv.Atoi(parts[1])
		if parts[0] != "172" || second < 16 || second > 31 || !strings.HasSuffix(cidr, ".0/24") {
			t.Errorf("slirpCIDR(%q) = %q, want 172.16-31.<n>.0/24", name, cidr)
		}
	}
}

func TestForwardKeyDistinguishesProto(t *testing.T) {
	if forwardKey("tcp", 8443) == forwardKey("udp", 8443) {
		t.Fatal("tcp and udp forwards on the same host port must not collide")
	}
	if forwardKey("", 8443) != forwardKey("tcp", 8443) {
		t.Fatal("empty proto must default to tcp")
	}
}

func TestSlirpCIDROverride(t *testing.T) {
	if got := vmSlirpCIDR("gwtest", "172.20.5.0/24"); got != "172.20.5.0/24" {
		t.Fatalf("override ignored: got %q", got)
	}
	if got := vmSlirpCIDR("gwtest", ""); got != slirpCIDR("gwtest") {
		t.Fatalf("default mismatch: got %q want %q", got, slirpCIDR("gwtest"))
	}
}

func TestGatewayTailscaleFlagsExplicit(t *testing.T) {
	spec := &config.TailscaleSpec{
		LoginServer:     "http://192.168.2.155:8080",
		AdvertiseRoutes: []string{"203.0.113.0/24"},
	}
	flags := spec.TailscaleFlags()
	found := false
	for _, f := range flags {
		if f == "--advertise-routes=203.0.113.0/24" {
			found = true
		}
	}
	if !found {
		t.Fatalf("flags %v missing explicit --advertise-routes", flags)
	}
	if got := (&config.TailscaleSpec{LoginServer: "x"}).TailscaleFlags(); len(got) != 1 {
		t.Fatalf("spec without advertise_routes must not emit it: %v", got)
	}
}

func TestCmdlineMatchesQEMU(t *testing.T) {
	// Real QEMU cmdline: argv is NUL-separated, -name takes the next token.
	match := []byte("qemu-system-x86_64\x00-name\x00microvm-foo\x00-machine\x00q35\x00")
	if !cmdlineMatchesQEMU(match, qemuInstName("foo")) {
		t.Fatal("cmdlineMatchesQEMU(microvm-foo) = false, want true")
	}
	// A longer VM name must not match a shorter prefix: token equality only.
	other := []byte("qemu-system-x86_64\x00-name\x00microvm-foobar\x00")
	if cmdlineMatchesQEMU(other, qemuInstName("foo")) {
		t.Fatal("cmdlineMatchesQEMU(microvm-foobar, foo) = true, want false (prefix collision)")
	}
	// The name must be a whole argv token, not a substring of a path.
	substr := []byte("qemu-system-x86_64\x00-drive\x00file=/tmp/microvm-foo.qcow2\x00")
	if cmdlineMatchesQEMU(substr, qemuInstName("foo")) {
		t.Fatal("cmdlineMatchesQEMU(substring in path) = true, want false")
	}
	// Non-QEMU binaries never match, even with a -name token.
	notQEMU := []byte("/usr/bin/foo\x00-name\x00microvm-foo\x00")
	if cmdlineMatchesQEMU(notQEMU, qemuInstName("foo")) {
		t.Fatal("cmdlineMatchesQEMU(non-qemu binary) = true, want false")
	}
	if cmdlineMatchesQEMU(nil, qemuInstName("foo")) || cmdlineMatchesQEMU([]byte(""), qemuInstName("foo")) {
		t.Fatal("cmdlineMatchesQEMU(empty) = true, want false")
	}
}

func TestStateRunningRejectsNonPositivePID(t *testing.T) {
	for _, pid := range []int{-1, 0} {
		if (&State{Name: "devbox", PID: pid}).Running() {
			t.Fatalf("State{PID: %d}.Running() = true, want false", pid)
		}
	}
	zero := State{}
	if zero.Running() || (*State)(nil).Running() {
		t.Fatal("zero/nil State.Running() = true, want false")
	}
}

func TestAllocLockedPortConcurrent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const n = 4
	ports := make([]int, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ports[i], errs[i] = allocLockedPort(fmt.Sprintf("vm%d", i), 2300, map[int]bool{})
		}(i)
	}
	wg.Wait()
	seen := map[int]bool{}
	for i, p := range ports {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}
		if seen[p] {
			t.Fatalf("duplicate locked port %d allocated", p)
		}
		seen[p] = true
	}
}

func TestAllocLockedVsockCIDConcurrent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const n = 4
	cids := make([]int, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cids[i], errs[i] = allocLockedVsockCID(fmt.Sprintf("vm%d", i))
		}(i)
	}
	wg.Wait()
	seen := map[int]bool{}
	for i, c := range cids {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}
		if seen[c] {
			t.Fatalf("duplicate locked CID %d allocated", c)
		}
		seen[c] = true
	}
}

func TestEgressGate(t *testing.T) {
	if err := egressGate(&config.VM{Egress: "open"}); err != nil {
		t.Fatalf("egressGate(open) = %v, want nil", err)
	}
	if err := egressGate(&config.VM{Egress: ""}); err != nil {
		t.Fatalf("egressGate(\"\") = %v, want nil", err)
	}
	for _, mode := range []string{"balanced", "deny"} {
		if err := egressGate(&config.VM{Egress: mode}); err != nil {
			t.Fatalf("egressGate(%s) = %v, want nil (broker implemented)", mode, err)
		}
	}
	// Secret bindings are allowed: the broker (P2) injects them.
	if err := egressGate(&config.VM{Egress: "deny", EgressSecrets: map[string]config.EgressSecret{"K": {Hosts: []string{"api.example.com"}}}}); err != nil {
		t.Fatalf("egressGate with egress_secrets = %v, want nil", err)
	}
}

func TestSnapshotVPN(t *testing.T) {
	cases := []struct {
		name    string
		vm      *config.VM
		wantVPN []string
		wantWG  bool
		wantOC  string
	}{
		{
			name:    "wg with conf",
			vm:      &config.VM{VPN: []string{"wg"}, VpnConf: "/home/u/wg0.conf"},
			wantVPN: []string{"wg"},
			wantWG:  true,
			wantOC:  "",
		},
		{
			name:    "openconnect gateway",
			vm:      &config.VM{VPN: []string{"openconnect"}, Gateway: &config.GatewaySpec{Iface: "osk0"}},
			wantVPN: []string{"openconnect"},
			wantWG:  false,
			wantOC:  "osk0",
		},
		{
			name:    "bare VM",
			vm:      &config.VM{},
			wantVPN: nil,
			wantWG:  false,
			wantOC:  "",
		},
		{
			name:    "nil VM",
			vm:      nil,
			wantVPN: nil,
			wantWG:  false,
			wantOC:  "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vpn, wgConf, ocIface := snapshotVPN(tc.vm)
			if !slices.Equal(vpn, tc.wantVPN) {
				t.Errorf("snapshotVPN(%+v) vpn = %v, want %v", tc.vm, vpn, tc.wantVPN)
			}
			if wgConf != tc.wantWG {
				t.Errorf("snapshotVPN(%+v) wgConf = %v, want %v", tc.vm, wgConf, tc.wantWG)
			}
			if ocIface != tc.wantOC {
				t.Errorf("snapshotVPN(%+v) ocIface = %q, want %q", tc.vm, ocIface, tc.wantOC)
			}
		})
	}
	// The snapshot must be a copy: mutating the result must not
	// mutate the VM's VPN list (and vice versa).
	vm := &config.VM{VPN: []string{"wg"}}
	vpn, _, _ := snapshotVPN(vm)
	vpn[0] = "mutated"
	if vm.VPN[0] != "wg" {
		t.Fatalf("snapshotVPN returned aliased slice: vm.VPN = %v, want [wg]", vm.VPN)
	}
}

func TestResolveViaControlURL(t *testing.T) {
	t.Setenv("TS_CONTROL_URL", "https://env-control.example")
	t.Setenv("TS_LOGIN_SERVER", "https://env-login.example")
	// Explicit Tailscale login_server wins over env.
	if got := resolveViaControlURL(&config.VM{Tailscale: &config.TailscaleSpec{LoginServer: "https://vm.example"}}); got != "https://vm.example" {
		t.Fatalf("resolveViaControlURL = %q, want vm login_server", got)
	}
	// Egress VMs have no vpn.tailscale: fall back to TS_CONTROL_URL.
	if got := resolveViaControlURL(&config.VM{}); got != "https://env-control.example" {
		t.Fatalf("resolveViaControlURL = %q, want TS_CONTROL_URL", got)
	}
	t.Setenv("TS_CONTROL_URL", "")
	if got := resolveViaControlURL(&config.VM{}); got != "https://env-login.example" {
		t.Fatalf("resolveViaControlURL = %q, want TS_LOGIN_SERVER", got)
	}
	t.Setenv("TS_LOGIN_SERVER", "")
	if got := resolveViaControlURL(&config.VM{}); got != "" {
		t.Fatalf("resolveViaControlURL = %q, want empty (caller must fail closed)", got)
	}
}

func TestStateRunningRejectsForeignLivePID(t *testing.T) {
	// A live process that is not this VM's QEMU (here: the test binary
	// itself) must not count as running, even though Signal(0) succeeds.
	if (&State{Name: "devbox", PID: os.Getpid()}).Running() {
		t.Fatal("State{PID: own pid}.Running() = true, want false (not QEMU)")
	}
	if (&State{Name: "devbox", PID: 999999}).Running() {
		t.Fatal("State{PID: 999999}.Running() = true, want false")
	}
}
