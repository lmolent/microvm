package egress

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/miekg/dns"

	"microvm/internal/gateway"
)

var (
	testGuestMAC = [6]byte{0x52, 0x54, 0x00, 0xaa, 0xbb, 0xcc}
	testGuestIP  = net.ParseIP("10.0.2.15").To4()
	testEchoIP   = net.ParseIP("127.0.0.1").To4() // checkIP stubbed in tests
	testEchoPort = uint16(18080)
)

func newTestBroker(t *testing.T, allow, deny []string) (*Broker, net.Conn) {
	t.Helper()
	p := mustPolicy(t, allow, deny)
	p.VM = "testvm"
	b := &Broker{
		policy:  p,
		fakeIP:  NewFakeIPAllocator(),
		audit:   nil,
		checkIP: func(net.IP) error { return nil }, // test hook: bypass D4 for local echo server
		conns:   map[connKey]*guestConn{},
		tcpSem:  make(chan struct{}, 512),
		udpSem:  make(chan struct{}, 256),
	}
	guestEnd, brokerEnd := net.Pipe()
	b.conn = brokerEnd
	go func() { _ = b.frameLoop() }()
	t.Cleanup(func() { guestEnd.Close(); brokerEnd.Close() })
	return b, guestEnd
}

func readFrame(t *testing.T, c net.Conn) ethernetFrame {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var prefix [4]byte
	if _, err := io.ReadFull(c, prefix[:]); err != nil {
		t.Fatalf("read frame prefix: %v", err)
	}
	buf := make([]byte, binary.BigEndian.Uint32(prefix[:]))
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatalf("read frame: %v", err)
	}
	f, err := parseEthernet(buf)
	if err != nil {
		t.Fatalf("parse frame: %v", err)
	}
	return f
}

