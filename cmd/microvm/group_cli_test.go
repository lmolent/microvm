package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"microvm/internal/config"
	"microvm/internal/vm"
)

func engineWithGlobal(t *testing.T, globalYAML string) *vm.Engine {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	cfgDir := filepath.Join(xdg, "microvm")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(globalYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &vm.Engine{Loaded: f}
}

func TestCheckGroupFlag(t *testing.T) {
	e := engineWithGlobal(t, "groups:\n  zakaznik1:\n    egress: open\n")
	if err := checkGroupFlag(e, ""); err != nil {
		t.Fatalf("empty group must pass: %v", err)
	}
	if err := checkGroupFlag(e, "zakaznik1"); err != nil {
		t.Fatalf("known group must pass: %v", err)
	}
	err := checkGroupFlag(e, "nosuch")
	if err == nil {
		t.Fatal("unknown group must error")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("zakaznik1")) {
		t.Fatalf("unknown-group error should list available groups: %v", err)
	}
}

func TestGroupFlagOnConfigVMError(t *testing.T) {
	e := engineWithGlobal(t, "groups:\n  zakaznik1:\n    egress: open\nvms:\n  work:\n    use: []\n")
	if err := groupFlagError(e, "work", true); err == nil {
		t.Fatal("--group on a global-config VM must error")
	}
	if err := groupFlagError(e, "work", false); err != nil {
		t.Fatalf("--group not given must pass: %v", err)
	}
	// Adhoc-only and unknown names are not config VMs.
	e2 := &vm.Engine{Loaded: &config.Loaded{
		Global: &config.File{VMs: map[string]config.Spec{}},
		Adhoc:  &config.File{VMs: map[string]config.Spec{"adhoc1": {}}},
	}}
	if err := groupFlagError(e2, "adhoc1", true); err != nil {
		t.Fatalf("--group on an adhoc VM must pass (warns at reconnect): %v", err)
	}
	if err := groupFlagError(e2, "fresh", true); err != nil {
		t.Fatalf("--group on a fresh name must pass: %v", err)
	}
}

func TestApplyRunNetworkFlagsPairReplacement(t *testing.T) {
	// --egress alone replaces the group's network pair: an empty
	// VPNConfig is stored so Merge clears the group VPN.
	spec := config.Spec{}
	if err := applyRunNetworkFlags(&spec, map[string]bool{"egress": true}, "", "balanced"); err != nil {
		t.Fatal(err)
	}
	if spec.VPN == nil || !spec.VPN.Empty() {
		t.Fatalf("--egress alone: spec.VPN = %+v, want empty (clearing)", spec.VPN)
	}
	if spec.Egress == nil || *spec.Egress != "balanced" {
		t.Fatalf("--egress alone: Egress = %v, want balanced", spec.Egress)
	}
	// --vpn alone drops the group's egress (open, not balanced).
	spec = config.Spec{}
	if err := applyRunNetworkFlags(&spec, map[string]bool{"vpn": true}, "tailscale", ""); err != nil {
		t.Fatal(err)
	}
	if spec.VPN == nil || !spec.VPN.Has("tailscale") {
		t.Fatalf("--vpn alone: spec.VPN = %+v, want tailscale", spec.VPN)
	}
	if spec.Egress == nil || *spec.Egress != "open" {
		t.Fatalf("--vpn alone: Egress = %v, want open", spec.Egress)
	}
	// Both given: both stored, neither cleared.
	spec = config.Spec{}
	if err := applyRunNetworkFlags(&spec, map[string]bool{"vpn": true, "egress": true}, "wg", "balanced"); err != nil {
		t.Fatal(err)
	}
	if spec.VPN == nil || !spec.VPN.Has("wg") || spec.Egress == nil || *spec.Egress != "balanced" {
		t.Fatalf("both: VPN=%+v Egress=%v", spec.VPN, spec.Egress)
	}
	// Neither given: untouched.
	spec = config.Spec{}
	if err := applyRunNetworkFlags(&spec, map[string]bool{}, "tailscale", "balanced"); err != nil {
		t.Fatal(err)
	}
	if spec.VPN != nil || spec.Egress != nil {
		t.Fatalf("neither: VPN=%+v Egress=%v, want untouched", spec.VPN, spec.Egress)
	}
	if err := applyRunNetworkFlags(&config.Spec{}, map[string]bool{"vpn": true}, "bogus", ""); err == nil {
		t.Fatal("unknown --vpn kind must error")
	}
}

func TestAdhocGroupForRunBakesDefaultsGroup(t *testing.T) {
	// A flat project `group: personal` (or global defaults.group) must be
	// persisted into the new adhoc spec: spec.yaml is the only record that
	// survives `microvm ls` / reconnect from outside the project dir.
	e := &vm.Engine{Loaded: &config.Loaded{
		Global:  &config.File{Groups: map[string]config.Spec{"personal": {}}},
		Project: &config.File{Defaults: config.Spec{Group: strPtr("personal")}},
	}}
	if got := adhocGroupForRun(e, &runFlags{}, map[string]bool{}); got == nil || *got != "personal" {
		t.Fatalf("adhocGroupForRun = %v, want *string(personal)", got)
	}
	// An explicit --group wins over the defaults.
	if got := adhocGroupForRun(e, &runFlags{group: "other"}, map[string]bool{"group": true}); got == nil || *got != "other" {
		t.Fatalf("adhocGroupForRun with --group = %v, want *string(other)", got)
	}
	// No flag and no defaults group: nothing to persist.
	e2 := &vm.Engine{Loaded: &config.Loaded{Global: &config.File{}}}
	if got := adhocGroupForRun(e2, &runFlags{}, map[string]bool{}); got != nil {
		t.Fatalf("adhocGroupForRun with no group source = %v, want nil", *got)
	}
}

func TestListShowsGroup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "microvm")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(`
groups:
  zakaznik1:
    egress: open
vms:
  work:
    group: zakaznik1
`), 0o644); err != nil {
		t.Fatal(err)
	}
	// printStructured writes to os.Stdout (fmt.Println), so capture
	// the process stdout for the duration of the command.
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	root := newRootCmd()
	root.SetErr(io.Discard)
	root.SetArgs([]string{"ls", "-o", "json"})
	execErr := root.Execute()
	_ = w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	if execErr != nil {
		t.Fatalf("ls: %v", execErr)
	}
	if !bytes.Contains(out, []byte(`"group": "zakaznik1"`)) {
		t.Fatalf("ls JSON missing group field:\n%s", out)
	}
}
