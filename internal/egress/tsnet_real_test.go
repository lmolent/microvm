package egress

import (
	"context"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"microvm/internal/gateway"
	"tailscale.com/tsnet"
)

// TestTsnetDialAgainstLocalHeadscale is a REAL integration test: it
// registers two tsnet nodes against a local Headscale server
// (HEADSCALE_URL + HEADSCALE_AUTHKEY env, skipped when unset) and
// dials the gateway node's SOCKS5 proxy through the tailnet.
//
// Setup (see scripts/tsnet-test.sh):
//
//	headscale serve -c <config>   # embedded DERP, prefixes 100.64.0.0/10
//	headscale users create lm
//	headscale preauthkeys create --user 1 --reusable --expiration 24h
func TestTsnetDialAgainstLocalHeadscale(t *testing.T) {
	url := os.Getenv("HEADSCALE_URL")
	key := os.Getenv("HEADSCALE_AUTHKEY")
	if url == "" || key == "" {
		t.Skip("HEADSCALE_URL/HEADSCALE_AUTHKEY not set")
	}
	base := t.TempDir()

	// Gateway node: SOCKS5 proxy on :1080 inside the tsnet netstack
	// (the <gateway VM name> role).
	gwSrv := &tsnet.Server{
		Dir:        base + "/gw",
		Hostname:   "gw-test",
		AuthKey:    key,
		ControlURL: url,
	}
	if err := gwSrv.Start(); err != nil {
		t.Fatal(err)
	}
	defer gwSrv.Close()
	gwStatus, err := gwSrv.Up(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(gwStatus.Self.TailscaleIPs) == 0 {
		t.Fatal("gateway node has no Tailscale IP")
	}
	proxyLn, err := gwSrv.Listen("tcp", ":1080")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()
	go func() { _ = (&gateway.Server{ListenAddr: proxyLn.Addr().String()}).Serve(proxyLn) }()

	// Client node dials the gateway through tsnet.
	client := &tsnet.Server{
		Dir:        base + "/client",
		Hostname:   "microvm-egress-test",
		AuthKey:    key,
		ControlURL: url,
	}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	dc := &TsnetClient{
		dial: client.Dial,
		gw:   gwStatus.Self.TailscaleIPs[0].String() + ":1080",
	}
	// Echo server reachable only via the gateway's SOCKS5 proxy: the
	// proxy dials it directly, so bind it on loopback.
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) { _, _ = io.Copy(c, c); c.Close() }(c)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, err := dc.DialSOCKS5(ctx, echo.Addr().String())
	if err != nil {
		t.Fatalf("DialSOCKS5 through real tsnet: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte("real")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "real" {
		t.Fatalf("echo via tsnet SOCKS5 = %q, %v", buf, err)
	}
}
