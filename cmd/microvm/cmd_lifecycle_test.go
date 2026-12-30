package main

import (
	"testing"

	"microvm/internal/config"
	"microvm/internal/egress"
)

func TestGWClientsFor(t *testing.T) {
	v := &config.VM{
		Via: "headscale:gw-att",
		EgressRoutes: []config.EgressRoute{
			{Match: "*.att.example", Via: "headscale:gw-att"},
			{Match: "10.9.0.0/16", Via: "headscale:gw-osk"},
		},
	}
	got := gwClientsFor(v)
	want := []string{"gw-att", "gw-osk"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("gwClientsFor = %v, want %v (routes in order, via last, deduped)", got, want)
	}
	if got := gwClientsFor(&config.VM{}); len(got) != 0 {
		t.Fatalf("gwClientsFor(empty) = %v, want none", got)
	}
}

func TestGWStatusFor(t *testing.T) {
	health := map[string]egress.GatewayHealth{
		"gw-att": {Client: "gw-att", OK: true},
		"gw-osk": {Client: "gw-osk", OK: false, Error: "connection refused"},
	}
	v := &config.VM{
		EgressRoutes: []config.EgressRoute{
			{Match: "*.att.example", Via: "headscale:gw-att"},
			{Match: "*.osk.example", Via: "headscale:gw-osk"},
			{Match: "*.lab.example", Via: "headscale:gw-lab"},
		},
	}
	if got := gwStatusFor(v, health); got != "gw-att:ok,gw-osk:down,gw-lab:?" {
		t.Fatalf("gwStatusFor = %q, want gw-att:ok,gw-osk:down,gw-lab:?", got)
	}
	if got := gwStatusFor(&config.VM{Gateway: &config.GatewaySpec{}}, health); got != "gw" {
		t.Fatalf("gwStatusFor(gateway VM) = %q, want gw", got)
	}
	if got := gwStatusFor(&config.VM{}, health); got != "-" {
		t.Fatalf("gwStatusFor(plain VM) = %q, want -", got)
	}
	if got := gwStatusFor(nil, health); got != "-" {
		t.Fatalf("gwStatusFor(nil) = %q, want -", got)
	}
}
