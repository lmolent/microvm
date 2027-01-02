package egress

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"microvm/internal/gateway"
)

func TestVMCALeafVerifies(t *testing.T) {
	ca, err := NewVMCA()
	if err != nil {
		t.Fatal(err)
	}
	pair, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "api.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "api.example.com"}); err != nil {
		t.Fatalf("leaf does not verify against CA: %v", err)
	}
	if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != "api.example.com" {
		t.Fatalf("leaf DNSNames = %v", leaf.DNSNames)
	}
}

func TestSubstituteHeadersAndLeak(t *testing.T) {
	bindings := []SecretBinding{
		{Name: "OPENAI_API_KEY", Hosts: []string{"api.openai.com"}, Placeholder: "sk-microvm_ph_abc", Value: "sk-real"},
		{Name: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}, Placeholder: "ghp_microvm_ph_def", Value: "ghp_real"},
	}
	req := httptest.NewRequest("GET", "https://api.openai.com/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-microvm_ph_abc")
	if !SubstituteHeaders(req, "api.openai.com", 443, bindings) {
		t.Fatal("bound substitution reported leak")
	}
	if req.Header.Get("Authorization") != "Bearer sk-real" {
		t.Fatalf("Authorization = %q, want substituted", req.Header.Get("Authorization"))
	}
	// Placeholder for a different host in the request = leak.
	req2 := httptest.NewRequest("GET", "https://api.openai.com/v1/models", nil)
	req2.Header.Set("Authorization", "Bearer ghp_microvm_ph_def")
	if SubstituteHeaders(req2, "api.openai.com", 443, bindings) {
		t.Fatal("leak to unbound host not detected")
	}
}

func TestPlaceholderPipeRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	bindings := []SecretBinding{{
		Name: "K", Hosts: []string{"api.example.com"}, Prefix: "sk_",
		Placeholder: "sk_microvm_ph_00", Value: "secret",
	}}
	if err := WriteSecretPipe(&buf, bindings); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSecretPipe(bytes.NewReader(buf.Bytes()))
	if err != nil || len(got) != 1 || got[0].Value != "secret" || got[0].Placeholder != "sk_microvm_ph_00" {
		t.Fatalf("pipe round-trip = %+v, %v", got, err)
	}
	ph, err := GeneratePlaceholder("sk_")
	if err != nil || !strings.HasPrefix(ph, "sk_microvm_ph_") || len(ph) != len("sk_microvm_ph_")+32 {
		t.Fatalf("placeholder = %q, %v", ph, err)
	}
}

func TestHandleMITMViaGateway(t *testing.T) {
	// Upstream TLS server behind a mock gateway SOCKS5 proxy: a route
	// for 127.0.0.0/8 must steer the MITM upstream dial through it.
	var gotAuth string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	upstreamHost := strings.TrimPrefix(upstream.URL, "https://")
	host := strings.Split(upstreamHost, ":")[0]
	upPort := upstream.Listener.Addr().(*net.TCPAddr).Port

	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()
	go func() { _ = (&gateway.Server{ListenAddr: proxyLn.Addr().String()}).Serve(proxyLn) }()

	ca, err := NewVMCA()
	if err != nil {
		t.Fatal(err)
	}
	upPool := x509.NewCertPool()
	upPool.AddCert(upstream.Certificate())
	rt, err := ParseRoutes([]struct {
		Match string
		Via   string
	}{{Match: "127.0.0.0/8", Via: "headscale:gw-test"}})
	if err != nil {
		t.Fatal(err)
	}
	p := mustPolicy(t, nil, nil)
	p.Routes = rt.Routes
	b := &Broker{
		policy:       p,
		fakeIP:       NewFakeIPAllocator(),
		audit:        nil,
		checkIP:      func(net.IP) error { return nil },
		ca:           ca,
		upstreamTLS:  &tls.Config{RootCAs: upPool, MinVersion: tls.VersionTLS12},
		upstreamPort: upPort,
		viaDialers: map[string]*TsnetClient{
			"gw-test": newViaDialerForTest(proxyLn.Addr().String()),
		},
		secrets: []SecretBinding{{
			Name: "K", Hosts: []string{host}, Placeholder: "microvm_ph_test", Value: "real-secret",
		}},
	}
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	go b.handleMITM(brokerEnd, host, 443, false)

	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	client := &http.Client{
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
		Timeout: 5 * time.Second,
	}
	req, _ := http.NewRequest("GET", "https://"+upstreamHost+"/v1", nil)
	req.Header.Set("Authorization", "Bearer microvm_ph_test")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("MITM via gateway client: %v", err)
	}
	defer resp.Body.Close()
	if gotAuth != "Bearer real-secret" {
		t.Fatalf("upstream Authorization = %q, want substituted real secret", gotAuth)
	}
}

func TestHandleMITMSubstitutesAndForwards(t *testing.T) {
	var gotAuth string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	upstreamHost := strings.TrimPrefix(upstream.URL, "https://")
	host := strings.Split(upstreamHost, ":")[0]

	ca, err := NewVMCA()
	if err != nil {
		t.Fatal(err)
	}
	// Point the guest at the CA: trust it in the client config below.
	// The upstream httptest server is self-signed: trust it via the hook.
	upPool := x509.NewCertPool()
	upPool.AddCert(upstream.Certificate())
	b := &Broker{
		policy:       mustPolicy(t, []string{host}, nil),
		fakeIP:       NewFakeIPAllocator(),
		audit:        nil,
		checkIP:      func(net.IP) error { return nil }, // dialRouted falls back to dialUpstream, which checks IP
		ca:           ca,
		upstreamTLS:  &tls.Config{RootCAs: upPool, MinVersion: tls.VersionTLS12},
		upstreamPort: int(upstream.Listener.Addr().(*net.TCPAddr).Port),
		secrets: []SecretBinding{{
			Name: "K", Hosts: []string{host}, Placeholder: "microvm_ph_test", Value: "real-secret",
		}},
	}
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	go b.handleMITM(brokerEnd, host, 443, false)

	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, _, _ := net.SplitHostPort(addr)
				tc := tls.Client(guest, &tls.Config{RootCAs: pool, ServerName: host})
				if err := tc.HandshakeContext(ctx); err != nil {
					return nil, err
				}
				return tc, nil
			},
		},
		Timeout: 5 * time.Second,
	}
	req, _ := http.NewRequest("GET", "https://"+upstreamHost+"/v1", nil)
	req.Header.Set("Authorization", "Bearer microvm_ph_test")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("MITM client: %v", err)
	}
	defer resp.Body.Close()
	if gotAuth != "Bearer real-secret" {
		t.Fatalf("upstream Authorization = %q, want substituted real secret", gotAuth)
	}
}
