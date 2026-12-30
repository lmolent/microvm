package config

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// WGSpec configures the WireGuard recipe.
type WGSpec struct {
	VpnConf *string `yaml:"vpn_conf"` // host path to a wg*.conf, delivered read-only into the guest
}

// OCServSpec is a presence-only marker: the ocserv server is set up
// externally (see scripts/e2e-gateway.sh), it takes no client config.
type OCServSpec struct{}

// VPNConfig is a `vpn:` value: a mapping keyed by VPN kind, each with
// its own parameters. Scalar shorthands still work: `vpn: none` means
// no VPN, `vpn: tailscale` means just that kind with an empty spec.
type VPNConfig struct {
	OpenConnect *GatewaySpec   `yaml:"openconnect"`
	WG          *WGSpec        `yaml:"wg"`
	Tailscale   *TailscaleSpec `yaml:"tailscale"`
	OCServ      *OCServSpec    `yaml:"ocserv"`
}

// vpnSubKeys lists the allowed keys per kind (strict decode: typos
// must error instead of being silently dropped).
var vpnSubKeys = map[string]map[string]bool{
	"openconnect": {"protocol": true, "iface": true, "server": true, "user": true, "authgroup": true, "os": true, "token_mode": true, "stokenrc": true, "csd_wrapper": true, "auth": true, "servercert": true, "servercert_pins": true, "routes": true, "reconnect_timeout": true, "force_dpd": true, "password_stdin": true},
	"wg":          {"vpn_conf": true},
	"tailscale":   {"login_server": true, "accept_routes": true, "exit_node": true, "advertise_routes": true, "advertise_exit_node": true, "tags": true},
	"ocserv":      {},
}

func checkVPNSubKeys(kind string, node yaml.Node) error {
	allowed, ok := vpnSubKeys[kind]
	if !ok {
		return nil // unknown kinds are reported by the caller
	}
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		// Bare `vpn: {ocserv:}` / `vpn: {tailscale:}` means presence
		// only — treat as an empty mapping.
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("vpn.%s: want a mapping", kind)
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if !allowed[node.Content[i].Value] {
			return fmt.Errorf("vpn.%s: unknown key %q", kind, node.Content[i].Value)
		}
	}
	return nil
}

// vpnKindOrder is the canonical stacking/boot order for recipes.
var vpnKindOrder = []string{"openconnect", "wg", "tailscale", "ocserv"}

func (v *VPNConfig) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag != "!!str" {
			return fmt.Errorf("vpn: want a mapping or a kind name")
		}
		if n.Value == "none" {
			*v = VPNConfig{}
			return nil
		}
		cfg := VPNConfigForKind(n.Value)
		if cfg == nil {
			return fmt.Errorf("vpn: unknown kind %q (openconnect|wg|tailscale|ocserv)", n.Value)
		}
		*v = *cfg
		return nil
	case yaml.MappingNode:
		var raw map[string]yaml.Node
		if err := n.Decode(&raw); err != nil {
			return err
		}
		*v = VPNConfig{}
		for key, node := range raw {
			if err := checkVPNSubKeys(key, node); err != nil {
				return err
			}
			switch key {
			case "openconnect":
				var s GatewaySpec
				if err := node.Decode(&s); err != nil {
					return err
				}
				v.OpenConnect = &s
			case "wg":
				var s WGSpec
				if err := node.Decode(&s); err != nil {
					return err
				}
				v.WG = &s
			case "tailscale":
				var s TailscaleSpec
				if err := node.Decode(&s); err != nil {
					return err
				}
				v.Tailscale = &s
			case "ocserv":
				var s OCServSpec
				if err := node.Decode(&s); err != nil {
					return err
				}
				v.OCServ = &s
			default:
				return fmt.Errorf("vpn: unknown kind %q (openconnect|wg|tailscale|ocserv)", key)
			}
		}
		return nil
	default:
		return fmt.Errorf("vpn: want a mapping or a kind name")
	}
}

