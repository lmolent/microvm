package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"microvm/internal/config"
	"microvm/internal/paths"
	"microvm/internal/secrets"
	"microvm/internal/vm"
)

func TestSSHTarget(t *testing.T) {
	if got := sshTarget("devbox"); got != "vm-devbox" {
		t.Errorf("sshTarget(\"devbox\") = %q, want \"vm-devbox\"", got)
	}
}

func TestSSHConfigFileRefreshesAndReturnsPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e := &vm.Engine{Loaded: &config.Loaded{Global: &config.File{VMs: map[string]config.Spec{
		"devbox": {SSH: &config.SSHSpec{User: "guest"}},
	}}}}
	got, err := sshConfigFile(e)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := paths.SSHConfigPath()
	if got != want {
		t.Errorf("sshConfigFile = %s, want %s", got, want)
	}
	if _, err := os.Stat(got); err != nil {
		t.Fatalf("sshConfigFile did not generate %s: %v", got, err)
	}
}

func TestSSHConfigFilePropagatesGenerateError(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// An invalid VM name makes Generate fail wholesale; internal ssh calls
	// must not proceed against a stale/missing config file.
	e := &vm.Engine{Loaded: &config.Loaded{Global: &config.File{VMs: map[string]config.Spec{
		"bad\nname": {SSH: &config.SSHSpec{User: "guest"}},
	}}}}
	if _, err := sshConfigFile(e); err == nil {
		t.Fatal("sshConfigFile with invalid VM name: expected error, got nil")
	}
}

func TestResolveSSHKeysExplicitOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519.pub"), []byte("ssh-ed25519 AAAA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := resolveSSHKeys("/explicit/key.pub")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "/explicit/key.pub" {
		t.Errorf("resolveSSHKeys(explicit) = %v, want [/explicit/key.pub]", got)
	}
	got, err = resolveSSHKeys("")
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Errorf("resolveSSHKeys(\"\") = %v, want nil (no auto-detect of user keys)", got)
	}
}

func TestStateOnlyNames(t *testing.T) {
	got := stateOnlyNames([]string{"balvm", "denyvm"}, []string{"balvm", "gwtest", "osk-gw", "gwtest"})
	if len(got) != 2 || got[0] != "gwtest" || got[1] != "osk-gw" {
		t.Fatalf("stateOnlyNames = %v, want [gwtest osk-gw] (deduped, sorted)", got)
	}
	if got := stateOnlyNames([]string{"a"}, []string{"a"}); len(got) != 0 {
		t.Fatalf("stateOnlyNames with no extras = %v, want empty", got)
	}
}

func TestRootHelpAndUnknownCommand(t *testing.T) {
	var out bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"--help"})
	if err := root.Execute(); err != nil {
		t.Fatalf("--help: %v", err)
	}
	if !strings.Contains(out.String(), "microvm") {
		t.Fatalf("help output missing microvm banner: %q", out.String()[:min(80, len(out.String()))])
	}
	root2 := newRootCmd()
	root2.SetOut(&out)
	root2.SetErr(&out)
	root2.SetArgs([]string{"chek"})
	err := root2.Execute()
	if err == nil {
		t.Fatalf("unknown command chek: expected error")
	}
	// check moved under `config`; the root must reject it.
	root3 := newRootCmd()
	root3.SetOut(&out)
	root3.SetErr(&out)
	root3.SetArgs([]string{"check"})
	if err := root3.Execute(); err == nil {
		t.Fatalf("bare `check` must no longer exist (use `config check`)")
	}
}

func TestPersistentConfigFlagSetsEnv(t *testing.T) {
	t.Setenv("MICROVM_CONFIG", "")
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"config", "check", "--config", filepath.Join(t.TempDir(), "alt.yaml")})
	// check will fail on the missing explicit config, but the flag must
	// have set MICROVM_CONFIG via PersistentPreRun before Load ran.
	_ = root.Execute()
	if got := os.Getenv("MICROVM_CONFIG"); got == "" || !strings.HasSuffix(got, "alt.yaml") {
		t.Fatalf("MICROVM_CONFIG = %q after --config", got)
	}
}

func TestConfigInitWritesPrivateFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "microvm.yaml")
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"config", "init", "--path", p})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Fatalf("config init mode = %o, want 0600", got)
	}
}

func TestReportConfigWarnings(t *testing.T) {
	var buf bytes.Buffer
	loaded := &config.Loaded{
		Global:  &config.File{Path: "global.yaml", Warnings: []string{"unknown key: bogus (line 3)"}},
		Project: &config.File{Path: "microvm.yaml", Warnings: []string{"some warning"}},
	}
	reportConfigWarnings(&buf, loaded)
	want := "warning [global.yaml]: unknown key: bogus (line 3)\nwarning [microvm.yaml]: some warning\n"
	if buf.String() != want {
		t.Fatalf("warnings = %q, want %q", buf.String(), want)
	}
}

func TestClassifyRunPositional(t *testing.T) {
	find := func(name string) (config.Spec, bool) {
		switch name {
		case "opencode", "agy", "dev":
			return config.Spec{}, true
		}
		return config.Spec{}, false
	}
	// `run opencode .` — built-in preset without -t.
	ws, mounts, toks, tmpl, _, err := classifyRunPositional([]string{"opencode", "."}, find)
	if err != nil {
		t.Fatal(err)
	}
	if tmpl != "opencode" || ws != "." || len(toks) != 0 || len(mounts) != 0 {
		t.Fatalf("got ws=%q mounts=%v toks=%v tmpl=%q", ws, mounts, toks, tmpl)
	}
	// `run . make test` — "make" is not a template, so it is a guest command.
	ws, _, toks, tmpl, _, err = classifyRunPositional([]string{".", "make", "test"}, find)
	if err != nil {
		t.Fatal(err)
	}
	if tmpl != "" || ws != "." || !reflect.DeepEqual(toks, []string{"make", "test"}) {
		t.Fatalf("got ws=%q toks=%v tmpl=%q", ws, toks, tmpl)
	}
	// `run dev . make test` — template + trailing command.
	_, _, toks, tmpl, _, err = classifyRunPositional([]string{"dev", ".", "make", "test"}, find)
	if err != nil || tmpl != "dev" || !reflect.DeepEqual(toks, []string{"make", "test"}) {
		t.Fatalf("got toks=%v tmpl=%q err=%v", toks, tmpl, err)
	}
	// Invalid mount is an error, not a silent drop.
	if _, _, _, _, _, err := classifyRunPositional([]string{"x:y:zz"}, find); err == nil {
		t.Fatal("expected error for invalid mount x:y:zz")
	}
	// `run opencode console .` — console is a reserved mode token, not a command.
	ws, _, toks, tmpl, mode, err := classifyRunPositional([]string{"opencode", "console", "."}, find)
	if err != nil || mode != "console" || tmpl != "opencode" || ws != "." || len(toks) != 0 {
		t.Fatalf("console classification: ws=%q toks=%v tmpl=%q mode=%q err=%v", ws, toks, tmpl, mode, err)
	}
	// `run shell .` — explicit shell marker.
	_, _, _, _, mode, err = classifyRunPositional([]string{"shell", "."}, find)
	if err != nil || mode != "shell" {
		t.Fatalf("shell classification: mode=%q err=%v", mode, err)
	}
	// A template named `shell` must not shadow the reserved word.
	if _, _, _, _, mode, err = classifyRunPositional([]string{"shell"}, find); err != nil || mode != "shell" {
		t.Fatalf("reserved shell: mode=%q err=%v", mode, err)
	}
}

func TestSelectProjectVM(t *testing.T) {
	e := &vm.Engine{Loaded: &config.Loaded{
		Project: &config.File{VMs: map[string]config.Spec{"only": {}}},
	}}
	if name, err := selectProjectVM(e, ""); err != nil || name != "only" {
		t.Fatalf("single project VM: name=%q err=%v", name, err)
	}
	if name, err := selectProjectVM(e, "/somewhere/else"); err != nil || name != "" {
		t.Fatalf("explicit different dir: name=%q err=%v, want no selection", name, err)
	}
	e.Loaded.Project.VMs["second"] = config.Spec{}
	if _, err := selectProjectVM(e, ""); err == nil {
		t.Fatal("multiple project VMs must error")
	}
	if _, err := selectProjectVM(e, "."); err == nil {
		t.Fatal("multiple project VMs must error for `.` too")
	}
}

