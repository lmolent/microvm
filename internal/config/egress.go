package config

import (
	_ "embed"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// EgressSecret binds a secret name (resolved host-side at broker start)
// to the hosts it may be injected for. The secret value never appears in
// a config file; only the declaration does.
type EgressSecret struct {
	Hosts      []string `yaml:"hosts"`
	Prefix     string   `yaml:"prefix,omitempty"`      // optional SDK prefix check, e.g. "ghp_"
	Substitute []string `yaml:"substitute,omitempty"`  // default [headers]; query|body only on explicit opt-in
	OnMismatch string   `yaml:"on_mismatch,omitempty"` // block (default) | passthrough
}

// EgressHTTPDenyRule is one egress_http_deny entry: L7 path deny
// (403) or sinkhole (200 {}) for a host:port path glob.
type EgressHTTPDenyRule struct {
	Host   string `yaml:"host"`             // hostname or *.wildcard, optional :port (default 443)
	Path   string `yaml:"path"`             // glob matched against URL path (* matches any chars)
	Action string `yaml:"action,omitempty"` // block (default) | sinkhole
}

// UnmarshalYAML accepts both the shorthand list form
// (`OPENAI_API_KEY: [api.openai.com]`) and the mapping form.
func (e *EgressSecret) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.SequenceNode:
		var hosts []string
		if err := n.Decode(&hosts); err != nil {
			return fmt.Errorf("egress_secrets: %w", err)
		}
		e.Hosts = hosts
		return nil
	case yaml.MappingNode:
		var aux EgressSecret
		// Decode via a plain struct to avoid recursing into this method.
		var raw struct {
			Hosts      []string `yaml:"hosts"`
			Prefix     string   `yaml:"prefix"`
			Substitute []string `yaml:"substitute"`
			OnMismatch string   `yaml:"on_mismatch"`
		}
		if err := n.Decode(&raw); err != nil {
			return fmt.Errorf("egress_secrets: %w", err)
		}
		aux.Hosts, aux.Prefix, aux.Substitute, aux.OnMismatch = raw.Hosts, raw.Prefix, raw.Substitute, raw.OnMismatch
		*e = aux
		return nil
	default:
		return fmt.Errorf("egress_secrets: want a host list or a mapping")
	}
}

func (e EgressSecret) MarshalYAML() (any, error) {
	aux := struct {
		Hosts      []string `yaml:"hosts,omitempty"`
		Prefix     string   `yaml:"prefix,omitempty"`
		Substitute []string `yaml:"substitute,omitempty"`
		OnMismatch string   `yaml:"on_mismatch,omitempty"`
	}{e.Hosts, e.Prefix, e.Substitute, e.OnMismatch}
	return aux, nil
}

//go:embed egress_presets.yaml
var builtinEgressPresetsYAML []byte

type egressPreset struct {
	Allow []string
	Deny  []string
}

var (
	egressPresetsOnce sync.Once
	egressPresets     map[string]egressPreset
)

func loadEgressPresets() {
	egressPresetsOnce.Do(func() {
		var doc map[string]struct {
			Allow []string `yaml:"allow"`
			Deny  []string `yaml:"deny"`
		}
		if err := yaml.Unmarshal(builtinEgressPresetsYAML, &doc); err != nil {
			panic("embedded egress_presets.yaml is invalid: " + err.Error())
		}
		egressPresets = map[string]egressPreset{}
		for name, p := range doc {
			egressPresets[name] = egressPreset{Allow: p.Allow, Deny: p.Deny}
		}
	})
}

// EgressPresetAllow returns the allow baseline for a named egress preset
// (currently only "balanced").
func EgressPresetAllow(name string) ([]string, bool) {
	loadEgressPresets()
	p, ok := egressPresets[name]
	if !ok {
		return nil, false
	}
	return append([]string(nil), p.Allow...), true
}

// EgressPresetDeny returns the preset deny baseline (telemetry).
func EgressPresetDeny(name string) ([]string, bool) {
	loadEgressPresets()
	p, ok := egressPresets[name]
	if !ok {
		return nil, false
	}
	return append([]string(nil), p.Deny...), true
}

// egressRule is one parsed egress_allow / egress_deny / egress_udp_allow
// entry: a hostname (optionally wildcarded), a CIDR, and an optional port.
type egressRule struct {
	host    string
	cidr    *net.IPNet
	port    int // 0 = rule has no explicit port
	hasPort bool
}

