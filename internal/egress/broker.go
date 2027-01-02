package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/miekg/dns"
)

// Frame-level egress broker: serves one QEMU -netdev stream connection
// (raw Ethernet frames) with ARP, DHCP, policy DNS and a minimal TCP
// relay. UDP/ICMP other than DNS are dropped unless egress_udp_allow
// matches. This replaces the gVisor netstack, which is not plain-go-
// buildable in current upstream (Bazel-generated assembly / test
// package layout), with a small, unit-testable L3/L4 implementation.

var (
	gatewayIP     = net.ParseIP("10.0.2.2").To4()
	dnsIP         = net.ParseIP("10.0.2.3").To4()
	hostServiceIP = net.ParseIP("10.0.2.100").To4()
	guestIP       = net.ParseIP("10.0.2.15").To4()
	brokerMAC     = [6]byte{0x52, 0x54, 0x00, 0x12, 0x34, 0x56}
)

var errNeedMore = errors.New("need more bytes for verification")

type connKey struct {
	guestPort uint16
	destIP    string
	destPort  uint16
}

type guestConn struct {
	key         connKey
	host        string
	destIP      net.IP // guest-side destination (Fake-IP or real IP)
	ingress     bool
	hostService bool
	hostConn    net.Conn
	upstream    net.Conn
	mitmIn      chan []byte
	guestNext   atomic.Uint32 // next guest seq expected
	serverSeq   atomic.Uint32 // next seq to send to the guest
	isn         uint32
	established atomic.Bool
	verified    bool
	pending     []byte // first data, buffered until L7 verification
	guestDone   atomic.Bool
	upDone      atomic.Bool
	semHeld     atomic.Bool
	dialing     bool
	stateMu     sync.Mutex
	estCh       chan struct{}
	closedCh    chan struct{}
	closeOnce   sync.Once

	// Outbound (host -> guest) send buffer: upstream bytes that the
	// guest has not yet ACKed. Sending beyond the guest's advertised
	// window drops segments the guest never retransmits-ACKs for,
	// leaving a permanent hole; flushOutLocked only sends within
	// the window and onGuestAck retransmits unacked bytes on a
	// duplicate ACK.
	outMu      sync.Mutex
	outBuf     []byte // not-yet-ACKed bytes
	outBase    uint32 // seq of outBuf[0]
	outInit    bool   // outBase set (first queueOut)
	outSent    uint32 // bytes of outBuf already transmitted
	guestWin   uint32 // last window advertised by the guest (scaled)
	winShift   uint8  // negotiated window_scale shift (0 = unscaled)
	finPending bool   // upstream closed; FIN once outBuf drains
}

type Broker struct {
	policy       *Policy
	fakeIP       *FakeIPAllocator
	audit        *AuditLog
	checkIP      func(net.IP) error // fail-closed IP check (policy.CheckIP in production)
	ca           *VMCA
	secrets      []SecretBinding
	upstreamTLS  *tls.Config                                   // test hook; nil = system roots
	upstreamPort int                                           // test hook; 0 = 443
	dialFunc     func(host string, port int) (net.Conn, error) // test hook for async dial
	viaOpts      BrokerOpts
	oauth        *OAuthStore
	dlp          []DLPValue
	transportMu  sync.Mutex
	transports   map[bool]*http.Transport
	viaDialers   map[string]*TsnetClient
	viaMu        sync.Mutex
	healthDir    string // broker state dir for gw-health.json ("" = no health recording)
	healthMu     sync.Mutex
	done         chan struct{} // closed when RunBroker returns; stops health loops
	conn         net.Conn

	mu          sync.Mutex
	conns       map[connKey]*guestConn
	guestMACVal atomic.Value // [6]byte, set on first guest frame
	idSeq       atomic.Uint32
	ingressSeq  atomic.Uint32
	tcpSem      chan struct{}
	udpSem      chan struct{}
	writeMu     sync.Mutex
}

// BrokerOpts carries P2 material handed from Engine.Start.
type BrokerOpts struct {
	Secrets       []SecretBinding
	CA            *VMCA
	ViaAuthKey    string
	ViaControlURL string
	ViaStateDir   string
	OAuth         []OAuthBinding
	DLP           []DLPValue
}

// RunBroker serves one QEMU stream connection until it closes.
func RunBroker(conn net.Conn, p Policy, dir string, opts BrokerOpts) error {
	b, err := newBroker(conn, p, dir, opts)
	if err != nil {
		return err
	}
	defer b.audit.Close()
	defer close(b.done)
	for _, f := range p.Forwards {
		if f.Proto == "tcp" || f.Proto == "" {
			go b.serveIngress(f)
		}
	}
	return b.frameLoop()
}

// newBroker constructs a Broker from opts, wiring OAuth/DLP/CA.
// Extracted from RunBroker so the wiring is unit-testable.
func newBroker(conn net.Conn, p Policy, dir string, opts BrokerOpts) (*Broker, error) {
	audit, err := OpenAudit(p.VM, dir)
	if err != nil {
		return nil, err
	}
	var oauthStore *OAuthStore
	if len(opts.OAuth) > 0 {
		oauthStore = NewOAuthStore(opts.OAuth)
	}
	return &Broker{
		policy: &p, fakeIP: NewFakeIPAllocator(), audit: audit, conn: conn,
		checkIP: (&p).CheckIP, ca: opts.CA, secrets: opts.Secrets, viaOpts: opts, oauth: oauthStore, dlp: opts.DLP,
		viaDialers:  map[string]*TsnetClient{},
		upstreamTLS: upstreamTLSConfig(p.CaCerts),
		conns:       map[connKey]*guestConn{},
		tcpSem:      make(chan struct{}, 512), udpSem: make(chan struct{}, 256),
		healthDir: dir,
		done:      make(chan struct{}),
	}, nil
}

