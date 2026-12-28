package layer

import (
	"strings"
	"testing"
)

func TestBuiltinVPNLayer(t *testing.T) {
	for _, kind := range []string{"wg", "tailscale", "openconnect"} {
		spec, ok := BuiltinVPNLayer(kind)
		if !ok {
			t.Fatalf("BuiltinVPNLayer(%q): not found", kind)
		}
		if len(spec.Packages) == 0 && spec.Run == "" {
			t.Fatalf("BuiltinVPNLayer(%q): empty recipe", kind)
		}
	}
	if _, ok := BuiltinVPNLayer("none"); ok {
		t.Fatal("BuiltinVPNLayer(none) should not exist")
	}
	if _, ok := BuiltinVPNLayer("bogus"); ok {
		t.Fatal("BuiltinVPNLayer(bogus) should not exist")
	}
	// same kind on different parents must hash differently (Merkle rooting)
	spec, _ := BuiltinVPNLayer("wg")
	if Hash(spec, "parent-a") == Hash(spec, "parent-b") {
		t.Fatal("VPN layer hash must depend on the parent hash")
	}
	// and deterministically on the same parent
	if Hash(spec, "parent-a") != Hash(spec, "parent-a") {
		t.Fatal("VPN layer hash must be deterministic")
	}
}

func TestHashPackagesOrderAndDuplicates(t *testing.T) {
	a := Hash(Spec{Packages: []string{"git", "jq"}}, "parent")
	b := Hash(Spec{Packages: []string{"jq", "git", "git"}}, "parent")
	if a != b {
		t.Fatalf("package order/duplicates changed hash: %s != %s", a, b)
	}
	if c := Hash(Spec{Packages: []string{"git"}}, "parent"); c == a {
		t.Fatal("different package set hashed identically")
	}
}

func TestBuildScriptQuotesInterpolatedValues(t *testing.T) {
	s, err := buildScript("x", Spec{
		Packages: []string{"git; rm -rf /", "jq"},
		Mise:     map[string]string{"node": "22\"; evil", "opencode": "latest"},
		Env:      map[string]string{"FOO": "a'b;$(id)"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`microvm-pkg 'git; rm -rf /' 'jq'`,
		`mise install 'node@22"; evil' 'opencode@latest'`,
		`export FOO='a'\''b;$(id)'`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("script missing quoted %q:\n%s", want, s)
		}
	}
	// TOML value must be escaped (\"), not interpolated raw into the
	// double-quoted string where `";` would close it and inject.
	if !strings.Contains(s, `node = "22\"; evil"`) {
		t.Fatalf("mise conf line must TOML-escape the version:\n%s", s)
	}
	if strings.Contains(s, `node = "22"; evil"`) {
		t.Fatalf("mise conf line interpolated version unescaped:\n%s", s)
	}
	if _, err := buildScript("x", Spec{Env: map[string]string{"X;Y": "1"}}); err == nil {
		t.Fatal("expected error for invalid env key")
	}
}

func TestVPNLayerNames(t *testing.T) {
	// StackVPN names artifacts vpn-<kind>-<hash12>.qcow2 under the layers dir.
	for _, kind := range []string{"wg", "tailscale", "openconnect"} {
		p := CachePath("vpn-"+kind, "0123456789abcdef")
		if len(p) == 0 {
			t.Fatalf("CachePath for vpn-%s empty", kind)
		}
	}
}
