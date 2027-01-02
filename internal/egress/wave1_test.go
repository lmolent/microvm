package egress

import (
	"net"
	"net/http/httptest"
	"testing"

	"github.com/miekg/dns"
)

func TestBindingsForHostPortAware(t *testing.T) {
	b := &Broker{secrets: []SecretBinding{
		{Name: "GH", Hosts: []string{"github.com"}, Placeholder: "ph_gh", Value: "v"},
		{Name: "API", Hosts: []string{"api.example.com:8443"}, Placeholder: "ph_api", Value: "v"},
	}}
	if got := b.BindingsForHost("github.com", 443); len(got) != 1 {
		t.Fatalf("443 bindings = %v, want 1", got)
	}
	if got := b.BindingsForHost("github.com", 22); len(got) != 0 {
		t.Fatalf("22 bindings = %v, want 0 (SSH must stay raw TCP)", got)
	}
	if got := b.BindingsForHost("api.example.com", 443); len(got) != 0 {
		t.Fatalf("explicit :8443 binding matched 443: %v", got)
	}
	if got := b.BindingsForHost("api.example.com", 8443); len(got) != 1 {
		t.Fatalf("8443 bindings = %v, want 1", got)
	}
	if !hostBound(b.secrets[0], "github.com", 443) || hostBound(b.secrets[0], "github.com", 22) {
		t.Fatal("hostBound port check wrong")
	}
}

func TestSubstituteHeadersCrossHostLeakBlockedAndPassthrough(t *testing.T) {
	bindings := []SecretBinding{
		{Name: "A", Hosts: []string{"hostA.example"}, Placeholder: "ph_A", Value: "realA"},
		{Name: "B", Hosts: []string{"hostB.example"}, Placeholder: "ph_B", Value: "realB"},
		{Name: "C", Hosts: []string{"hostC.example"}, Placeholder: "ph_C", Value: "realC", OnMismatch: "passthrough"},
	}
	req := httptest.NewRequest("GET", "https://hostA.example/", nil)
	req.Header.Set("Authorization", "Bearer ph_B")
	if SubstituteHeaders(req, "hostA.example", 443, bindings) {
		t.Fatal("cross-host placeholder should be blocked by default")
	}
	if req.Header.Get("Authorization") != "Bearer ph_B" {
		t.Fatal("blocked leak must not substitute real value")
	}
	req2 := httptest.NewRequest("GET", "https://hostA.example/", nil)
	req2.Header.Set("Authorization", "Bearer ph_C")
	if !SubstituteHeaders(req2, "hostA.example", 443, bindings) {
		t.Fatal("on_mismatch passthrough should allow untouched")
	}
	if req2.Header.Get("Authorization") != "Bearer ph_C" {
		t.Fatal("passthrough must leave placeholder untouched")
	}
	req3 := httptest.NewRequest("GET", "https://hostA.example/", nil)
	req3.Header.Set("Authorization", "Bearer ph_A")
	if !SubstituteHeaders(req3, "hostA.example", 443, bindings) || req3.Header.Get("Authorization") != "Bearer realA" {
		t.Fatal("bound substitution failed")
	}
}

func TestDNSAAAAHostServiceAndLearn(t *testing.T) {
	for _, tc := range []struct {
		name string
		pol  *Policy
	}{
		{"hostservice", &Policy{Mode: "deny", HostServices: mustRules(t, "svc.test:3306")}},
		{"learn", &Policy{Mode: "learn"}},
	} {
		h := &DNSHandler{Policy: tc.pol, FakeIP: NewFakeIPAllocator()}
		q := new(dns.Msg)
		host := "svc.test"
		if tc.name == "learn" {
			host = "anything.example"
		}
		q.SetQuestion(host+".", dns.TypeAAAA)
		resp := h.Answer(q)
		if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) != 0 {
			t.Fatalf("%s AAAA: rcode=%d answers=%d, want NOERROR empty", tc.name, resp.Rcode, len(resp.Answer))
		}
	}
	// Denied host still REFUSED.
	h := &DNSHandler{Policy: &Policy{Mode: "balanced"}, FakeIP: NewFakeIPAllocator()}
	q := new(dns.Msg)
	q.SetQuestion("evil.example.", dns.TypeAAAA)
	if resp := h.Answer(q); resp.Rcode != dns.RcodeRefused {
		t.Fatalf("denied AAAA rcode=%d want REFUSED", resp.Rcode)
	}
}

func mustRules(t *testing.T, raw ...string) []Rule {
	t.Helper()
	r, err := parseRules(raw)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestWindowScaleOptionKindIs3(t *testing.T) {
	seg := buildTCPWithOpts(net.ParseIP("10.0.2.15").To4(), net.ParseIP("10.0.2.2").To4(), 40000, 443, 1, 0, tcpFlagSYN, 64240, nil, 7, true)
	// Header is 24 bytes (data offset 6); option kind is first option byte.
	if seg[20] != 3 {
		t.Fatalf("window scale option kind = %d, want 3 (RFC 7323)", seg[20])
	}
}
