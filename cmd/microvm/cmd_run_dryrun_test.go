package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"microvm/internal/config"
	"microvm/internal/paths"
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

// setupDryRunHome isolates HOME/XDG state+config and returns the
// global config path. The caller writes the config and chdirs.
func setupDryRunHome(t *testing.T) string {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MICROVM_CONFIG", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/microvm-test-bus")
	t.Setenv("TS_AUTHKEY", "")
	cfg := filepath.Join(xdg, "microvm", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestRunDryRunNewVM(t *testing.T) {
	cfg := setupDryRunHome(t)
	if err := os.WriteFile(cfg, []byte("groups:\n  personal:\n    egress: open\n    vpn:\n      tailscale:\n        login_server: https://hs.example\n        accept_routes: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "okd")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "microvm.yaml"), []byte("egress: open\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	// group is global-only (#44): select it via the CLI flag.
	out, err := runRootCapture(t, "run", "--dry-run", "--group", "personal", "dev")
	if err != nil {
		t.Fatalf("run --dry-run: %v\n%s", err, out)
	}
	for _, want := range []string{
		`VM "personal-okd"`, "group: personal", "from --group flag",
		"template:dev", "group:personal",
		"login_server=https://hs.example", "TS_AUTHKEY",
		"not found — interactive login",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("plan missing %q:\n%s", want, out)
		}
	}
	if _, serr := os.Stat(filepath.Join(paths.StateDir(), "okd", "spec.yaml")); !os.IsNotExist(serr) {
		t.Fatalf("dry-run wrote spec.yaml (stat err = %v)", serr)
	}
}

func TestRunDryRunExistingVM(t *testing.T) {
	setupDryRunHome(t)
	dir := t.TempDir()
	specDir := filepath.Join(paths.StateDir(), "okd")
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(specDir, "spec.yaml"), []byte("shared: "+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	out, err := runRootCapture(t, "run", "--dry-run", "--name", "okd", ".")
	if err != nil {
		t.Fatalf("dry-run on existing VM: %v\n%s", err, out)
	}
	if !strings.Contains(out, "(existing config VM)") || !strings.Contains(out, "shared: "+dir) {
		t.Fatalf("existing dry-run plan missing label/shared:\n%s", out)
	}
}

func TestRunDryRunConfigDefinedVM(t *testing.T) {
	cfg := setupDryRunHome(t)
	if err := os.WriteFile(cfg, []byte("vms:\n  devbox:\n    shared: /tmp/devbox-work\n    cpus: 4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	out, err := runRootCapture(t, "run", "--dry-run", "--name", "devbox")
	if err != nil {
		t.Fatalf("dry-run config VM: %v\n%s", err, out)
	}
	if !strings.Contains(out, "cpus=4") || !strings.Contains(out, "nothing started") {
		t.Fatalf("config VM plan incomplete:\n%s", out)
	}
}

func TestRunDryRunCreateWouldCreate(t *testing.T) {
	setupDryRunHome(t)
	missing := filepath.Join(t.TempDir(), "brand-new")
	t.Chdir(t.TempDir())
	out, err := runRootCapture(t, "run", "--dry-run", "--create", "--name", "fresh", missing)
	if err != nil {
		t.Fatalf("run --dry-run --create: %v\n%s", err, out)
	}
	if !strings.Contains(out, "would create workspace") {
		t.Fatalf("plan missing would-create note:\n%s", out)
	}
	if _, serr := os.Stat(missing); !os.IsNotExist(serr) {
		t.Fatalf("dry-run created the workspace (stat err = %v)", serr)
	}
}

func TestRunDryRunMissingWorkspace(t *testing.T) {
	setupDryRunHome(t)
	missing := filepath.Join(t.TempDir(), "nope")
	t.Chdir(t.TempDir())
	_, err := runRootCapture(t, "run", "--dry-run", "--name", "fresh", missing)
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("dry-run on missing workspace: err = %v, want does-not-exist", err)
	}
}

func TestRunDryRunTemplateOnlyGroupNoProfileClaim(t *testing.T) {
	cfg := setupDryRunHome(t)
	// group is global-only (#44), so the template lives in global config.
	if err := os.WriteFile(cfg, []byte("groups:\n  personal:\n    vpn:\n      tailscale:\n        login_server: https://hs.example\ntemplates:\n  dev:\n    group: personal\n    packages: [htop]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "okd")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The group comes only from template expansion, which Merge's
	// effectiveGroup ignores — the profile must NOT be claimed.
	if err := os.WriteFile(filepath.Join(dir, "microvm.yaml"), []byte("egress: open\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	out, err := runRootCapture(t, "run", "--dry-run", "dev")
	if err != nil {
		t.Fatalf("run --dry-run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "group: personal") {
		t.Fatalf("plan missing merged group:\n%s", out)
	}
	if strings.Contains(out, "profile: global groups.personal") {
		t.Fatalf("plan falsely claims profile was applied:\n%s", out)
	}
	if strings.Contains(out, "login_server=https://hs.example") {
		t.Fatalf("plan shows profile values that were never merged:\n%s", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "build:") && strings.Contains(line, "group:") {
			t.Fatalf("build line falsely claims a group step:\n%s", out)
		}
	}
}

func TestRunDryRunViaMissingAuthKey(t *testing.T) {
	setupDryRunHome(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "microvm.yaml"), []byte("egress: balanced\nvia: headscale:gw-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	out, err := runRootCapture(t, "run", "--dry-run", "dev")
	if err == nil || !strings.Contains(err.Error(), "TS_AUTHKEY") {
		t.Fatalf("dry-run with via and no authkey: err = %v, want TS_AUTHKEY error\n%s", err, out)
	}
}

func TestRunDryRunEgressRouteMissingAuthKey(t *testing.T) {
	setupDryRunHome(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "microvm.yaml"), []byte("egress: balanced\negress_routes:\n  - { match: corp.example.com, via: headscale:gw-1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	out, err := runRootCapture(t, "run", "--dry-run", "dev")
	if err == nil || !strings.Contains(err.Error(), "TS_AUTHKEY") {
		t.Fatalf("dry-run with headscale route and no authkey: err = %v, want TS_AUTHKEY error\n%s", err, out)
	}
	if !strings.Contains(out, "corp.example.com") {
		t.Fatalf("plan missing egress route:\n%s", out)
	}
}

func TestRunDryRunStateOnlyExists(t *testing.T) {
	setupDryRunHome(t)
	dir := t.TempDir()
	stateDir := filepath.Join(paths.StateDir(), "ghost")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	out, err := runRootCapture(t, "run", "--dry-run", "--name", "ghost", ".")
	if err != nil {
		t.Fatalf("dry-run on state-only VM: %v\n%s", err, out)
	}
	if !strings.Contains(out, "(existing config VM)") {
		t.Fatalf("state-only dry-run plan missing existing label:\n%s", out)
	}
}

func TestRunDryRunSelectsProjectVM(t *testing.T) {
	setupDryRunHome(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "microvm.yaml"), []byte("vms:\n  work: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	out, err := runRootCapture(t, "run", "--dry-run", ".")
	if err != nil {
		t.Fatalf("dry-run selecting a config VM: %v\n%s", err, out)
	}
	if !strings.Contains(out, `(existing config VM)`) {
		t.Fatalf("config VM dry-run plan missing existing label:\n%s", out)
	}
}

func TestRunDryRunUnknownGroup(t *testing.T) {
	cfg := setupDryRunHome(t)
	if err := os.WriteFile(cfg, []byte("groups:\n  other:\n    egress: open\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	_, err := runRootCapture(t, "run", "--dry-run", "--group", "nosuch", "dev")
	if err == nil || !strings.Contains(err.Error(), "unknown group") {
		t.Fatalf("dry-run with unknown --group: err = %v, want unknown group", err)
	}
}

func TestRunDryRunOAuthMissing(t *testing.T) {
	cfg := setupDryRunHome(t)
	// oauth is host-facing: sanitize drops it from project configs,
	// so the fixture puts it in the global defaults.
	if err := os.WriteFile(cfg, []byte("defaults:\n  oauth:\n    github:\n      token_url: https://github.com/login/oauth/access_token\n      client_id: abc\n      refresh_secret: GH_REFRESH\n      api_hosts: [api.github.com]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "microvm.yaml"), []byte("egress: balanced\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("GH_REFRESH", "")
	_, err := runRootCapture(t, "run", "--dry-run", "dev")
	if err == nil || !strings.Contains(err.Error(), "GH_REFRESH") {
		t.Fatalf("dry-run with missing oauth refresh secret: err = %v, want GH_REFRESH error", err)
	}
}

func TestRunDryRunEgressSecretMissing(t *testing.T) {
	cfg := setupDryRunHome(t)
	// egress_secrets is host-facing: sanitize drops it from project
	// configs, so the fixture puts it in the global defaults.
	if err := os.WriteFile(cfg, []byte("defaults:\n  egress: balanced\n  egress_secrets:\n    API_KEY: [api.example]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "microvm.yaml"), []byte("egress: balanced\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("API_KEY", "")
	_, err := runRootCapture(t, "run", "--dry-run", "dev")
	if err == nil || !strings.Contains(err.Error(), "API_KEY") {
		t.Fatalf("dry-run with missing egress secret: err = %v, want API_KEY error", err)
	}
}
