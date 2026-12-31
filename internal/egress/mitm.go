package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// upstreamTLSConfig builds the upstream TLS config trusting the
// system roots plus any ca_certs PEM files. Nil when no ca_certs.
func upstreamTLSConfig(paths []string) *tls.Config {
	if len(paths) == 0 {
		return nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		pool.AppendCertsFromPEM(data)
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

// handleMITM terminates TLS for one guest connection to a secret-bound
// host: it signs a leaf with the per-VM CA, substitutes placeholders
// in HTTP headers, and forwards the request over a real TLS connection
// to the upstream. Non-HTTP traffic on a bound host is dropped.
func (b *Broker) handleMITM(guest net.Conn, host string, port int, hostService bool) {
	if b.ca == nil {
		guest.Close()
		return
	}
	// Secret bindings are keyed by the ClientHello SNI, which is
	// the only reliable host identity when the connection was
	// reached via a host_services IP (destIP 10.0.2.100).
	sni := host
	tlsConn := tls.Server(guest, &tls.Config{
		// Go does not send SNI for IP-literal hosts; fall back to the
		// host the connection was verified against.
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if hello.ServerName == "" {
				hello.ServerName = host
			}
			sni = hello.ServerName
			return b.ca.GetCertificate(hello)
		},
		MinVersion: tls.VersionTLS12,
	})
	if err := tlsConn.Handshake(); err != nil {
		guest.Close()
		return
	}
	defer tlsConn.Close()
	br := bufio.NewReader(tlsConn)
	for {
		_ = tlsConn.SetReadDeadline(time.Now().Add(60 * time.Second))
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if req.URL == nil || req.URL.Host == "" {
			req.URL.Host = sni
		}
		bindings := b.BindingsForHost(sni)
		if !SubstituteHeaders(req, sni, bindings) {
			b.audit.Log("secret_leak_blocked", "tcp", sni, port, "", "placeholder for another host")
			return
		}
		if b.oauth != nil {
			for _, ob := range b.oauth.BindingsForHost(sni) {
				tok, err := b.oauth.AccessToken(context.Background(), ob.Name)
				if err != nil {
					b.audit.Log("deny", "tcp", host, 443, "", "oauth refresh: "+err.Error())
					return
				}
				for k, vals := range req.Header {
					for i, v := range vals {
						if strings.Contains(v, ob.Placeholder) {
							vals[i] = strings.ReplaceAll(v, ob.Placeholder, tok)
							req.Header[k] = vals
						}
					}
				}
				b.audit.Log("secret_injected", "tcp", host, 443, "", "oauth "+ob.Name)
			}
		}
		upstreamCfg := &tls.Config{ServerName: sni, MinVersion: tls.VersionTLS12}
		if b.upstreamTLS != nil {
			upstreamCfg = b.upstreamTLS.Clone()
			upstreamCfg.ServerName = sni
		}
		// Routed secret-bound hosts dial through the gateway (tsnet ->
		// SOCKS5); unrouted hosts dial directly from the host. The
		// destination port comes from the guest connection (the
		// upstreamPort test hook wins when set).
		if b.upstreamPort != 0 {
			port = b.upstreamPort
		}
		var raw net.Conn
		if hostService {
			// host_services: dial the host loopback directly,
			// skipping the fail-closed IP check (explicit opt-in).
			raw, err = b.dialUpstreamChecked("127.0.0.1", port, false)
		} else {
			raw, err = b.dialRouted(sni, port)
		}
		if err != nil {
			b.audit.Log("deny", "tcp", host, 443, "", "upstream dial: "+err.Error())
			return
		}
		upstream := tls.Client(raw, upstreamCfg)
		if err := upstream.Handshake(); err != nil {
			upstream.Close()
			b.audit.Log("deny", "tcp", host, 443, "", "upstream tls: "+err.Error())
			return
		}
		if err := req.Write(upstream); err != nil {
			upstream.Close()
			return
		}
		_ = upstream.SetReadDeadline(time.Now().Add(60 * time.Second))
		ubr := bufio.NewReader(upstream)
		resp, err := http.ReadResponse(ubr, req)
		if err != nil {
			upstream.Close()
			return
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			b.audit.Log("secret_injected", "tcp", host, 443, "", "")
		}
		if err := resp.Write(tlsConn); err != nil {
			upstream.Close()
			return
		}
		upstream.Close()
		if resp.Close || req.Close {
			return
		}
	}
}

// guestFrameConn adapts a frame-level guestConn to net.Conn for MITM:
// Read pulls data segments delivered by the frame loop, Write sends
// TCP segments back to the guest.
type guestFrameConn struct {
	b   *Broker
	c   *guestConn
	in  chan []byte
	buf []byte
}

func (g *guestFrameConn) Read(p []byte) (int, error) {
	if len(g.buf) > 0 {
		n := copy(p, g.buf)
		g.buf = g.buf[n:]
		return n, nil
	}
	data, ok := <-g.in
	if !ok {
		return 0, io.EOF
	}
	n := copy(p, data)
	g.buf = append(g.buf, data[n:]...)
	return n, nil
}

func (g *guestFrameConn) Write(p []byte) (int, error) {
	for len(p) > 0 {
		chunk := p
		if len(chunk) > 1460 {
			chunk = chunk[:1460]
		}
		g.b.sendTCP(g.c.destIP, guestIP, g.c.key.destPort, g.c.key.guestPort,
			g.c.serverSeq.Load(), g.c.guestNext.Load(), tcpFlagPSH|tcpFlagACK, chunk)
		g.c.serverSeq.Add(uint32(len(chunk)))
		p = p[len(chunk):]
	}
	return len(p), nil
}

func (g *guestFrameConn) Close() error {
	// The inbound channel is closed by the broker's FIN handler.
	return nil
}

func (g *guestFrameConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: g.c.destIP, Port: int(g.c.key.destPort)}
}
func (g *guestFrameConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: guestIP, Port: int(g.c.key.guestPort)}
}
func (g *guestFrameConn) SetDeadline(t time.Time) error      { return nil }
func (g *guestFrameConn) SetReadDeadline(t time.Time) error  { return nil }
func (g *guestFrameConn) SetWriteDeadline(t time.Time) error { return nil }