func writeFrame(t *testing.T, c net.Conn, f []byte) {
	t.Helper()
	// QEMU prefixes each stream packet with a 4-byte big-endian length.
	var prefix [4]byte
	binary.BigEndian.PutUint32(prefix[:], uint32(len(f)))
	_ = c.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(prefix[:]); err != nil {
		t.Fatalf("write prefix: %v", err)
	}
	if _, err := c.Write(f); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func TestBrokerARPReply(t *testing.T) {
	_, guest := newTestBroker(t, nil, nil)
	arp := make([]byte, 28)
	binary.BigEndian.PutUint16(arp[0:2], 1)
	binary.BigEndian.PutUint16(arp[2:4], etherTypeIPv4)
	arp[4], arp[5] = 6, 4
	binary.BigEndian.PutUint16(arp[6:8], 1) // request
	copy(arp[8:14], testGuestMAC[:])
	copy(arp[14:18], testGuestIP.To4())
	copy(arp[24:28], gatewayIP.To4())
	writeFrame(t, guest, buildEthernet([6]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, testGuestMAC, etherTypeARP, arp))

	reply := readFrame(t, guest)
	if reply.Type != etherTypeARP {
		t.Fatalf("reply type = %#x, want ARP", reply.Type)
	}
	op, senderMAC, senderIP, _, ok := parseARP(reply.Payload)
	if !ok || op != 2 || senderMAC != brokerMAC || !senderIP.Equal(gatewayIP) {
		t.Fatalf("ARP reply = op %d mac %v ip %v ok %v", op, senderMAC, senderIP, ok)
	}
}

func TestBrokerDHCPOffer(t *testing.T) {
	_, guest := newTestBroker(t, nil, nil)
	req := make([]byte, 240)
	req[0] = 1 // BOOTREQUEST
	copy(req[4:8], []byte{0x12, 0x34, 0x56, 0x78})
	copy(req[28:34], testGuestMAC[:])
	binary.BigEndian.PutUint32(req[236:240], 0x63825363)
	req = append(req, 53, 1, 1, 255)
	writeFrame(t, guest, buildEthernet([6]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, net.ParseIP("255.255.255.255").To4(), protoUDP, 1,
			buildUDP(testGuestIP, net.ParseIP("255.255.255.255").To4(), 68, 67, req))))
	f := readFrame(t, guest)
	p, err := parseIPv4(f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	u, err := parseUDP(p.Src, p.Dst, p.Data)
	if err != nil {
		t.Fatal(err)
	}
	if u.DstPort != 68 || len(u.Data) < 236 || u.Data[0] != 2 {
		t.Fatalf("DHCP reply = op %d to port %d", u.Data[0], u.DstPort)
	}
	if !net.IP(u.Data[16:20]).Equal(guestIP) {
		t.Fatalf("DHCP yiaddr = %v, want %v", u.Data[16:20], guestIP)
	}
	if !net.IP(u.Data[20:24]).Equal(gatewayIP) {
		t.Fatalf("DHCP siaddr = %v, want %v", u.Data[20:24], gatewayIP)
	}
}

func TestBrokerDHCPDiscoverFromZeroAddress(t *testing.T) {
	_, guest := newTestBroker(t, nil, nil)
	req := make([]byte, 240)
	req[0] = 1
	copy(req[4:8], []byte{0x22, 0x33, 0x44, 0x55})
	copy(req[28:34], testGuestMAC[:])
	binary.BigEndian.PutUint32(req[236:240], 0x63825363)
	req = append(req, 53, 1, 1, 255)
	zero := net.ParseIP("0.0.0.0").To4()
	writeFrame(t, guest, buildEthernet([6]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, testGuestMAC, etherTypeIPv4,
		buildIPv4(zero, net.ParseIP("255.255.255.255").To4(), protoUDP, 1,
			buildUDP(zero, net.ParseIP("255.255.255.255").To4(), 68, 67, req))))
	f := readFrame(t, guest)
	p, err := parseIPv4(f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Dst.Equal(guestIP) {
		t.Fatalf("DHCP reply dst = %v, want guest %v (not 0.0.0.0)", p.Dst, guestIP)
	}
}

func TestBrokerDNSOverUDP(t *testing.T) {
	_, guest := newTestBroker(t, []string{"api.example.com"}, nil)
	data := buildDNSQuery(t, "evil.example.org.", 1)
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, dnsIP, protoUDP, 2, buildUDP(testGuestIP, dnsIP, 40000, 53, data))))
	f := readFrame(t, guest)
	p, err := parseIPv4(f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	u, err := parseUDP(p.Src, p.Dst, p.Data)
	if err != nil {
		t.Fatal(err)
	}
	resp := new(dns.Msg)
	if err := resp.Unpack(u.Data); err != nil {
		t.Fatal(err)
	}
	if resp.Rcode != dns.RcodeRefused {
		t.Fatalf("rcode = %d, want REFUSED", resp.Rcode)
	}
	// Allowed host gets a Fake-IP A answer.
	data = buildDNSQuery(t, "api.example.com.", 1)
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, dnsIP, protoUDP, 3, buildUDP(testGuestIP, dnsIP, 40001, 53, data))))
	f = readFrame(t, guest)
	p, _ = parseIPv4(f.Payload)
	u, _ = parseUDP(p.Src, p.Dst, p.Data)
	resp = new(dns.Msg)
	if err := resp.Unpack(u.Data); err != nil {
		t.Fatal(err)
	}
	if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) != 1 {
		t.Fatalf("allowed A: rcode=%d answers=%v", resp.Rcode, resp.Answer)
	}
	if a, ok := resp.Answer[0].(*dns.A); !ok || !a.A.To4().Equal(net.ParseIP("198.18.0.1").To4()) {
		t.Fatalf("A answer = %v, want Fake-IP 198.18.0.1", resp.Answer[0])
	}
}

