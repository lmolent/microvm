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

// readDataFrame reads frames until one carries data (skipping the
// ACK-only segments the broker now sends for guest data).
func readDataFrame(t *testing.T, c net.Conn) tcpSegment {
	t.Helper()
	for {
		f := readFrame(t, c)
		p, err := parseIPv4(f.Payload)
		if err != nil {
			t.Fatal(err)
		}
		seg, err := parseTCP(p.Src, p.Dst, p.Data)
		if err != nil {
			t.Fatal(err)
		}
		if len(seg.Data) > 0 {
			return seg
		}
	}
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

func TestBrokerWindowScalingNegotiated(t *testing.T) {
	br, guest := newTestBroker(t, []string{"127.0.0.0/8:18080"}, nil)
	// Guest SYN offering window scale 14 (must clamp to 7).
	syn := buildTCPWithOpts(testGuestIP, testEchoIP, 40000, testEchoPort, 1000, 0, tcpFlagSYN, 1024, nil, 14, true)
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 10, syn)))
	synAck := readFrame(t, guest)
	p, _ := parseIPv4(synAck.Payload)
	seg, _ := parseTCP(p.Src, p.Dst, p.Data)
	if !seg.HasWinShift || seg.WinShift != 7 {
		t.Fatalf("SYN-ACK window scale = %v shift %d, want true/7 (clamped)", seg.HasWinShift, seg.WinShift)
	}
	// The conn created by onSYN must carry the negotiated shift,
	// and a guest ACK with raw window 1024 must open 1024<<7 of
	// flight through the same conn (not a hand-built one).
	key := connKey{guestPort: 40000, destIP: testEchoIP.String(), destPort: testEchoPort}
	br.mu.Lock()
	c, ok := br.conns[key]
	br.mu.Unlock()
	if !ok {
		t.Fatal("onSYN did not register the conn")
	}
	if c.winShift != 7 {
		t.Fatalf("conn winShift = %d, want 7", c.winShift)
	}
	go func() { // drain the guest end so flushOut writes do not block
		buf := make([]byte, 65536)
		for {
			if _, err := guest.Read(buf); err != nil {
				return
			}
		}
	}()
	br.onGuestAck(c, tcpSegment{Flags: tcpFlagACK, Ack: seg.Seq + 1, Window: 1024})
	if c.guestWin != 1024<<7 {
		t.Fatalf("guestWin = %d, want %d", c.guestWin, 1024<<7)
	}
	// Queue 200 KiB: with scaling, flushOut sends >64 KiB at once.
	data := make([]byte, 200*1024)
	br.queueOut(c, data)
	c.outMu.Lock()
	sent := c.outSent
	c.outMu.Unlock()
	if sent <= 64*1024 {
		t.Fatalf("outSent = %d, want >64 KiB with window scaling", sent)
	}
}

func TestBrokerNoWindowScalingFallback(t *testing.T) {
	_, guest := newTestBroker(t, []string{"127.0.0.0/8:18080"}, nil)
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 10,
			buildTCP(testGuestIP, testEchoIP, 40000, testEchoPort, 1000, 0, tcpFlagSYN, 64240, nil))))
	synAck := readFrame(t, guest)
	p, _ := parseIPv4(synAck.Payload)
	seg, _ := parseTCP(p.Src, p.Dst, p.Data)
	if seg.HasWinShift {
		t.Fatal("SYN-ACK offered window scaling to a guest that did not")
	}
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
	seg = readDataFrame(t, guest)
	if string(seg.Data) != "hello" {
		t.Fatalf("echoed data = %q, want %q", seg.Data, "hello")
	}
}

