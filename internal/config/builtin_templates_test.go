package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuiltinTemplatesValidate(t *testing.T) {
	tpls := BuiltinTemplates()
	if len(tpls) < 10 {
		t.Fatalf("builtin templates = %d, want >= 10", len(tpls))
	}
	for name, spec := range tpls {
		if name == "" {
			t.Fatal("empty template name")
		}
		for _, u := range spec.Use.Items {
			if _, ok := tpls[u]; !ok {
				t.Errorf("template %s uses unknown template %s", name, u)
			}
		}
		if spec.From != "" && !isOSBase(spec.From) {
			if _, ok := tpls[spec.From]; !ok {
				t.Errorf("template %s from unknown %s", name, spec.From)
			}
		}
		if spec.Description == "" {
			t.Errorf("template %s missing description", name)
		}
	}
}

func TestGlobalDropinTemplate(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	_ = cfg
	dir := t.TempDir()
	drop := filepath.Join(dir, "templates")
	if err := os.MkdirAll(drop, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(drop, "mine.yaml"), []byte("description: \"Mine\"\npackages: [htop]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := loadDropinTemplates(drop)
	if err != nil || len(m) != 1 || m["mine"].Packages[0] != "htop" {
		t.Fatalf("drop-ins = %+v err=%v", m, err)
	}
	l := &Loaded{GlobalDropins: m}
	if _, ok := l.FindTemplate("mine"); !ok {
		t.Fatal("drop-in template not found")
	}
	if _, ok := l.FindTemplate("opencode"); !ok {
		t.Fatal("builtin still missing")
	}
}

func TestClaudeTemplateTelemetryEnv(t *testing.T) {
	c, ok := BuiltinTemplates()["claude"]
	if !ok {
		t.Fatal("claude template missing")
	}
	for _, k := range []string{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "DISABLE_TELEMETRY", "DISABLE_ERROR_REPORTING"} {
		if c.Env[k] != "1" {
			t.Fatalf("claude env %s = %q, want 1", k, c.Env[k])
		}
	}
	a, _ := BuiltinTemplates()["agy"]
	for _, m := range a.Mounts {
		if m.Host != "" || m.Keyring != "" || m.Secret != "" {
			t.Fatalf("agy template must mount no host dirs/keyring/secrets, got %+v", m)
		}
	}
}
