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
	if got := c.gatewayAddrFor(context.Background(), 1080); got != "100.64.0.55:1080" {
		t.Fatalf("gatewayAddrFor(1080) = %q, want 100.64.0.55:1080", got)
	}
}

func TestGatewayAddrForHonoursCancelledContext(t *testing.T) {
	// Resolution must see the caller's context: with a cancelled
	// context the resolver fails and the hostname fallback is used,
	// instead of resolving with context.Background() past the
	// dial/health timeouts.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &TsnetClient{
		gateway: "gw-osk",
		resolve: func(ctx context.Context) (string, error) {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "100.64.0.55", nil
		},
	}
	if got := c.gatewayAddrFor(ctx, 1080); got != "microvm-gw-osk:1080" {
		t.Fatalf("gatewayAddrFor(cancelled) = %q, want microvm-gw-osk:1080", got)
	}
}

func TestGatewayAddrForFallsBackToHostname(t *testing.T) {
	c := &TsnetClient{
		gateway: "gw-osk",
		resolve: func(context.Context) (string, error) {
			return "", errors.New("peer not found")
		},
	}
	if got := c.gatewayAddrFor(context.Background(), 1081); got != "microvm-gw-osk:1081" {
		t.Fatalf("gatewayAddrFor(1081) = %q, want microvm-gw-osk:1081", got)
	}
}
