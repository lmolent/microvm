package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"microvm/internal/config"
	"microvm/internal/secrets"
	"microvm/internal/vm"
)

// isolateSecrets points HOME/XDG at temp dirs and disables the
// keyring session bus so secrets resolve only from the file store
// (same pattern as internal/secrets/store_test.go).
func isolateSecrets(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/microvm-test-bus")
	t.Setenv("MICROVM_CONFIG", "")
}

func TestTsAuthkeySourceEnv(t *testing.T) {
	isolateSecrets(t)
	t.Setenv("TS_AUTHKEY", "tskey-secret-value")
	got := tsAuthkeySource(&config.VM{Name: "okd", Group: "personal"})
	if !strings.Contains(got, "host env") {
		t.Fatalf("tsAuthkeySource = %q, want host env", got)
	}
	if strings.Contains(got, "tskey-secret-value") {
		t.Fatalf("tsAuthkeySource leaked the value: %q", got)
	}
}

func TestTsAuthkeySourceGroupScope(t *testing.T) {
	isolateSecrets(t)
	t.Setenv("TS_AUTHKEY", "")
	if err := secrets.Set(secrets.Scope{Kind: "group", Name: "personal"}, "TS_AUTHKEY", "group-key"); err != nil {
		t.Fatal(err)
	}
	got := tsAuthkeySource(&config.VM{Name: "okd", Group: "personal"})
	if !strings.Contains(got, "group:personal") {
		t.Fatalf("tsAuthkeySource = %q, want group:personal", got)
	}
	if strings.Contains(got, "group-key") {
		t.Fatalf("tsAuthkeySource leaked the value: %q", got)
	}
}

func TestTsAuthkeySourceNotFound(t *testing.T) {
	isolateSecrets(t)
	t.Setenv("TS_AUTHKEY", "")
	got := tsAuthkeySource(&config.VM{Name: "okd", Group: "personal", Shared: t.TempDir()})
	if got != "not found — interactive login" {
		t.Fatalf("tsAuthkeySource = %q, want not found", got)
	}
}

func TestTsAuthkeySourceWorkspaceFile(t *testing.T) {
	isolateSecrets(t)
	t.Setenv("TS_AUTHKEY", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tailscale-authkey"), []byte("file-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := tsAuthkeySource(&config.VM{Name: "okd", Shared: dir})
	if !strings.Contains(got, "workspace file") {
		t.Fatalf("tsAuthkeySource = %q, want workspace file", got)
	}
	if strings.Contains(got, "file-key") {
		t.Fatalf("tsAuthkeySource leaked the value: %q", got)
	}
}

func TestSecretPresenceMissingAndEnv(t *testing.T) {
	isolateSecrets(t)
	if label, ok := secretPresence("NOPE", &config.VM{Name: "okd"}); ok {
		t.Fatalf("secretPresence(NOPE) = %q, true; want missing", label)
	}
	t.Setenv("NOPE", "v")
	label, ok := secretPresence("NOPE", &config.VM{Name: "okd"})
	if !ok || !strings.Contains(label, "host env") {
		t.Fatalf("secretPresence(NOPE) with env = %q, %v; want host env, true", label, ok)
	}
	if strings.Contains(label, "v") && len(label) < 10 {
		t.Fatalf("secretPresence leaked the value: %q", label)
	}
}

func TestDryRunCommand(t *testing.T) {
	mergedCmd := "merged-cmd"
	tplCmd := "template-cmd"
	e := &vm.Engine{Loaded: &config.Loaded{
		Project: &config.File{Templates: map[string]config.Spec{
			"dev": {Command: &tplCmd},
		}},
	}}
	merged := &config.VM{Command: mergedCmd}
	if got := dryRunCommand(e, "dev", "explicit-cmd", merged); got != "explicit-cmd" {
		t.Fatalf("explicit command: got %q", got)
	}
	if got := dryRunCommand(e, "dev", "", merged); got != tplCmd {
		t.Fatalf("positional template: got %q, want %q", got, tplCmd)
	}
	if got := dryRunCommand(e, "unknown", "", merged); got != mergedCmd {
		t.Fatalf("merged command: got %q, want %q", got, mergedCmd)
	}
	if got := dryRunCommand(e, "", "", &config.VM{}); got != "interactive shell" {
		t.Fatalf("fallback: got %q, want interactive shell", got)
	}
}

func TestGroupSource(t *testing.T) {
	e := &vm.Engine{Loaded: &config.Loaded{
		Global:  &config.File{Defaults: config.Spec{Group: strPtr("global")}},
		Project: &config.File{Defaults: config.Spec{Group: strPtr("personal")}},
	}}
	if got := groupSource(e, map[string]bool{"group": true}); got != "from --group flag" {
		t.Fatalf("flag: got %q", got)
	}
	if got := groupSource(e, map[string]bool{}); got != "from project defaults" {
		t.Fatalf("project: got %q", got)
	}
	e2 := &vm.Engine{Loaded: &config.Loaded{
		Global: &config.File{Defaults: config.Spec{Group: strPtr("global")}},
	}}
	if got := groupSource(e2, map[string]bool{}); got != "from global defaults" {
		t.Fatalf("global: got %q", got)
	}
	if got := groupSource(&vm.Engine{Loaded: &config.Loaded{}}, map[string]bool{}); got != "" {
		t.Fatalf("none: got %q, want empty", got)
	}
}
