package config

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// VPNList is a `vpn:` value: a single name (`vpn: tailscale`) or a list
// (`vpn: [tailscale, openconnect]`). "none" is the default / no-VPN
// marker and is filtered out by Active().
type VPNList []string

func (v *VPNList) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag != "!!str" {
			return fmt.Errorf("vpn: want a name or a list of names")
		}
		*v = VPNList{n.Value}
		return nil
	case yaml.SequenceNode:
		var list []string
		if err := n.Decode(&list); err != nil {
			return err
		}
		*v = VPNList(list)
		return nil
	default:
		return fmt.Errorf("vpn: want a name or a list of names")
	}
}

// Active returns the VPN kinds to actually bring up (drops "none"/"").
func (v VPNList) Active() []string {
	var out []string
	for _, name := range v {
		if name != "" && name != "none" {
			out = append(out, name)
		}
	}
	return out
}

func (v VPNList) Has(name string) bool {
	for _, n := range v.Active() {
		if n == name {
			return true
		}
	}
	return false
}

func (v VPNList) String() string { return strings.Join(v, ",") }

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
