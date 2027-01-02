package egress

import (
	"net"
	"testing"
)

func TestTCPSemaphoreHeldForConnectionLifetime(t *testing.T) {
	b := &Broker{
		policy: &Policy{Mode: "balanced", Allow: mustRules(t, "127.0.0.0/8:18080")},
		fakeIP: NewFakeIPAllocator(),
		conns:  map[connKey]*guestConn{},
		tcpSem: make(chan struct{}, 1),
		udpSem: make(chan struct{}, 256),
	}
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	defer brokerEnd.Close()
	b.conn = brokerEnd
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := guest.Read(buf); err != nil {
				return
			}
		}
	}()
	p := ipv4Packet{Src: testGuestIP, Dst: testEchoIP}
	seg := tcpSegment{SrcPort: 40000, DstPort: testEchoPort, Seq: 1000, Flags: tcpFlagSYN, Window: 1024}
	b.onSYN(connKey{guestPort: 40000, destIP: testEchoIP.String(), destPort: testEchoPort}, p, seg)
	if len(b.tcpSem) != 1 {
		t.Fatal("tcpSem slot not held after onSYN")
	}
	// Second SYN while first is open must be RST (semaphore full).
	seg2 := tcpSegment{SrcPort: 40001, DstPort: testEchoPort, Seq: 2000, Flags: tcpFlagSYN, Window: 1024}
	b.onSYN(connKey{guestPort: 40001, destIP: testEchoIP.String(), destPort: testEchoPort}, p, seg2)
	// Closing the first connection frees the slot.
	key := connKey{guestPort: 40000, destIP: testEchoIP.String(), destPort: testEchoPort}
	b.mu.Lock()
	c := b.conns[key]
	b.mu.Unlock()
	if c == nil {
		t.Fatal("first conn not registered")
	}
	b.closeConn(key, c)
	if len(b.tcpSem) != 0 {
		t.Fatal("tcpSem slot not released on closeConn")
	}
}