func (b *Broker) writeFrame(frame []byte) {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	// One write for prefix+frame (the stream netdev is length-prefixed).
	buf := make([]byte, 4, 4+len(frame))
	binary.BigEndian.PutUint32(buf, uint32(len(frame)))
	buf = append(buf, frame...)
	_, _ = b.conn.Write(buf)
}

func (b *Broker) nextID() uint16 {
	return uint16(b.idSeq.Add(1))
}

func (b *Broker) sendIP(src, dst net.IP, proto byte, payload []byte) {
	b.writeFrame(buildEthernet(b.guestMACOrBroadcast(), brokerMAC, etherTypeIPv4,
		buildIPv4(src, dst, proto, b.nextID(), payload)))
}

func (b *Broker) guestMACOrBroadcast() [6]byte {
	if v, ok := b.guestMACVal.Load().([6]byte); ok {
		return v
	}
	return [6]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
}

func (b *Broker) learnMAC(mac [6]byte) {
	b.guestMACVal.Store(mac)
}

func (b *Broker) sendTCP(src, dst net.IP, sport, dport uint16, seq, ack uint32, flags byte, payload []byte) {
	b.sendIP(src, dst, protoTCP, buildTCP(src, dst, sport, dport, seq, ack, flags, 65535, payload))
}

// sendTCPWithOpts is sendTCP with a window_scale option (SYN/SYN-ACK).
func (b *Broker) sendTCPWithOpts(src, dst net.IP, sport, dport uint16, seq, ack uint32, flags byte, payload []byte, winShift uint8, hasWinShift bool) {
	b.sendIP(src, dst, protoTCP, buildTCPWithOpts(src, dst, sport, dport, seq, ack, flags, 65535, payload, winShift, hasWinShift))
}

func (b *Broker) frameLoop() error {
	// QEMU's -netdev stream prefixes every packet with a 4-byte
	// big-endian length; packet boundaries are therefore explicit.
	br := bufio.NewReader(b.conn)
	var frame []byte
	for {
		var lenBuf [4]byte
		if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
			return err
		}
		n := int(binary.BigEndian.Uint32(lenBuf[:]))
		if n == 0 || n > 65536 {
			return fmt.Errorf("bad stream packet length %d", n)
		}
		if cap(frame) < n {
			frame = make([]byte, n)
		} else {
			frame = frame[:n]
		}
		if _, err := io.ReadFull(br, frame); err != nil {
			return err
		}
		b.handleFrame(frame)
	}
}

func (b *Broker) handleFrame(raw []byte) {
	f, err := parseEthernet(raw)
	if err != nil {
		return
	}
	b.learnMAC(f.Src)
	switch f.Type {
	case etherTypeARP:
		op, senderMAC, _, targetIP, ok := parseARP(f.Payload)
		if !ok || op != 1 { // request only
			return
		}
		if targetIP.Equal(gatewayIP) || targetIP.Equal(dnsIP) || targetIP.Equal(hostServiceIP) {
			b.writeFrame(buildEthernet(f.Src, brokerMAC, etherTypeARP,
				buildARPReply(brokerMAC, targetIP, senderMAC, net.ParseIP("10.0.2.15").To4())))
		}
	case etherTypeIPv4:
		p, err := parseIPv4(f.Payload)
		if err != nil {
			return
		}
		switch p.Proto {
		case protoUDP:
			b.handleUDP(p)
		case protoTCP:
			b.handleTCP(p)
		default:
			// ICMP and everything else: dropped (D8).
		}
	}
}

func (b *Broker) handleUDP(p ipv4Packet) {
	u, err := parseUDP(p.Src, p.Dst, p.Data)
	if err != nil {
		return
	}
	if p.Dst.Equal(dnsIP) && u.DstPort == 53 {
		b.handleDNS(p, u)
		return
	}
	if u.DstPort == 67 && p.Dst.To4() != nil && p.Dst[3] == 255 {
		b.handleDHCP(p, u)
		return
	}
	if !b.policy.UDP {
		return
	}
	b.handleUDPEgress(p, u)
}

func (b *Broker) handleDNS(p ipv4Packet, u udpPacket) {
	var q dns.Msg
	if err := q.Unpack(u.Data); err != nil {
		return
	}
	resp := (&DNSHandler{Policy: b.policy, FakeIP: b.fakeIP, Audit: b.audit}).Answer(&q)
	data, err := resp.Pack()
	if err != nil {
		return
	}
	b.sendIP(dnsIP, p.Src, protoUDP, buildUDP(dnsIP, p.Src, 53, u.SrcPort, data))
}

