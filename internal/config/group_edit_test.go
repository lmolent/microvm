package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func strPtrTest(s string) *string { return &s }
func boolPtrTest(b bool) *bool    { return &b }

func TestEditGroupCreatesFileAndGroupsKey(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nested", "config.yaml")
	if err := EditGroup(p, "zakaznik1", GroupPatch{
		LoginServer:  strPtrTest("http://192.168.2.155:8080"),
		AcceptRoutes: boolPtrTest(true),
		Egress:       strPtrTest("open"),
	}); err != nil {
		t.Fatal(err)
	}
	f, err := loadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	g, ok := f.Groups["zakaznik1"]
	if !ok {
		t.Fatalf("group not created: %+v", f.Groups)
	}
	if g.VPN == nil || g.VPN.Tailscale == nil || g.VPN.Tailscale.LoginServer != "http://192.168.2.155:8080" {
		t.Fatalf("tailscale login_server wrong: %+v", g.VPN)
	}
	if g.VPN.Tailscale.AcceptRoutes == nil || !*g.VPN.Tailscale.AcceptRoutes {
		t.Fatalf("accept_routes wrong: %+v", g.VPN.Tailscale)
	}
	if g.Egress == nil || *g.Egress != "open" {
		t.Fatalf("egress = %v, want open", g.Egress)
	}
}

func TestEditGroupPreservesCommentsAndOtherSections(t *testing.T) {
	p := writeConfig(t, "config.yaml", `# host-wide defaults, do not lose me
defaults:
  base: debian
vms:
  work:
    use: []
`)
	if err := EditGroup(p, "zakaznik1", GroupPatch{Egress: strPtrTest("open")}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# host-wide defaults, do not lose me", "defaults:\n  base: debian", "vms:\n  work:\n    use: []"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("file lost %q after edit:\n%s", want, raw)
		}
	}
	f, err := loadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.Groups["zakaznik1"]; !ok {
		t.Fatalf("group missing: %+v", f.Groups)
	}
}

func TestEditGroupUpsertPreservesHandEdits(t *testing.T) {
	p := writeConfig(t, "config.yaml", `
groups:
  zakaznik1:
    cpus: 4
    vpn:
      tailscale:
        login_server: http://old.example:8080
`)
	if err := EditGroup(p, "zakaznik1", GroupPatch{Egress: strPtrTest("open")}); err != nil {
		t.Fatal(err)
	}
	f, err := loadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	g := f.Groups["zakaznik1"]
	if g.CPUs == nil || *g.CPUs != 4 {
		t.Fatalf("hand-edited cpus lost: %v", g.CPUs)
	}
	if g.VPN.Tailscale.LoginServer != "http://old.example:8080" {
		t.Fatalf("login_server lost: %+v", g.VPN.Tailscale)
	}
	if g.Egress == nil || *g.Egress != "open" {
		t.Fatalf("egress not updated: %v", g.Egress)
	}
}

func TestEditGroupVia(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := EditGroup(p, "corp", GroupPatch{
		Via:    strPtrTest("headscale:gw-1"),
		Egress: strPtrTest("balanced"),
	}); err != nil {
		t.Fatal(err)
	}
	f, err := loadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	g := f.Groups["corp"]
	if g.Via == nil || *g.Via != "headscale:gw-1" {
		t.Fatalf("via = %v, want headscale:gw-1", g.Via)
	}
	if g.Egress == nil || *g.Egress != "balanced" {
		t.Fatalf("egress = %v, want balanced", g.Egress)
	}
}

func TestEditGroupRejectsInvalidCombos(t *testing.T) {
	p := writeConfig(t, "config.yaml", "vms:\n  x: {}\n")
	before, _ := os.ReadFile(p)
	cases := []GroupPatch{
		{Via: strPtrTest("headscale:gw-1"), LoginServer: strPtrTest("https://ts.example")},
		{Via: strPtrTest("headscale:gw-1"), AcceptRoutes: boolPtrTest(true)},
		{Via: strPtrTest("headscale:gw-1"), Egress: strPtrTest("open")},
		{Egress: strPtrTest("bogus")},
		{},
	}
	for i, patch := range cases {
		if err := EditGroup(p, "bad", patch); err == nil {
			t.Fatalf("case %d: expected error, got nil", i)
		}
		after, _ := os.ReadFile(p)
		if string(after) != string(before) {
			t.Fatalf("case %d: file modified on rejected edit:\n%s", i, after)
		}
	}
}

