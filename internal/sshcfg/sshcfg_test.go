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

func TestGenerateWrites0600(t *testing.T) {
	l := testLoaded(t, "guest", []string{"/home/lm/.ssh/id_ed25519.pub"})
	out, err := Generate(l)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("generated ssh_config mode = %o, want 0600", fi.Mode().Perm())
	}
	// Re-generating over an existing 0644 file must tighten it too.
	if err := os.Chmod(out, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(l); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(out); fi.Mode().Perm() != 0o600 {
		t.Fatalf("regenerated ssh_config mode = %o, want 0600", fi.Mode().Perm())
	}
}

func TestInstallWrites0600(t *testing.T) {
	l := testLoaded(t, "guest", nil)
	home := os.Getenv("HOME")
	sshDir := home + "/.ssh"
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	existing := sshDir + "/config"
	if err := os.WriteFile(existing, []byte("Host other\n  HostName example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Install(l); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(existing)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("~/.ssh/config mode = %o, want 0600", fi.Mode().Perm())
	}
	if fi, err := os.Stat(existing + ".bak"); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %v (err %v), want 0600", fi, err)
	}
}

func TestGenerateUsesGlobalKeyWhenNoKeysConfigured(t *testing.T) {
	l := testLoaded(t, "guest", nil)
	out, err := Generate(l)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	wantID := os.Getenv("XDG_CONFIG_HOME") + "/microvm/id_ed25519"
	if !strings.Contains(string(data), "IdentityFile "+wantID+"\n") {
		t.Fatalf("generated config missing global IdentityFile %q:\n%s", wantID, data)
	}
	if !strings.Contains(string(data), "IdentitiesOnly yes") {
		t.Fatalf("generated config missing IdentitiesOnly:\n%s", data)
	}
	if strings.Contains(string(data), ".ssh/") {
		t.Fatalf("generated config references user ssh keys:\n%s", data)
	}
}

func TestGenerateExplicitKeysWinOverGlobal(t *testing.T) {
	l := testLoaded(t, "guest", []string{"/home/lm/.ssh/id_ed25519.pub"})
	out, err := Generate(l)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "IdentityFile /home/lm/.ssh/id_ed25519\n") {
		t.Fatalf("explicit key missing from generated config:\n%s", data)
	}
	if strings.Contains(string(data), "microvm/id_ed25519") {
		t.Fatalf("global key leaked next to explicit keys:\n%s", data)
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
