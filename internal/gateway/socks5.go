// Package gateway implements the guest-side SOCKS5 proxy for gateway
// microVMs: remote DNS (ATYP=0x03) resolved via the VPN's resolv.conf
// on the guest, no iptables or kernel rebuild needed.
package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"
)

// Server is a minimal SOCKS5 CONNECT-only proxy.
type Server struct {
	ListenAddr string
	ResolvConf string // guest path, e.g. /run/microvm-gw/resolv.conf
	Dial       func(network, addr string) (net.Conn, error)
	Now        func() time.Time
}

// Serve accepts SOCKS5 connections on ListenAddr until the listener
// closes.
func (s *Server) Serve(ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.handle(c)
	}
}

func (s *Server) handle(c net.Conn) {
	defer c.Close()
	if err := s.handshake(c); err != nil {
		return
	}
	host, port, isDomain, err := s.readConnect(c)
	if err != nil {
		writeReply(c, 1, nil)
		return
	}
	if isDomain {
		addrs, err := s.resolve(host)
		if err != nil {
			writeReply(c, 4, nil) // host unreachable
			return
		}
		host = addrs[0].String()
	}
	dial := s.Dial
	if dial == nil {
		dial = net.Dial
	}
	up, err := dial("tcp", net.JoinHostPort(host, fmt.Sprint(port)))
	if err != nil {
		writeReply(c, 4, nil)
		return
	}
	defer up.Close()
	var bindIP net.IP
	if ta, ok := up.LocalAddr().(*net.TCPAddr); ok {
		bindIP = ta.IP
	}
	if err := writeReply(c, 0, bindIP); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
	<-done
	c.Close()
	up.Close()
	<-done
}

func (s *Server) handshake(c net.Conn) error {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return err
	}
	if hdr[0] != 5 {
		return errors.New("not SOCKS5")
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return err
	}
	for _, m := range methods {
		if m == 0 {
			_, err := c.Write([]byte{5, 0})
			return err
		}
	}
	if _, err := c.Write([]byte{5, 255}); err != nil {
		return err
	}
	return errors.New("no acceptable auth method")
}

func (s *Server) readConnect(c net.Conn) (host string, port int, isDomain bool, err error) {
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return "", 0, false, err
	}
	if hdr[0] != 5 || hdr[1] != 1 { // CONNECT only
		return "", 0, false, errors.New("only CONNECT is supported")
	}
	switch hdr[3] {
	case 1: // IPv4
		b := make([]byte, 4)
		if _, err := io.ReadFull(c, b); err != nil {
			return "", 0, false, err
		}
		host = net.IP(b).String()
	case 3: // domain (remote DNS)
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return "", 0, false, err
		}
		b := make([]byte, int(l[0]))
		if _, err := io.ReadFull(c, b); err != nil {
			return "", 0, false, err
		}
		host, isDomain = string(b), true
	case 4: // IPv6
		b := make([]byte, 16)
		if _, err := io.ReadFull(c, b); err != nil {
			return "", 0, false, err
		}
		host = net.IP(b).String()
	default:
		return "", 0, false, errors.New("unsupported address type")
	}
	var pb [2]byte
	if _, err := io.ReadFull(c, pb[:]); err != nil {
		return "", 0, false, err
	}
	return host, int(binary.BigEndian.Uint16(pb[:])), isDomain, nil
}

func writeReply(c net.Conn, code byte, bindIP net.IP) error {
	var b []byte
	b = append(b, 5, code, 0)
	if bindIP == nil {
		b = append(b, 1, 0, 0, 0, 0)
	} else if v4 := bindIP.To4(); v4 != nil {
		b = append(b, 1)
		b = append(b, v4...)
	} else {
		b = append(b, 4)
		b = append(b, bindIP.To16()...)
	}
	b = append(b, 0, 0)
	_, err := c.Write(b)
	return err
}

// resolve looks host up via the nameservers in ResolvConf (falling
// back to the system resolver when the file is absent/unreadable).
func (s *Server) resolve(host string) ([]netip.Addr, error) {
	servers := resolvServers(s.ResolvConf)
	if len(servers) == 0 {
		return net.DefaultResolver.LookupNetIP(context.Background(), "ip", host)
	}
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			for _, srv := range servers {
				target := srv
				if _, _, err := net.SplitHostPort(srv); err != nil {
					target = net.JoinHostPort(srv, "53")
				}
				c, err := net.DialTimeout("udp", target, 3*time.Second)
				if err == nil {
					return c, nil
				}
			}
			return nil, fmt.Errorf("no DNS server reachable")
		},
	}
	return r.LookupNetIP(context.Background(), "ip", host)
}

func resolvServers(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "nameserver" {
			out = append(out, fields[1])
		}
	}
	return out
}
