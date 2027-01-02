package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// frameGuestConn adapts the guest end of a net.Pipe frame stream to
// net.Conn: Read pulls TCP data segments from broker frames (sending
// ACKs, as a guest kernel would), Write sends TCP segments.
type frameGuestConn struct {
	c         net.Conn
	mu        sync.Mutex
	buf       []byte
	guestSeq  uint32
	ack       uint32
	nextSeq   uint32 // next expected server seq (dedupe)
	destIP    net.IP
	guestPort uint16
}

func writeFrameRaw(c net.Conn, frame []byte) {
	var prefix [4]byte
	binary.BigEndian.PutUint32(prefix[:], uint32(len(frame)))
	_, _ = c.Write(prefix[:])
	_, _ = c.Write(frame)
}

// bufferedPipeConn is a full-duplex in-memory conn with an unbounded
// queue (net.Pipe deadlocks when both ends write simultaneously).
type bufferedPipeConn struct {
	in     chan []byte
	buf    []byte
	closed atomic.Bool
	local  net.Addr
	remote net.Addr
}

func bufferedPipePair() (net.Conn, net.Conn) {
	guestAddr := &net.TCPAddr{IP: testGuestIP, Port: 40000}
	brokerAddr := &net.TCPAddr{IP: testEchoIP, Port: 443}
	a := &bufferedPipeConn{in: make(chan []byte, 1024), local: guestAddr, remote: brokerAddr}
	b := &bufferedPipeConn{in: make(chan []byte, 1024), local: brokerAddr, remote: guestAddr}
	return &pipeEnd{bufferedPipeConn: a, peer: b}, &pipeEnd{bufferedPipeConn: b, peer: a}
}

type pipeEnd struct {
	*bufferedPipeConn
	peer *bufferedPipeConn
}

func (p *pipeEnd) Write(b []byte) (int, error) {
	if p.closed.Load() {
		return 0, net.ErrClosed
	}
	p.peer.in <- append([]byte(nil), b...)
	return len(b), nil
}
func (p *pipeEnd) Read(b []byte) (int, error) {
	if len(p.buf) > 0 {
		n := copy(b, p.buf)
		p.buf = p.buf[n:]
		return n, nil
	}
	chunk, ok := <-p.in
	if !ok {
		return 0, io.EOF
	}
	n := copy(b, chunk)
	p.buf = append(p.buf, chunk[n:]...)
	return n, nil
}
func (p *pipeEnd) Close() error {
	if p.closed.Swap(true) {
		return nil
	}
	close(p.in)
	return nil
}
func (p *pipeEnd) LocalAddr() net.Addr              { return p.bufferedPipeConn.local }
func (p *pipeEnd) RemoteAddr() net.Addr             { return p.bufferedPipeConn.remote }
func (p *pipeEnd) SetDeadline(time.Time) error      { return nil }
func (p *pipeEnd) SetReadDeadline(time.Time) error  { return nil }
func (p *pipeEnd) SetWriteDeadline(time.Time) error { return nil }

func (f *frameGuestConn) Read(p []byte) (int, error) {
	if len(f.buf) > 0 {
		n := copy(p, f.buf)
		f.buf = f.buf[n:]
		return n, nil
	}
	for {
		var prefix [4]byte
		if _, err := io.ReadFull(f.c, prefix[:]); err != nil {
			return 0, err
		}
		buf := make([]byte, binary.BigEndian.Uint32(prefix[:]))
		if _, err := io.ReadFull(f.c, buf); err != nil {
			return 0, err
		}
		fr, err := parseEthernet(buf)
		if err != nil || fr.Type != etherTypeIPv4 {
			continue
		}
		pkt, err := parseIPv4(fr.Payload)
		if err != nil {
			continue
		}
		seg, err := parseTCP(pkt.Src, pkt.Dst, pkt.Data)
		if err != nil {
			continue
		}
		f.ack = seg.Ack
		if len(seg.Data) > 0 {
			if f.nextSeq != 0 && seg.Seq < f.nextSeq {
				continue // retransmit of already-delivered data
			}
			f.nextSeq = seg.Seq + uint32(len(seg.Data))
			f.ack = f.nextSeq
			// ACK synchronously (buffered pipe: no deadlock).
			f.mu.Lock()
			writeFrameRaw(f.c, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
				buildIPv4(testGuestIP, f.destIP, protoTCP, 99,
					buildTCP(testGuestIP, f.destIP, f.guestPort, 443, f.guestSeq, f.ack, tcpFlagACK, 65535, nil))))
			f.mu.Unlock()
			n := copy(p, seg.Data)
			f.buf = append(f.buf, seg.Data[n:]...)
			return n, nil
		}
		if seg.Flags&tcpFlagFIN != 0 {
			return 0, io.EOF
		}
	}
}

