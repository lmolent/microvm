package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"microvm/internal/config"
)

// Regression: `microvm run .` failed on machines where
// ~/.local/share/opencode/auth.json is a symlink (dotfiles-managed
// checkout) because the mount loop rejected every top-level symlink.
// A symlink mount must resolve to its target instead.
func TestResolveMountHostPathFollowsFileSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real", "auth.json")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "auth.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	got, skip, err := resolveMountHostPath("devbox", link, link, false)
	if err != nil {
		t.Fatalf("resolveMountHostPath: %v", err)
	}
	if skip {
		t.Fatal("skip = true, want false")
	}
	if got != target {
		t.Fatalf("resolved = %s, want target %s", got, target)
	}
}

func TestResolveMountHostPathFollowsDirSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "realdir")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "linkdir")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	got, skip, err := resolveMountHostPath("devbox", link, link, false)
	if err != nil || skip || got != target {
		t.Fatalf("resolved=%s skip=%v err=%v, want %s/false/nil", got, skip, err, target)
	}
}

func TestResolveMountHostPathPlainFileUnchanged(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, skip, err := resolveMountHostPath("devbox", f, f, false)
	if err != nil || skip || got != f {
		t.Fatalf("resolved=%s skip=%v err=%v, want %s/false/nil", got, skip, err, f)
	}
}

func TestResolveMountHostPathDanglingOptionalSkips(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "missing-target"), link); err != nil {
		t.Fatal(err)
	}
	_, skip, err := resolveMountHostPath("devbox", link, link, true)
	if err != nil || !skip {
		t.Fatalf("skip=%v err=%v, want skip=true, err=nil", skip, err)
	}
}

func TestResolveMountHostPathDanglingRequiredErrors(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "missing-target"), link); err != nil {
		t.Fatal(err)
	}
	_, skip, err := resolveMountHostPath("devbox", link, link, false)
	if err == nil || skip {
		t.Fatalf("skip=%v err=%v, want a not-found error", skip, err)
	}
	if !strings.Contains(err.Error(), "not found on host") {
		t.Fatalf("err = %q, want not-found message", err)
	}
}

func TestResolveMountHostPathMissingOptionalSkips(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	_, skip, err := resolveMountHostPath("devbox", missing, missing, true)
	if err != nil || !skip {
		t.Fatalf("skip=%v err=%v, want skip=true, err=nil", skip, err)
	}
}

func TestResolveMountHostPathMissingRequiredErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	_, skip, err := resolveMountHostPath("devbox", missing, missing, false)
	if err == nil || skip {
		t.Fatalf("skip=%v err=%v, want a not-found error", skip, err)
	}
	if !strings.Contains(err.Error(), "not found on host") || !strings.Contains(err.Error(), "optional") {
		t.Fatalf("err = %q, want not-found message with optional hint", err)
	}
}

