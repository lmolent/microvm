package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// isolateHome points HOME and all XDG dirs at fresh temp dirs and clears
// MICROVM_CONFIG so Load() sees only what each test sets up.
func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("MICROVM_CONFIG", "")
	return home
}

func writeFileAt(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadExplicitConfigIsSoleLayer(t *testing.T) {
	home := isolateHome(t)
	writeFileAt(t, filepath.Join(home, ".config", "microvm", "config.yaml"), "vms:\n  from_global: {}\n")
	dir := filepath.Join(home, "proj")
	writeFileAt(t, filepath.Join(dir, "microvm.yaml"), "vms:\n  from_project: {}\n")
	explicit := writeConfig(t, "explicit.yaml", "vms:\n  from_explicit: {}\n")
	t.Setenv("MICROVM_CONFIG", explicit)

	loaded, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Project != nil {
		t.Fatalf("Project = %s, want nil when MICROVM_CONFIG is explicit", loaded.Project.Path)
	}
	if loaded.Global == nil || loaded.Global.Path != explicit {
		t.Fatalf("Global = %+v, want explicit file %s", loaded.Global, explicit)
	}
	if !loaded.Explicit {
		t.Fatal("Explicit = false, want true for MICROVM_CONFIG")
	}
	names := loaded.VMNames()
	if len(names) != 1 || names[0] != "from_explicit" {
		t.Fatalf("VMNames = %v, want only [from_explicit]", names)
	}
}

func TestLoadExplicitConfigMissingIsError(t *testing.T) {
	isolateHome(t)
	t.Setenv("MICROVM_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	if _, err := Load(t.TempDir()); err == nil {
		t.Fatal("expected error for missing explicit config, got none")
	}
}

func TestLoadFindsProjectInParent(t *testing.T) {
	home := isolateHome(t)
	parent := filepath.Join(home, "proj")
	writeFileAt(t, filepath.Join(parent, "microvm.yaml"), "vms:\n  parent_vm: {}\n")
	deep := filepath.Join(parent, "sub", "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}

	loaded, err := Load(deep)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Project == nil || loaded.Project.Path != filepath.Join(parent, "microvm.yaml") {
		t.Fatalf("Project = %+v, want parent microvm.yaml", loaded.Project)
	}
}

func TestLoadNearestProjectWins(t *testing.T) {
	home := isolateHome(t)
	parent := filepath.Join(home, "proj")
	writeFileAt(t, filepath.Join(parent, "microvm.yaml"), "vms:\n  parent_vm: {}\n")
	sub := filepath.Join(parent, "sub")
	writeFileAt(t, filepath.Join(sub, "microvm.yaml"), "vms:\n  child_vm: {}\n")

	loaded, err := Load(sub)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Project == nil || loaded.Project.Path != filepath.Join(sub, "microvm.yaml") {
		t.Fatalf("Project = %+v, want nearest (sub) microvm.yaml", loaded.Project)
	}
}

func TestLoadFileRejectsUnsupportedVersion(t *testing.T) {
	for _, content := range []string{"version: 2\nvms:\n  x: {}\n", "version: -1\nvms:\n  x: {}\n"} {
		p := writeConfig(t, "config.yaml", content)
		if _, err := loadFile(p); err == nil {
			t.Fatalf("%q: expected error for unsupported version, got none", content)
		}
	}
	p := writeConfig(t, "config.yaml", "version: 1\nvms:\n  x: {}\n")
	if _, err := loadFile(p); err != nil {
		t.Fatalf("version 1 should load: %v", err)
	}
}

func TestMergeEnvOverridesConfig(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
defaults:
  cpus: 2
  mem: 2G
vms:
  devbox: {}
`)
	t.Setenv("MICROVM_CPUS", "5")
	t.Setenv("MICROVM_MEM", "3G")
	t.Setenv("MICROVM_BASE", "alpine")
	vm, err := loadLoaded(t, global).Merge("devbox")
	if err != nil {
		t.Fatal(err)
	}
	if vm.CPUs != 5 || vm.Mem != 3*1024*1024*1024 || vm.Base != "alpine" {
		t.Fatalf("env override not applied: cpus=%d mem=%d base=%q", vm.CPUs, vm.Mem, vm.Base)
	}
}

func TestMergeEnvIgnoredForAdhocVM(t *testing.T) {
	global := writeConfig(t, "config.yaml", "vms:\n  devbox: {}\n")
	loaded := loadLoaded(t, global)
	loaded.Adhoc = &File{Path: "(adhoc)", VMs: map[string]Spec{"devbox": {CPUs: intPtr(7)}}}
	t.Setenv("MICROVM_CPUS", "5")
	vm, err := loaded.Merge("devbox")
	if err != nil {
		t.Fatal(err)
	}
	if vm.CPUs != 7 {
		t.Fatalf("cpus = %d, want 7 (adhoc flag-encoded spec must win over env)", vm.CPUs)
	}
}

func TestLoadFileRejectsFlatAndDefaultsTogether(t *testing.T) {
	p := writeConfig(t, "microvm.yaml", "cpus: 5\ndefaults:\n  mem: 1G\nvms:\n  x: {}\n")
	_, err := loadFile(p)
	if err == nil {
		t.Fatal("expected error for flat fields combined with defaults:, got none")
	}
	if !strings.Contains(err.Error(), "defaults") {
		t.Fatalf("error = %q, want it to mention defaults:", err)
	}
}

func TestArtifactsURLDefaults(t *testing.T) {
	home := isolateHome(t)
	// No config at all: default applies.
	l, err := Load(filepath.Join(home, "empty"))
	if err != nil {
		t.Fatal(err)
	}
	if got := l.ArtifactsURL(); got != DefaultArtifactsURL {
		t.Fatalf("ArtifactsURL() = %q, want default %q", got, DefaultArtifactsURL)
	}
	// Global override wins.
	writeFileAt(t, filepath.Join(home, ".config", "microvm", "config.yaml"), "artifacts_url: https://example.invalid/releases/download\n")
	l, err = Load(filepath.Join(home, "empty"))
	if err != nil {
		t.Fatal(err)
	}
	if got := l.ArtifactsURL(); got != "https://example.invalid/releases/download" {
		t.Fatalf("ArtifactsURL() = %q, want global override", got)
	}
}
