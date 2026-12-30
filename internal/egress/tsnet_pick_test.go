package egress

import (
	"net/netip"
	"testing"
	"time"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/key"
)

func TestPickGatewayIPPrefersOnline(t *testing.T) {
	old := &ipnstate.PeerStatus{
		HostName: "microvm-gw-osk", Online: false,
		TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.52")},
		LastSeen:     time.Now().Add(-time.Hour),
	}
	now := &ipnstate.PeerStatus{
		HostName: "microvm-gw-osk", Online: true,
		TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.60")},
		LastWrite:    time.Now(),
	}
	other := &ipnstate.PeerStatus{
		HostName: "microvm-gwtest", Online: true,
		TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.61")},
		LastWrite:    time.Now(),
	}
	peers := map[key.NodePublic]*ipnstate.PeerStatus{
		key.NewNode().Public(): old,
		key.NewNode().Public(): now,
		key.NewNode().Public(): other,
	}
	if got, ok := pickGatewayIP(peers, "gw-osk"); !ok || got != "100.64.0.60" {
		t.Fatalf("pickGatewayIP = %q,%v want 100.64.0.60 (online peer)", got, ok)
	}
	if _, ok := pickGatewayIP(peers, "gw-missing"); ok {
		t.Fatal("pickGatewayIP found a missing gateway")
	}
}
