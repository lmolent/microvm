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