func buildDNSQuery(t *testing.T, name string, qtype uint16) []byte {
	t.Helper()
	m := new(dns.Msg)
	m.SetQuestion(name, qtype)
	data, err := m.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestBrokerTCPToCIDRServer(t *testing.T) {
	// Echo server on a public-looking address (checkIP stubbed in the
	// test broker). Policy allows the CIDR only.
	ln, err := net.Listen("tcp", net.JoinHostPort(testEchoIP.String(), strconv.Itoa(int(testEchoPort))))
	if err != nil {
		t.Skipf("cannot bind test echo server: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				buf := make([]byte, 1024)
				for {
					n, err := c.Read(buf)
					if err != nil || n == 0 {
						c.Close()
						return
					}
					if _, err := c.Write(buf[:n]); err != nil {
						c.Close()
						return
					}
				}
			}(c)
		}
	}()

	_, guest := newTestBroker(t, []string{"127.0.0.0/8:18080"}, nil)
	// SYN from guest.
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 10,
			buildTCP(testGuestIP, testEchoIP, 40000, testEchoPort, 1000, 0, tcpFlagSYN, 65535, nil))))
	synAck := readFrame(t, guest)
	p, err := parseIPv4(synAck.Payload)
	if err != nil {
		t.Fatal(err)
	}
	seg, err := parseTCP(p.Src, p.Dst, p.Data)
	if err != nil {
		t.Fatal(err)
	}
	if seg.Flags&(tcpFlagSYN|tcpFlagACK) != tcpFlagSYN|tcpFlagACK {
		t.Fatalf("expected SYN-ACK, got flags %#x", seg.Flags)
	}
	serverSeq := seg.Seq
	// ACK + data "hello" in one segment.
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 11,
			buildTCP(testGuestIP, testEchoIP, 40000, testEchoPort, 1001, serverSeq+1, tcpFlagPSH|tcpFlagACK, 65535, []byte("hello")))))
	// Echoed data comes back as a TCP segment.
	f := readFrame(t, guest)
	p, _ = parseIPv4(f.Payload)
	seg, _ = parseTCP(p.Src, p.Dst, p.Data)
	if string(seg.Data) != "hello" {
		t.Fatalf("echoed data = %q, want %q", seg.Data, "hello")
	}
}

func TestBrokerTCPViaGateway(t *testing.T) {
	// Echo server reachable only through a mock gateway SOCKS5 proxy;
	// a route for 127.0.0.0/8 via headscale:gw-test must steer the guest
	// connection through the proxy instead of dialing directly.
	ln, err := net.Listen("tcp", net.JoinHostPort(testEchoIP.String(), strconv.Itoa(int(testEchoPort))))
	if err != nil {
		t.Skipf("cannot bind test echo server: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				buf := make([]byte, 1024)
				for {
					n, err := c.Read(buf)
					if err != nil || n == 0 {
						c.Close()
						return
					}
					if _, err := c.Write(buf[:n]); err != nil {
						c.Close()
						return
					}
				}
			}(c)
		}
	}()
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()
	go func() { _ = (&gateway.Server{ListenAddr: proxyLn.Addr().String()}).Serve(proxyLn) }()

	p := mustPolicy(t, nil, nil)
	rt, err := ParseRoutes([]struct {
		Match string
		Via   string
	}{{Match: "127.0.0.0/8", Via: "headscale:gw-test"}})
	if err != nil {
		t.Fatal(err)
	}
	p.Routes = rt.Routes
	b := &Broker{
		policy: p,
		fakeIP: NewFakeIPAllocator(),
		// Direct dials to loopback are fail-closed; only the gateway
		// SOCKS5 path (which dials inside the VPN) may reach the echo.
		checkIP: func(ip net.IP) error {
			if v4 := ip.To4(); v4 != nil && v4[0] == 127 {
				return fmt.Errorf("blocked destination %s", v4)
			}
			return nil
		},
		conns:   map[connKey]*guestConn{},
		tcpSem:  make(chan struct{}, 512),
		udpSem:  make(chan struct{}, 256),
		viaDialers: map[string]*TsnetClient{
			"gw-test": newViaDialerForTest(proxyLn.Addr().String()),
		},
	}
	guestEnd, brokerEnd := net.Pipe()
	b.conn = brokerEnd
	go func() { _ = b.frameLoop() }()
	t.Cleanup(func() { guestEnd.Close(); brokerEnd.Close() })

	writeFrame(t, guestEnd, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 10,
			buildTCP(testGuestIP, testEchoIP, 40000, testEchoPort, 1000, 0, tcpFlagSYN, 65535, nil))))
	synAck := readFrame(t, guestEnd)
	pkt, err := parseIPv4(synAck.Payload)
	if err != nil {
		t.Fatal(err)
	}
	seg, err := parseTCP(pkt.Src, pkt.Dst, pkt.Data)
	if err != nil {
		t.Fatal(err)
	}
	if seg.Flags&(tcpFlagSYN|tcpFlagACK) != tcpFlagSYN|tcpFlagACK {
		t.Fatalf("expected SYN-ACK, got flags %#x", seg.Flags)
	}
	writeFrame(t, guestEnd, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 11,
			buildTCP(testGuestIP, testEchoIP, 40000, testEchoPort, 1001, seg.Seq+1, tcpFlagPSH|tcpFlagACK, 65535, []byte("hello")))))
	f := readFrame(t, guestEnd)
	pkt, _ = parseIPv4(f.Payload)
	seg, _ = parseTCP(pkt.Src, pkt.Dst, pkt.Data)
	if string(seg.Data) != "hello" {
		t.Fatalf("echoed data = %q, want %q (via gateway SOCKS5)", seg.Data, "hello")
	}
}

