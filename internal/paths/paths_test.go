package paths

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidName(t *testing.T) {
	for _, ok := range []string{"devbox", "my.vm", "a-b_c", "x"} {
		if !ValidName(ok) {
			t.Errorf("ValidName(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", ".", "..", "../etc", "a/b", "a\\b", "-x", "/abs"} {
		if ValidName(bad) {
			t.Errorf("ValidName(%q) = true, want false", bad)
		}
	}
}

func TestVMStateDirNeverEscapes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, name := range []string{"..", "../../etc", "a/b", "-x"} {
		dir := VMStateDir(name)
		rel, err := filepath.Rel(StateDir(), dir)
		if err != nil || strings.HasPrefix(rel, "..") {
			t.Errorf("VMStateDir(%q) = %s escapes %s", name, dir, StateDir())
		}
		if rel == "." {
			t.Errorf("VMStateDir(%q) = state root itself", name)
		}
	}
	// BootstrapDir must stay under ~/.config/microvm/bootstrap.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := BootstrapDir("..")
	if !strings.HasPrefix(dir, filepath.Join(os.Getenv("HOME"), ".config", "microvm", "bootstrap")+string(filepath.Separator)) {
		t.Errorf("BootstrapDir(\"..\") = %s escapes bootstrap root", dir)
	}
}

func TestMicrovmKeyPathFallsBackToHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	if got, want := MicrovmKeyPath(), filepath.Join(home, ".config", "microvm", "id_ed25519"); got != want {
		t.Errorf("MicrovmKeyPath() = %s, want %s", got, want)
	}
}

func TestBootstrapDirHonorsXDGConfigHome(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if got, want := BootstrapDir("devbox"), filepath.Join(xdg, "microvm", "bootstrap", "devbox"); got != want {
		t.Errorf("BootstrapDir = %s, want %s", got, want)
	}
}
