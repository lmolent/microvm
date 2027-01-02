package egress

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http2"
)

const maxMITMBody = 10 << 20 // 10 MiB bounded body scan/substitution

type DLPValue struct {
	Name  string
	Value string
}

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

// handleMITM terminates TLS for one guest connection and serves it
// with net/http (HTTP/1.1 + HTTP/2) behind a ReverseProxy, applying
// secret substitution, OAuth injection, L7 deny/sinkhole and DLP
// scanning before forwarding upstream.
func (b *Broker) handleMITM(guest net.Conn, host string, port int, hostService bool) {
	if b.ca == nil {
		guest.Close()
		return
	}
	// Trust the policy-checked Fake-IP host, never the handshake SNI:
	// an ECH ClientHello hides the inner SNI, and a guest could
	// present another host's SNI on an allowed connection.
	sni := host
	srv := &http.Server{
		TLSConfig: &tls.Config{
			GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
				if hello.ServerName == "" {
					hello.ServerName = host
				}
				return b.ca.GetCertificate(hello)
			},
			NextProtos: []string{"h2", "http/1.1"},
			MinVersion: tls.VersionTLS12,
		},
		ErrorLog:          log.New(io.Discard, "", 0),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			b.serveMITM(w, req, sni, port, hostService)
		}),
	}
	if err := http2.ConfigureServer(srv, &http2.Server{}); err != nil {
		guest.Close()
		return
	}
	_ = srv.ServeTLS(&singleConnListener{conn: guest}, "", "")
}

type singleConnListener struct {
	conn     net.Conn
	accepted atomic.Bool
	closed   atomic.Bool
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	if l.closed.Load() || !l.accepted.CompareAndSwap(false, true) {
		return nil, net.ErrClosed
	}
	return l.conn, nil
}
func (l *singleConnListener) Close() error {
	l.closed.Store(true)
	return nil
}
func (l *singleConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (b *Broker) serveMITM(w http.ResponseWriter, req *http.Request, sni string, port int, hostService bool) {
	if req.URL == nil {
		req.URL = &url.URL{}
	}
	if req.URL.Host == "" {
		req.URL.Host = sni
	}
	all := b.allSecrets()
	injected := false
	for _, s := range all {
		if hostBound(s, sni, port) && s.substituteHeaders() && s.Placeholder != "" {
			for _, vals := range req.Header {
				for _, v := range vals {
					if strings.Contains(v, s.Placeholder) {
						injected = true
					}
				}
			}
		}
	}
	if !SubstituteHeaders(req, sni, port, all) {
		b.audit.Log("secret_leak_blocked", "tcp", sni, port, "", "placeholder for another host")
		http.Error(w, "secret placeholder for another host", http.StatusForbidden)
		return
	}
	if b.policy != nil {
		if action, ok := b.policy.MatchHTTPDeny(sni, port, req.URL.Path); ok {
			if action == "sinkhole" {
				b.audit.Log("sinkhole", "tcp", sni, port, "", "egress_http_deny "+req.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("{}"))
			} else {
				b.audit.Log("deny", "tcp", sni, port, "", "egress_http_deny "+req.URL.Path)
				http.Error(w, "path denied by egress_http_deny", http.StatusForbidden)
			}
			return
		}
	}
	if b.oauth != nil {
		for _, ob := range b.oauth.BindingsForHost(sni, port) {
			tok, err := b.oauth.AccessToken(req.Context(), ob.Name)
			if err != nil {
				b.audit.Log("deny", "tcp", sni, port, "", "oauth refresh: "+err.Error())
				http.Error(w, "oauth refresh failed", http.StatusBadGateway)
				return
			}
			for k, vals := range req.Header {
				for i, v := range vals {
					if strings.Contains(v, ob.Placeholder) {
						injected = true
						vals[i] = strings.ReplaceAll(v, ob.Placeholder, tok)
						req.Header[k] = vals
					}
				}
			}
		}
	}
	if !b.processQueryAndBody(w, req, sni, port, all) {
		return // response already written (403)
	}
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1,
		Transport:     b.mitmTransport(hostService),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "https"
			pr.Out.URL.Host = net.JoinHostPort(sni, strconv.Itoa(port))
			pr.Out.Host = net.JoinHostPort(sni, strconv.Itoa(port))
		},
		ErrorHandler: func(rw http.ResponseWriter, r *http.Request, err error) {
			b.audit.Log("deny", "tcp", sni, port, "", "upstream: "+err.Error())
			http.Error(rw, "upstream error", http.StatusBadGateway)
		},
	}
	rec := &statusRecorder{ResponseWriter: w}
	proxy.ServeHTTP(rec, req)
	if injected && rec.status >= 200 && rec.status < 300 {
		b.audit.Log("secret_injected", "tcp", sni, port, "", "")
	}
}