func (b *Broker) handleDHCP(p ipv4Packet, u udpPacket) {
	data := u.Data
	if len(data) < 236 {
		return
	}
	op := data[0]
	if op != 1 { // BOOTREQUEST only
		return
	}
	xid := data[4:8]
	var chaddr [16]byte
	copy(chaddr[:], data[28:44])
	msgType := byte(0)
	// Options start at 236 (magic cookie).
	if len(data) >= 240 && binary.BigEndian.Uint32(data[236:240]) == 0x63825363 {
		for i := 240; i+2 <= len(data); {
			code, ln := data[i], int(data[i+1])
			if code == 0 { // pad
				i++
				continue
			}
			if code == 255 { // end
				break
			}
			if code == 53 && ln >= 1 {
				msgType = data[i+2]
			}
			i += 2 + ln
		}
	}
	var respType byte
	switch msgType {
	case 1: // DISCOVER
		respType = 2 // OFFER
	case 3: // REQUEST
		respType = 5 // ACK
	default:
		return
	}
	resp := make([]byte, 236)
	resp[0] = 2
	resp[1] = 1
	resp[2] = 6
	copy(resp[4:8], xid)
	copy(resp[16:20], guestIP.To4())
	copy(resp[20:24], gatewayIP.To4())
	copy(resp[28:44], chaddr[:])
	resp = append(resp, 0x63, 0x82, 0x53, 0x63) // magic cookie
	addOpt := func(code byte, val []byte) {
		resp = append(resp, code, byte(len(val)))
		resp = append(resp, val...)
	}
	addOpt(53, []byte{respType})
	addOpt(54, gatewayIP.To4())
	addOpt(51, []byte{0, 0, 0x80, 0x00}) // lease 32768s
	addOpt(1, []byte{255, 255, 255, 0})  // mask
	addOpt(3, gatewayIP.To4())           // router
	addOpt(6, dnsIP.To4())               // DNS
	resp = append(resp, 255)
	// DHCPDISCOVERs carry source address 0.0.0.0; answer the leased
	// guest address instead, or the offer never reaches the client.
	dst := p.Src
	if dst.To4() != nil && dst.To4()[3] == 0 && dst.To4()[0] == 0 && dst.To4()[1] == 0 && dst.To4()[2] == 0 {
		dst = guestIP
	}
	b.sendIP(gatewayIP, dst, protoUDP, buildUDP(gatewayIP, dst, 67, u.SrcPort, resp))
}

func (b *Broker) handleUDPEgress(p ipv4Packet, u udpPacket) {
	select {
	case b.udpSem <- struct{}{}:
	default:
		return
	}
	// DNS lookup / dial must not block frameLoop for all other traffic.
	go b.handleUDPEgressWork(p, u)
}

func (b *Broker) handleUDPEgressWork(p ipv4Packet, u udpPacket) {
	release := func() {
		if b.udpSem != nil {
			<-b.udpSem
		}
	}
	host, isFake := b.fakeIP.Lookup(p.Dst)
	if !isFake {
		host = p.Dst.String()
	}
	allowed := false
	for _, r := range b.policy.UDPAllow {
		if r.Matches(host, int(u.DstPort)) {
			allowed = true
			break
		}
	}
	if !allowed {
		b.audit.Log("deny", "udp", host, int(u.DstPort), "", "destination not in egress_udp_allow")
		release()
		return
	}
	// host_services: 10.0.2.100:<port> dials the host loopback
	// directly (explicit opt-in, fail-closed IP check skipped,
	// mirroring the TCP host_services path).
	if p.Dst.Equal(hostServiceIP) {
		up, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1").To4(), Port: int(u.DstPort)})
		if err != nil {
			release()
			return
		}
		if _, err := up.Write(u.Data); err != nil {
			up.Close()
			release()
			return
		}
		b.audit.Log("allow", "udp", host, int(u.DstPort), "", "")
		go func() {
			defer release()
			defer up.Close()
			buf := make([]byte, 65536)
			_ = up.SetReadDeadline(time.Now().Add(10 * time.Second))
			for {
				n, err := up.Read(buf)
				if err != nil || n == 0 {
					return
				}
				b.sendIP(p.Dst, p.Src, protoUDP, buildUDP(p.Dst, p.Src, u.DstPort, u.SrcPort, buf[:n]))
			}
		}()
		return
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(context.Background(), host)
	if err != nil || len(addrs) == 0 {
		release()
		return
	}
	if err := b.checkIP(addrs[0].IP); err != nil {
		b.audit.Log("deny", "udp", host, int(u.DstPort), "", err.Error())
		release()
		return
	}
	up, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: addrs[0].IP, Port: int(u.DstPort)})
	if err != nil {
		release()
		return
	}
	if _, err := up.Write(u.Data); err != nil {
		up.Close()
		release()
		return
	}
	b.audit.Log("allow", "udp", host, int(u.DstPort), "", "")
	go func() {
		defer release()
		defer up.Close()
		buf := make([]byte, 65536)
		_ = up.SetReadDeadline(time.Now().Add(10 * time.Second))
		for {
			n, err := up.Read(buf)
			if err != nil || n == 0 {
				return
			}
			b.sendIP(p.Dst, p.Src, protoUDP, buildUDP(p.Dst, p.Src, u.DstPort, u.SrcPort, buf[:n]))
		}
	}()
}

func (b *Broker) handleTCP(p ipv4Packet) {
	seg, err := parseTCP(p.Src, p.Dst, p.Data)
	if err != nil {
		return
	}
	key := connKey{guestPort: seg.SrcPort, destIP: p.Dst.String(), destPort: seg.DstPort}
	b.mu.Lock()
	c, ok := b.conns[key]
	if !ok && c == nil {
		// Ingress connections are keyed by the broker's ephemeral
		// source port; guest->broker segments carry it as DstPort.
		mirror := connKey{guestPort: seg.DstPort, destIP: p.Src.String(), destPort: seg.SrcPort}
		c, ok = b.conns[mirror]
		if ok {
			key = mirror
		}
	}
	b.mu.Unlock()

	if seg.Flags&tcpFlagSYN != 0 && seg.Flags&tcpFlagACK == 0 {
		b.onSYN(key, p, seg)
		return
	}
	if seg.Flags&tcpFlagSYN != 0 && seg.Flags&tcpFlagACK != 0 {
		// SYN-ACK: only for ingress (host-initiated) connections. The
		// key is mirrored: our ephemeral port is the destination here.
		ingKey := connKey{guestPort: seg.DstPort, destIP: p.Src.String(), destPort: seg.SrcPort}
		b.mu.Lock()
		ic, ok := b.conns[ingKey]
		b.mu.Unlock()
		if ok && ic.ingress && !ic.established.Load() {
			ic.guestNext.Store(seg.Seq + 1)
			ic.established.Store(true)
			if ic.estCh != nil {
				close(ic.estCh)
			}
			ic.serverSeq.Add(1) // SYN consumed one sequence number
			// Record the guest's advertised window now: the host
			// relay may already be buffering data, and the guest
			// will not send another segment until it sees our ACK.
			b.onGuestAck(ic, seg)
			b.sendTCP(p.Dst, p.Src, seg.DstPort, seg.SrcPort, ic.serverSeq.Load(), seg.Seq+1, tcpFlagACK, nil)
			b.audit.Log("allow", "tcp", p.Dst.String(), int(seg.SrcPort), "", "ingress established")
		}
		return
	}
	if !ok {
		return
	}
	if seg.Flags&tcpFlagRST != 0 {
		b.closeConn(key, c)
		return
	}
	if seg.Flags&tcpFlagACK != 0 && !c.established.Load() && seg.Ack == c.isn+1 && !c.ingress {
		c.established.Store(true)
	}
	if seg.Flags&tcpFlagACK != 0 {
		b.onGuestAck(c, seg)
	}
	if len(seg.Data) > 0 {
		b.onData(key, c, p, seg)
	}
	if seg.Flags&tcpFlagFIN != 0 {
		b.onFIN(key, c, p, seg)
	}
}

