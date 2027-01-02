package vm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSensitiveOverlapCredentialDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, d := range []string{".aws", ".kube", ".gnupg", ".docker", filepath.Join(".config", "gh"), filepath.Join(".config", "gcloud")} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o700); err != nil {
			t.Fatal(err)
		}
		if got := sensitiveOverlap(filepath.Join(home, d)); got == "" {
			t.Fatalf("sensitiveOverlap(%s) = \"\", want blocked", d)
		}
	}
	if got := sensitiveOverlap(t.TempDir()); got != "" {
		t.Fatalf("clean workspace flagged: %s", got)
	}
}
