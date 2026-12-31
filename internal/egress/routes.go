package egress

import (
	"fmt"
	"strings"
)

// Route is one egress_routes entry: destinations matching Match are
// dialed via the gateway VM named by Via ("headscale:<vm-name>").
type Route struct {
	Rule Rule
	Via  string
}

// RouteTable decides whether a destination goes via a gateway.
type RouteTable struct {
	Routes []Route
}

// ParseRoutes builds a RouteTable from config entries.
func ParseRoutes(entries []struct {
	Match string
	Via   string
}) (RouteTable, error) {
	var rt RouteTable
	for _, e := range entries {
		if !strings.HasPrefix(e.Via, "headscale:") || strings.TrimPrefix(e.Via, "headscale:") == "" {
			return RouteTable{}, fmt.Errorf("egress_routes via %q: only headscale:<gateway VM name> is supported", e.Via)
		}
		r, err := ParseRule(e.Match)
		if err != nil {
			return RouteTable{}, err
		}
		if r.CIDR != nil && !r.HasPort {
			r.AnyPort = true
		}
		rt.Routes = append(rt.Routes, Route{Rule: r, Via: e.Via})
	}
	return rt, nil
}

// Match returns the via target for host:port, if any route matches.
// First matching route wins.
func (rt RouteTable) Match(host string, port int) (string, bool) {
	for _, r := range rt.Routes {
		if r.Rule.Matches(host, port) {
			return r.Via, true
		}
	}
	return "", false
}

// GatewayName extracts the full gateway VM name from
// "headscale:<vm-name>" (e.g. "gw-osk", not a client suffix).
func GatewayName(via string) string {
	return strings.TrimPrefix(via, "headscale:")
}