// processQueryAndBody scans query + bounded body (gzip-aware) for
// cross-host placeholders and DLP values, and substitutes bound
// placeholders when substitute includes query/body. Returns false
// after writing a 403.
func (b *Broker) processQueryAndBody(w http.ResponseWriter, req *http.Request, sni string, port int, all []SecretBinding) bool {
	if req.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(req.Body, maxMITMBody+1))
		_ = req.Body.Close()
		if err != nil || len(raw) > maxMITMBody {
			b.audit.Log("secret_leak_blocked", "tcp", sni, port, "", "request body too large")
			http.Error(w, "request body too large", http.StatusForbidden)
			return false
		}
		if len(raw) > 0 || req.ContentLength > 0 {
			body := raw
			gzipped := strings.EqualFold(req.Header.Get("Content-Encoding"), "gzip")
			plain := raw
			if gzipped {
				zr, err := gzip.NewReader(bytes.NewReader(raw))
				if err != nil {
					b.audit.Log("secret_leak_blocked", "tcp", sni, port, "", "undecodable gzip body")
					http.Error(w, "undecodable gzip body", http.StatusForbidden)
					return false
				}
				plain, err = io.ReadAll(io.LimitReader(zr, maxMITMBody+1))
				_ = zr.Close()
				if err != nil || len(plain) > maxMITMBody {
					b.audit.Log("secret_leak_blocked", "tcp", sni, port, "", "gzip body too large")
					http.Error(w, "gzip body too large", http.StatusForbidden)
					return false
				}
			}
			changed := false
			for _, s := range all {
				if hostBound(s, sni, port) && s.substituteBody() {
					if newPlain, ok := substituteAll(string(plain), s.Placeholder, s.Value); ok {
						plain = []byte(newPlain)
						changed = true
					}
				}
			}
			if !scanLeakText(string(plain), sni, port, all, b.dlpValues(), func(name string) bool {
				b.audit.Log("secret_leak_blocked", "tcp", sni, port, "", "placeholder/DLP in body: "+name)
				return true
			}) {
				http.Error(w, "secret placeholder for another host in body", http.StatusForbidden)
				return false
			}
			if changed {
				if gzipped {
					var buf bytes.Buffer
					gw := gzip.NewWriter(&buf)
					_, _ = gw.Write(plain)
					_ = gw.Close()
					body = buf.Bytes()
				} else {
					body = plain
				}
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			req.ContentLength = int64(len(body))
			if len(body) == 0 {
				req.ContentLength = 0
			}
		} else {
			req.Body = io.NopCloser(bytes.NewReader(nil))
		}
	}
	// Query: substitute bound, scan leaks.
	q := req.URL.RawQuery
	changedQ := false
	for _, s := range all {
		if hostBound(s, sni, port) && s.substituteQuery() {
			if nq, ok := substituteAll(q, s.Placeholder, s.Value); ok {
				q, changedQ = nq, true
			}
		}
	}
	if !scanLeakText(q, sni, port, all, b.dlpValues(), func(name string) bool {
		b.audit.Log("secret_leak_blocked", "tcp", sni, port, "", "placeholder/DLP in query: "+name)
		return true
	}) {
		http.Error(w, "secret placeholder for another host in query", http.StatusForbidden)
		return false
	}
	if changedQ {
		req.URL.RawQuery = q
	}
	// DLP in headers (values only, never logged).
	for _, name := range b.dlpNamesInHeaders(req) {
		b.audit.Log("secret_leak_blocked", "tcp", sni, port, "", "DLP secret in header: "+name)
		http.Error(w, "protected value in headers", http.StatusForbidden)
		return false
	}
	return true
}

func substituteAll(s, old, new string) (string, bool) {
	if old == "" || !strings.Contains(s, old) {
		return s, false
	}
	return strings.ReplaceAll(s, old, new), true
}

// scanLeakText reports false when a placeholder bound to another
// host (and not passthrough) or a DLP value appears in text.
func scanLeakText(text, host string, port int, bindings []SecretBinding, dlp []DLPValue, onHit func(name string) bool) bool {
	for _, s := range bindings {
		if hostBound(s, host, port) || s.OnMismatch == "passthrough" || s.Placeholder == "" {
			continue
		}
		if strings.Contains(text, s.Placeholder) {
			onHit(s.Name)
			return false
		}
	}
	for _, d := range dlp {
		if d.Value == "" {
			continue
		}
		for _, variant := range dlpVariants(d.Value) {
			if strings.Contains(text, variant) {
				onHit(d.Name)
				return false
			}
		}
	}
	return true
}

// dlpVariants enumerates encodings of a protected value that an
// upstream would decode back to the raw value.
func dlpVariants(v string) []string {
	b := []byte(v)
	return []string{
		v,
		base64.StdEncoding.EncodeToString(b),
		base64.RawStdEncoding.EncodeToString(b),
		base64.URLEncoding.EncodeToString(b),
		base64.RawURLEncoding.EncodeToString(b),
		url.QueryEscape(v),
		url.PathEscape(v),
	}
}

