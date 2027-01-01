package gateway

import (
	"fmt"
	"net"
	"net/http"
	"os"
)

// Run binds listen, serves the health endpoint on health, and serves
// SOCKS5 connections until the listener closes. Used by both the
// `microvm microvm-gateway-proxy` subcommand and the standalone
// cmd/microvm-gateway-proxy binary shipped into gateway guests.
func Run(listen, resolv, health string) error {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	return Serve(ln, resolv, health)
}

// Serve serves SOCKS5 on an already-bound listener and the /health
// endpoint on health (best effort: a health bind failure must not
// take the proxy down).
func Serve(ln net.Listener, resolv, health string) error {
	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(fmt.Sprintf(`{"iface":%q,"pid":%d,"resolv_conf":%q}`,
				ln.Addr().String(), os.Getpid(), resolv)))
		})
		_ = http.ListenAndServe(health, mux)
	}()
	return (&Server{ListenAddr: ln.Addr().String(), ResolvConf: resolv}).Serve(ln)
}
