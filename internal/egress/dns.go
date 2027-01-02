package egress

import (
	"net"
	"strings"

	"github.com/miekg/dns"
)

// DNSHandler answers guest DNS queries from policy alone: allowed hosts
// get a Fake-IP (A) or an empty NOERROR (AAAA); everything else gets
// REFUSED without ever contacting an upstream resolver (no DNS
// exfiltration channel).
type DNSHandler struct {
	Policy *Policy
	FakeIP *FakeIPAllocator
	Audit  *AuditLog
}

func (h *DNSHandler) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	_ = w.WriteMsg(h.Answer(r))
}

// Answer builds the policy response for a query without touching a
// ResponseWriter (used by the frame broker's UDP path).
func (h *DNSHandler) Answer(r *dns.Msg) *dns.Msg {
	m := new(dns.Msg)
	m.SetReply(r)
	for _, q := range r.Question {
		host := strings.TrimSuffix(strings.ToLower(q.Name), ".")
		switch q.Qtype {
		case dns.TypeA:
			// host_services names resolve to the broker's host-service
			// address; learn mode answers Fake-IP for everything.
			if h.Policy.HostServiceAddr(host) {
				m.Answer = append(m.Answer, &dns.A{
					Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
					A:   net.ParseIP("10.0.2.100").To4(),
				})
				break
			}
			if h.Policy.Learn() {
				if ip, err := h.FakeIP.Allocate(host); err == nil {
					m.Answer = append(m.Answer, &dns.A{
						Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
						A:   ip,
					})
				}
				break
			}
			if !h.Policy.DNSAllowed(host) {
				m.Rcode = dns.RcodeRefused
				if h.Audit != nil {
					h.Audit.Log("deny", "dns", host, 53, "", "not in egress policy")
				}
				return m
			}
			ip, err := h.FakeIP.Allocate(host)
			if err != nil {
				m.Rcode = dns.RcodeServerFailure
				return m
			}
			m.Answer = append(m.Answer, &dns.A{
				Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   ip,
			})
		case dns.TypeAAAA:
			if h.Policy.HostServiceAddr(host) || h.Policy.Learn() {
				break // empty NOERROR, like A for host services / learn
			}
			if !h.Policy.DNSAllowed(host) {
				m.Rcode = dns.RcodeRefused
				if h.Audit != nil {
					h.Audit.Log("deny", "dns", host, 53, "", "not in egress policy")
				}
				return m
			}
			// Allowed hosts deliberately get an empty AAAA answer:
			// the guest must use the Fake-IP A record.
		default:
			m.Rcode = dns.RcodeRefused
			return m
		}
	}
	return m
}
