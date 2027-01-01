package config

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMergeGroupProfileVPNPerKind(t *testing.T) {
	// defaults set wg only; the group sets tailscale only. Both
	// kinds must survive, and the group's login_server must not
	// wipe the defaults' wg.
	global := writeConfig(t, "config.yaml", `
defaults:
  vpn:
    wg:
      vpn_conf: ~/wg0.conf
groups:
  zakaznik1:
    egress: open
    vpn:
      tailscale:
        login_server: http://192.168.2.155:8080
vms:
  work:
    group: zakaznik1
`)
	l := loadLoaded(t, global)
	vm, err := l.Merge("work")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(vm.VPN, "wg") || vm.VpnConf != "~/wg0.conf" {
		t.Fatalf("wg kind lost in group merge: VPN=%v VpnConf=%q", vm.VPN, vm.VpnConf)
	}
	if vm.Tailscale == nil || vm.Tailscale.LoginServer != "http://192.168.2.155:8080" {
		t.Fatalf("tailscale kind missing from group merge: %+v", vm.Tailscale)
	}
	if vm.Egress != "open" {
		t.Fatalf("Egress = %q, want open (from group)", vm.Egress)
	}
}

func TestMergeGroupProfileFieldWiseTailscale(t *testing.T) {
	// defaults set tailscale.login_server; the group sets only
	// accept_routes. Both must survive (field-wise, not replace).
	global := writeConfig(t, "config.yaml", `
defaults:
  vpn:
    tailscale:
      login_server: http://global.example:8080
groups:
  zakaznik1:
    vpn:
      tailscale:
        accept_routes: true
vms:
  work:
    group: zakaznik1
    use: []
`)
	l := loadLoaded(t, global)
	vm, err := l.Merge("work")
	if err != nil {
		t.Fatal(err)
	}
	if vm.Tailscale == nil || vm.Tailscale.LoginServer != "http://global.example:8080" {
		t.Fatalf("defaults login_server lost: %+v", vm.Tailscale)
	}
	if vm.Tailscale.AcceptRoutes == nil || !*vm.Tailscale.AcceptRoutes {
		t.Fatalf("group accept_routes lost: %+v", vm.Tailscale)
	}
}

func TestMergeGroupProfileVMOverridesGroup(t *testing.T) {
	// The VM spec itself overrides the group profile.
	global := writeConfig(t, "config.yaml", `
groups:
  zakaznik1:
    cpus: 2
    egress: open
vms:
  work:
    group: zakaznik1
    cpus: 4
`)
	l := loadLoaded(t, global)
	vm, err := l.Merge("work")
	if err != nil {
		t.Fatal(err)
	}
	if vm.CPUs != 4 {
		t.Fatalf("CPUs = %d, want 4 (VM overrides group)", vm.CPUs)
	}
	if vm.Egress != "open" {
		t.Fatalf("Egress = %q, want open (from group)", vm.Egress)
	}
}

func TestMergeUnknownGroupError(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
vms:
  work:
    group: nosuchgroup
`)
	l := loadLoaded(t, global)
	if _, err := l.Merge("work"); err == nil {
		t.Fatal("Merge with unknown group succeeded, want error")
	}
}

func TestMergeFlatGroupSelectsProfile(t *testing.T) {
	// Flat project config: top-level group: decodes into
	// Defaults.Group and must select the group profile.
	global := writeConfig(t, "config.yaml", `
groups:
  zakaznik1:
    egress: open
    vpn:
      tailscale:
        login_server: http://192.168.2.155:8080
`)
	l := loadLoaded(t, global)
	proj := writeConfig(t, "microvm.yaml", `
group: zakaznik1
vms:
  work: {}
`)
	pf, err := loadFile(proj)
	if err != nil {
		t.Fatal(err)
	}
	l.Project = pf
	vm, err := l.Merge("work")
	if err != nil {
		t.Fatal(err)
	}
	if vm.Tailscale == nil || vm.Tailscale.LoginServer != "http://192.168.2.155:8080" {
		t.Fatalf("flat group did not select profile: %+v", vm.Tailscale)
	}
}

func TestMergeVPNNoneClearsDefaults(t *testing.T) {
	// `vpn: none` on a VM must clear a VPN inherited from defaults
	// (per-kind merging must not turn an explicit none into a no-op).
	global := writeConfig(t, "config.yaml", `
defaults:
  vpn:
    wg:
      vpn_conf: ~/wg0.conf
vms:
  work:
    vpn: none
    use: []
`)
	l := loadLoaded(t, global)
	vm, err := l.Merge("work")
	if err != nil {
		t.Fatal(err)
	}
	if len(vm.VPN) != 0 || vm.VpnConf != "" {
		t.Fatalf("vpn: none did not clear defaults: VPN=%v VpnConf=%q", vm.VPN, vm.VpnConf)
	}
}

func TestMergeGroupVPNNoneClearsDefaults(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
defaults:
  vpn:
    wg:
      vpn_conf: ~/wg0.conf
groups:
  plain:
    vpn: none
vms:
  work:
    group: plain
    use: []
`)
	l := loadLoaded(t, global)
	vm, err := l.Merge("work")
	if err != nil {
		t.Fatal(err)
	}
	if len(vm.VPN) != 0 {
		t.Fatalf("group vpn: none did not clear defaults: VPN=%v", vm.VPN)
	}
}

