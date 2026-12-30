package egress

import (
	"context"
	"errors"
	"testing"
)

func TestGatewayAddrForUsesResolvedIP(t *testing.T) {
	c := &TsnetClient{
		gateway: "gw-osk",
		resolve: func(context.Context) (string, error) {
			return "100.64.0.55", nil
		},
	}
	if got := c.gatewayAddrFor(1080); got != "100.64.0.55:1080" {
		t.Fatalf("gatewayAddrFor(1080) = %q, want 100.64.0.55:1080", got)
	}
}

func TestGatewayAddrForFallsBackToHostname(t *testing.T) {
	c := &TsnetClient{
		gateway: "gw-osk",
		resolve: func(context.Context) (string, error) {
			return "", errors.New("peer not found")
		},
	}
	if got := c.gatewayAddrFor(1081); got != "microvm-gw-osk:1081" {
		t.Fatalf("gatewayAddrFor(1081) = %q, want microvm-gw-osk:1081", got)
	}
}
