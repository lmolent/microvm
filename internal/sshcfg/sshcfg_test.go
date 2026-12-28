package sshcfg

import (
	"os"
	"strings"
	"testing"

	"microvm/internal/config"
)

func testLoaded(t *testing.T, user string, keys []string) *config.Loaded {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	return &config.Loaded{Global: &config.File{
		VMs: map[string]config.Spec{
			"devbox": {SSH: &config.SSHSpec{User: user, Keys: keys}},
		},
	}}
}

func TestGenerateRejectsNewlineInSSHUser(t *testing.T) {
	l := testLoaded(t, "guest\nHost *\n  ProxyCommand evil", nil)
	if _, err := Generate(l); err == nil {
		t.Fatal("Generate with newline in ssh.user: expected error, got nil")
	}
}

func TestGenerateRejectsInvalidVMName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	l := &config.Loaded{Global: &config.File{VMs: map[string]config.Spec{
		"bad\nname": {SSH: &config.SSHSpec{User: "guest"}},
	}}}
	if _, err := Generate(l); err == nil {
		t.Fatal("Generate with newline in VM name: expected error, got nil")
	}
}

func TestGenerateRejectsKeyPathWithWhitespace(t *testing.T) {
	l := testLoaded(t, "guest", []string{"/home/lm/.ssh/my key.pub"})
	if _, err := Generate(l); err == nil {
		t.Fatal("Generate with whitespace in key path: expected error, got nil")
	}
}

func TestGenerateValidVM(t *testing.T) {
	l := testLoaded(t, "guest", []string{"/home/lm/.ssh/id_ed25519.pub"})
	out, err := Generate(l)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	want := "Host vm-devbox"
	if !strings.Contains(string(data), want) {
		t.Fatalf("generated config missing %q:\n%s", want, data)
	}
}
