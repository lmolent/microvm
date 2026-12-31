package egress

import (
	"net"
	"testing"
)

func mustPolicy(t *testing.T, allow, deny []string) *Policy {
	t.Helper()
	a, err := parseRules(allow)
	if err != nil {
		t.Fatal(err)
	}
	d, err := parseRules(deny)
	if err != nil {
		t.Fatal(err)
	}
	return &Policy{Mode: "deny", Allow: a, Deny: d}
}

func TestPolicyAllowDenyWins(t *testing.T) {
	p := mustPolicy(t, []string{"api.example.com", "*.example.com:443"}, []string{"evil.example.com"})
	if !p.Allowed("api.example.com", 443) || !p.Allowed("a.example.com", 443) {
		t.Fatal("allowed host rejected")
	}
	if p.Allowed("evil.example.com", 443) {
		t.Fatal("deny did not win over wildcard allow")
	}
	if p.Allowed("api.example.com", 22) || p.Allowed("example.com", 443) {
		t.Fatal("bare/wildcard rule matched wrong port or apex")
	}
	if p.Allowed("unknown.org", 443) {
		t.Fatal("unknown host allowed in deny mode")
	}
}

func TestPolicyViaCatchAllMatchesAnything(t *testing.T) {
	// VM-level `via:` is built as ParseRule("*") in FromVM; it must match
	// every host and port, not just port 443 / the literal "*".
	r, err := ParseRule("*")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host string
		port int
	}{
		{"api.openai.com", 443}, {"corp.example.com", 8443},
		{"10.8.0.9", 5432}, {"8.8.8.8", 53},
	} {
		if !r.Matches(tc.host, tc.port) {
			t.Fatalf("catch-all rule did not match %s:%d", tc.host, tc.port)
		}
	}
}

func TestPolicyAllowedViaRoute(t *testing.T) {
	// A destination that only appears in egress_routes (not in
	// egress_allow) must still pass the SYN gate, and deny must win
	// over a route.
	p := mustPolicy(t, nil, []string{"evil.example.com"})
	rt, err := ParseRoutes([]struct {
		Match string
		Via   string
	}{
		{Match: "corp.example.com", Via: "headscale:gw-att"},
		{Match: "evil.example.com", Via: "headscale:gw-att"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.Routes = rt.Routes
	if !p.Allowed("corp.example.com", 443) {
		t.Fatal("routed host rejected by Allowed")
	}
	if p.Allowed("evil.example.com", 443) {
		t.Fatal("deny did not win over route")
	}
	if p.Allowed("unknown.org", 443) {
		t.Fatal("unrouted, unallowed host allowed")
	}
}

func TestPolicyDNSAllowedAnyPort(t *testing.T) {
	// DNS is port-agnostic: a host allowed only on a non-443 port, or
	// only via a route, must still resolve.
	p := mustPolicy(t, []string{"api.example.com:8443"}, nil)
	if !p.DNSAllowed("api.example.com") {
		t.Fatal("DNSAllowed rejected host allowed only on 8443")
	}
	rt, err := ParseRoutes([]struct {
		Match string
		Via   string
	}{
		{Match: "corp.example.com", Via: "headscale:gw-att"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.Routes = rt.Routes
	if !p.DNSAllowed("corp.example.com") {
		t.Fatal("DNSAllowed rejected routed-only host")
	}
	if p.DNSAllowed("unknown.org") {
		t.Fatal("DNSAllowed allowed unknown host")
	}
}

func TestPolicyDNSAllowedDenyWins(t *testing.T) {
	// Deny must win at DNS too, mirroring TestPolicyAllowedViaRoute:
	// a host in both allow and deny, or in deny and a route, must not
	// resolve (the TCP gate alone is not enough — DNS hands out a
	// Fake-IP for the denied host).
	p := mustPolicy(t, []string{"*.example.com", "api.example.com"}, []string{"evil.example.com"})
	if p.DNSAllowed("evil.example.com") {
		t.Fatal("DNSAllowed allowed host denied over wildcard allow")
	}
	if !p.DNSAllowed("api.example.com") {
		t.Fatal("DNSAllowed rejected non-denied allowed host")
	}
	rt, err := ParseRoutes([]struct {
		Match string
		Via   string
	}{
		{Match: "evil.example.com", Via: "headscale:gw-att"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.Routes = rt.Routes
	if p.DNSAllowed("evil.example.com") {
		t.Fatal("DNSAllowed allowed host denied over route")
	}
}

func TestPolicyCIDRAndPorts(t *testing.T) {
	p := mustPolicy(t, []string{"10.1.0.0/24:5432", "github.com:22"}, nil)
	if !p.Allowed("10.1.0.9", 5432) || p.Allowed("10.2.0.9", 5432) || p.Allowed("10.1.0.9", 443) {
		t.Fatal("CIDR rule mismatch")
	}
	if !p.Allowed("github.com", 22) || p.Allowed("github.com", 443) {
		t.Fatal("explicit port rule mismatch")
	}
}

func TestPolicyPorts(t *testing.T) {
	p := mustPolicy(t, []string{"a.com", "b.com:22", "c.com:443", "*.d.com"}, nil)
	got := p.Ports()
	seen := map[int]bool{}
	for _, port := range got {
		seen[port] = true
	}
	if len(got) != 2 || !seen[443] || !seen[22] {
		t.Fatalf("Ports() = %v, want [443 22] (deduped)", got)
	}
}

func TestCheckIPFailClosed(t *testing.T) {
	p := &Policy{}
	blocked := []string{
		"127.0.0.1", "0.0.0.0", "::1", "10.1.2.3", "172.16.0.5", "192.168.1.1",
		"100.64.0.1", "169.254.169.254", "168.63.129.16", "10.0.2.15",
		"fd00::1", "fe80::1", "::ffff:127.0.0.1",
		"64:ff9b::a9fe:a9fe", // NAT64 wrapping 169.254.169.254
		"64:ff9b::7f00:1",    // NAT64 wrapping 127.0.0.1
	}
	for _, s := range blocked {
		if err := p.CheckIP(net.ParseIP(s)); err == nil {
			t.Errorf("CheckIP(%s) = nil, want blocked", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2001:4860:4860::8888", "64:ff9b::808:808"} {
		if err := p.CheckIP(net.ParseIP(s)); err != nil {
			t.Errorf("CheckIP(%s) = %v, want allowed", s, err)
		}
	}
	if err := p.CheckIP(nil); err == nil {
		t.Fatal("CheckIP(nil) = nil, want error")
	}
}

func TestFakeIPAllocator(t *testing.T) {
	a := newFakeIPAllocator(ipToUint32(net.ParseIP("198.18.0.0").To4())+1, ipToUint32(net.ParseIP("198.18.0.0").To4())+3)
	ip1, err := a.Allocate("api.example.com")
	if err != nil || ip1.String() != "198.18.0.1" {
		t.Fatalf("Allocate = %v, %v", ip1, err)
	}
	ip2, err := a.Allocate("api.example.com")
	if err != nil || !ip2.Equal(ip1) {
		t.Fatalf("re-Allocate = %v, want stable %v", ip2, ip1)
	}
	if host, ok := a.Lookup(ip1); !ok || host != "api.example.com" {
		t.Fatalf("Lookup(%v) = %q, %v", ip1, host, ok)
	}
	for _, h := range []string{"b.com", "c.com"} {
		if _, err := a.Allocate(h); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Allocate("d.com"); err == nil {
		t.Fatal("expected pool exhaustion, got nil")
	}
}
