package egress

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"tailscale.com/tsnet"
)

// ViaDialer dials a target through a gateway VM's SOCKS5 proxy over
// the tsnet tailnet. Production uses TsnetClient; tests inject a
// dialer pointed at a mock SOCKS5 upstream.
type ViaDialer interface {
	DialSOCKS5(ctx context.Context, target string) (net.Conn, error)
}

// TsnetClient wraps a tsnet.Server for one gateway VM.
type TsnetClient struct {
	// dial is the tailnet transport: srv.Dial in production.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// gw is the gateway SOCKS5 address: the full gateway VM name
	// plus :1080, e.g. "gw-osk:1080".
	gw string
}

// gatewayAddr returns the SOCKS5 address for a gateway VM by full name.
func gatewayAddr(name string) string { return name + ":1080" }

// disableTsnetLogUpload sets the env knob tsnet's logtail enable path
// reads (envknob.NoLogsNoSupport), so broker nodes never upload logs
// to log.tailscale.com. Must be set before srv.Start().
func disableTsnetLogUpload() {
	_ = os.Setenv("TS_NO_LOGS_NO_SUPPORT", "true")
}

// NewTsnetClient starts a tsnet node for gateway (full VM name,
// state in dir).
func NewTsnetClient(gateway, controlURL, authKey, dir string) (*TsnetClient, error) {
	disableTsnetLogUpload()
	srv := &tsnet.Server{
		Dir:        dir,
		Hostname:   "microvm-egress-" + gateway,
		AuthKey:    authKey,
		ControlURL: controlURL,
	}
	if err := srv.Start(); err != nil {
		return nil, fmt.Errorf("tsnet start for %s: %w", gateway, err)
	}
	return &TsnetClient{
		dial: srv.Dial,
		gw:   gatewayAddr(gateway),
	}, nil
}

// newViaDialerForTest builds a client dialing the mock SOCKS5 proxy
// directly (no tsnet).
func newViaDialerForTest(proxyAddr string) *TsnetClient {
	return &TsnetClient{
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
		},
		gw: proxyAddr,
	}
}

// DialSOCKS5 connects through the gateway's SOCKS5 proxy (remote DNS,
// ATYP=0x03 for hostnames) to target ("host:port").
func (c *TsnetClient) DialSOCKS5(ctx context.Context, target string) (net.Conn, error) {
	conn, err := c.dial(ctx, "tcp", c.gw)
	if err != nil {
		return nil, fmt.Errorf("dial gateway %s: %w", c.gw, err)
	}
	if err := socks5Handshake(conn, target); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func socks5Handshake(conn net.Conn, target string) error {
	// Greeting: version 5, one method (no auth).
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		return err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return err
	}
	if resp[0] != 5 || resp[1] != 0 {
		return fmt.Errorf("SOCKS5 greeting rejected: %v", resp)
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return err
	}
	var req []byte
	req = append(req, 5, 1, 0)
	if ip := net.ParseIP(host); ip != nil {
		req = append(req, 1)
		req = append(req, ip.To4()...)
	} else {
		req = append(req, 3, byte(len(host)))
		req = append(req, host...)
	}
	var pb [2]byte
	binary.BigEndian.PutUint16(pb[:], uint16(mustPort(port)))
	req = append(req, pb[:]...)
	if _, err := conn.Write(req); err != nil {
		return err
	}
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		return err
	}
	if hdr[0] != 5 || hdr[1] != 0 {
		return fmt.Errorf("SOCKS5 connect failed: reply %d", hdr[1])
	}
	// Skip the bound address.
	switch hdr[3] {
	case 1:
		if _, err := io.CopyN(io.Discard, conn, 4+2); err != nil {
			return err
		}
	case 3:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			return err
		}
		if _, err := io.CopyN(io.Discard, conn, int64(l[0])+2); err != nil {
			return err
		}
	case 4:
		if _, err := io.CopyN(io.Discard, conn, 16+2); err != nil {
			return err
		}
	default:
		return fmt.Errorf("SOCKS5 reply: unknown address type %d", hdr[3])
	}
	return nil
}

func mustPort(s string) int {
	var p int
	_, _ = fmt.Sscanf(s, "%d", &p)
	return p
}
