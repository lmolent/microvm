package vm

import (
	"os"
	"path/filepath"
	"testing"
)

// Re-staging an ro file on the next start must overwrite the previous
// 0444 staged file, not fail with EACCES.
func TestStageFileOverwritesReadOnly(t *testing.T) {
	dir := t.TempDir()
	if err := stageFile(dir, "file0", []byte("v1"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := stageFile(dir, "file0", []byte("v2"), 0o444); err != nil {
		t.Fatalf("second stage of read-only file: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "file0"))
	if err != nil || string(b) != "v2" {
		t.Fatalf("staged content = %q, %v; want v2", b, err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "file0")); fi.Mode().Perm() != 0o444 {
		t.Fatalf("staged perm = %o, want 0444", fi.Mode().Perm())
	}
}
