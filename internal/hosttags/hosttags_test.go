package hosttags

import (
	"os"
	"path/filepath"
	"testing"

	"microvm/internal/config"
)

func TestNamespaceDistinctForCaseAndUnderscore(t *testing.T) {
	if namespace("foo") == namespace("FOO") {
		t.Fatal("namespace(foo) == namespace(FOO): collision")
	}
	if namespace("foo") == namespace("foo_bar") {
		t.Fatal("namespace(foo) == namespace(foo_bar): collision")
	}
	if namespace("FOO") == namespace("foo_bar") {
		t.Fatal("namespace(FOO) == namespace(foo_bar): collision")
	}
}

func TestPruneDoesNotDeleteHashedVariant(t *testing.T) {
	dir := t.TempDir()
	plain := namespace("foo")
	hashed := namespace("FOO")
	plainFile := plain + "-foot.desktop"
	hashedFile := hashed + "-foot.desktop"
	for _, f := range []string{plainFile, hashedFile} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := prune(plain, [][2]string{{"desktop", dir}}, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, plainFile)); !os.IsNotExist(err) {
		t.Fatalf("plain launcher %s should be pruned", plainFile)
	}
	if _, err := os.Stat(filepath.Join(dir, hashedFile)); err != nil {
		t.Fatalf("hashed variant launcher %s was wrongly pruned: %v", hashedFile, err)
	}
}

func TestLauncherEntryRejectsControlChars(t *testing.T) {
	if _, err := launcherEntry("/usr/bin/microvm", "devbox", "foot\n[Desktop Action]\nExec=evil", "", config.AppSpec{Name: "foot"}); err == nil {
		t.Fatal("launcherEntry with newline in app name: expected error")
	}
	if _, err := launcherEntry("/usr/bin/microvm", "devbox", "foot", "", config.AppSpec{Name: "foot", WMClass: "foot\nExec=evil"}); err == nil {
		t.Fatal("launcherEntry with newline in WMClass: expected error")
	}
	if _, err := launcherEntry("/usr/bin/microvm", "devbox", "foot", "icon\nExec=evil", config.AppSpec{Name: "foot"}); err == nil {
		t.Fatal("launcherEntry with newline in icon: expected error")
	}
	if _, err := launcherEntry("/usr/bin/microvm", "devbox", "foot", "", config.AppSpec{Name: "foot"}); err != nil {
		t.Fatalf("launcherEntry valid: %v", err)
	}
}
