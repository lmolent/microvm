package egress

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func netPool(up *httptest.Server) *tls.Config {
	p := x509.NewCertPool()
	p.AddCert(up.Certificate())
	return &tls.Config{RootCAs: p, MinVersion: tls.VersionTLS12}
}
func caPool(ca *VMCA) *tls.Config {
	p := x509.NewCertPool()
	p.AddCert(ca.cert)
	return &tls.Config{RootCAs: p}
}
func dialGuest(guest net.Conn, pool *tls.Config) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		h, _, _ := net.SplitHostPort(addr)
		tc := tls.Client(guest, &tls.Config{RootCAs: pool.RootCAs, ServerName: h})
		return tc, tc.HandshakeContext(ctx)
	}
}

func TestHTTPDenyBlockAndSinkhole(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("upstream")) }))
	defer upstream.Close()
	ca, _ := NewVMCA()
	upPool := netPool(upstream)
	b := &Broker{policy: &Policy{HTTPDeny: []HTTPDenyRule{
		{Host: "127.0.0.1", Path: "*recordTrajectoryAnalytics*", Action: "block"},
		{Host: "127.0.0.1", Path: "/telemetry", Action: "sinkhole"},
	}}, fakeIP: NewFakeIPAllocator(), checkIP: func(net.IP) error { return nil }, ca: ca, upstreamTLS: upPool, upstreamPort: upstream.Listener.Addr().(*net.TCPAddr).Port}
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	go b.handleMITM(brokerEnd, "127.0.0.1", 443, false)
	pool := caPool(ca)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: pool, DialTLSContext: dialGuest(guest, pool)}, Timeout: 5 * time.Second}
	for _, tc := range []struct {
		path, wantBody string
		wantStatus     int
	}{
		{"/v1/recordTrajectoryAnalytics", "path denied by egress_http_deny\n", 403},
		{"/telemetry", "{}", 200},
		{"/v1/models", "upstream", 200},
	} {
		resp, err := client.Get(upstream.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.wantStatus || string(body) != tc.wantBody {
			t.Fatalf("%s = %d %q, want %d %q", tc.path, resp.StatusCode, body, tc.wantStatus, tc.wantBody)
		}
	}
}

func TestDLPBodyQueryAndGzipLeaksBlocked(t *testing.T) {
	makeClient := func(t *testing.T) (*http.Client, *httptest.Server) {
		upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("upstream")) }))
		t.Cleanup(upstream.Close)
		ca, _ := NewVMCA()
		b := &Broker{policy: &Policy{}, fakeIP: NewFakeIPAllocator(), checkIP: func(net.IP) error { return nil }, ca: ca, upstreamTLS: netPool(upstream), upstreamPort: upstream.Listener.Addr().(*net.TCPAddr).Port,
			secrets: []SecretBinding{
				{Name: "A", Hosts: []string{"127.0.0.1"}, Placeholder: "ph_A", Value: "realA"},
				{Name: "B", Hosts: []string{"other.example"}, Placeholder: "ph_B", Value: "realB"},
			},
			dlp: []DLPValue{{Name: "DB_PASS", Value: "hunter2-secret"}}}
		guest, brokerEnd := net.Pipe()
		t.Cleanup(func() { guest.Close() })
		go b.handleMITM(brokerEnd, "127.0.0.1", 443, false)
		pool := caPool(ca)
		return &http.Client{Transport: &http.Transport{TLSClientConfig: pool, DialTLSContext: dialGuest(guest, pool)}, Timeout: 5 * time.Second}, upstream
	}
	client, upstream := makeClient(t)
	req, _ := http.NewRequest("POST", upstream.URL+"/", strings.NewReader(`{"pw":"hunter2-secret"}`))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("dlp body status=%d want 403", resp.StatusCode)
	}
	client, upstream = makeClient(t)
	resp, err = client.Get(upstream.URL + "/?x=ph_B")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("placeholder query status=%d want 403", resp.StatusCode)
	}
	client, upstream = makeClient(t)
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, _ = gw.Write([]byte(`{"pw":"hunter2-secret"}`))
	_ = gw.Close()
	req, _ = http.NewRequest("POST", upstream.URL+"/", bytes.NewReader(gz.Bytes()))
	req.Header.Set("Content-Encoding", "gzip")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("gzip DLP status=%d want 403", resp.StatusCode)
	}
	client, upstream = makeClient(t)
	resp, err = client.Post(upstream.URL+"/", "application/json", strings.NewReader(`{"ok":1}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("clean status=%d", resp.StatusCode)
	}
}

func TestGlobMatch(t *testing.T) {
	if !globMatch("*recordTrajectoryAnalytics*", "/v1/recordTrajectoryAnalytics") || globMatch("/a/*", "/b/c") || !globMatch("/a/*", "/a/b/c") {
		t.Fatal("globMatch wrong")
	}
}
