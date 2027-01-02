package egress

import "testing"

func TestGuestFrameConnCloseReleasesSem(t *testing.T) {
	b := &Broker{conns: map[connKey]*guestConn{}, tcpSem: make(chan struct{}, 1)}
	c := &guestConn{key: connKey{guestPort: 40000, destPort: 443}}
	c.semHeld.Store(true)
	b.tcpSem <- struct{}{}
	b.conns[c.key] = c
	gc := &guestFrameConn{b: b, c: c, in: make(chan []byte, 1)}
	if err := gc.Close(); err != nil {
		t.Fatal(err)
	}
	if len(b.tcpSem) != 0 {
		t.Fatal("tcpSem not released by guestFrameConn.Close")
	}
	if _, ok := b.conns[c.key]; ok {
		t.Fatal("conn still registered after MITM Close")
	}
}

func TestHasHTTPDenyStar(t *testing.T) {
	p := &Policy{HTTPDeny: []HTTPDenyRule{{Host: "*", Path: "*/telemetry/*", Action: "sinkhole"}}}
	if !p.HasHTTPDenyFor("anything.example", 443) {
		t.Fatal("wildcard HTTP-deny host not recognised")
	}
	if p.HasHTTPDenyFor("anything.example", 80) {
		t.Fatal("HTTP-deny without port matched port 80")
	}
}

func TestDLPOnlyHasMITMBindings(t *testing.T) {
	b := &Broker{dlp: []DLPValue{{Name: "DB", Value: "x"}}}
	if !b.hasMITMBindings("any.example", 443) {
		t.Fatal("DLP-only config should MITM TLS")
	}
	if b.hasMITMBindings("any.example", 3306) {
		t.Fatal("DLP MITM must not hijack non-TLS ports")
	}
}
