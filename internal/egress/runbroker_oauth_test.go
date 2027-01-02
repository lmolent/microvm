package egress

import (
	"net"
	"testing"
)

func TestNewBrokerWiresOAuth(t *testing.T) {
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	defer brokerEnd.Close()
	dir := t.TempDir()
	b, err := newBroker(brokerEnd, Policy{VM: "testvm", Mode: "balanced"}, dir, BrokerOpts{
		OAuth: []OAuthBinding{{Name: "agy", TokenURL: "https://example.invalid/token", APIHosts: []string{"api.example.com"}, Placeholder: "ph"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.audit.Close()
	if b.oauth == nil {
		t.Fatal("RunBroker wiring: b.oauth is nil with opts.OAuth set")
	}
	if got := b.oauth.BindingsForHost("api.example.com", 443); len(got) != 1 {
		t.Fatalf("oauth BindingsForHost = %v, want 1", got)
	}
	if !b.hasMITMBindings("api.example.com", 443) {
		t.Fatal("oauth-only host:443 should be MITM")
	}
	if b.hasMITMBindings("api.example.com", 22) {
		t.Fatal("oauth binding should not match port 22")
	}
	// No secrets: still MITM via OAuth.
	if len(b.secrets) != 0 {
		t.Fatal("unexpected secrets")
	}
}
