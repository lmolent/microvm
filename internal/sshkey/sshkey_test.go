package sshkey

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"microvm/internal/paths"
)

func TestMicrovmKeyPathHonorsXDGConfigHome(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	got := paths.MicrovmKeyPath()
	want := filepath.Join(xdg, "microvm", "id_ed25519")
	if got != want {
		t.Errorf("MicrovmKeyPath() = %s, want %s", got, want)
	}
}

func TestEnsureCreatesEd25519PairAndIsIdempotent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	priv, pub, err := Ensure()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(priv, "microvm/id_ed25519") {
		t.Errorf("priv = %s, want <config>/microvm/id_ed25519", priv)
	}
	if pub != priv+".pub" {
		t.Errorf("pub = %s, want %s", pub, priv+".pub")
	}
	privData, err := os.ReadFile(priv)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(privData), "OPENSSH PRIVATE KEY") {
		t.Errorf("priv does not look like an OpenSSH key:\n%s", string(privData))
	}
	pubData, err := os.ReadFile(pub)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(pubData)), "ssh-ed25519 ") {
		t.Errorf("pub is not an ed25519 key: %s", pubData)
	}
	if fi, _ := os.Stat(priv); fi.Mode().Perm() != 0o600 {
		t.Errorf("priv mode = %o, want 0600", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(pub); fi.Mode().Perm() != 0o644 {
		t.Errorf("pub mode = %o, want 0644", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Dir(priv)); fi.Mode().Perm() != 0o700 {
		t.Errorf("key dir mode = %o, want 0700", fi.Mode().Perm())
	}
	// Second call: same pair, private key untouched.
	priv2, pub2, err := Ensure()
	if err != nil {
		t.Fatal(err)
	}
	if priv2 != priv || pub2 != pub {
		t.Errorf("Ensure returned different paths: %s %s", priv2, pub2)
	}
	privData2, _ := os.ReadFile(priv)
	if string(privData2) != string(privData) {
		t.Error("private key was regenerated on the second Ensure call")
	}
	pubData2, _ := os.ReadFile(pub)
	if string(pubData2) != string(pubData) {
		t.Error("pubkey changed across Ensure calls")
	}
}

func TestEnsureRestoresMissingPubWithoutRegeneratingPrivate(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	priv, pub, err := Ensure()
	if err != nil {
		t.Fatal(err)
	}
	privData, _ := os.ReadFile(priv)
	pubData, _ := os.ReadFile(pub)
	if err := os.Remove(pub); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Ensure(); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(pub)
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != string(pubData) {
		t.Error("restored pubkey does not match the original")
	}
	privData2, _ := os.ReadFile(priv)
	if string(privData2) != string(privData) {
		t.Error("private key was regenerated while restoring the pubkey")
	}
}

func TestEnsureFailsWithoutSSHKeygen(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	empty := t.TempDir()
	t.Setenv("PATH", empty)
	if _, _, err := Ensure(); err == nil {
		t.Fatal("Ensure without ssh-keygen on PATH: expected error, got nil")
	}
}

func TestEffectiveKeys(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	// No user keys: just the global one.
	got := EffectiveKeys(nil)
	want := paths.MicrovmKeyPath() + ".pub"
	if len(got) != 1 || got[0] != want {
		t.Errorf("EffectiveKeys(nil) = %v, want [%s]", got, want)
	}
	// User pubkeys present: global first, then the user's, sorted.
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"z_rsa.pub", "a_ed25519.pub"} {
		if err := os.WriteFile(filepath.Join(sshDir, n), []byte("ssh-ed25519 AAAA\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_rsa"), []byte("PRIVATE"), 0o600); err != nil {
		t.Fatal(err)
	}
	got = EffectiveKeys(nil)
	wantAll := []string{
		want,
		filepath.Join(sshDir, "a_ed25519.pub"),
		filepath.Join(sshDir, "z_rsa.pub"),
	}
	if len(got) != len(wantAll) {
		t.Fatalf("EffectiveKeys(nil) = %v, want %v", got, wantAll)
	}
	for i := range wantAll {
		if got[i] != wantAll[i] {
			t.Errorf("EffectiveKeys(nil)[%d] = %s, want %s", i, got[i], wantAll[i])
		}
	}
	// Explicit keys still win alone.
	explicit := []string{"/home/lm/.ssh/id_ed25519.pub", "ssh-ed25519 AAAA inline"}
	got = EffectiveKeys(explicit)
	if len(got) != 2 || got[0] != explicit[0] || got[1] != explicit[1] {
		t.Errorf("EffectiveKeys(explicit) = %v, want passthrough %v", got, explicit)
	}
}

func TestIdentities(t *testing.T) {
	got := Identities([]string{
		"/home/lm/.ssh/id_ed25519.pub",
		"ssh-ed25519 AAAA inline",
		"/opt/keys/other.pub",
	})
	want := []string{"/home/lm/.ssh/id_ed25519", "/opt/keys/other"}
	if len(got) != len(want) {
		t.Fatalf("Identities = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Identities[%d] = %s, want %s", i, got[i], want[i])
		}
	}
}
