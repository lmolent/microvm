package egress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

func mitmClient(t *testing.T, ca *VMCA, guest net.Conn, pool *x509.CertPool) *http.Client {
	t.Helper()
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				h, _, _ := net.SplitHostPort(addr)
				tc := tls.Client(guest, &tls.Config{RootCAs: pool, ServerName: h})
				if err := tc.HandshakeContext(ctx); err != nil {
					return nil, err
				}
				return tc, nil
			},
		},
		Timeout: 10 * time.Second,
	}
}

func TestGuestFrameConnWriteReturnsLenAndQueues(t *testing.T) {
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	defer brokerEnd.Close()
	b := &Broker{conn: brokerEnd, conns: map[connKey]*guestConn{}}
	c := &guestConn{key: connKey{guestPort: 40000, destIP: "127.0.0.1", destPort: 443}, destIP: net.ParseIP("127.0.0.1").To4()}
	c.serverSeq.Store(1001)
	c.guestWin = 1 << 20
	gc := &guestFrameConn{b: b, c: c, in: make(chan []byte, 1)}
	done := make(chan struct{})
	go func() {
		var prefix [4]byte
		_, _ = io.ReadFull(guest, prefix[:])
		buf := make([]byte, binary.BigEndian.Uint32(prefix[:]))
		_, _ = io.ReadFull(guest, buf)
		close(done)
	}()
	n, err := gc.Write([]byte("hello world"))
	if err != nil || n != len("hello world") {
		t.Fatalf("Write = %d, %v, want %d, nil", n, err, len("hello world"))
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("queued frame never arrived")
	}
	if err := gc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := gc.Write([]byte("x")); err == nil {
		t.Fatal("Write after Close should error")
	}
}

func TestHandleMITMLargeResponseOverPipe(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("A", 200*1024)))
	}))
	defer upstream.Close()
	ca, _ := NewVMCA()
	upPool := x509.NewCertPool()
	upPool.AddCert(upstream.Certificate())
	b := &Broker{policy: mustPolicy(t, nil, nil), fakeIP: NewFakeIPAllocator(), checkIP: func(net.IP) error { return nil }, ca: ca, upstreamTLS: &tls.Config{RootCAs: upPool, MinVersion: tls.VersionTLS12}, upstreamPort: upstream.Listener.Addr().(*net.TCPAddr).Port}
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	go b.handleMITM(brokerEnd, "127.0.0.1", 443, false)
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	client := mitmClient(t, ca, guest, pool)
	resp, err := client.Get(upstream.URL + "/big")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || len(body) != 200*1024 {
		t.Fatalf("large response = %d bytes, err=%v, want 204800", len(body), err)
	}
}

func TestHandleMITMCrossHostLeakBlocked(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer upstream.Close()
	ca, _ := NewVMCA()
	upPool := x509.NewCertPool()
	upPool.AddCert(upstream.Certificate())
	host := "127.0.0.1"
	b := &Broker{policy: mustPolicy(t, []string{host}, nil), fakeIP: NewFakeIPAllocator(), checkIP: func(net.IP) error { return nil }, ca: ca, upstreamTLS: &tls.Config{RootCAs: upPool, MinVersion: tls.VersionTLS12}, upstreamPort: upstream.Listener.Addr().(*net.TCPAddr).Port,
		secrets: []SecretBinding{
			{Name: "A", Hosts: []string{host}, Placeholder: "ph_A", Value: "realA"},
			{Name: "B", Hosts: []string{"other.example"}, Placeholder: "ph_B", Value: "realB"},
		}}
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	go b.handleMITM(brokerEnd, host, 443, false)
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	client := mitmClient(t, ca, guest, pool)
	req, _ := http.NewRequest("GET", upstream.URL+"/", nil)
	req.Header.Set("Authorization", "Bearer ph_B")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-host leak status = %d, want 403", resp.StatusCode)
	}
}

func TestHandleMITMOAuthOnlyHost(t *testing.T) {
	var gotAuth string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok-123","expires_in":3600}`))
	}))
	defer tokenSrv.Close()
	ca, _ := NewVMCA()
	upPool := x509.NewCertPool()
	upPool.AddCert(upstream.Certificate())
	host := "127.0.0.1"
	b := &Broker{policy: mustPolicy(t, []string{host}, nil), fakeIP: NewFakeIPAllocator(), checkIP: func(net.IP) error { return nil }, ca: ca, upstreamTLS: &tls.Config{RootCAs: upPool, MinVersion: tls.VersionTLS12}, upstreamPort: upstream.Listener.Addr().(*net.TCPAddr).Port,
		oauth: NewOAuthStore([]OAuthBinding{{Name: "agy", TokenURL: tokenSrv.URL, APIHosts: []string{host}, Placeholder: "oauth_ph"}})}
	// No secrets at all: oauth-only host must still MITM.
	if !b.hasMITMBindings(host, 443) {
		t.Fatal("oauth-only host not recognised as MITM binding")
	}
	if b.hasMITMBindings(host, 22) {
		t.Fatal("oauth binding matched port 22")
	}
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	go b.handleMITM(brokerEnd, host, 443, false)
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	client := mitmClient(t, ca, guest, pool)
	req, _ := http.NewRequest("GET", upstream.URL+"/", nil)
	req.Header.Set("Authorization", "Bearer oauth_ph")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotAuth != "Bearer tok-123" {
		t.Fatalf("upstream Authorization = %q, want oauth token", gotAuth)
	}
}

func TestHandleMITMHTTP2(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("h2-ok")) }))
	defer upstream.Close()
	ca, _ := NewVMCA()
	upPool := x509.NewCertPool()
	upPool.AddCert(upstream.Certificate())
	b := &Broker{policy: mustPolicy(t, nil, nil), fakeIP: NewFakeIPAllocator(), checkIP: func(net.IP) error { return nil }, ca: ca, upstreamTLS: &tls.Config{RootCAs: upPool, MinVersion: tls.VersionTLS12}, upstreamPort: upstream.Listener.Addr().(*net.TCPAddr).Port}
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	go b.handleMITM(brokerEnd, "127.0.0.1", 443, false)
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	tr := &http2.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
			tc := tls.Client(guest, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", NextProtos: []string{"h2"}})
			if err := tc.HandshakeContext(ctx); err != nil {
				return nil, err
			}
			return tc, nil
		},
	}
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	resp, err := client.Get(upstream.URL + "/")
	if err != nil {
		t.Fatalf("h2 client: %v", err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("ProtoMajor = %d, want 2", resp.ProtoMajor)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "h2-ok" {
		t.Fatalf("body = %q", body)
	}
}
