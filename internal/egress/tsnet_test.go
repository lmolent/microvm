package egress

import (
	"context"
	"testing"
)

func TestGatewayNameIsFullVMName(t *testing.T) {
	// via: headscale:<vm-name> names the gateway VM in full; the
	// SOCKS5 dial address is exactly that name, not "gw-<name>".
	if got := GatewayName("headscale:gw-osk"); got != "gw-osk" {
		t.Fatalf("GatewayName(headscale:gw-osk) = %q, want gw-osk", got)
	}
	if got := GatewayName("headscale:osk-gw"); got != "osk-gw" {
		t.Fatalf("GatewayName(headscale:osk-gw) = %q, want osk-gw", got)
	}
	// A TsnetClient built for a full gateway name dials by its
	// tailnet hostname (microvm-<name>) when no IP is resolved yet.
	c := &TsnetClient{gateway: "gw-osk"}
	if got := c.gatewayAddrFor(context.Background(), 1080); got != "microvm-gw-osk:1080" {
		t.Fatalf("gatewayAddrFor(1080) = %q, want microvm-gw-osk:1080", got)
	}
}
