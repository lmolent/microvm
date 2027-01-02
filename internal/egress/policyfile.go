package egress

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// PolicyFile is the JSON-serializable policy handed from Engine.Start to
// the broker child process. It never contains secret values.
type PolicyFile struct {
	VM           string            `json:"vm"`
	Mode         string            `json:"mode"`
	Allow        []string          `json:"allow"`
	Deny         []string          `json:"deny"`
	UDP          bool              `json:"udp"`
	UDPAllow     []string          `json:"udp_allow"`
	HostServices []string          `json:"host_services"`
	CaCerts      []string          `json:"ca_certs"`
	Forwards     []Forward         `json:"forwards"`
	Routes       []PolicyRouteFile `json:"routes,omitempty"`
	UserAllow    []string          `json:"user_allow,omitempty"`
	PresetDeny   []string          `json:"preset_deny,omitempty"`
	HTTPDeny     []HTTPDenyFile    `json:"http_deny,omitempty"`
}

type HTTPDenyFile struct {
	Host    string `json:"host"`
	Port    int    `json:"port,omitempty"`
	HasPort bool   `json:"has_port,omitempty"`
	Path    string `json:"path"`
	Action  string `json:"action,omitempty"`
}

// PolicyRouteFile is one egress_routes entry in policy.json form:
// Match is the original rule text (Raw), Via is "headscale:<vm-name>".
type PolicyRouteFile struct {
	Match string `json:"match"`
	Via   string `json:"via"`
}

// WritePolicyFile writes <dir>/policy.json (0600) for the broker.
func WritePolicyFile(dir string, p Policy) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	pf := PolicyFile{VM: p.VM, Mode: p.Mode, UDP: p.UDP, Forwards: p.Forwards}
	for _, r := range p.Allow {
		pf.Allow = append(pf.Allow, r.Raw)
	}
	for _, r := range p.Deny {
		pf.Deny = append(pf.Deny, r.Raw)
	}
	for _, r := range p.UDPAllow {
		pf.UDPAllow = append(pf.UDPAllow, r.Raw)
	}
	for _, r := range p.HostServices {
		pf.HostServices = append(pf.HostServices, r.Raw)
	}
	pf.CaCerts = p.CaCerts
	for _, r := range p.UserAllow {
		pf.UserAllow = append(pf.UserAllow, r.Raw)
	}
	for _, r := range p.PresetDeny {
		pf.PresetDeny = append(pf.PresetDeny, r.Raw)
	}
	for _, r := range p.HTTPDeny {
		pf.HTTPDeny = append(pf.HTTPDeny, HTTPDenyFile{Host: r.Host, Port: r.Port, HasPort: r.HasPort, Path: r.Path, Action: r.Action})
	}
	for _, r := range p.Routes {
		pf.Routes = append(pf.Routes, PolicyRouteFile{Match: r.Rule.Raw, Via: r.Via})
	}
	data, err := json.MarshalIndent(pf, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "policy.json"), data, 0o600)
}

// LoadPolicyFile reads and re-parses <dir>/policy.json into a Policy.
func LoadPolicyFile(dir string) (Policy, error) {
	data, err := os.ReadFile(filepath.Join(dir, "policy.json"))
	if err != nil {
		return Policy{}, err
	}
	var pf PolicyFile
	if err := json.Unmarshal(data, &pf); err != nil {
		return Policy{}, err
	}
	allow, err := parseRules(pf.Allow)
	if err != nil {
		return Policy{}, err
	}
	deny, err := parseRules(pf.Deny)
	if err != nil {
		return Policy{}, err
	}
	udpAllow, err := parseRules(pf.UDPAllow)
	if err != nil {
		return Policy{}, err
	}
	hostServices, err := parseRules(pf.HostServices)
	if err != nil {
		return Policy{}, err
	}
	routes := RouteTable{}
	for _, e := range pf.Routes {
		rt, err := ParseRoutes([]struct {
			Match string
			Via   string
		}{{Match: e.Match, Via: e.Via}})
		if err != nil {
			return Policy{}, err
		}
		routes.Routes = append(routes.Routes, rt.Routes...)
	}
	userAllow, err := parseRules(pf.UserAllow)
	if err != nil {
		return Policy{}, err
	}
	presetDeny, err := parseRules(pf.PresetDeny)
	if err != nil {
		return Policy{}, err
	}
	var httpDeny []HTTPDenyRule
	for _, r := range pf.HTTPDeny {
		httpDeny = append(httpDeny, HTTPDenyRule{Host: r.Host, Port: r.Port, HasPort: r.HasPort, Path: r.Path, Action: r.Action})
	}
	return Policy{
		VM: pf.VM, Mode: pf.Mode, Allow: allow, UserAllow: userAllow, PresetDeny: presetDeny, Deny: deny,
		UDP: pf.UDP, UDPAllow: udpAllow, HostServices: hostServices, CaCerts: pf.CaCerts, Forwards: pf.Forwards,
		Routes: routes.Routes, HTTPDeny: httpDeny,
	}, nil
}