func TestSplitDashDash(t *testing.T) {
	before, after := splitDashDash([]string{"opencode", ".", "--", "opencode", "run", "hi"})
	if !reflect.DeepEqual(before, []string{"opencode", "."}) || !reflect.DeepEqual(after, []string{"opencode", "run", "hi"}) {
		t.Fatalf("splitDashDash = %v / %v", before, after)
	}
	before, after = splitDashDash([]string{"-d", "."})
	if !reflect.DeepEqual(before, []string{"-d", "."}) || after != nil {
		t.Fatalf("no --: before=%v after=%v", before, after)
	}
}

func TestLoadEnvFileEqualsAndExport(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env")
	content := "# comment\nHOME_API_TOKEN=abc123\nexport OTHER=\"with space\"\nQUOTED='single'\nBARE_VAR\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ents, err := loadEnvFile(p)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"HOME_API_TOKEN=abc123", "OTHER=with space", "QUOTED=single", "BARE_VAR"}
	if !reflect.DeepEqual(ents, want) {
		t.Fatalf("ents = %q, want %q", ents, want)
	}
}

func TestMergeSessionEnvBareKeyFromHost(t *testing.T) {
	t.Setenv("MICROVM_TEST_BARE", "from-host")
	out, err := mergeSessionEnv(nil, nil, envList{"MICROVM_TEST_BARE", "EXPLICIT=1"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out, []string{"MICROVM_TEST_BARE=from-host", "EXPLICIT=1"}) {
		t.Fatalf("out = %v", out)
	}
	if _, err := mergeSessionEnv(nil, nil, envList{"MICROVM_TEST_UNSET_XYZ"}); err == nil {
		t.Fatal("expected error for unset bare env var")
	}
}

func TestMergeSessionEnvConfigFileBareKeyRejected(t *testing.T) {
	// A bare KEY in a config env_file must not pull the host value into
	// the guest: a cloned project could otherwise exfiltrate e.g.
	// AWS_SECRET_ACCESS_KEY by listing it bare. KEY=VALUE stays fine.
	t.Setenv("MICROVM_TEST_CONFIG_BARE", "host-secret")
	p := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(p, []byte("OK_KEY=from-file\nMICROVM_TEST_CONFIG_BARE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mergeSessionEnv([]string{p}, nil, nil); err == nil {
		t.Fatal("bare key in config env_file: expected error, got nil")
	}
	q := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(q, []byte("OK_KEY=from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := mergeSessionEnv([]string{q}, nil, envList{"EXTRA=1"}); err != nil {
		t.Fatalf("KEY=VALUE in config env_file rejected: %v", err)
	} else if len(out) != 2 {
		t.Fatalf("out = %v, want 2 entries", out)
	}
}

func TestMergeSessionEnvCLIFilesAllowBareKey(t *testing.T) {
	// --env-file / -e are explicit host-side invocations: bare lookup
	// from host env is the documented behaviour there.
	t.Setenv("MICROVM_TEST_CLI_BARE", "from-host")
	p := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(p, []byte("MICROVM_TEST_CLI_BARE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := mergeSessionEnv(nil, []string{p}, envList{"MICROVM_TEST_CLI_BARE"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out, []string{"MICROVM_TEST_CLI_BARE=from-host"}) {
		t.Fatalf("out = %v", out)
	}
}

func TestDefaultVMName(t *testing.T) {
	if got := defaultVMName("/home/u/work/att/api", "att", nil); got != "att-api" {
		t.Fatalf("grouped name = %q, want att-api", got)
	}
	if got := defaultVMName("/home/u/work/att/api", "", nil); got != "api" {
		t.Fatalf("ungrouped name = %q, want api", got)
	}
	// Collision: another VM already named `api` from a different path.
	loaded := &config.Loaded{Global: &config.File{VMs: map[string]config.Spec{
		"api": {Shared: strPtr("/home/u/work/osk/api")},
	}}}
	got := defaultVMName("/home/u/work/att/api", "", &vm.Engine{Loaded: loaded})
	if !strings.HasPrefix(got, "api-") || len(got) != len("api-")+4 {
		t.Fatalf("collision name = %q, want api-<hash4>", got)
	}
	// Same path re-run keeps the plain name.
	if got := defaultVMName("/home/u/work/osk/api", "", &vm.Engine{Loaded: loaded}); got != "api" {
		t.Fatalf("same-path name = %q, want api", got)
	}
}

func TestSandboxColorStable(t *testing.T) {
	if sandboxColor("att") != sandboxColor("att") || sandboxColor("att") == "" {
		t.Fatal("sandboxColor not stable/non-empty")
	}
}

func TestSplitRunArgs(t *testing.T) {
	cases := []struct {
		args   []string
		dashAt int
		before []string
		after  []string
	}{
		{[]string{".", "curl", "https://a:b"}, -1, []string{".", "curl", "https://a:b"}, nil},
		{[]string{".", "curl", "https://a:b"}, 1, []string{"."}, []string{"curl", "https://a:b"}},
		{[]string{"."}, 1, []string{"."}, nil},
		{[]string{"curl", "x"}, 0, nil, []string{"curl", "x"}},
	}
	for _, c := range cases {
		before, after := splitRunArgs(c.args, c.dashAt)
		if fmt.Sprint(before) != fmt.Sprint(c.before) || fmt.Sprint(after) != fmt.Sprint(c.after) {
			t.Errorf("splitRunArgs(%v, %d) = (%v, %v), want (%v, %v)", c.args, c.dashAt, before, after, c.before, c.after)
		}
	}
}

func TestResolveSessionSecretsAutoInject(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/microvm-test-bus")
	if err := secrets.Set(secrets.Scope{}, "AUTO_KEY", "global-val"); err != nil {
		t.Fatal(err)
	}
	if err := secrets.Set(secrets.Scope{Kind: "vm", Name: "dev"}, "AUTO_KEY", "vm-val"); err != nil {
		t.Fatal(err)
	}
	if err := secrets.Set(secrets.Scope{Kind: "vm", Name: "other"}, "OTHER_KEY", "other-val"); err != nil {
		t.Fatal(err)
	}
	// Auto-inject: applicable secrets appear without -e.
	out := resolveSessionSecrets(&config.VM{Name: "dev"}, nil)
	if len(out) != 1 || out[0] != "AUTO_KEY=vm-val" {
		t.Fatalf("auto-inject = %v, want [AUTO_KEY=vm-val] (vm scope wins)", out)
	}
	// Explicit -e KEY=VALUE wins over the stored secret.
	out = resolveSessionSecrets(&config.VM{Name: "dev"}, envList{"AUTO_KEY=override"})
	if len(out) != 1 || out[0] != "AUTO_KEY=override" {
		t.Fatalf("explicit override = %v", out)
	}
	// Bare -e KEY resolves from the store; other VMs' secrets stay out.
	out = resolveSessionSecrets(&config.VM{Name: "dev"}, envList{"AUTO_KEY"})
	if len(out) != 1 || out[0] != "AUTO_KEY=vm-val" {
		t.Fatalf("bare -e = %v", out)
	}
	out = resolveSessionSecrets(&config.VM{Name: "fresh"}, nil)
	if len(out) != 1 || out[0] != "AUTO_KEY=global-val" {
		t.Fatalf("global auto-inject = %v", out)
	}
	// egress_secrets keys are broker-injected, never plain env.
	v := &config.VM{Name: "dev", EgressSecrets: map[string]config.EgressSecret{"AUTO_KEY": {Hosts: []string{"api.example.com"}}}}
	if out := resolveSessionSecrets(v, nil); len(out) != 0 {
		t.Fatalf("egress_secrets key auto-injected as plain env: %v", out)
	}
}

func TestCheckEgressSecretLiterals(t *testing.T) {
	v := &config.VM{EgressSecrets: map[string]config.EgressSecret{
		"OPENAI_API_KEY": {Hosts: []string{"api.openai.com"}},
	}}
	if err := checkEgressSecretLiterals(v, []string{"OPENAI_API_KEY=sk-real", "OTHER=1"}); err == nil {
		t.Fatal("literal egress secret in session env: expected error")
	}
	if err := checkEgressSecretLiterals(v, []string{"OTHER=1"}); err != nil {
		t.Fatalf("unrelated env rejected: %v", err)
	}
	if err := checkEgressSecretLiterals(&config.VM{}, []string{"OPENAI_API_KEY=sk-real"}); err != nil {
		t.Fatalf("no egress_secrets: should not reject: %v", err)
	}
}

func TestMergeSessionEnvRejectsInvalidKey(t *testing.T) {
	for _, e := range []string{"X;Y=1", "1BAD=1", "X Y=1", "=1"} {
		if _, err := mergeSessionEnv(nil, nil, envList{e}); err == nil {
			t.Fatalf("mergeSessionEnv(%q): expected error for invalid key", e)
		}
	}
	if _, err := mergeSessionEnv(nil, nil, envList{"GOOD_KEY_1=ok"}); err != nil {
		t.Fatalf("valid key rejected: %v", err)
	}
}

func TestMergeSessionEnvOverride(t *testing.T) {
	p := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(p, []byte("K=file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := mergeSessionEnv([]string{p}, nil, envList{"K=flag"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out, []string{"K=flag"}) {
		t.Fatalf("out = %v", out)
	}
}

func TestSftpQuoteRejectsControlChars(t *testing.T) {
	for _, p := range []string{"a\n!id", "a\rb", "a\x00b"} {
		if _, err := sftpQuote(p); err == nil {
			t.Errorf("sftpQuote(%q): expected error, got nil", p)
		}
	}
	got, err := sftpQuote(`a"b\c`)
	if err != nil {
		t.Fatal(err)
	}
	if got != `"a\"b\\c"` {
		t.Errorf("sftpQuote = %q, want %q", got, `"a\"b\\c"`)
	}
	if _, err := sftpQuote("/plain/path"); err != nil {
		t.Errorf("sftpQuote plain path: %v", err)
	}
}

func TestTemplateViewHidesHomeInMounts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	spec := config.Spec{Mounts: []config.Mount{
		{Host: filepath.Join(home, ".tmux.conf"), To: "~/.tmux.conf", Mode: "copy", Optional: true},
		{Host: "/etc/hostname", To: "/tmp/hostname", Mode: "ro"},
	}}
	b, err := yaml.Marshal(templateView(spec))
	if err != nil {
		t.Fatal(err)
	}
	out := string(b)
	if strings.Contains(out, home) {
		t.Fatalf("templateView leaks host home %q:\n%s", home, out)
	}
	if !strings.Contains(out, "host: ~/.tmux.conf") {
		t.Fatalf("templateView missing ~ form:\n%s", out)
	}
	if !strings.Contains(out, "host: /etc/hostname") {
		t.Fatalf("non-home host path should stay absolute:\n%s", out)
	}
}

func TestFilterEgressLog(t *testing.T) {
	entries := []egressLogEntry{
		{Action: "allow", Host: "api.example.com"},
		{Action: "deny", Host: "evil.example.com"},
		{Action: "secret_injected", Host: "api.openai.com"},
		{Action: "secret_leak_blocked", Host: "api.github.com"},
	}
	if got := filterEgressLog(entries, false, 20); len(got) != 4 {
		t.Fatalf("unfiltered = %d entries, want 4", len(got))
	}
	if got := filterEgressLog(entries, false, 2); len(got) != 2 || got[0].Action != "secret_injected" {
		t.Fatalf("last 2 = %+v", got)
	}
	if got := filterEgressLog(entries, true, 20); len(got) != 2 || got[0].Host != "evil.example.com" || got[1].Action != "secret_leak_blocked" {
		t.Fatalf("denied-only = %+v", got)
	}
	if got := filterEgressLog(nil, false, 20); got != nil {
		t.Fatalf("nil entries = %v, want nil", got)
	}
}

func writeStatusTestConfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	runErr := fn()
	_ = w.Close()
	os.Stdout = old
	return <-done, runErr
}

func TestStatusUnknownVM(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MICROVM_CONFIG", writeStatusTestConfig(t, "vms: {}\n"))
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"status", "definitely-not-a-vm-xyz"})
	if err := root.Execute(); err == nil {
		t.Fatal("status of unknown VM: expected error")
	}
}

func TestStatusRegistered(t *testing.T) {
	var out bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"--help"})
	if err := root.Execute(); err != nil {
		t.Fatalf("--help: %v", err)
	}
	if !strings.Contains(out.String(), "status") {
		t.Fatalf("help output missing status command: %q", out.String())
	}
}