func TestResolveMountHostPathSymlinkLoopErrors(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	if err := os.Symlink(b, a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(a, b); err != nil {
		t.Fatal(err)
	}
	_, skip, err := resolveMountHostPath("devbox", a, a, false)
	if err == nil || skip {
		t.Fatalf("skip=%v err=%v, want a loop error", skip, err)
	}
}

// Pure helpers that previously had no tests.
func TestResolveInit(t *testing.T) {
	cases := []struct {
		desired, detected, wantMode, wantParam string
	}{
		{"", "systemd", "systemd", ""},
		{"", "busybox", "busybox", "init=/init"},
		{"auto", "systemd", "systemd", ""},
		{"auto", "", "busybox", "init=/init"},
		{"busybox", "systemd", "busybox", "init=/init"},
		{"systemd", "busybox", "systemd", ""},
		{"/sbin/myinit", "systemd", "custom", "init=/sbin/myinit"},
	}
	for _, c := range cases {
		mode, param := ResolveInit(c.desired, c.detected)
		if mode != c.wantMode || param != c.wantParam {
			t.Errorf("ResolveInit(%q, %q) = %q, %q; want %q, %q", c.desired, c.detected, mode, param, c.wantMode, c.wantParam)
		}
	}
}

func TestExpandGuestAndHostPath(t *testing.T) {
	if got := expandGuestPath("~", "guest"); got != "/home/guest" {
		t.Errorf("expandGuestPath(~) = %q", got)
	}
	if got := expandGuestPath("~/x/y", "guest"); got != "/home/guest/x/y" {
		t.Errorf("expandGuestPath(~/x/y) = %q", got)
	}
	if got := expandGuestPath("/abs", "guest"); got != "/abs" {
		t.Errorf("expandGuestPath(/abs) = %q", got)
	}
	if got := expandHostPath("~", "/home/lm"); got != "/home/lm" {
		t.Errorf("expandHostPath(~) = %q", got)
	}
	if got := expandHostPath("~/x", "/home/lm"); got != "/home/lm/x" {
		t.Errorf("expandHostPath(~/x) = %q", got)
	}
	if got := expandHostPath("/abs", "/home/lm"); got != "/abs" {
		t.Errorf("expandHostPath(/abs) = %q", got)
	}
}

func TestAllocPortSkipsUsed(t *testing.T) {
	p, err := allocPort(2200, map[int]bool{2200: true, 2201: true})
	if err != nil {
		t.Fatal(err)
	}
	if p < 2202 {
		t.Fatalf("allocPort(2200, used 2200-2201) = %d, want >= 2202", p)
	}
	// Exhausting the range by marking every candidate used must error.
	used := map[int]bool{}
	for i := 0; i < 200; i++ {
		used[2200+i] = true
	}
	if _, err := allocPort(2200, used); err == nil {
		t.Fatal("allocPort with all 200 used: expected error")
	}
}

func TestSensitiveOverlapSymlinkToSSH(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(home, "workspace")
	if err := os.Symlink(sshDir, ws); err != nil {
		t.Fatal(err)
	}
	if got := sensitiveOverlap(ws); got == "" {
		t.Fatal("sensitiveOverlap(symlink -> ~/.ssh) = \"\", want overlap")
	}
	plain := filepath.Join(home, "proj")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := sensitiveOverlap(plain); got != "" {
		t.Fatalf("sensitiveOverlap(plain dir) = %q, want \"\"", got)
	}
}

func TestSensitiveMountOverlap(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Directory and single-file host mounts into sensitive dirs are flagged.
	for _, m := range []config.Mount{
		{Host: "~/.ssh"},
		{Host: filepath.Join(home, ".config", "microvm", "secrets", "token")},
	} {
		if got := sensitiveMountOverlap([]config.Mount{m}); got == "" {
			t.Errorf("sensitiveMountOverlap(%q) = \"\", want overlap", m.Host)
		}
	}
	// Inline and keyring mounts have no host path and are not flagged here
	// (keyring mounts from project configs are stripped at load time).
	for _, m := range []config.Mount{
		{Inline: "hello", To: "/etc/test.conf"},
		{Keyring: "gemini/antigravity-unified", To: "~/.gemini/token"},
		{Host: filepath.Join(home, "proj", "data")},
	} {
		if got := sensitiveMountOverlap([]config.Mount{m}); got != "" {
			t.Errorf("sensitiveMountOverlap(%+v) = %q, want \"\"", m, got)
		}
	}
}

func TestPidIsQEMURejectsSelf(t *testing.T) {
	if pidIsQEMU(os.Getpid(), "microvm-devbox") {
		t.Fatal("pidIsQEMU(self) = true, want false (test binary is not qemu)")
	}
	if pidIsQEMU(999999, "microvm-devbox") {
		t.Fatal("pidIsQEMU(nonexistent) = true, want false")
	}
	if processCmdlineContains(999999, "qemu-system") {
		t.Fatal("processCmdlineContains(nonexistent) = true, want false")
	}
}
