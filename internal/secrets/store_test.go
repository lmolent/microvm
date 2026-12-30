package secrets

import (
	"reflect"
	"testing"
)

func TestParseKeyringUsername(t *testing.T) {
	cases := []struct {
		in   string
		want Scope
		name string
		ok   bool
	}{
		{"global:TOKEN", Scope{}, "TOKEN", true},
		{"global:A:B", Scope{}, "A:B", true},
		{"vm:akv:TOKEN", Scope{Kind: "vm", Name: "akv"}, "TOKEN", true},
		{"vm:akv:MY:TOKEN", Scope{Kind: "vm", Name: "akv"}, "MY:TOKEN", true},
		{"group:dev:K", Scope{Kind: "group", Name: "dev"}, "K", true},
		{"global:", Scope{}, "", false},
		{"vm:akv:", Scope{}, "", false},
		{"garbage", Scope{}, "", false},
	}
	for _, c := range cases {
		sc, name, ok := parseKeyringUsername(c.in)
		if sc != c.want || name != c.name || ok != c.ok {
			t.Errorf("parseKeyringUsername(%q) = (%+v, %q, %v), want (%+v, %q, %v)", c.in, sc, name, ok, c.want, c.name, c.ok)
		}
	}
	// Round-trip through keyringUsername for colon-containing names.
	for _, sc := range []Scope{{}, {Kind: "vm", Name: "akv"}} {
		got, name, ok := parseKeyringUsername(keyringUsername(sc, "A:B"))
		if !ok || name != "A:B" || got != sc {
			t.Errorf("round-trip %+v = (%+v, %q, %v)", sc, got, name, ok)
		}
	}
}

func TestParseScope(t *testing.T) {
	if _, err := ParseScope("akv", "dev"); err == nil {
		t.Fatal("expected error for --vm and --group together")
	}
	if sc, err := ParseScope("akv", ""); err != nil || sc != (Scope{Kind: "vm", Name: "akv"}) {
		t.Fatalf("ParseScope(vm) = %+v, %v", sc, err)
	}
	if _, err := ParseScope("", ""); err != nil {
		t.Fatalf("ParseScope() = %v, want nil", err)
	}
}

func TestStoreRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/microvm-test-bus")
	if err := Set(Scope{}, "MY_TOKEN", "s3cr3t\n"); err != nil {
		t.Fatal(err)
	}
	if v, ok := Get(Scope{}, "MY_TOKEN"); !ok || v != "s3cr3t" {
		t.Fatalf("Get = %q, %v", v, ok)
	}
	if names, _ := List(); !reflect.DeepEqual(names, []string{"global MY_TOKEN"}) {
		t.Fatalf("List = %v", names)
	}
	if _, ok := Get(Scope{}, "UNSET"); ok {
		t.Fatal("expected miss for UNSET")
	}
	if err := Set(Scope{}, "../escape", "x"); err == nil {
		t.Fatal("expected error for path-traversal secret name")
	}
}

func TestStoreScopes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/microvm-test-bus")
	vmSc := Scope{Kind: "vm", Name: "akv"}
	grpSc := Scope{Kind: "group", Name: "dev"}
	if err := Set(Scope{}, "K", "global-val"); err != nil {
		t.Fatal(err)
	}
	if err := Set(grpSc, "K", "group-val"); err != nil {
		t.Fatal(err)
	}
	if err := Set(vmSc, "K", "vm-val"); err != nil {
		t.Fatal(err)
	}
	if err := Set(vmSc, "ONLY_VM", "x"); err != nil {
		t.Fatal(err)
	}
	// precedence: vm > group > global
	if v, sc, ok := Lookup("K", []Scope{vmSc, grpSc, {}}); !ok || v != "vm-val" || sc != vmSc {
		t.Fatalf("Lookup with vm = %q %+v, %v", v, sc, ok)
	}
	if v, _, ok := Lookup("K", []Scope{grpSc, {}}); !ok || v != "group-val" {
		t.Fatalf("Lookup without vm = %q, %v", v, ok)
	}
	if v, _, ok := Lookup("K", []Scope{{}}); !ok || v != "global-val" {
		t.Fatalf("global Lookup = %q, %v", v, ok)
	}
	if _, _, ok := Lookup("ONLY_VM", []Scope{{}}); ok {
		t.Fatal("vm-scoped secret must not leak into global lookup")
	}
	if names, _ := List(); !reflect.DeepEqual(names, []string{"global K", "group:dev K", "vm:akv K", "vm:akv ONLY_VM"}) {
		t.Fatalf("List = %v", names)
	}
	if err := Set(Scope{Kind: "vm", Name: "../evil"}, "K", "x"); err == nil {
		t.Fatal("expected error for path-traversal scope name")
	}
	// Delete removes the file-store copy.
	if err := Delete(Scope{}, "K"); err != nil {
		t.Fatal(err)
	}
	if _, ok := Get(Scope{}, "K"); ok {
		t.Fatal("deleted secret still readable")
	}
	if err := Delete(Scope{}, "K"); err == nil {
		t.Fatal("expected error deleting a missing secret")
	}
}