func (f *frameGuestConn) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := len(p)
	for len(p) > 0 {
		chunk := p
		if len(chunk) > 1460 {
			chunk = chunk[:1460]
		}
		writeFrameRaw(f.c, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
			buildIPv4(testGuestIP, f.destIP, protoTCP, 98,
				buildTCP(testGuestIP, f.destIP, f.guestPort, 443, f.guestSeq, f.ack, tcpFlagPSH|tcpFlagACK, 65535, chunk))))
		f.guestSeq += uint32(len(chunk))
		p = p[len(chunk):]
	}
	return total, nil
}

func (f *frameGuestConn) Close() error { return f.c.Close() }
func (f *frameGuestConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: testGuestIP, Port: int(f.guestPort)}
}
func (f *frameGuestConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: f.destIP, Port: 443}
}
func (f *frameGuestConn) SetDeadline(time.Time) error      { return nil }
func (f *frameGuestConn) SetReadDeadline(time.Time) error  { return nil }
func (f *frameGuestConn) SetWriteDeadline(time.Time) error { return nil }

func TestMITMThroughFrameBrokerLargeResponse(t *testing.T) {
	var gotAuth string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(strings.Repeat("B", 200*1024)))
	}))
	defer upstream.Close()
	ca, err := NewVMCA()
	if err != nil {
		t.Fatal(err)
	}
	upPool := x509.NewCertPool()
	upPool.AddCert(upstream.Certificate())
	p := mustPolicy(t, []string{"127.0.0.0/8:443"}, nil)
	p.VM = "testvm"
	b := &Broker{
		policy: p, fakeIP: NewFakeIPAllocator(), checkIP: func(net.IP) error { return nil },
		ca: ca, upstreamTLS: &tls.Config{RootCAs: upPool, MinVersion: tls.VersionTLS12},
		upstreamPort: upstream.Listener.Addr().(*net.TCPAddr).Port,
		secrets:      []SecretBinding{{Name: "K", Hosts: []string{"127.0.0.1"}, Placeholder: "ph_frame", Value: "real-frame"}},
		conns:        map[connKey]*guestConn{},
		tcpSem:       make(chan struct{}, 512), udpSem: make(chan struct{}, 256),
		done: make(chan struct{}),
	}
	guest, brokerEnd := bufferedPipePair()
	b.conn = brokerEnd
	go func() { _ = b.frameLoop() }()
	defer guest.Close()
	defer brokerEnd.Close()

	destIP := testEchoIP
	// SYN.
	writeFrameRaw(guest, buildEthernet(brokerMAC, testGuestMAC, etherTypeIPv4,
		buildIPv4(testGuestIP, destIP, protoTCP, 10,
			buildTCP(testGuestIP, destIP, 40000, 443, 1000, 0, tcpFlagSYN, 65535, nil))))
	_ = guest.SetReadDeadline(time.Now().Add(5 * time.Second))
	synAck := readFrame(t, guest)
	sp, _ := parseIPv4(synAck.Payload)
	seg, _ := parseTCP(sp.Src, sp.Dst, sp.Data)
	if seg.Flags&(tcpFlagSYN|tcpFlagACK) != tcpFlagSYN|tcpFlagACK {
		t.Fatalf("no SYN-ACK, flags %#x", seg.Flags)
	}
	fg := &frameGuestConn{c: guest, guestSeq: 1001, ack: seg.Seq + 1, destIP: destIP, guestPort: 40000}
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	tlsConn := tls.Client(fg, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", NextProtos: []string{"http/1.1"}})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("TLS handshake over frames: %v", err)
	}
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return tlsConn, nil
			},
		},
		Timeout: 10 * time.Second,
	}
	req, _ := http.NewRequest("GET", "https://127.0.0.1:443/frame", nil)
	req.Header.Set("Authorization", "Bearer ph_frame")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTP over frame MITM: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || len(body) != 200*1024 {
		t.Fatalf("frame MITM body = %d bytes, err=%v, want 204800", len(body), err)
	}
	if gotAuth != "Bearer real-frame" {
		t.Fatalf("upstream Authorization = %q, want substituted", gotAuth)
	}
	_ = bufio.NewReader
}
