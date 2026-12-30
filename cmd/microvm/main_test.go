package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"microvm/internal/config"
)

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
	if err == nil || !strings.Contains(err.Error(), "check") {
		t.Fatalf("unknown command chek: err = %v, want suggestion mentioning check", err)
	}
}

func TestPersistentConfigFlagSetsEnv(t *testing.T) {
	t.Setenv("MICROVM_CONFIG", "")
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"check", "--config", filepath.Join(t.TempDir(), "alt.yaml")})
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
	ws, mounts, toks, tmpl, err := classifyRunPositional([]string{"opencode", "."}, find)
	if err != nil {
		t.Fatal(err)
	}
	if tmpl != "opencode" || ws != "." || len(toks) != 0 || len(mounts) != 0 {
		t.Fatalf("got ws=%q mounts=%v toks=%v tmpl=%q", ws, mounts, toks, tmpl)
	}
	// `run . make test` — "make" is not a template, so it is a guest command.
	ws, _, toks, tmpl, err = classifyRunPositional([]string{".", "make", "test"}, find)
	if err != nil {
		t.Fatal(err)
	}
	if tmpl != "" || ws != "." || !reflect.DeepEqual(toks, []string{"make", "test"}) {
		t.Fatalf("got ws=%q toks=%v tmpl=%q", ws, toks, tmpl)
	}
	// `run dev . make test` — template + trailing command.
	_, _, toks, tmpl, err = classifyRunPositional([]string{"dev", ".", "make", "test"}, find)
	if err != nil || tmpl != "dev" || !reflect.DeepEqual(toks, []string{"make", "test"}) {
		t.Fatalf("got toks=%v tmpl=%q err=%v", toks, tmpl, err)
	}
	// Invalid mount is an error, not a silent drop.
	if _, _, _, _, err := classifyRunPositional([]string{"x:y:zz"}, find); err == nil {
		t.Fatal("expected error for invalid mount x:y:zz")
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

func TestParseKeyringUsername(t *testing.T) {
	cases := []struct {
		in   string
		want secretScope
		name string
		ok   bool
	}{
		{"global:TOKEN", secretScope{}, "TOKEN", true},
		{"global:A:B", secretScope{}, "A:B", true},
		{"vm:akv:TOKEN", secretScope{Kind: "vm", Name: "akv"}, "TOKEN", true},
		{"vm:akv:MY:TOKEN", secretScope{Kind: "vm", Name: "akv"}, "MY:TOKEN", true},
		{"group:dev:K", secretScope{Kind: "group", Name: "dev"}, "K", true},
		{"global:", secretScope{}, "", false},
		{"vm:akv:", secretScope{}, "", false},
		{"garbage", secretScope{}, "", false},
	}
	for _, c := range cases {
		sc, name, ok := parseKeyringUsername(c.in)
		if ok != c.ok || sc != c.want || name != c.name {
			t.Errorf("parseKeyringUsername(%q) = (%+v, %q, %v), want (%+v, %q, %v)", c.in, sc, name, ok, c.want, c.name, c.ok)
		}
	}
	// Round-trip through keyringUsername for colon-containing names.
	for _, sc := range []secretScope{{}, {Kind: "vm", Name: "akv"}} {
		got, name, ok := parseKeyringUsername(keyringUsername(sc, "A:B"))
		if !ok || got != sc || name != "A:B" {
			t.Errorf("round-trip %+v = (%+v, %q, %v)", sc, got, name, ok)
		}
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

func TestSecretStoreRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/microvm-test-bus")
	if err := secretSet("MY_TOKEN", "s3cr3t\n"); err != nil {
		t.Fatal(err)
	}
	if v, ok := secretGet("MY_TOKEN"); !ok || v != "s3cr3t" {
		t.Fatalf("secretGet = %q, %v", v, ok)
	}
	if names, _ := secretList(); !reflect.DeepEqual(names, []string{"global MY_TOKEN"}) {
		t.Fatalf("secretList = %v", names)
	}
	if _, ok := secretGet("UNSET"); ok {
		t.Fatal("expected miss for unset secret")
	}
	if err := secretSet("../escape", "x"); err == nil {
		t.Fatal("expected error for path-traversal secret name")
	}
}

func TestSecretStoreScopes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/microvm-test-bus")
	vmSc := secretScope{Kind: "vm", Name: "akv"}
	grpSc := secretScope{Kind: "group", Name: "dev"}
	if err := secretSet("K", "global-val"); err != nil {
		t.Fatal(err)
	}
	if err := secretSetScoped(grpSc, "K", "group-val"); err != nil {
		t.Fatal(err)
	}
	if err := secretSetScoped(vmSc, "K", "vm-val"); err != nil {
		t.Fatal(err)
	}
	if err := secretSetScoped(vmSc, "ONLY_VM", "x"); err != nil {
		t.Fatal(err)
	}
	// precedence: vm > group > global
	if v, sc, ok := secretLookup("K", []secretScope{vmSc, grpSc, {}}); !ok || v != "vm-val" || sc != vmSc {
		t.Fatalf("lookup with vm = %q %v %v", v, sc, ok)
	}
	if v, sc, ok := secretLookup("K", []secretScope{grpSc, {}}); !ok || v != "group-val" || sc != grpSc {
		t.Fatalf("lookup without vm = %q %v %v", v, sc, ok)
	}
	if v, _, ok := secretLookup("K", []secretScope{{}}); !ok || v != "global-val" {
		t.Fatalf("global lookup = %q %v", v, ok)
	}
	if _, _, ok := secretLookup("ONLY_VM", []secretScope{{}}); ok {
		t.Fatal("vm-scoped secret must not leak into global lookup")
	}
	names, _ := secretList()
	want := []string{"global K", "group:dev K", "vm:akv K", "vm:akv ONLY_VM"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("secretList = %v, want %v", names, want)
	}
	if _, err := parseSecretScope("akv", "dev"); err == nil {
		t.Fatal("expected error for --vm and --group together")
	}
	if err := secretSetScoped(secretScope{Kind: "vm", Name: "../evil"}, "K", "x"); err == nil {
		t.Fatal("expected error for path-traversal scope name")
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