func TestMergeOpenConnectPreservedByGroupTailscale(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
defaults:
  vpn:
    openconnect:
      protocol: anyconnect
      iface: vpn0
      server: vpn.example.com
      user: alice
groups:
  zakaznik1:
    vpn:
      tailscale:
        login_server: http://192.168.2.155:8080
vms:
  work:
    group: zakaznik1
    use: []
`)
	l := loadLoaded(t, global)
	vm, err := l.Merge("work")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(vm.VPN, "openconnect") {
		t.Fatalf("openconnect kind lost: VPN=%v", vm.VPN)
	}
	if vm.Gateway == nil || vm.Gateway.Server != "vpn.example.com" || vm.Gateway.User != "alice" {
		t.Fatalf("openconnect fields lost: %+v", vm.Gateway)
	}
	if vm.Tailscale == nil || vm.Tailscale.LoginServer != "http://192.168.2.155:8080" {
		t.Fatalf("tailscale kind missing: %+v", vm.Tailscale)
	}
}

func TestGroupBodyUnknownKeyWarned(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
groups:
  zakaznik1:
    egress: open
    bogus_key: 1
`)
	f, err := loadFile(global)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range f.Warnings {
		if strings.Contains(w, "unknown key") && strings.Contains(w, "groups.zakaznik1.bogus_key") {
			found = true
		}
	}
	if !found {
		t.Fatalf("typo inside groups: not warned: %v", f.Warnings)
	}
}

func TestDefaultGroupProjectOverGlobal(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := []struct {
		name   string
		loaded *Loaded
		want   string
	}{
		{"none", &Loaded{}, ""},
		{"global only", &Loaded{Global: &File{Defaults: Spec{Group: str("global")}}}, "global"},
		{"project only", &Loaded{Project: &File{Defaults: Spec{Group: str("personal")}}}, "personal"},
		{"project over global", &Loaded{
			Global:  &File{Defaults: Spec{Group: str("global")}},
			Project: &File{Defaults: Spec{Group: str("personal")}},
		}, "personal"},
		{"project empty does not clear global", &Loaded{
			Global:  &File{Defaults: Spec{Group: str("global")}},
			Project: &File{Defaults: Spec{Group: str("")}},
		}, "global"},
	}
	for _, tc := range cases {
		if got := DefaultGroup(tc.loaded); got != tc.want {
			t.Errorf("%s: DefaultGroup = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestAdhocGroupSurvivesLoadFromOtherDir(t *testing.T) {
	// An adhoc VM whose group was baked into spec.yaml at creation must
	// keep it when loaded from a directory with no project config
	// (the `microvm ls` / reconnect-from-anywhere case).
	home := isolateHome(t)
	writeFileAt(t, filepath.Join(home, ".config", "microvm", "config.yaml"), "groups:\n  personal:\n    egress: open\n")
	dir := filepath.Join(home, "okd")
	ws := dir
	group := "personal"
	if err := SaveVMState("okd", Spec{Shared: &ws, SharedAtHost: boolPtr(true), Group: &group}); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(filepath.Join(home, "elsewhere"))
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Project != nil {
		t.Fatalf("Project = %s, want nil for a dir without microvm.yaml", loaded.Project.Path)
	}
	vm, err := loaded.Merge("okd")
	if err != nil {
		t.Fatal(err)
	}
	if vm.Group != "personal" {
		t.Fatalf("vm.Group = %q, want personal (persisted in adhoc spec)", vm.Group)
	}
}

func TestProjectGroupsDropped(t *testing.T) {
	home := isolateHome(t)
	writeFileAt(t, filepath.Join(home, ".config", "microvm", "config.yaml"), "vms:\n  x: {}\n")
	dir := filepath.Join(home, "proj")
	writeFileAt(t, filepath.Join(dir, "microvm.yaml"), "groups:\n  zakaznik1:\n    egress: open\nvms:\n  work: {}\n")
	loaded, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Project == nil || len(loaded.Project.Groups) != 0 {
		t.Fatalf("project groups not dropped: %+v", loaded.Project)
	}
}
