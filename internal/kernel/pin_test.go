package kernel

import (
	"os"
	"strings"
	"testing"
)

func TestPinnedFallbackMatchesRootPin(t *testing.T) {
	root, err := os.ReadFile("../../kernel.version")
	if err != nil {
		t.Skipf("repo-root kernel.version not available: %v", err)
	}
	if got, want := pinnedFallback(), strings.TrimSpace(string(root)); got != want {
		t.Fatalf("pinnedFallback() = %q, want %q (internal/kernel/kernel.version is out of sync with repo-root kernel.version)", got, want)
	}
}