func TestFlushOutMACOrder(t *testing.T) {
	br := &Broker{
		policy:  &Policy{VM: "testvm"},
		fakeIP:  NewFakeIPAllocator(),
		checkIP: func(net.IP) error { return nil },
		conns:   map[connKey]*guestConn{},
	}
	guest, brokerEnd := net.Pipe()
	br.conn = brokerEnd
	guestMAC := [6]byte{0x52, 0x54, 0x00, 0xaa, 0xbb, 0xcc}
	br.learnMAC(guestMAC)
	c := &guestConn{
		key: connKey{guestPort: 40000, destIP: testEchoIP.String(), destPort: testEchoPort},
		destIP: testEchoIP, isn: 1000,
	}
	c.serverSeq.Store(1001)
	c.outInit = true
	c.outBase = 1001
	c.guestWin = 1 << 20
	br.conns[c.key] = c
	done := make(chan ethernetFrame, 1)
	go func() {
		var prefix [4]byte
		_, _ = io.ReadFull(guest, prefix[:])
		buf := make([]byte, binary.BigEndian.Uint32(prefix[:]))
		_, _ = io.ReadFull(guest, buf)
		f, err := parseEthernet(buf)
		if err == nil {
			done <- f
		}
	}()
	br.queueOut(c, []byte("hello"))
	select {
	case f := <-done:
		if f.Dst != guestMAC {
			t.Fatalf("frame dst MAC = %v, want guest MAC %v", f.Dst, guestMAC)
		}
		if f.Src != brokerMAC {
			t.Fatalf("frame src MAC = %v, want broker MAC %v", f.Src, brokerMAC)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no frame received")
	}
}

func BenchmarkFlushOut(b *testing.B) {
	br := &Broker{
		policy:  &Policy{VM: "testvm"},
		fakeIP:  NewFakeIPAllocator(),
		checkIP: func(net.IP) error { return nil },
		conns:   map[connKey]*guestConn{},
	}
	guest, brokerEnd := net.Pipe()
	br.conn = brokerEnd
	c := &guestConn{
		key:    connKey{guestPort: 40000, destIP: testEchoIP.String(), destPort: testEchoPort},
		destIP: testEchoIP, isn: 1000,
	}
	c.serverSeq.Store(1001)
	br.conns[c.key] = c
	// Drain the guest end so writes do not block.
	go func() {
		buf := make([]byte, 65536)
		for {
			if _, err := guest.Read(buf); err != nil {
				return
			}
		}
	}()
	data := make([]byte, 65536)
	for i := range data {
		data[i] = byte(i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.outMu.Lock()
		c.outBuf = append(c.outBuf[:0], data...)
		c.outBase = 1001
		c.outInit = true
		c.outSent = 0
		c.guestWin = 1 << 20
		br.flushOutLocked(c)
		c.outMu.Unlock()
	}
}

func TestBrokerTCPRespectsGuestWindow(t *testing.T) {
	// Upstream burst server: reads one request, writes 10KB at once.
	// The guest advertises a 1024-byte receive window; the broker must
	// not blast more than the window (the guest drops excess and the
	// broker must retransmit unacked bytes on a duplicate ACK, or
	// large transfers stall permanently).
	ln, err := net.Listen("tcp", net.JoinHostPort(testEchoIP.String(), strconv.Itoa(int(testEchoPort))))
	if err != nil {
		t.Skipf("cannot bind test burst server: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 1024)
				if _, err := c.Read(buf); err != nil {
					return
				}
				_, _ = c.Write(bytes.Repeat([]byte("x"), 10000))
				// Keep the connection open until the test ends.
				_, _ = c.Read(buf)
			}(c)
		}
	}()

	_, guest := newTestBroker(t, []string{"127.0.0.0/8:18080"}, nil)
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 10,
			buildTCP(testGuestIP, testEchoIP, 40000, testEchoPort, 1000, 0, tcpFlagSYN, 1024, nil))))
	synAck := readFrame(t, guest)
	p, _ := parseIPv4(synAck.Payload)
	seg, _ := parseTCP(p.Src, p.Dst, p.Data)
	serverSeq := seg.Seq
	// ACK + "hello", still window 1024.
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 11,
			buildTCP(testGuestIP, testEchoIP, 40000, testEchoPort, 1001, serverSeq+1, tcpFlagPSH|tcpFlagACK, 1024, []byte("hello")))))

	// First data segment must fit the advertised window.
	seg = readDataFrame(t, guest)
	if len(seg.Data) > 1024 {
		t.Fatalf("first data segment %d bytes exceeds guest window 1024", len(seg.Data))
	}
	firstSeq, firstData := seg.Seq, string(seg.Data)

	// Duplicate ACK (same Ack) must trigger a retransmit of the
	// first unacked segment.
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 12,
			buildTCP(testGuestIP, testEchoIP, 40000, testEchoPort, 1006, serverSeq+1, tcpFlagACK, 1024, nil))))
	seg = readDataFrame(t, guest)
	if seg.Seq != firstSeq || string(seg.Data) != firstData {
		t.Fatalf("duplicate ACK retransmit = seq %d %q, want seq %d %q", seg.Seq, seg.Data, firstSeq, firstData)
	}

	// Slide the window: ACK each segment as it arrives, window 1024,
	// until all 10000 bytes have been delivered in order.
	total := len(firstData)
	ack := firstSeq + uint32(len(firstData))
	for total < 10000 {
		writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
			buildIPv4(testGuestIP, testEchoIP, protoTCP, 13,
				buildTCP(testGuestIP, testEchoIP, 40000, testEchoPort, 1006, ack, tcpFlagACK, 1024, nil))))
		seg = readDataFrame(t, guest)
		if len(seg.Data) > 1024 {
			t.Fatalf("data segment %d bytes exceeds guest window 1024", len(seg.Data))
		}
		if seg.Seq != ack {
			t.Fatalf("segment seq %d, want %d (hole in stream)", seg.Seq, ack)
		}
		if string(seg.Data) != string(bytes.Repeat([]byte("x"), len(seg.Data))) {
			t.Fatal("segment payload corrupted")
		}
		total += len(seg.Data)
		ack += uint32(len(seg.Data))
	}
	if total != 10000 {
		t.Fatalf("delivered %d bytes, want 10000", total)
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
		conns:  map[connKey]*guestConn{},
		tcpSem: make(chan struct{}, 512),
		udpSem: make(chan struct{}, 256),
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
	seg = readDataFrame(t, guestEnd)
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

func TestBrokerIngressHostDataBeforeSynAck(t *testing.T) {
	// The host client may send its banner before the guest's SYN-ACK
	// lands. The relay must learn the guest's window from the SYN-ACK
	// itself, or the buffered data deadlocks (guest waits for our
	// ACK, we wait for a guest segment to learn the window).
	b, guest := newTestBroker(t, nil, nil)
	// serveIngress owns the listen socket; dial a (likely free) port.
	hostPort := 18123
	go b.serveIngress(Forward{Host: hostPort, Guest: 22, Proto: "tcp"})
	var host net.Conn
	for i := 0; i < 50; i++ {
		var err error
		host, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort)), 100*time.Millisecond)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if host == nil {
		t.Fatal("could not connect to serveIngress listener")
	}
	defer host.Close()
	// Host banner first (no SYN-ACK from the guest yet).
	if _, err := host.Write([]byte("SSH-2.0-test\r\n")); err != nil {
		t.Fatal(err)
	}
	// Broker's SYN to the guest: discover its source port.
	f := readFrame(t, guest)
	p, _ := parseIPv4(f.Payload)
	seg, _ := parseTCP(p.Src, p.Dst, p.Data)
	srcPort := seg.SrcPort
	// Guest SYN-ACK advertising window 1024.
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(guestIP, gatewayIP, protoTCP, 20,
			buildTCP(guestIP, gatewayIP, 22, srcPort, 9000, seg.Seq+1, tcpFlagSYN|tcpFlagACK, 1024, nil))))
	// Broker must ACK and deliver the buffered banner.
	deadline := time.Now().Add(3 * time.Second)
	_ = guest.SetReadDeadline(deadline)
	var got []byte
	for time.Now().Before(deadline) && len(got) < len("SSH-2.0-test\r\n") {
		var prefix [4]byte
		if _, err := io.ReadFull(guest, prefix[:]); err != nil {
			t.Fatalf("read frame: %v (got %q)", err, got)
		}
		buf := make([]byte, binary.BigEndian.Uint32(prefix[:]))
		if _, err := io.ReadFull(guest, buf); err != nil {
			t.Fatalf("read frame body: %v", err)
		}
		ff, err := parseEthernet(buf)
		if err != nil {
			t.Fatal(err)
		}
		pp, _ := parseIPv4(ff.Payload)
		ss, _ := parseTCP(pp.Src, pp.Dst, pp.Data)
		if len(ss.Data) > 0 && (ss.SrcPort != srcPort || ss.DstPort != 22) {
			t.Fatalf("data segment ports %d->%d, want %d->22 (ingress ports swapped)", ss.SrcPort, ss.DstPort, srcPort)
		}
		got = append(got, ss.Data...)
	}
	if string(got) != "SSH-2.0-test\r\n" {
		t.Fatalf("guest received %q, want banner", got)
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
