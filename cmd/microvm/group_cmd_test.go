package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runRootCapture executes the root command capturing os.Stdout
// (printStructured writes there, not to cobra's SetOut).
func runRootCapture(t *testing.T, args ...string) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	root := newRootCmd()
	root.SetErr(io.Discard)
	root.SetArgs(args)
	execErr := root.Execute()
	_ = w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	return string(out), execErr
}

func isolateGroupConfig(t *testing.T) string {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("MICROVM_CONFIG", "")
	t.Chdir(t.TempDir())
	return filepath.Join(xdg, "microvm", "config.yaml")
}

func TestGroupAddAndShowRoundTrip(t *testing.T) {
	isolateGroupConfig(t)
	if _, err := runRootCapture(t, "group", "add", "zakaznik1",
		"--login-server", "http://192.168.2.155:8080", "--accept-routes", "--egress", "open"); err != nil {
		t.Fatalf("group add: %v", err)
	}
	out, err := runRootCapture(t, "group", "show", "zakaznik1")
	if err != nil {
		t.Fatalf("group show: %v", err)
	}
	if !strings.Contains(out, "login_server: http://192.168.2.155:8080") || !strings.Contains(out, "egress: open") {
		t.Fatalf("show output missing fields:\n%s", out)
	}
}

func TestGroupAddViaAndLs(t *testing.T) {
	isolateGroupConfig(t)
	if _, err := runRootCapture(t, "group", "add", "corp", "--via", "headscale:gw-1", "--egress", "balanced"); err != nil {
		t.Fatalf("group add: %v", err)
	}
	out, err := runRootCapture(t, "group", "ls", "-o", "json")
	if err != nil {
		t.Fatalf("group ls: %v", err)
	}
	if !strings.Contains(out, `"name": "corp"`) || !strings.Contains(out, `"via": "headscale:gw-1"`) {
		t.Fatalf("ls JSON missing corp/via:\n%s", out)
	}
}

func TestGroupAddRejectsViaPlusTailscale(t *testing.T) {
	cfg := isolateGroupConfig(t)
	if _, err := runRootCapture(t, "group", "add", "bad",
		"--via", "headscale:gw-1", "--login-server", "https://ts.example"); err == nil {
		t.Fatal("via + login-server must error")
	}
	if b, err := os.ReadFile(cfg); err == nil && strings.Contains(string(b), "groups:") {
		t.Fatalf("rejected add must not write groups:\n%s", b)
	}
}

func TestGroupRmRemovesAndUnknownErrors(t *testing.T) {
	isolateGroupConfig(t)
	if _, err := runRootCapture(t, "group", "add", "temp", "--egress", "open"); err != nil {
		t.Fatalf("group add: %v", err)
	}
	if _, err := runRootCapture(t, "group", "rm", "temp"); err != nil {
		t.Fatalf("group rm: %v", err)
	}
	if _, err := runRootCapture(t, "group", "show", "temp"); err == nil {
		t.Fatal("show after rm must error")
	}
	if _, err := runRootCapture(t, "group", "rm", "nosuch"); err == nil {
		t.Fatal("rm of unknown group must error")
	}
}

func TestGroupAddExplicitConfigTarget(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Chdir(t.TempDir())
	explicit := filepath.Join(t.TempDir(), "explicit.yaml")
	t.Setenv("MICROVM_CONFIG", explicit)
	if _, err := runRootCapture(t, "group", "add", "corp", "--egress", "deny"); err != nil {
		t.Fatalf("group add: %v", err)
	}
	if _, err := os.Stat(explicit); err != nil {
		t.Fatalf("explicit config not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(xdg, "microvm", "config.yaml")); err == nil {
		t.Fatal("group add wrote to XDG global config despite MICROVM_CONFIG")
	}
}
