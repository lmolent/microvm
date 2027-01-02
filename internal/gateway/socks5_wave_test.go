package gateway

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
)

func TestWriteReplyIPv6AndNil(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, _ := ln.Accept()
		if c != nil {
			_ = writeReply(c, 0, net.ParseIP("2001:db8::1"))
			c.Close()
		}
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	b := make([]byte, 22)
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatalf("IPv6 reply read: %v (want 22 bytes)", err)
	}
	if b[3] != 4 {
		t.Fatalf("ATYP = %d, want 4", b[3])
	}
	// nil -> IPv4 0.0.0.0, 10 bytes
	ln2, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln2.Close()
	go func() {
		c, _ := ln2.Accept()
		if c != nil {
			_ = writeReply(c, 1, nil)
			c.Close()
		}
	}()
	c2, _ := net.Dial("tcp", ln2.Addr().String())
	defer c2.Close()
	b2 := make([]byte, 10)
	if _, err := io.ReadFull(c2, b2); err != nil || b2[3] != 1 {
		t.Fatalf("nil reply = %v %v, want 10-byte IPv4", b2, err)
	}
}

func TestHandshakeRejectsNoAuth(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		c, _ := ln.Accept()
		if c != nil {
			_ = (&Server{}).handshake(c)
			c.Close()
		}
	}()
	c, _ := net.Dial("tcp", ln.Addr().String())
	defer c.Close()
	if _, err := c.Write([]byte{5, 1, 2}); err != nil { // only auth method 2
		t.Fatal(err)
	}
	b := make([]byte, 2)
	if _, err := io.ReadFull(c, b); err != nil || b[0] != 5 || b[1] != 255 {
		t.Fatalf("rejected handshake reply = %v %v", b, err)
	}
	// Connection must be closed after rejection: next read gets EOF.
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection still open after rejected handshake")
	}
}

func TestReadConnectLiteralIsNotDomain(t *testing.T) {
	type result struct {
		host string
		port int
		d    bool
		err  error
	}
	done := make(chan result, 1)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		h, p, d, err := (&Server{}).readConnect(c)
		done <- result{h, p, d, err}
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var msg []byte
	msg = append(msg, 5, 1, 0, 4) // CONNECT, IPv6
	msg = append(msg, net.ParseIP("2001:db8::5").To16()...)
	var pb [2]byte
	binary.BigEndian.PutUint16(pb[:], 8443)
	msg = append(msg, pb[:]...)
	if _, err := c.Write(msg); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil || r.host != "2001:db8::5" || r.port != 8443 || r.d {
		t.Fatalf("readConnect = %+v, want IPv6 literal, not domain", r)
	}
}
