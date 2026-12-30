package config

import (
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestVPNConfigUnmarshal(t *testing.T) {
	// Nested mapping: kinds in canonical order regardless of document order.
	var spec Spec
	if err := yaml.Unmarshal([]byte(`
vpn:
  tailscale:
    login_server: http://192.168.2.155:8080
    advertise_routes: [203.0.113.0/24]
  openconnect:
    server: vpn.test
    routes: [203.0.113.0/24]
`), &spec); err != nil {
		t.Fatal(err)
	}
	if got := spec.VPN.Kinds(); !reflect.DeepEqual(got, []string{"openconnect", "tailscale"}) {
		t.Fatalf("Kinds() = %v, want canonical order", got)
	}
	if spec.VPN.OpenConnect == nil || spec.VPN.OpenConnect.Server != "vpn.test" {
		t.Fatalf("openconnect not decoded: %+v", spec.VPN.OpenConnect)
	}
	if spec.VPN.Tailscale == nil || spec.VPN.Tailscale.LoginServer != "http://192.168.2.155:8080" {
		t.Fatalf("tailscale not decoded: %+v", spec.VPN.Tailscale)
	}
	if !spec.VPN.Has("tailscale") || spec.VPN.Has("wg") {
		t.Fatal("Has() wrong")
	}

	// Scalar shorthands.
	var none Spec
	if err := yaml.Unmarshal([]byte("vpn: none\n"), &none); err != nil {
		t.Fatal(err)
	}
	if !none.VPN.Empty() || len(none.VPN.Kinds()) != 0 {
		t.Fatalf("vpn: none = %+v, want empty", none.VPN)
	}
	var single Spec
	if err := yaml.Unmarshal([]byte("vpn: tailscale\n"), &single); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(single.VPN.Kinds(), []string{"tailscale"}) || single.VPN.Tailscale == nil {
		t.Fatalf("scalar vpn = %+v", single.VPN)
	}

	// wg and ocserv presence.
	var wg Spec
	if err := yaml.Unmarshal([]byte("vpn:\n  wg:\n    vpn_conf: ~/wg.conf\n  ocserv: {}\n"), &wg); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(wg.VPN.Kinds(), []string{"wg", "ocserv"}) {
		t.Fatalf("wg/ocserv kinds = %v", wg.VPN.Kinds())
	}
	if wg.VPN.WG == nil || wg.VPN.WG.VpnConf == nil || *wg.VPN.WG.VpnConf != "~/wg.conf" {
		t.Fatalf("wg.vpn_conf not decoded: %+v", wg.VPN.WG)
	}

	// Empty mapping means no VPN.
	var empty Spec
	if err := yaml.Unmarshal([]byte("vpn: {}\n"), &empty); err != nil {
		t.Fatal(err)
	}
	if !empty.VPN.Empty() {
		t.Fatalf("empty mapping = %+v, want empty", empty.VPN)
	}

	// Bare (null) sub-blocks mean presence only.
	var bare Spec
	if err := yaml.Unmarshal([]byte("vpn:\n  ocserv:\n  tailscale:\n"), &bare); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(bare.VPN.Kinds(), []string{"tailscale", "ocserv"}) {
		t.Fatalf("bare sub-blocks kinds = %v", bare.VPN.Kinds())
	}
	if bare.VPN.OCServ == nil || bare.VPN.Tailscale == nil {
		t.Fatalf("bare sub-blocks not decoded: %+v", bare.VPN)
	}
	// Unknown sub-key is rejected.
	var badSub Spec
	if err := yaml.Unmarshal([]byte("vpn:\n  openconnect:\n    bogus_field: 1\n"), &badSub); err == nil {
		t.Fatal("unknown vpn sub-key accepted")
	}

	// Unknown kind and bad scalar error.
	var bad Spec
	if err := yaml.Unmarshal([]byte("vpn:\n  fortinet: {}\n"), &bad); err == nil {
		t.Fatal("unknown kind accepted")
	}
	if err := yaml.Unmarshal([]byte("vpn: 42\n"), &bad); err == nil {
		t.Fatal("numeric vpn accepted")
	}
}

func TestVPNConfigMarshalRoundTrip(t *testing.T) {
	var spec Spec
	if err := yaml.Unmarshal([]byte(`
vpn:
  openconnect:
    server: vpn.test
    routes: [203.0.113.0/24]
  tailscale:
    login_server: http://192.168.2.155:8080
`), &spec); err != nil {
		t.Fatal(err)
	}
	out, err := yaml.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var back Spec
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back.VPN.Kinds(), spec.VPN.Kinds()) {
		t.Fatalf("round-trip kinds = %v, want %v", back.VPN.Kinds(), spec.VPN.Kinds())
	}
	if back.VPN.OpenConnect == nil || back.VPN.OpenConnect.Server != "vpn.test" {
		t.Fatalf("round-trip openconnect lost: %+v", back.VPN.OpenConnect)
	}
}