// MarshalYAML emits a mapping of present kinds in canonical order
// ("none" when empty), so spec.yaml round-trips.
func (v VPNConfig) MarshalYAML() (any, error) {
	if v.Empty() {
		return "none", nil
	}
	node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	add := func(key string, val any) error {
		kv, err := yaml.Marshal(val)
		if err != nil {
			return err
		}
		var vn yaml.Node
		if err := yaml.Unmarshal(kv, &vn); err != nil {
			return err
		}
		node.Content = append(node.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
			vn.Content[0])
		return nil
	}
	if v.OpenConnect != nil {
		if err := add("openconnect", v.OpenConnect); err != nil {
			return nil, err
		}
	}
	if v.WG != nil {
		if err := add("wg", v.WG); err != nil {
			return nil, err
		}
	}
	if v.Tailscale != nil {
		if err := add("tailscale", v.Tailscale); err != nil {
			return nil, err
		}
	}
	if v.OCServ != nil {
		if err := add("ocserv", v.OCServ); err != nil {
			return nil, err
		}
	}
	return node, nil
}

// Kinds returns the present kinds in canonical stacking order.
func (v VPNConfig) Kinds() []string {
	var out []string
	for _, kind := range vpnKindOrder {
		if v.Has(kind) {
			out = append(out, kind)
		}
	}
	return out
}

func (v VPNConfig) Has(name string) bool {
	switch name {
	case "openconnect":
		return v.OpenConnect != nil
	case "wg":
		return v.WG != nil
	case "tailscale":
		return v.Tailscale != nil
	case "ocserv":
		return v.OCServ != nil
	}
	return false
}

func (v VPNConfig) Empty() bool { return len(v.Kinds()) == 0 }

func (v VPNConfig) String() string { return strings.Join(v.Kinds(), ",") }

// VPNConfigForKind returns a VPNConfig with only the named kind
// present (empty spec), or nil for an unknown kind.
func VPNConfigForKind(kind string) *VPNConfig {
	switch kind {
	case "none":
		return &VPNConfig{}
	case "openconnect":
		return &VPNConfig{OpenConnect: &GatewaySpec{}}
	case "wg":
		return &VPNConfig{WG: &WGSpec{}}
	case "tailscale":
		return &VPNConfig{Tailscale: &TailscaleSpec{}}
	case "ocserv":
		return &VPNConfig{OCServ: &OCServSpec{}}
	}
	return nil
}

// TailscaleSpec configures the tailscale recipe (Headscale included).
type TailscaleSpec struct {
	LoginServer       string   `yaml:"login_server"`        // control URL (e.g. https://headscale.example); $TS_LOGIN_SERVER also honored
	AcceptRoutes      *bool    `yaml:"accept_routes"`       // accept subnet/exit routes from peers
	ExitNode          string   `yaml:"exit_node"`           // peer IP/hostname for exit-node routing
	AdvertiseRoutes   []string `yaml:"advertise_routes"`    // CIDRs to advertise
	AdvertiseExitNode *bool    `yaml:"advertise_exit_node"` // offer this node as exit node
	Tags              []string `yaml:"tags"`                // --tags=tag:x,tag:y
}

// TailscaleFlags renders the spec as `tailscale up` flag lines (one per
// line) for the hostvpn ts-flags file.
func (t *TailscaleSpec) TailscaleFlags() []string {
	if t == nil {
		return nil
	}
	var out []string
	if t.LoginServer != "" {
		out = append(out, "--login-server="+t.LoginServer)
	}
	if t.AcceptRoutes != nil && *t.AcceptRoutes {
		out = append(out, "--accept-routes")
	}
	if t.ExitNode != "" {
		out = append(out, "--exit-node="+t.ExitNode)
	}
	if len(t.AdvertiseRoutes) > 0 {
		out = append(out, "--advertise-routes="+strings.Join(t.AdvertiseRoutes, ","))
	}
	if t.AdvertiseExitNode != nil && *t.AdvertiseExitNode {
		out = append(out, "--advertise-exit-node")
	}
	if len(t.Tags) > 0 {
		prefixed := make([]string, 0, len(t.Tags))
		for _, tag := range t.Tags {
			if strings.HasPrefix(tag, "tag:") {
				prefixed = append(prefixed, tag)
			} else {
				prefixed = append(prefixed, "tag:"+tag)
			}
		}
		out = append(out, "--tags="+strings.Join(prefixed, ","))
	}
	return out
}
