package config

import "fmt"

// GatewaySpec declares a customer gateway microVM (isolated VPN
// endpoint) instead of hand-written host VPN scripts.
type GatewaySpec struct {
	Protocol         string   `yaml:"protocol"` // anyconnect | fortinet | gp | nc | wg
	Iface            string   `yaml:"iface"`    // att0 | osk0 | fg0 | ...
	Server           string   `yaml:"server"`   // VPN server host
	User             string   `yaml:"user"`
	AuthGroup        string   `yaml:"authgroup"`
	OS               string   `yaml:"os"`                // os version string for the client
	TokenMode        string   `yaml:"token_mode"`        // rsa | ...
	Stokenrc         string   `yaml:"stokenrc"`          // host path to RSA token rc file
	CSDWrapper       string   `yaml:"csd_wrapper"`       // host path to CSD wrapper script
	Auth             string   `yaml:"auth"`              // otp | saml
	ServerCerts      []string `yaml:"servercert"`        // PEM files pinned for the server
	ServerCertPins   []string `yaml:"servercert_pins"`   // openconnect pin-sha256 values: SHA256 of the server cert's public key (not of the cert DER)
	Routes           []string `yaml:"routes"`            // CIDRs installed via ip r replace
	ReconnectTimeout int      `yaml:"reconnect_timeout"` // seconds
	ForceDPD         *bool    `yaml:"force_dpd"`
	PasswordStdin    bool     `yaml:"password_stdin"` // read password from stdin (--passwd-on-stdin) instead of prompting
}

// empty reports whether the block carries no gateway configuration
// (e.g. the `vpn: openconnect` scalar shorthand): no validation then.
func (g *GatewaySpec) empty() bool {
	return g == nil || (g.Protocol == "" && g.Iface == "" && g.Server == "" &&
		g.User == "" && g.AuthGroup == "" && g.OS == "" && g.TokenMode == "" &&
		g.Stokenrc == "" && g.CSDWrapper == "" && g.Auth == "" &&
		len(g.ServerCerts) == 0 && len(g.ServerCertPins) == 0 &&
		len(g.Routes) == 0 && g.ReconnectTimeout == 0 && g.ForceDPD == nil &&
		!g.PasswordStdin)
}

// Validate checks the gateway block shape.
func (g *GatewaySpec) Validate(name string) error {
	if g == nil {
		return nil
	}
	switch g.Protocol {
	case "anyconnect", "fortinet", "gp", "nc", "wg":
	default:
		return fmt.Errorf("VM %q: gateway.protocol must be anyconnect|fortinet|gp|nc|wg", name)
	}
	if g.Server == "" {
		return fmt.Errorf("VM %q: gateway.server is required", name)
	}
	if g.Iface == "" {
		return fmt.Errorf("VM %q: gateway.iface is required", name)
	}
	switch g.Auth {
	case "", "otp", "saml":
	default:
		return fmt.Errorf("VM %q: gateway.auth must be otp|saml", name)
	}
	return nil
}