func TestMergeNestedVPN(t *testing.T) {
	p := writeConfig(t, "config.yaml", `
vms:
  gw:
    use: []
    vpn:
      openconnect:
        protocol: anyconnect
        iface: osk0
        server: vpn.test
        routes: [203.0.113.0/24]
      tailscale:
        login_server: http://192.168.2.155:8080
        advertise_routes: [203.0.113.0/24]
`)
	vm, err := loadLoaded(t, p).Merge("gw")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(vm.VPN, []string{"openconnect", "tailscale"}) {
		t.Fatalf("VM.VPN = %v", vm.VPN)
	}
	if vm.Gateway == nil || vm.Gateway.Server != "vpn.test" {
		t.Fatalf("VM.Gateway = %+v", vm.Gateway)
	}
	if vm.Tailscale == nil || vm.Tailscale.LoginServer != "http://192.168.2.155:8080" {
		t.Fatalf("VM.Tailscale = %+v", vm.Tailscale)
	}
}

func TestValidateAdvertiseSubset(t *testing.T) {
	// Advertised prefix outside openconnect.routes must fail.
	p := writeConfig(t, "config.yaml", `
vms:
  gw:
    use: []
    vpn:
      openconnect:
        protocol: anyconnect
        iface: osk0
        server: vpn.test
        routes: [203.0.113.0/24]
      tailscale:
        advertise_routes: [10.0.0.0/8]
`)
	if _, err := loadLoaded(t, p).Merge("gw"); err == nil {
		t.Fatal("advertise outside openconnect.routes accepted")
	}
	// Advertised with no openconnect block must fail.
	p = writeConfig(t, "config.yaml", `
vms:
  gw:
    vpn:
      tailscale:
        advertise_routes: [203.0.113.0/24]
`)
	if _, err := loadLoaded(t, p).Merge("gw"); err == nil {
		t.Fatal("advertise without openconnect accepted")
	}
	// Subset (including equal) passes.
	p = writeConfig(t, "config.yaml", `
vms:
  gw:
    use: []
    vpn:
      openconnect:
        protocol: anyconnect
        iface: osk0
        server: vpn.test
        routes: [203.0.113.0/24]
      tailscale:
        advertise_routes: [203.0.113.0/25]
`)
	if _, err := loadLoaded(t, p).Merge("gw"); err != nil {
		t.Fatalf("valid advertise subset rejected: %v", err)
	}
}

func TestOldVPNKeysRejected(t *testing.T) {
	for _, content := range []string{
		"vms:\n  x:\n    gateway:\n      server: vpn.test\n",
		"vms:\n  x:\n    tailscale:\n      login_server: http://x\n",
		"vms:\n  x:\n    vpn_conf: ~/wg.conf\n",
		// defaults first must not mask a bad vms: entry after it.
		"defaults:\n  cpus: 2\nvms:\n  x:\n    gateway:\n      server: vpn.test\n",
		// flat config: old keys at the top level.
		"gateway:\n  server: vpn.test\n",
		"vpn_conf: ~/wg.conf\n",
		"tailscale:\n  login_server: http://x\n",
	} {
		p := writeConfig(t, "config.yaml", content)
		if _, err := loadFile(p); err == nil {
			t.Errorf("old key accepted: %q", content)
		}
	}
}

func TestVPNConfigForKindNone(t *testing.T) {
	cfg := VPNConfigForKind("none")
	if cfg == nil || !cfg.Empty() {
		t.Fatalf("VPNConfigForKind(none) = %+v, want empty config", cfg)
	}
	if VPNConfigForKind("bogus") != nil {
		t.Fatal("unknown kind must return nil")
	}
}

func TestTailscaleFlags(t *testing.T) {
	spec := &TailscaleSpec{
		LoginServer:       "https://headscale.example",
		AcceptRoutes:      boolPtr(true),
		ExitNode:          "100.64.0.1",
		AdvertiseRoutes:   []string{"10.1.0.0/16", "192.168.0.0/24"},
		AdvertiseExitNode: boolPtr(true),
		Tags:              []string{"server", "tag:db"},
	}
	got := spec.TailscaleFlags()
	want := []string{
		"--login-server=https://headscale.example",
		"--accept-routes",
		"--exit-node=100.64.0.1",
		"--advertise-routes=10.1.0.0/16,192.168.0.0/24",
		"--advertise-exit-node",
		"--tags=tag:server,tag:db",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("flags = %v, want %v", got, want)
	}
	if got := (*TailscaleSpec)(nil).TailscaleFlags(); got != nil {
		t.Fatalf("nil spec flags = %v, want nil", got)
	}
}