func TestDialViaProxyConnect(t *testing.T) {
	// Echo server the proxy will tunnel to.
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
			go func(c net.Conn) {
				buf := make([]byte, 1024)
				for {
					n, err := c.Read(buf)
					if err != nil || n == 0 {
						c.Close()
						return
					}
					if _, err := c.Write(buf[:n]); err != nil {
						c.Close()
						return
					}
				}
			}(c)
		}
	}()
	// Minimal CONNECT proxy: accept, read CONNECT, dial target, reply 200, relay.
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	go func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != "CONNECT" {
					c.Close()
					return
				}
				up, err := net.Dial("tcp", req.Host)
				if err != nil {
					c.Close()
					return
				}
				_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				go func() { _, _ = io.Copy(up, br); up.Close() }()
				_, _ = io.Copy(c, up)
				c.Close()
			}(c)
		}
	}()

	b := &Broker{checkIP: func(net.IP) error { return nil }}
	t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())
	conn, err := b.dialUpstream("127.0.0.1", echo.Addr().(*net.TCPAddr).Port)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "ping" {
		t.Fatalf("tunneled echo = %q", buf)
	}
}

func TestBrokerIngressSynAckEstablishes(t *testing.T) {
	b, guest := newTestBroker(t, nil, nil)
	srcPort := uint16(40001)
	key := connKey{guestPort: srcPort, destIP: guestIP.String(), destPort: 22}
	c := &guestConn{
		key: key, host: guestIP.String(), destIP: guestIP, ingress: true,
		hostConn: nil, isn: 5000,
	}
	c.serverSeq.Store(5000)
	b.conns[key] = c
	// Guest replies SYN-ACK: src guestIP:22, dst gatewayIP:srcPort.
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(guestIP, gatewayIP, protoTCP, 20,
			buildTCP(guestIP, gatewayIP, 22, srcPort, 9000, 5001, tcpFlagSYN|tcpFlagACK, 65535, nil))))
	// Broker must ACK the SYN-ACK.
	f := readFrame(t, guest)
	p, err := parseIPv4(f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	seg, err := parseTCP(p.Src, p.Dst, p.Data)
	if err != nil {
		t.Fatal(err)
	}
	if seg.Flags&tcpFlagACK == 0 || seg.SrcPort != srcPort || seg.DstPort != 22 {
		t.Fatalf("expected ACK to port 22, got flags %#x %d->%d", seg.Flags, seg.SrcPort, seg.DstPort)
	}
	if !c.established.Load() || c.guestNext.Load() != 9001 {
		t.Fatalf("ingress not established: %v guestNext=%d", c.established.Load(), c.guestNext.Load())
	}
}

