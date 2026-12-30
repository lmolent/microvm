package config

import (
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestVPNListUnmarshal(t *testing.T) {
	var spec Spec
	if err := yaml.Unmarshal([]byte("vpn: tailscale\n"), &spec); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*spec.VPN, VPNList{"tailscale"}) {
		t.Fatalf("scalar vpn = %v", *spec.VPN)
	}
	if err := yaml.Unmarshal([]byte("vpn: [tailscale, openconnect]\n"), &spec); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*spec.VPN, VPNList{"tailscale", "openconnect"}) {
		t.Fatalf("list vpn = %v", *spec.VPN)
	}
	if got := spec.VPN.Active(); !reflect.DeepEqual(got, []string{"tailscale", "openconnect"}) {
		t.Fatalf("Active() = %v", got)
	}
	if err := yaml.Unmarshal([]byte("vpn: 42\n"), &spec); err == nil {
		t.Fatal("numeric vpn accepted")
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