func (b *Broker) onSYN(key connKey, p ipv4Packet, seg tcpSegment) {
	b.mu.Lock()
	if c, ok := b.conns[key]; ok && !c.ingress {
		b.mu.Unlock()
		// Retransmitted SYN: resend SYN-ACK (with window scaling,
		// so a guest that missed the first one still negotiates).
		b.sendTCP(p.Dst, p.Src, seg.DstPort, seg.SrcPort, c.isn, seg.Seq+1, tcpFlagSYN|tcpFlagACK, nil)
		return
	}
	b.mu.Unlock()

	select {
	case b.tcpSem <- struct{}{}:
		// Slot held for connection lifetime; released in closeConn.
	default:
		b.sendTCP(p.Dst, p.Src, seg.DstPort, seg.SrcPort, 0, seg.Seq+1, tcpFlagRST|tcpFlagACK, nil)
		b.audit.Log("deny", "tcp", p.Dst.String(), int(seg.DstPort), "", "connection limit reached")
		return
	}
	releaseSem := func() {
		if b.tcpSem != nil {
			<-b.tcpSem
		}
	}
	host, isFake := b.fakeIP.Lookup(p.Dst)
	if !isFake {
		host = p.Dst.String()
	}
	// host_services: 10.0.2.100:<port> dials the host loopback service
	// (explicit opt-in, so the fail-closed IP check does not apply).
	// Match by destination IP too: guests reach the service via a
	// Fake-IP name (host == "secret.test"), not the literal IP.
	_, isHostService := b.policy.HostServicePort(host, int(seg.DstPort))
	if !isHostService && p.Dst.Equal(hostServiceIP) {
		_, isHostService = b.policy.HostServicePort(p.Dst.String(), int(seg.DstPort))
	}
	if !isHostService && !b.policy.Learn() && !b.policy.Allowed(host, int(seg.DstPort)) {
		releaseSem()
		b.sendTCP(p.Dst, p.Src, seg.DstPort, seg.SrcPort, 0, seg.Seq+1, tcpFlagRST|tcpFlagACK, nil)
		b.audit.Log("deny", "tcp", host, int(seg.DstPort), "", "destination not in egress policy")
		return
	}
	c := &guestConn{
		key: key, host: host, destIP: p.Dst, hostService: isHostService,
		isn:   uint32(time.Now().UnixNano()&0xffffffff) | 1,
		estCh: make(chan struct{}), closedCh: make(chan struct{}),
	}
	c.semHeld.Store(true)
	c.guestNext.Store(seg.Seq + 1)
	c.serverSeq.Store(c.isn)
	b.mu.Lock()
	b.conns[key] = c
	b.mu.Unlock()
	b.sendTCP(p.Dst, p.Src, seg.DstPort, seg.SrcPort, c.isn, seg.Seq+1, tcpFlagSYN|tcpFlagACK, nil)
	c.serverSeq.Add(1) // SYN consumed one sequence number
}

