package egress

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"microvm/internal/gateway"
)

func TestRouteTableMatch(t *testing.T) {
	rt, err := ParseRoutes([]struct {
		Match string
		Via   string
	}{
		{Match: "corp.example.com", Via: "headscale:gw-att"},
		{Match: "10.1.0.0/16", Via: "headscale:gw-osk"},
		{Match: "*.example.com:443", Via: "headscale:gw-att"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if via, ok := rt.Match("corp.example.com", 443); !ok || via != "headscale:gw-att" {
		t.Fatalf("corp match = %q, %v", via, ok)
	}
	if via, ok := rt.Match("10.1.2.3", 5432); !ok || via != "headscale:gw-osk" {
		t.Fatalf("cidr match = %q, %v", via, ok)
	}
	if _, ok := rt.Match("api.openai.com", 443); ok {
		t.Fatal("unrouted host matched a route")
	}
	if _, err := ParseRoutes([]struct {
		Match string
		Via   string
	}{{Match: "x.com", Via: "vpn:att"}}); err == nil {
		t.Fatal("non-headscale via accepted")
	}
	if _, err := ParseRoutes([]struct {
		Match string
		Via   string
	}{{Match: "x.com", Via: "headscale:"}}); err == nil {
		t.Fatal("empty gateway name accepted")
	}
}

func TestTsnetDialerThroughMockSOCKS5(t *testing.T) {
	// Echo server + gateway SOCKS5 proxy as the mock <gateway VM name>:1080.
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
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()
	go func() { _ = (&gateway.Server{ListenAddr: proxyLn.Addr().String()}).Serve(proxyLn) }()

	dc := newViaDialerForTest(proxyLn.Addr().String())
	// Echo server is on loopback; resolve via the mock proxy by IP.
	target := echo.Addr().String()
	conn, err := dc.DialSOCKS5(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("routed")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 6)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "routed" {
		t.Fatalf("routed echo = %q, %v", buf, err)
	}
}

func TestViaDialerForRequiresAuthKey(t *testing.T) {
	b := &Broker{viaDialers: map[string]*TsnetClient{}}
	if _, err := b.viaDialerFor("att"); err == nil {
		t.Fatal("expected error without TS_AUTHKEY")
	}
}