func TestBrokerIngressGuestDataFlowsToHost(t *testing.T) {
	b, guest := newTestBroker(t, nil, nil)
	srcPort := uint16(40001)
	hostEnd, brokerEnd := net.Pipe()
	key := connKey{guestPort: srcPort, destIP: guestIP.String(), destPort: 22}
	c := &guestConn{
		key: key, host: guestIP.String(), destIP: guestIP, ingress: true,
		hostConn: brokerEnd, isn: 5000,
	}
	c.serverSeq.Store(5000)
	b.conns[key] = c
	// Guest SYN-ACK.
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(guestIP, gatewayIP, protoTCP, 20,
			buildTCP(guestIP, gatewayIP, 22, srcPort, 9000, 5001, tcpFlagSYN|tcpFlagACK, 65535, nil))))
	_ = readFrame(t, guest) // broker ACK
	// Guest sends SSH banner.
	banner := []byte("SSH-2.0-OpenSSH_9.6\r\n")
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(guestIP, gatewayIP, protoTCP, 21,
			buildTCP(guestIP, gatewayIP, 22, srcPort, 9001, 5001, tcpFlagPSH|tcpFlagACK, 65535, banner))))
	// Host side must receive the banner.
	_ = hostEnd.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 64)
	if _, err := io.ReadFull(hostEnd, buf[:len(banner)]); err != nil {
		t.Fatalf("host did not receive banner: %v", err)
	}
	if string(buf[:len(banner)]) != string(banner) {
		t.Fatalf("host received %q, want banner", buf[:len(banner)])
	}
	// Broker must ACK the banner data back to the guest.
	f := readFrame(t, guest)
	p, _ := parseIPv4(f.Payload)
	seg, _ := parseTCP(p.Src, p.Dst, p.Data)
	if seg.Flags&tcpFlagACK == 0 || seg.Ack != 9001+uint32(len(banner)) {
		t.Fatalf("expected ACK ack=%d, got flags %#x ack=%d", 9001+uint32(len(banner)), seg.Flags, seg.Ack)
	}
}

func TestParseClientHelloSNI(t *testing.T) {
	// Build a minimal ClientHello with a server_name extension.
	var ext bytes.Buffer
	ext.Write([]byte{0, 0}) // server_name list length placeholder
	name := []byte("api.example.com")
	ext.WriteByte(0) // host_name
	_ = binary.Write(&ext, binary.BigEndian, uint16(len(name)))
	ext.Write(name)
	list := ext.Bytes()
	list[0] = byte(len(list) - 2>>8)
	list[1] = byte(len(list) - 2)
	var exts bytes.Buffer
	binary.Write(&exts, binary.BigEndian, uint16(0))
	binary.Write(&exts, binary.BigEndian, uint16(len(list)))
	exts.Write(list)
	var hb bytes.Buffer
	hb.Write([]byte{1, 0, 0, 0}) // handshake type + length placeholder
	hb.Write([]byte{3, 3})       // version
	hb.Write(make([]byte, 32))
	hb.WriteByte(0) // session id len
	_ = binary.Write(&hb, binary.BigEndian, uint16(2))
	hb.Write([]byte{0x13, 0x01}) // cipher suite
	hb.Write([]byte{1, 0})       // compression count + null
	_ = binary.Write(&hb, binary.BigEndian, uint16(exts.Len()))
	hb.Write(exts.Bytes())
	hello := hb.Bytes()
	hello[1] = byte(len(hello) - 4>>16)
	hello[2] = byte(len(hello) - 4>>8)
	hello[3] = byte(len(hello) - 4)
	sni, hasECH, ok := parseClientHelloSNI(hello)
	if !ok || sni != "api.example.com" || hasECH {
		t.Fatalf("parseClientHelloSNI = %q, %v, %v", sni, hasECH, ok)
	}
}

func TestBrokerTCPDeniedGetsRST(t *testing.T) {
	_, guest := newTestBroker(t, nil, nil)
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 10,
			buildTCP(testGuestIP, testEchoIP, 40000, 443, 1000, 0, tcpFlagSYN, 65535, nil))))
	f := readFrame(t, guest)
	p, err := parseIPv4(f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	seg, err := parseTCP(p.Src, p.Dst, p.Data)
	if err != nil {
		t.Fatal(err)
	}
	if seg.Flags&tcpFlagRST == 0 {
		t.Fatalf("expected RST for denied SYN, got flags %#x", seg.Flags)
	}
}