func (b *Broker) onData(key connKey, c *guestConn, p ipv4Packet, seg tcpSegment) {
	if c.ingress {
		if c.hostConn != nil && seg.Seq >= c.guestNext.Load() {
			_, _ = c.hostConn.Write(seg.Data)
			c.guestNext.Add(uint32(len(seg.Data)))
			b.sendTCP(p.Dst, p.Src, seg.DstPort, seg.SrcPort, c.serverSeq.Load(), c.guestNext.Load(), tcpFlagACK, nil)
		}
		return
	}
	if seg.Seq < c.guestNext.Load() {
		return // duplicate / retransmit
	}
	if seg.Seq > c.guestNext.Load() {
		return // out of order; guest will retransmit
	}
	c.guestNext.Add(uint32(len(seg.Data)))
	c.stateMu.Lock()
	dialingNow := c.dialing
	if dialingNow {
		c.pending = append(c.pending, seg.Data...)
	}
	c.stateMu.Unlock()
	if dialingNow {
		b.ackGuest(c, p, seg)
		return
	}
	if !c.verified {
		c.pending = append(c.pending, seg.Data...)
		if err := b.verifyFirstData(c); err != nil {
			if errors.Is(err, errNeedMore) {
				b.ackGuest(c, p, seg)
				return
			}
			b.audit.Log("deny", "tcp", c.host, int(c.key.destPort), "", err.Error())
			b.sendTCP(p.Dst, p.Src, seg.DstPort, seg.SrcPort, c.serverSeq.Load(), c.guestNext.Load(), tcpFlagRST|tcpFlagACK, nil)
			b.closeConn(key, c)
			return
		}
		// verified: secret/oauth/HTTP-deny bound host:ports go
		// through selective TLS MITM. Everything else (including
		// non-TLS host_services ports) is raw TCP passthrough.
		if b.hasMITMBindings(c.host, int(c.key.destPort)) {
			c.verified = true
			gc := &guestFrameConn{b: b, c: c, in: make(chan []byte, 64)}
			c.mitmIn = gc.in
			go b.handleMITM(gc, c.host, int(c.key.destPort), c.hostService)
			if len(c.pending) > 0 {
				gc.in <- c.pending
				c.pending = nil
			}
			return
		}
		// Dial upstream asynchronously so a slow/blackholed upstream
		// never blocks frameLoop for other connections. Additional
		// guest segments buffer in c.pending until the dial lands.
		c.stateMu.Lock()
		if c.dialing {
			c.stateMu.Unlock()
			b.ackGuest(c, p, seg)
			return
		}
		c.dialing = true
		c.stateMu.Unlock()
		go b.dialUpstreamAsync(key, c, p, seg)
		b.ackGuest(c, p, seg)
		return
	}
	if c.mitmIn != nil {
		// Copy: seg.Data aliases the frameLoop's reused buffer,
		// which the next ReadFull overwrites while the MITM
		// goroutine may still be reading it.
		data := append([]byte(nil), seg.Data...)
		select {
		case c.mitmIn <- data:
		default:
		}
		b.ackGuest(c, p, seg)
		return
	}
	c.stateMu.Lock()
	if c.upstream == nil {
		// Dial still in flight: buffer, never overtake pending bytes.
		c.pending = append(c.pending, seg.Data...)
		c.stateMu.Unlock()
		b.ackGuest(c, p, seg)
		return
	}
	up := c.upstream
	c.stateMu.Unlock()
	_, _ = up.Write(seg.Data)
	b.ackGuest(c, p, seg)
}

func (b *Broker) dialUpstreamAsync(key connKey, c *guestConn, p ipv4Packet, seg tcpSegment) {
	var up net.Conn
	var err error
	if b.dialFunc != nil {
		up, err = b.dialFunc(c.host, int(c.key.destPort))
	} else if c.hostService {
		up, err = b.dialUpstreamChecked("127.0.0.1", int(c.key.destPort), false)
	} else {
		up, err = b.dialRouted(c.host, int(c.key.destPort))
	}
	if err != nil {
		b.audit.Log("deny", "tcp", c.host, int(c.key.destPort), "", err.Error())
		b.sendTCP(p.Dst, p.Src, seg.DstPort, seg.SrcPort, c.serverSeq.Load(), c.guestNext.Load(), tcpFlagRST|tcpFlagACK, nil)
		b.closeConn(key, c)
		return
	}
	c.stateMu.Lock()
	pending := c.pending
	c.pending = nil
	c.upstream = up
	c.verified = true
	c.dialing = false
	// Flush pending while holding stateMu so a concurrent onData
	// direct write (which also takes stateMu) cannot overtake it.
	var werr error
	if len(pending) > 0 {
		_, werr = up.Write(pending)
	}
	c.stateMu.Unlock()
	b.audit.Log("allow", "tcp", c.host, int(c.key.destPort), "", "")
	if werr != nil {
		b.closeConn(key, c)
		return
	}
	go b.relayUpstream(c)
	b.ackGuest(c, p, seg)
}

func (b *Broker) hasMITMBindings(host string, port int) bool {
	// Secret/OAuth bindings are port-aware (explicit :port only for
	// non-443), so a plain-HTTP or SSH port never enters TLS MITM.
	if len(b.BindingsForHost(host, port)) > 0 {
		return true
	}
	if b.oauth != nil && len(b.oauth.BindingsForHost(host, port)) > 0 {
		return true
	}
	// HTTP-deny and DLP scanning only make sense on TLS (443).
	if port != 443 {
		return false
	}
	if b.policy != nil && b.policy.HasHTTPDenyFor(host, port) {
		return true
	}
	if len(b.dlp) > 0 {
		return true // DLP-only: scan every TLS connection
	}
	return false
}

// ackGuest ACKs the guest data just consumed: the guest retransmits
// unacked segments, which corrupts the upstream stream (duplicate
// ClientHello records break the TLS handshake).
func (b *Broker) ackGuest(c *guestConn, p ipv4Packet, seg tcpSegment) {
	seq := c.serverSeq.Load()
	c.outMu.Lock()
	if c.outInit {
		seq = c.outBase + uint32(len(c.outBuf))
	}
	c.outMu.Unlock()
	b.sendTCP(p.Dst, p.Src, seg.DstPort, seg.SrcPort, seq, c.guestNext.Load(), tcpFlagACK, nil)
}

