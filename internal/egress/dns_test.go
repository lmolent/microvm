package egress

import (
	"net"
	"testing"

	"github.com/miekg/dns"
)

func serveDNS(t *testing.T, h *DNSHandler) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &dns.Server{PacketConn: pc, Handler: h}
	go func() { _ = srv.ActivateAndServe() }()
	t.Cleanup(func() { _ = srv.Shutdown() })
	return pc.LocalAddr().String()
}

func query(t *testing.T, addr, name string, qtype uint16) *dns.Msg {
	t.Helper()
	c := new(dns.Client)
	m := new(dns.Msg)
	m.SetQuestion(name, qtype)
	resp, _, err := c.Exchange(m, addr)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestDNSNon443AndRoutedHostResolve(t *testing.T) {
	// Host allowed only on 8443 and host only present as a route
	// must still get a Fake-IP A answer (DNS is port-agnostic).
	p := mustPolicy(t, []string{"api.example.com:8443"}, nil)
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
	h := &DNSHandler{Policy: p, FakeIP: NewFakeIPAllocator()}
	addr := serveDNS(t, h)
	for _, name := range []string{"api.example.com.", "corp.example.com."} {
		resp := query(t, addr, name, dns.TypeA)
		if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) != 1 {
			t.Fatalf("%s: rcode=%v answers=%v, want Fake-IP", name, resp.Rcode, resp.Answer)
		}
	}
}

func TestDNSFakeIPAndRefused(t *testing.T) {
	p := mustPolicy(t, []string{"api.example.com", "*.example.com"}, nil)
	h := &DNSHandler{Policy: p, FakeIP: NewFakeIPAllocator()}
	addr := serveDNS(t, h)

	resp := query(t, addr, "api.example.com.", dns.TypeA)
	if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) != 1 {
		t.Fatalf("allowed A: rcode=%v answers=%v", resp.Rcode, resp.Answer)
	}
	if a, ok := resp.Answer[0].(*dns.A); !ok || !a.A.To4().Equal(net.ParseIP("198.18.0.1").To4()) {
		t.Fatalf("allowed A answer = %v, want Fake-IP 198.18.0.1", resp.Answer[0])
	}
	// Same host again: stable Fake-IP.
	resp = query(t, addr, "api.example.com.", dns.TypeA)
	if a, ok := resp.Answer[0].(*dns.A); !ok || !a.A.To4().Equal(net.ParseIP("198.18.0.1").To4()) {
		t.Fatalf("second A answer = %v, want stable Fake-IP", resp.Answer[0])
	}
	if resp := query(t, addr, "api.example.com.", dns.TypeAAAA); resp.Rcode != dns.RcodeSuccess || len(resp.Answer) != 0 {
		t.Fatalf("allowed AAAA: rcode=%v answers=%v, want NOERROR empty", resp.Rcode, resp.Answer)
	}
	if resp := query(t, addr, "evil.example.org.", dns.TypeA); resp.Rcode != dns.RcodeRefused {
		t.Fatalf("denied A: rcode=%v, want REFUSED", resp.Rcode)
	}
	if resp := query(t, addr, "api.example.com.", dns.TypeTXT); resp.Rcode != dns.RcodeRefused {
		t.Fatalf("TXT: rcode=%v, want REFUSED", resp.Rcode)
	}
}