func parseEgressRule(s string) (egressRule, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return egressRule{}, fmt.Errorf("empty egress rule")
	}
	// CIDR rule: host part contains '/', port follows the last ':' after it.
	if _, _, found := strings.Cut(s, "/"); found {
		rest := s
		var r egressRule
		if i := strings.LastIndex(rest, ":"); i >= 0 {
			p, err := strconv.Atoi(rest[i+1:])
			if err != nil || p < 1 || p > 65535 {
				return egressRule{}, fmt.Errorf("egress rule %q: invalid port", s)
			}
			r.port, r.hasPort = p, true
			rest = rest[:i]
		}
		_, ipnet, err := net.ParseCIDR(rest)
		if err != nil {
			return egressRule{}, fmt.Errorf("egress rule %q: %w", s, err)
		}
		r.cidr = ipnet
		return r, nil
	}
	if i := strings.LastIndex(s, ":"); i >= 0 {
		p, err := strconv.Atoi(s[i+1:])
		if err != nil || p < 1 || p > 65535 {
			return egressRule{}, fmt.Errorf("egress rule %q: invalid port", s)
		}
		return egressRule{host: strings.ToLower(s[:i]), port: p, hasPort: true}, nil
	}
	return egressRule{host: strings.ToLower(s)}, nil
}

