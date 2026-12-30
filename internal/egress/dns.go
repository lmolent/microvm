package egress

import (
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
	m := new(dns.Msg)
	m.SetReply(r)
	for _, q := range r.Question {
		host := strings.TrimSuffix(strings.ToLower(q.Name), ".")
		switch q.Qtype {
		case dns.TypeA:
			if !h.Policy.Allowed(host, 443) {
				m.Rcode = dns.RcodeRefused
				if h.Audit != nil {
					h.Audit.Log("deny", "dns", host, 53, "", "not in egress policy")
				}
				_ = w.WriteMsg(m)
				return
			}
			ip, err := h.FakeIP.Allocate(host)
			if err != nil {
				m.Rcode = dns.RcodeServerFailure
				_ = w.WriteMsg(m)
				return
			}
			m.Answer = append(m.Answer, &dns.A{
				Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   ip,
			})
		case dns.TypeAAAA:
			if !h.Policy.Allowed(host, 443) {
				m.Rcode = dns.RcodeRefused
				if h.Audit != nil {
					h.Audit.Log("deny", "dns", host, 53, "", "not in egress policy")
				}
				_ = w.WriteMsg(m)
				return
			}
			// Allowed hosts deliberately get an empty AAAA answer:
			// the guest must use the Fake-IP A record.
		default:
			m.Rcode = dns.RcodeRefused
			_ = w.WriteMsg(m)
			return
		}
	}
	_ = w.WriteMsg(m)
}
