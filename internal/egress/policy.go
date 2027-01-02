// Package egress implements the host-side egress broker (P1): a
// gVisor netstack behind QEMU's -netdev stream, with Fake-IP DNS,
// fail-closed IP checks and an audit log. Policy data comes from
// internal/config (egress_presets.yaml folded in by EgressEffectiveAllow).
package egress

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"microvm/internal/config"
)

// Rule is one parsed egress_allow / egress_deny / egress_udp_allow entry.
type Rule struct {
	Host    string // hostname, optionally "*.suffix" (lowercased)
	CIDR    *net.IPNet
	Port    int // 0 = rule has no explicit port
	HasPort bool
	AnyPort bool // CIDR routes only: match any port
	AnyHost bool // "*" catch-all (VM-level via): match any host and port
	Raw     string
}

func ParseRule(s string) (Rule, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Rule{}, fmt.Errorf("empty egress rule")
	}
	if s == "*" {
		return Rule{Host: "*", AnyHost: true, Raw: s}, nil
	}
	r := Rule{Raw: s}
	if _, _, found := strings.Cut(s, "/"); found {
		rest := s
		if i := strings.LastIndex(rest, ":"); i >= 0 {
			p, err := strconv.Atoi(rest[i+1:])
			if err != nil || p < 1 || p > 65535 {
				return Rule{}, fmt.Errorf("egress rule %q: invalid port", s)
			}
			r.Port, r.HasPort = p, true
			rest = rest[:i]
		}
		_, ipnet, err := net.ParseCIDR(rest)
		if err != nil {
			return Rule{}, fmt.Errorf("egress rule %q: %w", s, err)
		}
		r.CIDR = ipnet
		return r, nil
	}
	if i := strings.LastIndex(s, ":"); i >= 0 {
		p, err := strconv.Atoi(s[i+1:])
		if err != nil || p < 1 || p > 65535 {
			return Rule{}, fmt.Errorf("egress rule %q: invalid port", s)
		}
		return Rule{Host: strings.ToLower(s[:i]), Port: p, HasPort: true, Raw: s}, nil
	}
	return Rule{Host: strings.ToLower(s), Raw: s}, nil
}

