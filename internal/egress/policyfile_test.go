package egress

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPolicyFileRoundTrip(t *testing.T) {
	pol := mustPolicy(t, []string{"api.example.com", "10.1.0.0/24:5432"}, []string{"evil.example.com"})
	pol.VM = "devbox"
	pol.Mode = "deny"
	pol.UDP = true
	pol.UDPAllow, _ = parseRules([]string{"ntp.example.com:123"})
	pol.Forwards = []Forward{{Host: 2222, Guest: 22, Proto: "tcp"}}

	dir := t.TempDir()
	if err := WritePolicyFile(dir, *pol); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "policy.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("policy.json mode = %v, %v (want 0600)", fi, err)
	}
	got, err := LoadPolicyFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.VM != "devbox" || got.Mode != "deny" || !got.UDP {
		t.Fatalf("round-trip header = %+v", got)
	}
	if len(got.Allow) != 2 || len(got.Deny) != 1 || len(got.UDPAllow) != 1 || len(got.Forwards) != 1 {
		t.Fatalf("round-trip rules = %+v", got)
	}
	if !got.Allowed("api.example.com", 443) || got.Allowed("evil.example.com", 443) || !got.Allowed("10.1.0.5", 5432) {
		t.Fatal("round-tripped policy matching wrong")
	}
}