func TestStatusStoppedDefinedVM(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MICROVM_CONFIG", writeStatusTestConfig(t, "vms:\n  stoppedvm:\n    use: []\n    vpn: tailscale\n"))
	out, err := captureStdout(t, func() error {
		root := newRootCmd()
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs([]string{"status", "stoppedvm", "--json"})
		return root.Execute()
	})
	if err != nil {
		t.Fatalf("status stoppedvm: %v", err)
	}
	var report struct {
		Name    string `json:"name"`
		Running bool   `json:"running"`
		VPN     []struct {
			Kind     string `json:"kind"`
			State    string `json:"state"`
			Activity string `json:"activity"`
		} `json:"vpn"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("status JSON: %v\noutput: %s", err, out)
	}
	if report.Name != "stoppedvm" || report.Running {
		t.Fatalf("report = %+v, want stoppedvm running:false", report)
	}
	if len(report.VPN) != 1 || report.VPN[0].Kind != "tailscale" || report.VPN[0].State != "down" || report.VPN[0].Activity != "unknown" {
		t.Fatalf("report.vpn = %+v, want one tailscale down/unknown", report.VPN)
	}
}

func TestStatusStoppedText(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MICROVM_CONFIG", writeStatusTestConfig(t, "vms:\n  stoppedvm:\n    use: []\n    vpn: tailscale\n"))
	out, err := captureStdout(t, func() error {
		root := newRootCmd()
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs([]string{"status", "stoppedvm"})
		return root.Execute()
	})
	if err != nil {
		t.Fatalf("status stoppedvm: %v", err)
	}
	if !strings.Contains(out, "stoppedvm  stopped") || !strings.Contains(out, "tailscale") || !strings.Contains(out, "down") {
		t.Fatalf("stopped text = %q, want name/stopped, tailscale, down", out)
	}
}

func TestStatusStoppedDiskOnly(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MICROVM_CONFIG", writeStatusTestConfig(t, "vms: {}\n"))
	dir := paths.VMStateDir("stateonly")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "disk.qcow2"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error {
		root := newRootCmd()
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs([]string{"status", "stateonly", "--json"})
		return root.Execute()
	})
	if err != nil {
		t.Fatalf("status stateonly: %v", err)
	}
	var report struct {
		Name    string          `json:"name"`
		Running bool            `json:"running"`
		VPN     json.RawMessage `json:"vpn"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("status JSON: %v\noutput: %s", err, out)
	}
	if report.Name != "stateonly" || report.Running {
		t.Fatalf("report = %+v, want stateonly running:false", report)
	}
	if string(report.VPN) != "[]" {
		t.Fatalf("report.vpn = %s, want [] only (not null)", report.VPN)
	}
}

func TestStatusInvalidName(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MICROVM_CONFIG", writeStatusTestConfig(t, "vms: {}\n"))
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"status", "bad/name"})
	if err := root.Execute(); err == nil {
		t.Fatal("status bad/name: expected error")
	}
}