func (b *Broker) dlpValues() []DLPValue {
	if b == nil {
		return nil
	}
	return b.dlp
}

func (b *Broker) dlpNamesInHeaders(req *http.Request) []string {
	var names []string
	for _, d := range b.dlpValues() {
		if d.Value == "" {
			continue
		}
		for _, vals := range req.Header {
			for _, v := range vals {
				for _, variant := range dlpVariants(d.Value) {
					if strings.Contains(v, variant) {
						names = append(names, d.Name)
						break
					}
				}
			}
		}
	}
	return names
}

func (b *Broker) mitmTransport(hostService bool) *http.Transport {
	b.transportMu.Lock()
	defer b.transportMu.Unlock()
	if b.transports == nil {
		b.transports = map[bool]*http.Transport{}
	}
	if tr, ok := b.transports[hostService]; ok {
		return tr
	}
	tr := &http.Transport{
		ForceAttemptHTTP2: true,
		Proxy:             nil,
		MaxIdleConns:      100,
		IdleConnTimeout:   90 * time.Second,
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, pstr, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			p, _ := strconv.Atoi(pstr)
			if b.upstreamPort != 0 {
				p = b.upstreamPort
			}
			var raw net.Conn
			if hostService {
				raw, err = b.dialUpstreamChecked("127.0.0.1", p, false)
			} else {
				raw, err = b.dialRouted(host, p)
			}
			if err != nil {
				return nil, err
			}
			cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}}
			if b.upstreamTLS != nil {
				cfg = b.upstreamTLS.Clone()
				cfg.ServerName = host
				cfg.NextProtos = []string{"h2", "http/1.1"}
			}
			tc := tls.Client(raw, cfg)
			if err := tc.HandshakeContext(ctx); err != nil {
				raw.Close()
				return nil, err
			}
			return tc, nil
		},
	}
	b.transports[hostService] = tr
	return tr
}

// guestFrameConn adapts a frame-level guestConn to net.Conn for MITM.
type guestFrameConn struct {
	b             *Broker
	c             *guestConn
	in            chan []byte
	buf           []byte
	closed        atomic.Bool
	deadlineMu    sync.Mutex
	readDeadline  time.Time
	deadlineTimer *time.Timer
}

func (g *guestFrameConn) Read(p []byte) (int, error) {
	if len(g.buf) > 0 {
		n := copy(p, g.buf)
		g.buf = g.buf[n:]
		return n, nil
	}
	g.deadlineMu.Lock()
	deadline, timer := g.readDeadline, g.deadlineTimer
	g.deadlineMu.Unlock()
	if !deadline.IsZero() && time.Now().After(deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	if timer == nil {
		data, ok := <-g.in
		if !ok {
			return 0, io.EOF
		}
		n := copy(p, data)
		g.buf = append(g.buf, data[n:]...)
		return n, nil
	}
	select {
	case data, ok := <-g.in:
		if !ok {
			return 0, io.EOF
		}
		n := copy(p, data)
		g.buf = append(g.buf, data[n:]...)
		return n, nil
	case <-timer.C:
		return 0, os.ErrDeadlineExceeded
	}
}

func (g *guestFrameConn) Write(p []byte) (int, error) {
	if g.closed.Load() {
		return 0, net.ErrClosed
	}
	n := len(p)
	if n == 0 || g.c == nil {
		return n, nil
	}
	g.b.queueOut(g.c, p)
	return n, nil
}

func (g *guestFrameConn) Close() error {
	if g.closed.Swap(true) {
		return nil
	}
	if g.c != nil {
		if g.c.outInit {
			g.c.outMu.Lock()
			g.c.finPending = true
			g.b.flushOutLocked(g.c)
			g.c.outMu.Unlock()
		}
		// Release the conn entry + TCP semaphore: MITM has no
		// upstream relay, so nothing else would call closeConn.
		g.b.closeConn(g.c.key, g.c)
	}
	return nil
}

func (g *guestFrameConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: g.c.destIP, Port: int(g.c.key.destPort)}
}
func (g *guestFrameConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: guestIP, Port: int(g.c.key.guestPort)}
}
func (g *guestFrameConn) SetDeadline(t time.Time) error { return g.SetReadDeadline(t) }
func (g *guestFrameConn) SetReadDeadline(t time.Time) error {
	g.deadlineMu.Lock()
	defer g.deadlineMu.Unlock()
	if g.deadlineTimer != nil {
		g.deadlineTimer.Stop()
		g.deadlineTimer = nil
	}
	g.readDeadline = t
	if !t.IsZero() {
		g.deadlineTimer = time.NewTimer(time.Until(t))
	}
	return nil
}
func (g *guestFrameConn) SetWriteDeadline(t time.Time) error { return nil }
