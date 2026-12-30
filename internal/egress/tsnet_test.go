package egress

import "testing"

func TestGatewayNameIsFullVMName(t *testing.T) {
	// via: headscale:<vm-name> names the gateway VM in full; the
	// SOCKS5 dial address is exactly that name, not "gw-<name>".
	if got := GatewayName("headscale:gw-osk"); got != "gw-osk" {
		t.Fatalf("GatewayName(headscale:gw-osk) = %q, want gw-osk", got)
	}
	if got := GatewayName("headscale:osk-gw"); got != "osk-gw" {
		t.Fatalf("GatewayName(headscale:osk-gw) = %q, want osk-gw", got)
	}
	// A TsnetClient built for a full gateway name dials it verbatim.
	c := &TsnetClient{gw: gatewayAddr("gw-osk")}
	if c.gw != "gw-osk:1080" {
		t.Fatalf("gatewayAddr(gw-osk) = %q, want gw-osk:1080", c.gw)
	}
}
