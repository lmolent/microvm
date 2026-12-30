package egress

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPolicyFileRoundTrip(t *testing.T) {
	pol := mustPolicy(t, []string{"api.example.com", "10.1.0.0/24:5432"}, []string{"evil.example.com"})
	pol.VM = "devbox"
	pol.Mode = "deny"
	pol.UDP = true
	pol.UDPAllow, _ = parseRules([]string{"ntp.example.com:123"})
	pol.Forwards = []Forward{{Host: 2222, Guest: 22, Proto: "tcp"}}

	dir := t.TempDir()
	if err := WritePolicyFile(dir, *pol); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "policy.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("policy.json mode = %v, %v (want 0600)", fi, err)
	}
	got, err := LoadPolicyFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.VM != "devbox" || got.Mode != "deny" || !got.UDP {
		t.Fatalf("round-trip header = %+v", got)
	}
	if len(got.Allow) != 2 || len(got.Deny) != 1 || len(got.UDPAllow) != 1 || len(got.Forwards) != 1 {
		t.Fatalf("round-trip rules = %+v", got)
	}
	if !got.Allowed("api.example.com", 443) || got.Allowed("evil.example.com", 443) || !got.Allowed("10.1.0.5", 5432) {
		t.Fatal("round-tripped policy matching wrong")
	}
}

func TestPolicyFileRoundTripRoutes(t *testing.T) {
	// Routes (egress_routes + VM-level via catch-all) must survive the
	// policy.json round-trip: the broker child loads the policy from
	// disk, so a dropped route means routed traffic is denied.
	pol := mustPolicy(t, nil, nil)
	pol.VM = "gwvia"
	pol.Mode = "deny"
	rt, err := ParseRoutes([]struct {
		Match string
		Via   string
	}{
		{Match: "*.att.example", Via: "headscale:gw-att"},
		{Match: "10.8.0.0/16", Via: "headscale:gw-att"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pol.Routes = rt.Routes
	catchAll, err := ParseRule("*")
	if err != nil {
		t.Fatal(err)
	}
	pol.Routes = append(pol.Routes, Route{Rule: catchAll, Via: "headscale:gw-osk"})

	dir := t.TempDir()
	if err := WritePolicyFile(dir, *pol); err != nil {
		t.Fatal(err)
	}
	got, err := LoadPolicyFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Routes) != 3 {
		t.Fatalf("round-trip routes = %v, want 3", got.Routes)
	}
	if via, ok := (RouteTable{Routes: got.Routes}).Match("x.att.example", 443); !ok || via != "headscale:gw-att" {
		t.Fatalf("route match = %q,%v want headscale:gw-att", via, ok)
	}
	if via, ok := (RouteTable{Routes: got.Routes}).Match("10.8.0.9", 5432); !ok || via != "headscale:gw-att" {
		t.Fatalf("CIDR route match = %q,%v want headscale:gw-att", via, ok)
	}
	// Catch-all must match any host:port after the round-trip.
	if via, ok := (RouteTable{Routes: got.Routes}).Match("unrelated.org", 8443); !ok || via != "headscale:gw-osk" {
		t.Fatalf("catch-all match = %q,%v want headscale:gw-osk", via, ok)
	}
	if !got.Allowed("x.att.example", 443) || !got.Allowed("unrelated.org", 8443) {
		t.Fatal("round-tripped routed destinations not Allowed")
	}
}