// matches reports whether the rule covers host:port. A rule without an
// explicit port covers port 443 only (D8: a bare domain is not all ports).
func (r egressRule) matches(host string, port int) bool {
	if !r.hasPort && port != 443 {
		return false
	}
	if r.hasPort && r.port != port {
		return false
	}
	if r.cidr != nil {
		ip := net.ParseIP(host)
		return ip != nil && r.cidr.Contains(ip)
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if strings.HasPrefix(r.host, "*.") {
		suffix := strings.TrimPrefix(r.host, "*.")
		// Wildcard covers subdomains only, never the apex itself.
		return strings.HasSuffix(host, "."+suffix) && host != suffix
	}
	return host == r.host
}

func egressRuleMatches(rules []string, host string, port int) bool {
	for _, raw := range rules {
		if r, err := parseEgressRule(raw); err == nil && r.matches(host, port) {
			return true
		}
	}
	return false
}

// EgressEffectiveAllow is the allow list after folding in the named
// preset baseline (balanced) plus the VM's own egress_allow.
func (v *VM) EgressEffectiveAllow() []string {
	var out []string
	if v.Egress == "balanced" {
		if preset, ok := EgressPresetAllow("balanced"); ok {
			out = append(out, preset...)
		}
	}
	return append(out, v.EgressAllow...)
}

// EgressEffectiveDeny returns preset deny baseline plus VM deny.
// Explicit VM deny always wins; VM egress_allow opts back in over
// preset deny only (see Policy.Allowed).
func (v *VM) EgressEffectiveDeny() []string {
	var out []string
	if v.Egress == "balanced" {
		if d, ok := EgressPresetDeny("balanced"); ok {
			out = append(out, d...)
		}
	}
	return append(out, v.EgressDeny...)
}

// EgressHostAllowed reports whether host:443 is permitted. Explicit
// deny always wins; VM allow opts back in over preset deny.
func (v *VM) EgressHostAllowed(host string) bool {
	if egressRuleMatches(v.EgressDeny, host, 443) {
		return false
	}
	if egressRuleMatches(v.EgressAllow, host, 443) {
		return true
	}
	if v.Egress == "balanced" {
		if d, ok := EgressPresetDeny("balanced"); ok && egressRuleMatches(d, host, 443) {
			return false
		}
	}
	return egressRuleMatches(v.EgressEffectiveAllow(), host, 443)
}

func egressModeOf(s *Spec) string {
	if s.Egress == nil || *s.Egress == "" {
		return "open"
	}
	return *s.Egress
}

func validateEgress(name string, s *Spec) error {
	mode := egressModeOf(s)
	switch mode {
	case "open", "balanced", "deny", "learn":
	default:
		return fmt.Errorf("VM %q: egress must be open|balanced|deny|learn", name)
	}
	for _, raw := range s.HostServices {
		r, err := parseEgressRule(raw)
		if err != nil || !r.hasPort {
			return fmt.Errorf("VM %q: host_services %q must be host:port", name, raw)
		}
	}
	if len(s.EgressAllow) > 0 || len(s.EgressDeny) > 0 {
		for _, raw := range append(append([]string{}, s.EgressAllow...), s.EgressDeny...) {
			if _, err := parseEgressRule(raw); err != nil {
				return fmt.Errorf("VM %q: %w", name, err)
			}
		}
	}
	if len(s.EgressUDPAllow) > 0 {
		if s.EgressUDP == nil || !*s.EgressUDP {
			return fmt.Errorf("VM %q: egress_udp_allow requires egress_udp: true", name)
		}
		for _, raw := range s.EgressUDPAllow {
			r, err := parseEgressRule(raw)
			if err != nil || !r.hasPort {
				return fmt.Errorf("VM %q: egress_udp_allow %q must be host:port", name, raw)
			}
		}
	}
	if len(s.EgressSecrets) > 0 {
		if mode == "open" {
			return fmt.Errorf("VM %q: egress_secrets requires egress: balanced or deny (no broker runs with egress: open)", name)
		}
		// Effective policy for the secret-host check: preset + allow,
		// deny wins — same shape as VM.EgressHostAllowed, on the Spec.
		var allow []string
		if mode == "balanced" {
			if preset, ok := EgressPresetAllow("balanced"); ok {
				allow = append(allow, preset...)
			}
		}
		allow = append(allow, s.EgressAllow...)
		for key, sec := range s.EgressSecrets {
			if len(sec.Hosts) == 0 {
				return fmt.Errorf("VM %q: egress_secrets %s: hosts is required", name, key)
			}
			for _, sub := range sec.Substitute {
				switch sub {
				case "headers", "query", "body":
				default:
					return fmt.Errorf("VM %q: egress_secrets %s: substitute %q must be headers|query|body", name, key, sub)
				}
			}
			switch sec.OnMismatch {
			case "", "block", "passthrough":
			default:
				return fmt.Errorf("VM %q: egress_secrets %s: on_mismatch must be block|passthrough", name, key)
			}
			for _, host := range sec.Hosts {
				// Secret hosts may carry a port (e.g. secret.test:18443);
				// check the effective policy at that port (default 443).
				checkHost, checkPort := host, 443
				if r, err := parseEgressRule(host); err == nil && r.hasPort {
					checkPort = r.port
					checkHost = r.host
				}
				// learn mode allows everything for observation.
				if mode != "learn" && (egressRuleMatches(s.EgressDeny, checkHost, checkPort) || !egressRuleMatches(allow, checkHost, checkPort)) {
					return fmt.Errorf("VM %q: egress_secrets %s: host %s is not allowed by the effective egress policy", name, key, host)
				}
			}
		}
	}
	for _, r := range s.EgressHTTPDeny {
		if mode == "open" {
			return fmt.Errorf("VM %q: egress_http_deny requires egress: balanced, deny or learn", name)
		}
		if strings.TrimSpace(r.Host) == "" || strings.TrimSpace(r.Path) == "" {
			return fmt.Errorf("VM %q: egress_http_deny entries need host and path", name)
		}
		if r.Action != "" && r.Action != "block" && r.Action != "sinkhole" {
			return fmt.Errorf("VM %q: egress_http_deny action %q must be block|sinkhole", name, r.Action)
		}
	}
	if len(s.EgressDLPSecrets) > 0 && mode == "open" {
		return fmt.Errorf("VM %q: egress_dlp_secrets requires egress: balanced, deny or learn", name)
	}
	if s.VPN != nil && len(s.VPN.Kinds()) > 0 && mode != "open" {
		return fmt.Errorf("VM %q: egress: %s conflicts with vpn: %s (VPN and egress are mutually exclusive trust domains)", name, mode, s.VPN.String())
	}
	// via / egress_routes only make sense with a broker (egress != open).
	if s.Via != nil && *s.Via != "" && mode == "open" {
		return fmt.Errorf("VM %q: via: requires egress: balanced, deny or learn (no broker runs with egress: open)", name)
	}
	if len(s.EgressRoutes) > 0 && mode == "open" {
		return fmt.Errorf("VM %q: egress_routes: requires egress: balanced, deny or learn (no broker runs with egress: open)", name)
	}
	if s.Via != nil && *s.Via != "" && (!strings.HasPrefix(*s.Via, "headscale:") || strings.TrimPrefix(*s.Via, "headscale:") == "") {
		return fmt.Errorf("VM %q: via %q: only headscale:<gateway VM name> is supported", name, *s.Via)
	}
	for _, r := range s.EgressRoutes {
		if !strings.HasPrefix(r.Via, "headscale:") || strings.TrimPrefix(r.Via, "headscale:") == "" {
			return fmt.Errorf("VM %q: egress_routes via %q: only headscale:<gateway VM name> is supported", name, r.Via)
		}
		if _, err := parseEgressRule(r.Match); err != nil {
			return fmt.Errorf("VM %q: egress_routes match %q: %w", name, r.Match, err)
		}
	}
	return nil
}
