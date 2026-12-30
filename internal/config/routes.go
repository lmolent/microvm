package config

// EgressRoute sends matching destinations through a gateway instead
// of the direct host dialer.
type EgressRoute struct {
	Match string `yaml:"match"` // host, *.suffix, host:port, or CIDR[:port]
	Via   string `yaml:"via"`   // headscale:<gateway VM name>
}
