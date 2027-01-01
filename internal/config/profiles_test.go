package config

import (
	"path/filepath"
	"testing"
)

func TestProfileGlobMatch(t *testing.T) {
	cases := []struct {
		pattern, dir string
		want         bool
	}{
		{"/home/u/work/att/**", "/home/u/work/att/api", true},
		{"/home/u/work/att/**", "/home/u/work/att", true},
		{"/home/u/work/att/**", "/home/u/work/osk/api", false},
		{"/home/u/work/*/api", "/home/u/work/att/api", true},
		{"/home/u/work/*/api", "/home/u/work/att/sub/api", false},
		{"/home/u/work/**", "/home/u/work/a/b/c", true},
		{"/home/u/work/*", "/home/u/work/a", true},
		{"/home/u/work/*", "/home/u/work/a/b", false},
	}
	for _, c := range cases {
		if got := (Profile{Match: c.pattern}).Matches(c.dir); got != c.want {
			t.Errorf("Profile{%q}.Matches(%q) = %v, want %v", c.pattern, c.dir, got, c.want)
		}
	}
}

func TestProfileUseComposes(t *testing.T) {
	home := isolateHome(t)
	global := filepath.Join(home, ".config", "microvm", "config.yaml")
	writeFileAt(t, global, `
templates:
  att:
    from: debian
    mise: [opencode]
    cpus: 4
profiles:
  - match: `+filepath.Join(home, "work/att/**")+`
    use: [att]
defaults:
  cpus: 2
vms:
  api: {}
`)
	proj := filepath.Join(home, "work/att/api")
	writeFileAt(t, filepath.Join(proj, "microvm.yaml"), "vms:\n  api:\n    shared: .\n")
	loaded, err := Load(proj)
	if err != nil {
		t.Fatal(err)
	}
	vm, err := loaded.Merge("api")
	if err != nil {
		t.Fatal(err)
	}
	if vm.CPUs != 4 {
		t.Fatalf("CPUs = %d, want 4 (profile template applied over global defaults)", vm.CPUs)
	}
	// A profile is only a `use:` carrier: its template becomes a shared
	// Kind:"template" step, not a profile-named bucket.
	found := false
	for _, s := range vm.BuildSteps {
		if s.Kind == "template" && s.Name == "att" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no template/att BuildStep in %+v", vm.BuildSteps)
	}
	// Outside the glob: profile does not apply.
	other := filepath.Join(home, "work/osk/api")
	writeFileAt(t, filepath.Join(other, "microvm.yaml"), "vms:\n  api:\n    shared: .\n")
	loaded2, err := Load(other)
	if err != nil {
		t.Fatal(err)
	}
	vm2, err := loaded2.Merge("api")
	if err != nil {
		t.Fatal(err)
	}
	if vm2.CPUs != 2 {
		t.Fatalf("CPUs = %d outside profile glob, want 2 (global defaults)", vm2.CPUs)
	}
}

func TestProjectProfilesDropped(t *testing.T) {
	home := isolateHome(t)
	writeFileAt(t, filepath.Join(home, ".config", "microvm", "config.yaml"), "vms:\n  x: {}\n")
	dir := filepath.Join(home, "proj")
	writeFileAt(t, filepath.Join(dir, "microvm.yaml"), "profiles:\n  - match: '**'\n    use: [evil]\nvms:\n  x: {}\n")
	loaded, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Project == nil || len(loaded.Project.Profiles) != 0 {
		t.Fatalf("project profiles not dropped: %+v", loaded.Project)
	}
	found := false
	for _, w := range loaded.Project.Warnings {
		if w == "project: ignored profiles (global-only field)" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected profiles warning, got %v", loaded.Project.Warnings)
	}
}
