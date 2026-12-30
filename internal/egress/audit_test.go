package egress

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditLogWrites0600JSONL(t *testing.T) {
	dir := t.TempDir()
	log, err := OpenAudit("devbox", dir)
	if err != nil {
		t.Fatal(err)
	}
	log.Log("deny", "tcp", "evil.example.com", 443, "203.0.113.9", "not in egress policy")
	log.Log("allow", "tcp", "api.example.com", 443, "203.0.113.10", "")
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("log.jsonl mode = %o, want 0600", fi.Mode().Perm())
	}
	data, err := os.ReadFile(filepath.Join(dir, "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("bad JSONL line %q: %v", line, err)
		}
		entries = append(entries, e)
	}
	if len(entries) != 2 || entries[0]["action"] != "deny" || entries[0]["vm"] != "devbox" || entries[1]["action"] != "allow" {
		t.Fatalf("entries = %v", entries)
	}
}