func (b *Broker) verifyFirstData(c *guestConn) error {
	_, isFake := b.fakeIP.Lookup(c.destIP)
	if !isFake {
		c.verified = true // CIDR raw TCP: no L7 inspection
		return nil
	}
	switch c.key.destPort {
	case 443:
		if len(c.pending) < 5 {
			return errNeedMore
		}
		recLen := int(binary.BigEndian.Uint16(c.pending[3:5]))
		if len(c.pending) < 5+recLen {
			return errNeedMore
		}
		if c.pending[0] != 0x16 {
			return fmt.Errorf("expected TLS handshake record, got type %d", c.pending[0])
		}
		sni, hasECH, ok := parseClientHelloSNI(c.pending[5 : 5+recLen])
		if !ok {
			return fmt.Errorf("unparseable ClientHello")
		}
		if hasECH {
			// ECH hides the inner SNI, so it cannot be checked
			// directly. The destination is a Fake-IP, so the
			// intended host is already known from DNS policy and
			// the upstream is dialed by that host: forward the
			// ClientHello unchanged and let the guest and the
			// server negotiate ECH (or retry without it).
			// Stripping ECH breaks the client's ECH state
			// machine, and rejecting it breaks Bun/opencode
			// fetch entirely. Residual risk: a guest could
			// spoof the inner SNI to another host on the same
			// CDN (its built-in ECH configs are public); the
			// DNS/TCP allow list and the Fake-IP allocation
			// still bound what it can reach.
			return nil
		}
		if !strings.EqualFold(sni, c.host) {
			return fmt.Errorf("SNI %q does not match %q", sni, c.host)
		}
	case 80:
		if !bytes.Contains(c.pending, []byte("\r\n\r\n")) {
			return errNeedMore
		}
		return verifyHTTPBytes(c.pending, c.host)
	}
	c.verified = true
	return nil
}

func parseClientHelloSNI(payload []byte) (sni string, hasECH bool, ok bool) {
	if len(payload) < 4 || payload[0] != 1 {
		return "", false, false
	}
	i := 4 + 2 + 32 // handshake hdr + version + random
	if i >= len(payload) {
		return "", false, false
	}
	sidLen := int(payload[i])
	i++
	if i+sidLen > len(payload) {
		return "", false, false
	}
	i += sidLen
	if i+2 > len(payload) {
		return "", false, false
	}
	csLen := int(binary.BigEndian.Uint16(payload[i:]))
	i += 2 + csLen
	if i >= len(payload) {
		return "", false, false
	}
	i += 1 + int(payload[i]) // compression count + methods
	if i+2 > len(payload) {
		return "", false, false
	}
	extLen := int(binary.BigEndian.Uint16(payload[i:]))
	i += 2
	if i+extLen > len(payload) {
		return "", false, false
	}
	end := i + extLen
	for i+4 <= end {
		typ := binary.BigEndian.Uint16(payload[i:])
		l := int(binary.BigEndian.Uint16(payload[i+2:]))
		i += 4
		if i+l > end {
			return "", false, false
		}
		switch typ {
		case 0xfe0d: // encrypted_client_hello
			hasECH = true
		case 0: // server_name: list_len(2) + type(1) + name_len(2) + name
			body := payload[i : i+l]
			if len(body) >= 5 && body[2] == 0 {
				nameLen := int(binary.BigEndian.Uint16(body[3:5]))
				if 5+nameLen <= len(body) {
					sni = string(body[5 : 5+nameLen])
				}
			}
		}
		i += l
	}
	return sni, hasECH, true
}

func verifyHTTPBytes(data []byte, host string) error {
	head := data[:bytes.Index(data, []byte("\r\n\r\n"))+4]
	lines := strings.Split(string(head), "\r\n")
	parts := strings.SplitN(strings.TrimSpace(lines[0]), " ", 3)
	if len(parts) < 3 {
		return fmt.Errorf("malformed HTTP request line")
	}
	if parts[0] == "CONNECT" {
		return fmt.Errorf("CONNECT is not allowed")
	}
	gotHost := ""
	for _, ln := range lines[1:] {
		if k, v, ok := strings.Cut(ln, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Host") {
			gotHost = strings.TrimSpace(v)
		}
	}
	if h, _, err := net.SplitHostPort(gotHost); err == nil {
		gotHost = h
	}
	if !strings.EqualFold(gotHost, host) {
		return fmt.Errorf("HTTP Host %q does not match %q", gotHost, host)
	}
	return nil
}

// queueOut buffers upstream bytes and sends as much as the guest's
// advertised window allows; the rest waits for ACKs.
func (b *Broker) queueOut(c *guestConn, data []byte) {
	c.outMu.Lock()
	defer c.outMu.Unlock()
	if !c.outInit {
		c.outBase = c.serverSeq.Load()
		c.outInit = true
	}
	c.outBuf = append(c.outBuf, data...)
	c.serverSeq.Store(c.outBase + uint32(len(c.outBuf)))
	b.flushOutLocked(c)
}

// flushOutLocked sends buffered bytes within the guest window.
// Caller must hold c.outMu.
// Segments are batched into a single conn.Write (each frame still
// gets its own 4-byte length prefix, as the stream netdev
// requires). Caller must hold c.outMu.
func (b *Broker) flushOutLocked(c *guestConn) {
	// Ingress connections originate from the broker's gateway address
	// on the broker's ephemeral port; egress connections from the
	// (Fake-IP) destination address on the destination port.
	src := c.destIP
	sport, dport := c.key.destPort, c.key.guestPort
	if c.ingress {
		src = gatewayIP
		sport, dport = c.key.guestPort, c.key.destPort
	}
	var batch []byte
	for uint32(len(c.outBuf)) > c.outSent && c.guestWin > c.outSent {
		n := uint32(len(c.outBuf)) - c.outSent
		if avail := c.guestWin - c.outSent; n > avail {
			n = avail
		}
		// Never exceed the guest's 1500-byte MTU (1460 payload):
		// oversized segments are dropped by the guest kernel and
		// would never be retransmitted, stalling the connection.
		if n > 1460 {
			n = 1460
		}
		frameStart := len(batch)
		batch = append(batch, 0, 0, 0, 0) // length prefix placeholder
		batch = appendTCPFrame(batch, brokerMAC, b.guestMACOrBroadcast(), src, guestIP, sport, dport,
			c.outBase+c.outSent, c.guestNext.Load(), tcpFlagPSH|tcpFlagACK, 65535, b.nextID(),
			c.outBuf[c.outSent:c.outSent+n])
		binary.BigEndian.PutUint32(batch[frameStart:frameStart+4], uint32(len(batch)-frameStart-4))
		c.outSent += n
	}
	if len(batch) > 0 {
		b.writeMu.Lock()
		_, _ = b.conn.Write(batch)
		b.writeMu.Unlock()
	}
	if c.finPending && len(c.outBuf) == 0 {
		c.finPending = false
		b.sendTCP(src, guestIP, sport, dport,
			c.outBase, c.guestNext.Load(), tcpFlagFIN|tcpFlagACK, nil)
		c.serverSeq.Add(1)
	}
}

