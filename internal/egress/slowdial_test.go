package egress

import (
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

func TestSlowDialDoesNotBlockFrameLoop(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	echoPort := ln.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) { _, _ = io.Copy(c, c); c.Close() }(c)
		}
	}()
	p := mustPolicy(t, []string{"127.0.0.0/8:" + strconv.Itoa(echoPort)}, nil)
	p.VM = "testvm"
	b := &Broker{
		policy: p, fakeIP: NewFakeIPAllocator(), checkIP: func(net.IP) error { return nil },
		conns: map[connKey]*guestConn{}, tcpSem: make(chan struct{}, 512), udpSem: make(chan struct{}, 256),
		done: make(chan struct{}),
	}
	release := make(chan struct{})
	b.dialFunc = func(host string, port int) (net.Conn, error) {
		<-release
		return net.Dial("tcp", ln.Addr().String())
	}
	guest, brokerEnd := net.Pipe()
	b.conn = brokerEnd
	go func() { _ = b.frameLoop() }()
	defer guest.Close()
	defer brokerEnd.Close()

	// SYN to echo server, then ACK+data "hello" (first data triggers dial).
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 10,
			buildTCP(testGuestIP, testEchoIP, 40000, uint16(echoPort), 1000, 0, tcpFlagSYN, 65535, nil))))
	synAck := readFrame(t, guest)
	sp, _ := parseIPv4(synAck.Payload)
	seg, _ := parseTCP(sp.Src, sp.Dst, sp.Data)
	writeFrame(t, guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, testEchoIP, protoTCP, 11,
			buildTCP(testGuestIP, testEchoIP, 40000, uint16(echoPort), 1001, seg.Seq+1, tcpFlagPSH|tcpFlagACK, 65535, []byte("hello")))))

	// Consume the ACK for the data segment (net.Pipe writes are
	// synchronous; the dial itself stays blocked).
	_ = readFrame(t, guest)
	// While the dial is blocked, an ARP request must still be answered.
	arp := make([]byte, 28)
	binary.BigEndian.PutUint16(arp[0:2], 1)      // htype ethernet
	binary.BigEndian.PutUint16(arp[2:4], 0x0800) // ptype IPv4
	arp[4] = 6
	arp[5] = 4
	binary.BigEndian.PutUint16(arp[6:8], 1) // op request
	copy(arp[8:14], testGuestMAC[:])
	copy(arp[24:28], gatewayIP.To4())
	writeFrame(t, guest, buildEthernet([6]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, testGuestMAC, etherTypeARP, arp))
	_ = guest.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		f := readFrame(t, guest)
		if f.Type == etherTypeARP {
			break
		}
		// Skip ACK-only TCP frames from the data segment.
	}
	// Release the dial: the buffered "hello" must echo back.
	close(release)
	_ = guest.SetReadDeadline(time.Now().Add(3 * time.Second))
	// Drain possible ACKs until data.
	for {
		fr := readFrame(t, guest)
		pkt, err := parseIPv4(fr.Payload)
		if err != nil {
			t.Fatal(err)
		}
		s, err := parseTCP(pkt.Src, pkt.Dst, pkt.Data)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Data) > 0 {
			if string(s.Data) != "hello" {
				t.Fatalf("echo = %q, want hello", s.Data)
			}
			break
		}
	}
}

func TestIngressRSTClosesEstablishment(t *testing.T) {
	b := &Broker{conns: map[connKey]*guestConn{}, done: make(chan struct{})}
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	defer brokerEnd.Close()
	b.conn = brokerEnd
	host, hostEnd := net.Pipe()
	defer host.Close()
	defer hostEnd.Close()
	go b.startIngress(hostEnd, Forward{Host: 2200, Guest: 22, Proto: "tcp"})
	// Drain the SYN startIngress sent on b.conn.
	_ = readFrame(t, guest)
	// Find the conn the broker registered.
	b.mu.Lock()
	var c *guestConn
	for _, v := range b.conns {
		c = v
	}
	b.mu.Unlock()
	if c == nil || c.closedCh == nil {
		t.Fatal("ingress conn not registered with closedCh")
	}
	// Guest sends RST for the ingress conn: handleTCP must close it.
	p := ipv4Packet{Src: guestIP, Dst: gatewayIP,
		Data: buildTCP(guestIP, gatewayIP, c.key.destPort, c.key.guestPort, 1, 1, tcpFlagRST, 1024, nil)}
	b.handleTCP(p)
	select {
	case <-c.closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("ingress closedCh not closed on guest RST (relay goroutine would leak)")
	}
}
