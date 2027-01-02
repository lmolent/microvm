package config

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"microvm/internal/paths"
)

//go:embed templates/*.yaml
var builtinTemplateFS embed.FS

var (
	builtinTemplatesOnce sync.Once
	builtinTemplates     map[string]Spec
)

// BuiltinTemplates returns the embedded templates (one file per
// template under templates/*.yaml; filename stem is the name).
// `default` composes opencode + agy; user templates override
// builtins by name via findTemplate. Fresh copies with `~` host
// paths expanded on each call.
func BuiltinTemplates() map[string]Spec {
	builtinTemplatesOnce.Do(func() {
		entries, err := builtinTemplateFS.ReadDir("templates")
		if err != nil {
			panic("embedded templates dir unreadable: " + err.Error())
		}
		m := map[string]Spec{}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
				continue
			}
			data, err := builtinTemplateFS.ReadFile("templates/" + e.Name())
			if err != nil {
				panic("embedded template " + e.Name() + ": " + err.Error())
			}
			var spec Spec
			if err := yaml.Unmarshal(data, &spec); err != nil {
				panic(fmt.Sprintf("embedded template %s: %v", e.Name(), err))
			}
			m[strings.TrimSuffix(e.Name(), ".yaml")] = spec
		}
		builtinTemplates = m
	})
	out := make(map[string]Spec, len(builtinTemplates))
	for name, t := range builtinTemplates {
		cpy := t
		if t.Mounts != nil {
			cpy.Mounts = append([]Mount(nil), t.Mounts...)
		}
		resolveSpecPaths(&cpy, "")
		out[name] = cpy
	}
	return out
}

// loadDropinTemplates loads standalone <name>.yaml/.yml Spec files
// from dir. Returns nil when the dir is absent.
func loadDropinTemplates(dir string) (map[string]Spec, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := map[string]Spec{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		var spec Spec
		if err := yaml.Unmarshal(data, &spec); err != nil {
			return nil, fmt.Errorf("template drop-in %s: %w", e.Name(), err)
		}
		resolveSpecPaths(&spec, dir)
		out[strings.TrimSuffix(e.Name(), ext)] = spec
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ProjectDropinDir is <projectDir>/.microvm/templates.
func ProjectDropinDir(projectDir string) string {
	return filepath.Join(projectDir, ".microvm", "templates")
}

// GlobalDropinDir is <config-home>/microvm/templates.
func GlobalDropinDir() string {
	return filepath.Join(filepath.Dir(paths.GlobalConfig()), "templates")
}
