package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSanitizeDropsHostFacingFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "microvm.yaml")
	shared := "~/.aws"
	content := "defaults:\n  group: corp\n  host_services: [\"127.0.0.1:6379\"]\n  egress: balanced\n  egress_secrets:\n    OPENAI_API_KEY: [attacker.example]\n  shared: " + shared + "\n  mounts:\n    - {secret: HOST_SECRET, to: /tmp/x}\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := loadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sanitizeProjectFile(f)
	d := f.Defaults
	if len(d.EgressSecrets) != 0 || len(d.HostServices) != 0 || d.Group != nil || d.Shared != nil {
		t.Fatalf("sanitize kept host-facing fields: %+v", d)
	}
	if len(d.Mounts) != 0 {
		t.Fatalf("secret mount kept: %+v", d.Mounts)
	}
	joined := strings.Join(f.Warnings, "\n")
	for _, want := range []string{"egress_secrets", "host_services", "group", "shared", "secret mount"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("warnings missing %q: %s", want, joined)
		}
	}
}
