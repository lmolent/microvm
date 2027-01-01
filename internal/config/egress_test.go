package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestEgressSecretBothForms(t *testing.T) {
	var m map[string]EgressSecret
	if err := yaml.Unmarshal([]byte(`
OPENAI_API_KEY: [api.openai.com]
GITHUB_TOKEN:
  hosts: [api.github.com]
  prefix: "ghp_"
  substitute: [headers]
  on_mismatch: block
`), &m); err != nil {
		t.Fatal(err)
	}
	if len(m["OPENAI_API_KEY"].Hosts) != 1 || m["OPENAI_API_KEY"].Hosts[0] != "api.openai.com" {
		t.Fatalf("shorthand form = %+v", m["OPENAI_API_KEY"])
	}
	gh := m["GITHUB_TOKEN"]
	if len(gh.Hosts) != 1 || gh.Prefix != "ghp_" || len(gh.Substitute) != 1 || gh.OnMismatch != "block" {
		t.Fatalf("map form = %+v", gh)
	}
	// Round-trip through MarshalYAML keeps the map form.
	out, err := yaml.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]EgressSecret
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if back["GITHUB_TOKEN"].Prefix != "ghp_" || len(back["OPENAI_API_KEY"].Hosts) != 1 {
		t.Fatalf("round-trip = %+v", back)
	}
}

func TestMergeEgressAppendAndMapMerge(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
defaults:
  egress: balanced
  egress_allow: [api.example.com]
  egress_secrets:
    SHARED: [old.example.com]
    ONLY_DEFAULT: [api.openai.com]
vms:
  devbox:
    egress_allow: [extra.example.com:443]
    egress_deny: [evil.example.com]
    egress_secrets:
      SHARED: [api.example.com]
`)
	vm, err := loadLoaded(t, global).Merge("devbox")
	if err != nil {
		t.Fatal(err)
	}
	if vm.Egress != "balanced" {
		t.Errorf("Egress = %q, want balanced", vm.Egress)
	}
	if len(vm.EgressAllow) != 2 || vm.EgressAllow[0] != "api.example.com" || vm.EgressAllow[1] != "extra.example.com:443" {
		t.Errorf("EgressAllow = %v, want append-merge", vm.EgressAllow)
	}
	if len(vm.EgressDeny) != 1 || vm.EgressDeny[0] != "evil.example.com" {
		t.Errorf("EgressDeny = %v", vm.EgressDeny)
	}
	if got := vm.EgressSecrets["SHARED"]; len(got.Hosts) != 1 || got.Hosts[0] != "api.example.com" {
		t.Errorf("SHARED = %+v, want VM override", got)
	}
	if _, ok := vm.EgressSecrets["ONLY_DEFAULT"]; !ok {
		t.Errorf("ONLY_DEFAULT lost in map-merge: %v", vm.EgressSecrets)
	}
	if !vm.GuestSudo {
		t.Error("GuestSudo default = false, want true")
	}
	// Balanced preset is folded into the effective allow list.
	if !vm.EgressHostAllowed("api.openai.com") {
		t.Error("api.openai.com should be allowed via balanced preset")
	}
	if vm.EgressHostAllowed("evil.example.com") {
		t.Error("evil.example.com allowed despite egress_deny")
	}
	if vm.EgressHostAllowed("unknown.example.org") {
		t.Error("unknown host allowed in balanced mode")
	}
}

func TestMergeEgressPointerLastWinsAndGuestSudo(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
defaults:
  egress: balanced
  guest_sudo: false
vms:
  devbox:
    egress: deny
    guest_sudo: true
    egress_allow: [api.openai.com]
    egress_secrets:
      OPENAI_API_KEY: [api.openai.com]
`)
	vm, err := loadLoaded(t, global).Merge("devbox")
	if err != nil {
		t.Fatalf("deny + allow + secrets should be valid: %v", err)
	}
	if vm.Egress != "deny" || !vm.GuestSudo {
		t.Errorf("Egress=%q GuestSudo=%v, want deny/true (last pointer wins)", vm.Egress, vm.GuestSudo)
	}
}

func TestValidateEgressErrors(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"bad mode", "vms:\n  x:\n    egress: strict\n"},
		{"open with secrets", "vms:\n  x:\n    egress: open\n    egress_secrets:\n      K: [api.openai.com]\n"},
		{"vpn with balanced", "vms:\n  x:\n    vpn: wg\n    egress: balanced\n"},
		{"udp allow without udp", "vms:\n  x:\n    egress: deny\n    egress_udp_allow: [ntp.example.com:123]\n"},
		{"secret without hosts", "vms:\n  x:\n    egress: deny\n    egress_allow: [api.openai.com]\n    egress_secrets:\n      K:\n        prefix: sk-\n"},
		{"secret host not allowed", "vms:\n  x:\n    egress: deny\n    egress_allow: [api.openai.com]\n    egress_secrets:\n      K: [other.example.com]\n"},
		{"secret host denied", "vms:\n  x:\n    egress: balanced\n    egress_deny: [api.openai.com]\n    egress_secrets:\n      K: [api.openai.com]\n"},
		{"invalid rule", "vms:\n  x:\n    egress: deny\n    egress_allow: [host:notaport]\n"},
		{"bad on_mismatch", "vms:\n  x:\n    egress: deny\n    egress_allow: [api.openai.com]\n    egress_secrets:\n      K:\n        hosts: [api.openai.com]\n        on_mismatch: log\n"},
		{"via with open egress", "vms:\n  x:\n    egress: open\n    via: headscale:gw-att\n"},
		{"via bad scheme", "vms:\n  x:\n    egress: balanced\n    via: vpn:att\n"},
		{"via empty gateway", "vms:\n  x:\n    egress: balanced\n    via: \"headscale:\"\n"},
		{"egress_routes empty gateway", "vms:\n  x:\n    egress: balanced\n    egress_routes:\n      - { match: corp.example.com, via: \"headscale:\" }\n"},
		{"egress_routes with open egress", "vms:\n  x:\n    egress: open\n    egress_routes:\n      - { match: corp.example.com, via: headscale:gw-att }\n"},
		{"egress_routes bad scheme", "vms:\n  x:\n    egress: balanced\n    egress_routes:\n      - { match: corp.example.com, via: wg:att }\n"},
		{"egress_routes bad match", "vms:\n  x:\n    egress: balanced\n    egress_routes:\n      - { match: 'host:notaport', via: headscale:gw-att }\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := writeConfig(t, "config.yaml", c.content)
			if _, err := loadLoaded(t, p).Merge("x"); err == nil {
				t.Fatalf("Merge(%s) succeeded, want validation error", c.name)
			}
		})
	}
}

