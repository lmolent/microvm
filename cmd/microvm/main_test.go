package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"microvm/internal/config"
)

func TestExtractGlobalFlagsConfigForms(t *testing.T) {
	t.Setenv("MICROVM_CONFIG", "")
	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{"--config", []string{"--config", "/x/y.yaml", "check"}, "/x/y.yaml"},
		{"--config=", []string{"--config=/x/y.yaml", "check"}, "/x/y.yaml"},
		{"-c", []string{"-c", "/x/y.yaml", "check"}, "/x/y.yaml"},
		{"-c=", []string{"-c=/x/y.yaml", "check"}, "/x/y.yaml"},
		{"after subcommand", []string{"check", "--config", "/x/y.yaml"}, "/x/y.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kept, err := extractGlobalFlags(tc.argv)
			if err != nil {
				t.Fatal(err)
			}
			if got := os.Getenv("MICROVM_CONFIG"); got != tc.want {
				t.Fatalf("MICROVM_CONFIG = %q, want %q", got, tc.want)
			}
			if len(kept) != 1 || kept[0] != "check" {
				t.Fatalf("kept = %v, want [check]", kept)
			}
		})
	}
}

func TestExtractGlobalFlagsConfigMissingValue(t *testing.T) {
	if _, err := extractGlobalFlags([]string{"--config"}); err == nil {
		t.Fatal("expected error for --config without a value")
	}
	if _, err := extractGlobalFlags([]string{"-c"}); err == nil {
		t.Fatal("expected error for -c without a value")
	}
	// A --config after -- is a guest argument, never a host flag.
	kept, err := extractGlobalFlags([]string{"run", ".", "--", "--config", "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 5 || kept[3] != "--config" {
		t.Fatalf("kept = %v, want guest args untouched", kept)
	}
}

func TestConfigInitWritesPrivateFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "microvm.yaml")
	if err := cmdConfig([]string{"init", "--path", p}); err != nil {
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
		Project: &config.File{Path: "microvm.yaml", Warnings: []string{"deprecated: `layers:`"}},
	}
	reportConfigWarnings(&buf, loaded)
	want := "warning [global.yaml]: unknown key: bogus (line 3)\nwarning [microvm.yaml]: deprecated: `layers:`\n"
	if buf.String() != want {
		t.Fatalf("warnings = %q, want %q", buf.String(), want)
	}
}

func TestSuggestCommand(t *testing.T) {
	cases := []struct{ in, want string }{
		{"statsu", "status"}, // transposition: edit distance 2
		{"chek", "check"},
		{"stat", "status"}, // prefix
		{"xyzzy", ""},      // no close match
		{"-v", ""},         // flag-like: no suggestion
	}
	for _, c := range cases {
		if got := suggestCommand(c.in, topCommands); got != c.want {
			t.Errorf("suggestCommand(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := suggestCommand("lst", []string{"set", "list", "rm"}); got != "list" {
		t.Errorf("secret suggestCommand(%q) = %q, want list", "lst", got)
	}
}

func TestParseFlagsHelpAndBadFlag(t *testing.T) {
	newFS := func() *flag.FlagSet {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		setUsage(fs, "usage: microvm test")
		fs.Bool("time", false, "")
		return fs
	}
	if err := parseFlags(newFS(), []string{"--help"}); !errors.Is(err, errHelpRequested) {
		t.Fatalf("--help: err = %v, want errHelpRequested", err)
	}
	if err := parseFlags(newFS(), []string{"-h"}); !errors.Is(err, errHelpRequested) {
		t.Fatalf("-h: err = %v, want errHelpRequested", err)
	}
	fs := newFS()
	fs.SetOutput(io.Discard)
	if err := parseFlags(fs, []string{"--bogus"}); !errors.Is(err, errFlagParse) {
		t.Fatalf("--bogus: err = %v, want errFlagParse", err)
	}
	if err := parseFlags(newFS(), []string{"--time"}); err != nil {
		t.Fatalf("--time: unexpected err %v", err)
	}
	// help after "--" is a guest argument, not a host help request.
	if err := parseFlags(newFS(), []string{"--", "--help"}); err != nil {
		t.Fatalf("-- --help: unexpected err %v", err)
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

func TestParseInterleavedFlagsAfterPositional(t *testing.T) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	var envs envList
	fs.Var(&envs, "env", "")
	fs.Var(&envs, "e", "")
	fs.Bool("detach", false, "")
	fs.String("name", "", "")
	pos, err := parseInterleaved(fs, []string{"opencode", "-e", "K=V", ".", "--name", "x"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pos, []string{"opencode", "."}) {
		t.Fatalf("pos = %v, want [opencode .]", pos)
	}
	if !reflect.DeepEqual([]string(envs), []string{"K=V"}) {
		t.Fatalf("envs = %v", envs)
	}
	if fs.Lookup("name") == nil || fs.Lookup("name").Value.String() != "x" {
		t.Fatalf("name flag not parsed: %v", fs.Lookup("name"))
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
	out, err := mergeSessionEnv(nil, envList{"MICROVM_TEST_BARE", "EXPLICIT=1"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out, []string{"MICROVM_TEST_BARE=from-host", "EXPLICIT=1"}) {
		t.Fatalf("out = %v", out)
	}
	if _, err := mergeSessionEnv(nil, envList{"MICROVM_TEST_UNSET_XYZ"}); err == nil {
		t.Fatal("expected error for unset bare env var")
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
		if _, err := mergeSessionEnv(nil, envList{e}); err == nil {
			t.Fatalf("mergeSessionEnv(%q): expected error for invalid key", e)
		}
	}
	if _, err := mergeSessionEnv(nil, envList{"GOOD_KEY_1=ok"}); err != nil {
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
	out, err := mergeSessionEnv([]string{p}, envList{"K=flag"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out, []string{"K=flag"}) {
		t.Fatalf("out = %v", out)
	}
}