// Matches reports whether the rule covers host:port. A rule without an
// explicit port covers port 443 only (D8), unless AnyPort is set
// (CIDR egress_routes, which span customer networks on any port).
func (r Rule) Matches(host string, port int) bool {
	if r.AnyHost {
		return true
	}
	if !r.HasPort && !r.AnyPort && port != 443 {
		return false
	}
	if r.HasPort && r.Port != port {
		return false
	}
	if r.CIDR != nil {
		ip := net.ParseIP(host)
		return ip != nil && r.CIDR.Contains(ip)
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if strings.HasPrefix(r.Host, "*.") {
		suffix := strings.TrimPrefix(r.Host, "*.")
		return strings.HasSuffix(host, "."+suffix) && host != suffix
	}
	return host == r.Host
}

func rulesMatch(rules []Rule, host string, port int) bool {
	for _, r := range rules {
		if r.Matches(host, port) {
			return true
		}
	}
	return false
}

// Policy is the resolved, broker-ready egress policy for one VM.
type Policy struct {
	VM           string
	Mode         string // open | balanced | deny | learn
	Allow        []Rule
	UserAllow    []Rule // VM egress_allow only (opts back in over preset deny)
	PresetDeny   []Rule // preset telemetry deny baseline
	Deny         []Rule
	UDP          bool
	UDPAllow     []Rule
	HostServices []Rule
	CaCerts      []string
	Routes       []Route
	Forwards     []Forward
	HTTPDeny     []HTTPDenyRule
}

// HTTPDenyRule is an L7 path deny/sinkhole rule for host:port.
type HTTPDenyRule struct {
	Host    string
	Port    int
	HasPort bool
	Path    string
	Action  string // block | sinkhole
}

func (p *Policy) MatchHTTPDeny(host string, port int, path string) (string, bool) {
	for _, r := range p.HTTPDeny {
		if r.HasPort && r.Port != port {
			continue
		}
		if !r.HasPort && port != 443 {
			continue
		}
		if !ruleMatchesHost(Rule{Host: strings.ToLower(r.Host), AnyHost: r.Host == "*"}, host) {
			continue
		}
		if globMatch(r.Path, path) {
			action := r.Action
			if action == "" {
				action = "block"
			}
			return action, true
		}
	}
	return "", false
}

func (p *Policy) HasHTTPDenyFor(host string, port int) bool {
	for _, r := range p.HTTPDeny {
		if (r.HasPort && r.Port == port) || (!r.HasPort && port == 443) {
			rule := Rule{Host: strings.ToLower(r.Host), AnyHost: r.Host == "*"}
			if ruleMatchesHost(rule, host) {
				return true
			}
		}
	}
	return false
}

// globMatch matches pattern against s where * matches any run of
// characters (including '/') and ? matches one character.
func globMatch(pattern, s string) bool {
	px, sx := 0, 0
	star, starS := -1, 0
	for sx < len(s) {
		if px < len(pattern) && (pattern[px] == '?' || pattern[px] == s[sx]) {
			px++
			sx++
		} else if px < len(pattern) && pattern[px] == '*' {
			star, starS = px, sx
			px++
		} else if star >= 0 {
			px = star + 1
			starS++
			sx = starS
		} else {
			return false
		}
	}
	for px < len(pattern) && pattern[px] == '*' {
		px++
	}
	return px == len(pattern)
}

func (p *Policy) Learn() bool { return p.Mode == "learn" }

// HostServicePort returns the host port for a guest destination
// (host name or 10.0.2.100) when a host_services entry matches.
func (p *Policy) HostServicePort(host string, port int) (int, bool) {
	for _, r := range p.HostServices {
		if r.Matches(host, port) {
			return port, true
		}
	}
	return 0, false
}

// Forward is a host->guest TCP ingress mapping (hostfwd replacement).
type Forward struct {
	Host  int
	Guest int
	Proto string // "tcp" (UDP forwards are dropped in P1)
}

func parseRules(raw []string) ([]Rule, error) {
	out := make([]Rule, 0, len(raw))
	for _, s := range raw {
		r, err := ParseRule(s)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// FromVM builds a broker Policy from a merged config.VM. The balanced
// preset baseline is folded in via EgressEffectiveAllow.
func FromVM(vm *config.VM) (Policy, error) {
	allow, err := parseRules(vm.EgressEffectiveAllow())
	if err != nil {
		return Policy{}, err
	}
	deny, err := parseRules(vm.EgressDeny)
	if err != nil {
		return Policy{}, err
	}
	userAllow, err := parseRules(vm.EgressAllow)
	if err != nil {
		return Policy{}, err
	}
	presetDeny, err := parseRules(vm.EgressEffectiveDeny())
	if err != nil {
		return Policy{}, err
	}
	// EffectiveDeny includes VM deny; strip those (already in Deny).
	var pd []Rule
	for _, r := range presetDeny {
		skip := false
		for _, d := range deny {
			if d.Raw == r.Raw {
				skip = true
			}
		}
		if !skip {
			pd = append(pd, r)
		}
	}
	udpAllow, err := parseRules(vm.EgressUDPAllow)
	if err != nil {
		return Policy{}, err
	}
	hostServices, err := parseRules(vm.HostServices)
	if err != nil {
		return Policy{}, err
	}
	routes := RouteTable{}
	for _, e := range vm.EgressRoutes {
		rt, err := ParseRoutes([]struct {
			Match string
			Via   string
		}{{Match: e.Match, Via: e.Via}})
		if err != nil {
			return Policy{}, err
		}
		routes.Routes = append(routes.Routes, rt.Routes...)
	}
	if vm.Via != "" {
		// VM-level via is the catch-all fallback route.
		if r, err := ParseRule("*"); err == nil {
			routes.Routes = append(routes.Routes, Route{Rule: r, Via: vm.Via})
		}
	}
	forwards := make([]Forward, 0, len(vm.Forwards))
	for _, f := range vm.Forwards {
		forwards = append(forwards, Forward{Host: f.Host, Guest: f.Guest, Proto: f.Proto})
	}
	var httpDeny []HTTPDenyRule
	for _, r := range vm.EgressHTTPDeny {
		hr := HTTPDenyRule{Host: r.Host, Path: r.Path, Action: r.Action}
		if h, pstr, err := net.SplitHostPort(r.Host); err == nil {
			hr.Host = h
			if n, err := strconv.Atoi(pstr); err == nil {
				hr.Port, hr.HasPort = n, true
			}
		}
		httpDeny = append(httpDeny, hr)
	}
	return Policy{
		VM: vm.Name, Mode: vm.Egress, Allow: allow, UserAllow: userAllow, PresetDeny: pd, Deny: deny,
		UDP: vm.EgressUDP, UDPAllow: udpAllow, HostServices: hostServices, CaCerts: vm.CaCerts, Routes: routes.Routes, Forwards: forwards, HTTPDeny: httpDeny,
	}, nil
}

// Allow reports whether host:port is permitted. Deny always wins (D4).
// A destination matched by an egress route (via:) is permitted too:
// routes select the transport (gateway), not the right to connect.
func (p *Policy) Allowed(host string, port int) bool {
	if rulesMatch(p.Deny, host, port) {
		return false
	}
	if rulesMatch(p.UserAllow, host, port) {
		return true // explicit user allow opts back in over preset deny
	}
	if rulesMatch(p.PresetDeny, host, port) {
		return false
	}
	if rulesMatch(p.Allow, host, port) {
		return true
	}
	_, ok := (RouteTable{Routes: p.Routes}).Match(host, port)
	return ok
}

// DNSAllowed reports whether host may be resolved at all. DNS is
// port-agnostic: the guest resolves first and connects second, so a
// host permitted on any port (allow rule or route) must resolve.
// Deny always wins, host-level: a denied host must not get a
// Fake-IP at all (the TCP gate alone would still deny the SYN).
// Port-level denial is enforced at the TCP SYN gate, not here.
func (p *Policy) DNSAllowed(host string) bool {
	for _, r := range p.Deny {
		if ruleMatchesHost(r, host) {
			return false
		}
	}
	for _, r := range p.UserAllow {
		if ruleMatchesHost(r, host) {
			return true
		}
	}
	for _, r := range p.PresetDeny {
		if ruleMatchesHost(r, host) {
			return false
		}
	}
	for _, r := range p.Allow {
		if ruleMatchesHost(r, host) {
			return true
		}
	}
	for _, rt := range p.Routes {
		if ruleMatchesHost(rt.Rule, host) {
			return true
		}
	}
	return false
}

// ruleMatchesHost reports whether r covers host, ignoring any port.
func ruleMatchesHost(r Rule, host string) bool {
	if r.AnyHost {
		return true
	}
	if r.CIDR != nil {
		ip := net.ParseIP(host)
		return ip != nil && r.CIDR.Contains(ip)
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if strings.HasPrefix(r.Host, "*.") {
		suffix := strings.TrimPrefix(r.Host, "*.")
		return strings.HasSuffix(host, "."+suffix) && host != suffix
	}
	return host == r.Host
}

// HostServiceAddr reports whether host names a host_services entry,
// ignoring the port (used by DNS, which is port-agnostic).
func (p *Policy) HostServiceAddr(host string) bool {
	for _, r := range p.HostServices {
		if ruleMatchesHost(r, host) {
			return true
		}
	}
	return false
}

// Ports returns the distinct TCP ports the broker must listen on:
// every explicit allow port plus 443 for bare-host rules.
func (p *Policy) Ports() []int {
	seen := map[int]bool{}
	var out []int
	for _, r := range p.Allow {
		port := r.Port
		if !r.HasPort {
			port = 443
		}
		if !seen[port] {
			seen[port] = true
			out = append(out, port)
		}
	}
	return out
}

// blockedCIDRs is the D4 fail-closed table: loopback, unspecified,
// private, CGNAT, link-local, cloud IMDS, IPv4-mapped variants and the
// guest subnet. Explicit CIDR rules override it at the policy layer,
// never at this layer.
var blockedCIDRs = mustCIDRs(
	"127.0.0.0/8", "0.0.0.0/8", "::1/128", "::/128",
	"::ffff:127.0.0.0/104", "::ffff:0.0.0.0/104",
	"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10",
	"169.254.0.0/16", "168.63.129.16/32",
	"fc00::/7", "fe80::/10",
	"10.0.2.0/24", // guest subnet (10.0.2.3:53 DNS is a separate listener)
)

// CheckIP reports whether dialing ip would leave the fail-closed
// boundary. NAT64 addresses (64:ff9b::/96) are unwrapped and the
// embedded IPv4 re-checked against the same table.
func (p *Policy) CheckIP(ip net.IP) error {
	if ip == nil {
		return fmt.Errorf("nil IP")
	}
	// NAT64 (64:ff9b::/96): unwrap the embedded IPv4 and re-check it
	// against the same table. ::ffff:a.b.c.d unwraps via To4() below.
	if embedded, ok := unwrapNAT64(ip.To16()); ok {
		ip = embedded
	}
	if v4 := ip.To4(); v4 != nil {
		for _, n := range blockedCIDRs {
			if n.Contains(v4) {
				return fmt.Errorf("blocked destination %s", v4)
			}
		}
		return nil
	}
	if ip16 := ip.To16(); ip16 != nil {
		for _, n := range blockedCIDRs {
			if n.Contains(ip16) {
				return fmt.Errorf("blocked destination %s", ip16)
			}
		}
		return nil
	}
	return fmt.Errorf("invalid IP %s", ip)
}

func unwrapNAT64(ip net.IP) (net.IP, bool) {
	if len(ip) != 16 {
		return nil, false
	}
	prefix := []byte{0x00, 0x64, 0xff, 0x9b, 0, 0, 0, 0, 0, 0, 0, 0}
	for i, b := range prefix {
		if ip[i] != b {
			return nil, false
		}
	}
	return net.IPv4(ip[12], ip[13], ip[14], ip[15]), true
}

func mustCIDRs(list ...string) []*net.IPNet {
	var out []*net.IPNet
	for _, s := range list {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			panic("egress: bad blocked CIDR " + s)
		}
		out = append(out, n)
	}
	return out
}