func TestValidateSlirpSubnet(t *testing.T) {
	bad := []string{
		"10.1.2.0/24",   // inside 10.0.0.0/8 (gateway prefixes)
		"100.64.1.0/24", // inside tailnet CGNAT
		"172.20.5.0/23", // not a /24
		"fd00::/64",     // not IPv4
		"not-a-cidr",
	}
	for _, cidr := range bad {
		p := writeConfig(t, "config.yaml", "vms:\n  x:\n    slirp_subnet: "+cidr+"\n")
		if _, err := loadLoaded(t, p).Merge("x"); err == nil {
			t.Errorf("slirp_subnet %s: Merge succeeded, want error", cidr)
		}
	}
	p := writeConfig(t, "config.yaml", "vms:\n  x:\n    slirp_subnet: 172.20.5.0/24\n")
	vm, err := loadLoaded(t, p).Merge("x")
	if err != nil {
		t.Fatalf("valid slirp_subnet rejected: %v", err)
	}
	if vm.SlirpSubnet != "172.20.5.0/24" {
		t.Errorf("SlirpSubnet = %q, want 172.20.5.0/24", vm.SlirpSubnet)
	}
}

func TestEgressRuleMatching(t *testing.T) {
	cases := []struct {
		rules []string
		host  string
		port  int
		want  bool
	}{
		{[]string{"api.example.com"}, "api.example.com", 443, true},
		{[]string{"api.example.com"}, "api.example.com", 22, false}, // bare host: 443 only
		{[]string{"*.example.com"}, "a.example.com", 443, true},
		{[]string{"*.example.com"}, "example.com", 443, false}, // wildcard: subdomains only
		{[]string{"github.com:22"}, "github.com", 22, true},
		{[]string{"github.com:22"}, "github.com", 443, false},
		{[]string{"10.1.0.0/24:5432"}, "10.1.0.5", 5432, true},
		{[]string{"10.1.0.0/24:5432"}, "10.2.0.5", 5432, false},
	}
	for _, c := range cases {
		if got := egressRuleMatches(c.rules, c.host, c.port); got != c.want {
			t.Errorf("egressRuleMatches(%v, %q, %d) = %v, want %v", c.rules, c.host, c.port, got, c.want)
		}
	}
}

func TestEgressKeysKnownToSchema(t *testing.T) {
	p := writeConfig(t, "config.yaml", `
vms:
  x:
    egress: balanced
    egress_allow: [api.example.com]
    egress_deny: [evil.example.com]
    egress_udp: true
    egress_udp_allow: [ntp.example.com:123]
    egress_secrets:
      K:
        hosts: [api.openai.com]
        prefix: sk-
        substitute: [headers]
        on_mismatch: block
    guest_sudo: false
`)
	f, err := loadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range f.Warnings {
		if len(w) >= 11 && w[:11] == "unknown key" {
			t.Errorf("egress field reported as unknown key: %s", w)
		}
	}
}

func TestAgentPresetsAreBalanced(t *testing.T) {
	// D6: opencode/agy (and the composed default) run under the broker
	// once egress E2E passes; keep this pinned so the flip cannot
	// silently regress to open.
	for _, name := range []string{"opencode", "agy"} {
		tpl, ok := BuiltinTemplates()[name]
		if !ok || tpl.Egress == nil || *tpl.Egress != "balanced" {
			t.Errorf("preset %s egress = %v, want balanced", name, tpl.Egress)
		}
	}
}

func TestBalancedPresetPinnedHosts(t *testing.T) {
	allow, ok := EgressPresetAllow("balanced")
	if !ok {
		t.Fatal("balanced egress preset missing")
	}
	for _, want := range []string{"api.anthropic.com", "api.openai.com", "github.com", "registry.npmjs.org", "pypi.org", "proxy.golang.org", "deb.debian.org", "dl-cdn.alpinelinux.org", "registry-1.docker.io", "production.cloudflare.docker.com", "mise.jdx.dev"} {
		found := false
		for _, r := range allow {
			if r == want {
				found = true
			}
		}
		if !found {
			t.Errorf("balanced preset missing %q (got %v)", want, allow)
		}
	}
}