// onGuestAck tracks the guest's window and ACKs: it drops acked
// bytes, opens the window for more data, and retransmits the first
// unacked segment when the guest ACKs without progress (duplicate
// ACK = a segment was lost).
func (b *Broker) onGuestAck(c *guestConn, seg tcpSegment) {
	c.outMu.Lock()
	defer c.outMu.Unlock()
	c.guestWin = uint32(seg.Window) << c.winShift
	if !c.outInit {
		return
	}
	if seg.Ack > c.outBase && seg.Ack <= c.outBase+uint32(len(c.outBuf)) {
		drop := seg.Ack - c.outBase
		c.outBuf = c.outBuf[drop:]
		c.outBase = seg.Ack
		if c.outSent > drop {
			c.outSent -= drop
		} else {
			c.outSent = 0
		}
		b.flushOutLocked(c)
		return
	}
	// No ACK progress: either a duplicate ACK (retransmit the
	// first unacked segment) or a window reopening with nothing
	// sent yet (flush whatever is buffered within the new window).
	// Flushing unconditionally also covers the window-reopen case
	// where outSent == 0 and the duplicate-ACK branch would not.
	if seg.Ack <= c.outBase && c.outSent > 0 && c.guestWin > 0 {
		n := c.outSent
		if n > c.guestWin {
			n = c.guestWin
		}
		if n > 1460 {
			n = 1460
		}
		src := c.destIP
		sport, dport := c.key.destPort, c.key.guestPort
		if c.ingress {
			src = gatewayIP
			sport, dport = c.key.guestPort, c.key.destPort
		}
		b.sendTCP(src, guestIP, sport, dport,
			c.outBase, c.guestNext.Load(), tcpFlagPSH|tcpFlagACK,
			c.outBuf[:n])
	}
	b.flushOutLocked(c)
}

func (b *Broker) relayUpstream(c *guestConn) {
	buf := make([]byte, 65536)
	for {
		n, err := c.upstream.Read(buf)
		if n > 0 {
			b.queueOut(c, buf[:n])
		}
		if err != nil {
			c.upDone.Store(true)
			c.outMu.Lock()
			c.finPending = true
			b.flushOutLocked(c)
			c.outMu.Unlock()
			if c.guestDone.Load() {
				b.closeConn(c.key, c)
			}
			return
		}
	}
}

func (b *Broker) onFIN(key connKey, c *guestConn, p ipv4Packet, seg tcpSegment) {
	if c.mitmIn != nil {
		close(c.mitmIn)
		c.mitmIn = nil
	}
	if c.ingress {
		if c.hostConn != nil {
			if cw, ok := c.hostConn.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			}
		}
		return
	}
	c.guestDone.Store(true)
	if c.upstream != nil {
		if cw, ok := c.upstream.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}
	// Do not echo FIN to the guest yet: upstream data may still be
	// in flight, and a premature FIN makes the guest drop it.
	// relayUpstream sends the FIN once the upstream closes and
	// the send buffer drains (finPending in flushOutLocked).
	if c.upDone.Load() {
		b.closeConn(key, c)
	}
}

func (b *Broker) closeConn(key connKey, c *guestConn) {
	b.mu.Lock()
	delete(b.conns, key)
	b.mu.Unlock()
	if c.semHeld.Swap(false) && b.tcpSem != nil {
		<-b.tcpSem
	}
	if c.closedCh != nil {
		c.closeOnce.Do(func() { close(c.closedCh) })
	}
	if c.upstream != nil {
		c.upstream.Close()
	}
	if c.hostConn != nil {
		c.hostConn.Close()
	}
}

// dialUpstream resolves host and dials it, re-checking the resolved IP
// against the fail-closed table just before connect(2). When
// HTTPS_PROXY is set on the host, the connection goes through a CONNECT
// tunnel to that proxy (corporate egress, P3); the destination IP
// check then applies to the proxy address.
func (b *Broker) dialUpstream(host string, port int) (net.Conn, error) {
	return b.dialUpstreamChecked(host, port, true)
}

func (b *Broker) dialUpstreamChecked(host string, port int, checkIP bool) (net.Conn, error) {
	d := &net.Dialer{
		Timeout: 15 * time.Second,
		ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
			h, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(h)
			if ip == nil {
				return fmt.Errorf("upstream dial resolved to non-IP %s", address)
			}
			if checkIP {
				return b.checkIP(ip)
			}
			return nil
		},
	}
	target := net.JoinHostPort(host, strconv.Itoa(port))
	if proxyURL := os.Getenv("HTTPS_PROXY"); proxyURL != "" {
		return dialViaProxy(d, proxyURL, target)
	}
	return d.DialContext(context.Background(), "tcp", target)
}

