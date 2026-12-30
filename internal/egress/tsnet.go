package egress

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"
	"tailscale.com/types/key"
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
	// gateway is the full gateway VM name (e.g. "gw-osk"). The node's
	// tailnet hostname is "microvm-<name>" (microvm-net-start).
	gateway string
	// resolve returns the gateway's Tailscale IP (no port), or an
	// error when the peer is not (yet) in the netmap. Dialing by IP
	// avoids depending on MagicDNS; the hostname is the fallback.
	resolve func(ctx context.Context) (string, error)
	// gw is the fallback SOCKS5 address used when resolve is nil
	// (tests): a literal host:port.
	gw string
	// cachedIP/cachedAt cache the last successful resolution so a
	// busy client does not pay a netmap Status call per connection.
	// Dial failures invalidate the cache (the gateway may have
	// restarted with a new IP).
	mu       sync.Mutex
	cachedIP string
	cachedAt time.Time
}

const gatewayIPCacheTTL = time.Minute

// gatewayAddrFor returns the address to dial for port: the resolved
// Tailscale IP when available, else the node's tailnet hostname.
// Resolution uses the caller's ctx so the dial/health timeouts bound
// the netmap lookup too.
func (c *TsnetClient) gatewayAddrFor(ctx context.Context, port int) string {
	if c.resolve != nil {
		c.mu.Lock()
		if c.cachedIP != "" && time.Since(c.cachedAt) < gatewayIPCacheTTL {
			ip := c.cachedIP
			c.mu.Unlock()
			return net.JoinHostPort(ip, strconv.Itoa(port))
		}
		c.mu.Unlock()
		if ip, err := c.resolve(ctx); err == nil && ip != "" {
			c.mu.Lock()
			c.cachedIP, c.cachedAt = ip, time.Now()
			c.mu.Unlock()
			return net.JoinHostPort(ip, strconv.Itoa(port))
		}
	}
	if c.gw != "" {
		return c.gw
	}
	return net.JoinHostPort("microvm-"+c.gateway, strconv.Itoa(port))
}

// invalidateGatewayIP drops the cached gateway IP so the next dial
// re-resolves from the netmap.
func (c *TsnetClient) invalidateGatewayIP() {
	c.mu.Lock()
	c.cachedIP = ""
	c.mu.Unlock()
}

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
		dial:    srv.Dial,
		gateway: gateway,
		resolve: gatewayIPResolver(srv, gateway),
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

// gatewayIPResolver looks the gateway up in the local netmap by
// tailnet hostname ("microvm-<name>") and returns its first
// Tailscale IP. Dialing by IP needs no MagicDNS.
func gatewayIPResolver(srv *tsnet.Server, gateway string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		lc, err := srv.LocalClient()
		if err != nil {
			return "", err
		}
		st, err := lc.Status(ctx)
		if err != nil {
			return "", err
		}
		if ip, ok := pickGatewayIP(st.Peer, gateway); ok {
			return ip, nil
		}
		return "", fmt.Errorf("gateway %s not in netmap", gateway)
	}
}

// pickGatewayIP picks the Tailscale IP of the gateway VM from the
// netmap. Hostnames are not unique: every VM start with a reusable
// preauth key registers a fresh node, leaving stale offline peers
// behind. Online peers win; among them the most recently written
// one wins. Returns false when no peer matches.
func pickGatewayIP(peers map[key.NodePublic]*ipnstate.PeerStatus, gateway string) (string, bool) {
	var best *ipnstate.PeerStatus
	for _, peer := range peers {
		if peer == nil || peer.HostName != "microvm-"+gateway || len(peer.TailscaleIPs) == 0 {
			continue
		}
		if best == nil || peerOnlineRank(peer) > peerOnlineRank(best) ||
			(peerOnlineRank(peer) == peerOnlineRank(best) && peer.LastWrite.After(best.LastWrite)) {
			best = peer
		}
	}
	if best == nil {
		return "", false
	}
	return best.TailscaleIPs[0].String(), true
}

func peerOnlineRank(p *ipnstate.PeerStatus) int {
	if p.Online {
		return 1
	}
	return 0
}

// DialSOCKS5 connects through the gateway's SOCKS5 proxy (remote DNS,
// ATYP=0x03 for hostnames) to target ("host:port").
func (c *TsnetClient) DialSOCKS5(ctx context.Context, target string) (net.Conn, error) {
	addr := c.gatewayAddrFor(ctx, 1080)
	conn, err := c.dial(ctx, "tcp", addr)
	if err != nil {
		c.invalidateGatewayIP() // gateway may have restarted with a new IP
		return nil, fmt.Errorf("dial gateway %s: %w", addr, err)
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
