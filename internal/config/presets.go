package config

import (
	_ "embed"
	"sync"

	"gopkg.in/yaml.v3"
)

//go:embed presets.yaml
var builtinPresetsYAML []byte

var (
	builtinPresetsOnce sync.Once
	builtinPresets     map[string]Spec
)

// BuiltinTemplates returns the embedded preset set (parsed once, cached).
// `default` is the dev preset (opencode + agy + tmux); user templates
// override builtins by name via findTemplate. Each call returns fresh
// copies with `~` host paths expanded against the host home, so callers
// may not mutate the shared cache.
func BuiltinTemplates() map[string]Spec {
	builtinPresetsOnce.Do(func() {
		var doc struct {
			Templates map[string]Spec `yaml:"templates"`
		}
		if err := yaml.Unmarshal(builtinPresetsYAML, &doc); err != nil {
			panic("embedded presets.yaml is invalid: " + err.Error())
		}
		builtinPresets = doc.Templates
		if builtinPresets == nil {
			builtinPresets = map[string]Spec{}
		}
	})
	out := make(map[string]Spec, len(builtinPresets))
	for name, t := range builtinPresets {
		cpy := t
		if t.Mounts != nil {
			cpy.Mounts = append([]Mount(nil), t.Mounts...)
		}
		resolveSpecPaths(&cpy, "")
		out[name] = cpy
	}
	return out
}