// dialRouted dials host:port, preferring an egress_routes gateway when
// one matches (tsnet -> <gateway VM name>:1080 SOCKS5).
func (b *Broker) dialRouted(host string, port int) (net.Conn, error) {
	for _, r := range b.policy.Routes {
		if r.Rule.Matches(host, port) {
			gateway := GatewayName(r.Via)
			dc, err := b.viaDialerFor(gateway)
			if err != nil {
				_ = b.recordGatewayHealth(gateway, false, err.Error())
				return nil, err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			conn, err := dc.DialSOCKS5(ctx, net.JoinHostPort(host, strconv.Itoa(port)))
			if err != nil {
				_ = b.recordGatewayHealth(gateway, false, err.Error())
				return nil, err
			}
			_ = b.recordGatewayHealth(gateway, true, "")
			return conn, nil
		}
	}
	return b.dialUpstream(host, port)
}

// viaDialerFor returns (creating on first use) the tsnet client for a
// gateway VM. With no auth key configured it fails closed.
func (b *Broker) viaDialerFor(gateway string) (*TsnetClient, error) {
	b.viaMu.Lock()
	defer b.viaMu.Unlock()
	if dc, ok := b.viaDialers[gateway]; ok {
		return dc, nil
	}
	if b.viaOpts.ViaAuthKey == "" {
		return nil, fmt.Errorf("egress_routes via headscale:%s: no TS_AUTHKEY configured", gateway)
	}
	dc, err := NewTsnetClient(gateway, b.viaOpts.ViaControlURL, b.viaOpts.ViaAuthKey,
		filepath.Join(b.viaOpts.ViaStateDir, gateway))
	if err != nil {
		return nil, err
	}
	b.viaDialers[gateway] = dc
	go b.gatewayHealthLoop(dc, gateway)
	return dc, nil
}

// checkGatewayHealth pings <gateway VM>:1081/health over tsnet; a dead
// gateway (2FA VPN down) is surfaced in the audit log and recorded
// to the health file for `microvm ls`.
func (b *Broker) checkGatewayHealth(dc *TsnetClient, gateway string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := dc.dial(ctx, "tcp", dc.gatewayAddrFor(ctx, 1081))
	if err != nil {
		dc.invalidateGatewayIP() // gateway may have restarted with a new IP
		if b.audit != nil {
			b.audit.Log("deny", "tcp", gateway, 1081, "", "gateway health check failed (2FA VPN down? try microvm gw login "+gateway+")")
		}
		_ = b.recordGatewayHealth(gateway, false, err.Error())
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = conn.Write([]byte("GET /health HTTP/1.0\r\nHost: " + gateway + ":1081\r\n\r\n"))
	buf := make([]byte, 64)
	if _, err := conn.Read(buf); err != nil {
		if b.audit != nil {
			b.audit.Log("deny", "tcp", gateway, 1081, "", "gateway health check: no response")
		}
		_ = b.recordGatewayHealth(gateway, false, err.Error())
		return
	}
	_ = b.recordGatewayHealth(gateway, true, "")
}

// dialViaProxy opens a CONNECT tunnel through an HTTP proxy.
func dialViaProxy(d *net.Dialer, proxyURL, target string) (net.Conn, error) {
	u, err := url.Parse(proxyURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid HTTPS_PROXY %q", proxyURL)
	}
	conn, err := d.DialContext(context.Background(), "tcp", u.Host)
	if err != nil {
		return nil, err
	}
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
	if u.User != nil {
		if pw, ok := u.User.Password(); ok {
			req += "Proxy-Authorization: Basic " + basicAuth(u.User.Username(), pw) + "\r\n"
		}
	}
	req += "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("proxy CONNECT response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("proxy CONNECT %s: %s", target, resp.Status)
	}
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, buf: br}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	buf *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.buf.Read(p) }

func basicAuth(user, pass string) string {
	sum := make([]byte, 0, len(user)+len(pass)+1)
	sum = append(sum, user...)
	sum = append(sum, ':')
	sum = append(sum, pass...)
	return base64.StdEncoding.EncodeToString(sum)
}

func (b *Broker) serveIngress(f Forward) {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(f.Host)))
	if err != nil {
		return
	}
	defer ln.Close()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go b.startIngress(c, f)
	}
}

func (b *Broker) startIngress(hostConn net.Conn, f Forward) {
	// Pick an unused ephemeral port under b.mu to avoid collisions.
	var srcPort uint16
	b.mu.Lock()
	for i := 0; i < 30000; i++ {
		candidate := uint16(32768 + (b.ingressSeq.Add(1) % 30000))
		if _, taken := b.conns[connKey{guestPort: candidate, destIP: guestIP.String(), destPort: uint16(f.Guest)}]; !taken {
			srcPort = candidate
			break
		}
	}
	if srcPort == 0 {
		hostConn.Close()
		b.mu.Unlock()
		return
	}
	key := connKey{guestPort: srcPort, destIP: guestIP.String(), destPort: uint16(f.Guest)}
	c := &guestConn{
		key: key, host: guestIP.String(), destIP: guestIP, ingress: true,
		hostConn: hostConn,
		isn:      uint32(time.Now().UnixNano()&0xffffffff) | 1,
		estCh:    make(chan struct{}), closedCh: make(chan struct{}),
	}
	c.serverSeq.Store(c.isn)
	b.conns[key] = c
	b.mu.Unlock()
	b.sendTCP(gatewayIP, guestIP, srcPort, c.key.destPort, c.isn, 0, tcpFlagSYN, nil)
	// host -> guest relay: wait for establishment via channels,
	// exiting on guest RST (closeConn), broker shutdown, or timeout.
	go func() {
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case <-c.estCh:
		case <-c.closedCh:
			return
		case <-b.done:
			return
		case <-timer.C:
			return
		}
		buf := make([]byte, 65536)
		for {
			n, err := hostConn.Read(buf)
			if err != nil || n == 0 {
				return
			}
			b.queueOut(c, buf[:n])
		}
	}()
}
