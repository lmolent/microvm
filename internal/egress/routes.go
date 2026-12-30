package egress

import (
	"fmt"
	"strings"
)

// Route is one egress_routes entry: destinations matching Match are
// dialed via the gateway named by Via ("headscale:<client>").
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
		if !strings.HasPrefix(e.Via, "headscale:") {
			return RouteTable{}, fmt.Errorf("egress_routes via %q: only headscale:<client> is supported", e.Via)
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

// Client extracts the gateway client name from "headscale:<client>".
func ClientOf(via string) string {
	return strings.TrimPrefix(via, "headscale:")
}
