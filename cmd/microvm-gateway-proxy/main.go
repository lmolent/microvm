// Command microvm-gateway-proxy is the guest-side SOCKS5 proxy for
// gateway VMs. It is a small static binary (stdlib only) staged into
// gateway guests by the engine, so it runs on any base image (glibc
// or musl). The host `microvm microvm-gateway-proxy` subcommand
// serves the same code.
package main

import (
	"flag"
	"log"

	"microvm/internal/gateway"
)

func main() {
	listen := flag.String("listen", ":1080", "SOCKS5 listen address (bind to the tailscale IP, e.g. 100.64.0.5:1080)")
	resolv := flag.String("resolv", "/run/microvm-gw/resolv.conf", "VPN resolv.conf for remote DNS")
	health := flag.String("health", ":1081", "health HTTP listen address")
	flag.Parse()
	if err := gateway.Run(*listen, *resolv, *health); err != nil {
		log.Fatal(err)
	}
}