func TestEditGroupMergedStateConflicts(t *testing.T) {
	// Upserting against an existing group must validate the merged
	// state, not just the flags in this invocation.
	tsGroup := `
groups:
  g:
    vpn:
      tailscale:
        login_server: http://old.example:8080
`
	viaGroup := `
groups:
  g:
    egress: balanced
    via: headscale:gw-1
`
	openGroup := `
groups:
  g:
    egress: open
`
	cases := []struct {
		name  string
		start string
		patch GroupPatch
	}{
		{"via onto tailscale group", tsGroup, GroupPatch{Via: strPtrTest("headscale:gw-1")}},
		{"login-server onto via group", viaGroup, GroupPatch{LoginServer: strPtrTest("https://ts.example")}},
		{"egress open onto via group", viaGroup, GroupPatch{Egress: strPtrTest("open")}},
		{"via onto egress-open group", openGroup, GroupPatch{Via: strPtrTest("headscale:gw-1")}},
		{"egress deny onto tailscale group", tsGroup, GroupPatch{Egress: strPtrTest("deny")}},
	}
	for _, tc := range cases {
		p := writeConfig(t, "config.yaml", tc.start)
		before, _ := os.ReadFile(p)
		if err := EditGroup(p, "g", tc.patch); err == nil {
			t.Fatalf("%s: expected error, got nil", tc.name)
		}
		after, _ := os.ReadFile(p)
		if string(after) != string(before) {
			t.Fatalf("%s: file modified on rejected edit:\n%s", tc.name, after)
		}
	}
	// Compatible upserts still work: egress open onto a tailscale
	// group, and via onto a group with no network state.
	p := writeConfig(t, "config.yaml", tsGroup)
	if err := EditGroup(p, "g", GroupPatch{Egress: strPtrTest("open")}); err != nil {
		t.Fatalf("egress open onto tailscale group: %v", err)
	}
	p = writeConfig(t, "config.yaml", "vms:\n  x: {}\n")
	if err := EditGroup(p, "g", GroupPatch{Via: strPtrTest("headscale:gw-1")}); err != nil {
		t.Fatalf("via onto fresh group: %v", err)
	}
}

func TestEditGroupRejectsNonMappingRoot(t *testing.T) {
	for _, start := range []string{"null\n", "just a string\n", "- one\n- two\n"} {
		p := writeConfig(t, "config.yaml", start)
		before, _ := os.ReadFile(p)
		if err := EditGroup(p, "g", GroupPatch{Egress: strPtrTest("open")}); err == nil {
			t.Fatalf("start %q: expected error, got nil", start)
		}
		after, _ := os.ReadFile(p)
		if string(after) != string(before) {
			t.Fatalf("start %q: file modified on rejected edit", start)
		}
	}
}

func TestRemoveGroupAndEmptyGroupsKey(t *testing.T) {
	p := writeConfig(t, "config.yaml", `
groups:
  one:
    egress: open
  two:
    egress: open
`)
	if err := RemoveGroup(p, "one"); err != nil {
		t.Fatal(err)
	}
	f, err := loadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.Groups["one"]; ok || len(f.Groups) != 1 {
		t.Fatalf("after removing one: %+v", f.Groups)
	}
	if err := RemoveGroup(p, "two"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if strings.Contains(string(raw), "groups:") {
		t.Fatalf("groups: key should be gone after last removal:\n%s", raw)
	}
	err = RemoveGroup(p, "two")
	if err == nil {
		t.Fatal("removing unknown group must error")
	}
	if !strings.Contains(err.Error(), "two") {
		t.Fatalf("error should name the missing group: %v", err)
	}
}

func TestRemoveGroupUnknownListsAvailable(t *testing.T) {
	p := writeConfig(t, "config.yaml", `
groups:
  alpha:
    egress: open
  beta:
    egress: open
`)
	err := RemoveGroup(p, "nosuch")
	if err == nil {
		t.Fatal("expected error for unknown group")
	}
	if !strings.Contains(err.Error(), "alpha") || !strings.Contains(err.Error(), "beta") {
		t.Fatalf("error should list available groups: %v", err)
	}
}
