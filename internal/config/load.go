package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"microvm/internal/paths"
)

func ProjectCandidates(dir string) []string {
	return []string{
		filepath.Join(dir, "microvm.yaml"),
		filepath.Join(dir, "microvm.yml"),
	}
}

// FindProjectConfig returns the nearest project config at or above dir,
// walking up to the filesystem root. "" when none exists.

func FindProjectConfig(dir string) string {
	for {
		for _, c := range ProjectCandidates(dir) {
			if _, err := os.Stat(c); err == nil {
				return c
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// Load parses global + project configs (project dir defaults to cwd).
// Missing files are not an error. An explicit $MICROVM_CONFIG (set by
// --config) is the sole config: the project source is not merged, and a
// missing explicit file is an error.

func Load(projectDir string) (*Loaded, error) {
	if projectDir == "" {
		projectDir, _ = os.Getwd()
	}
	l := &Loaded{ProjectDir: projectDir}
	if gp := os.Getenv("MICROVM_CONFIG"); gp != "" {
		g, err := loadFile(gp)
		if err != nil {
			return nil, fmt.Errorf("config %s: %w", gp, err)
		}
		l.Explicit = true
		l.Global = g
		if d, err := loadDropinTemplates(filepath.Join(filepath.Dir(gp), "templates")); err == nil {
			l.GlobalDropins = d
		}
		l.Adhoc = loadAdhoc()
		return l, nil
	}
	gp := paths.GlobalConfig()
	if _, err := os.Stat(gp); err == nil {
		g, err := loadFile(gp)
		if err != nil {
			return nil, fmt.Errorf("global config %s: %w", gp, err)
		}
		l.Global = g
	}
	if c := FindProjectConfig(projectDir); c != "" {
		p, err := loadFile(c)
		if err != nil {
			return nil, fmt.Errorf("project config %s: %w", c, err)
		}
		// A project config is untrusted input: it may not grant host
		// authority. allow_sensitive and artifact/kernel/image URLs
		// belong to the global config (or --config), not to a cloned
		// repository.
		sanitizeProjectFile(p)
		l.Project = p
	}
	if d, err := loadDropinTemplates(GlobalDropinDir()); err != nil {
		l.Warnings = append(l.Warnings, "global template drop-ins: "+err.Error())
	} else {
		l.GlobalDropins = d
	}
	if d, err := loadDropinTemplates(ProjectDropinDir(projectDir)); err != nil {
		l.Warnings = append(l.Warnings, "project template drop-ins: "+err.Error())
	} else if len(d) > 0 {
		// Project drop-ins are untrusted: sanitize like a
		// project microvm.yaml.
		sf := &File{Path: filepath.Join(projectDir, "microvm.yaml"), Templates: d}
		sanitizeProjectFile(sf)
		l.ProjectDropins = sf.Templates
	}
	l.Adhoc = loadAdhoc()
	if l.Global == nil && l.Project == nil && l.Adhoc == nil {
		l.Warnings = append(l.Warnings,
			"no config found: create one with `microvm config init`")
	}
	return l, nil
}

// sanitizeProjectFile drops host-authority fields from a project config:
// allow_sensitive, artifact/kernel/image URLs, and host-facing paths
// (mounts, env_file, ssh keys, vpn_conf/ts_authkey, autostart, apps)
// pointing outside the project directory. A warning records every
// dropped field so the restriction is visible, not silent. Templates
// are sanitized too: a project template must not smuggle these fields
// into VMs that use it via use:/from:.

func loadAdhoc() *File {
	root := paths.StateDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	f := &File{Path: "(adhoc)", VMs: map[string]Spec{}}
	for _, e := range entries {
		if !e.IsDir() || !paths.ValidName(e.Name()) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, e.Name(), "spec.yaml"))
		if err != nil {
			continue
		}
		var s Spec
		if yaml.Unmarshal(data, &s) != nil {
			continue
		}
		f.VMs[e.Name()] = s
	}
	if len(f.VMs) == 0 {
		return nil
	}
	return f
}

// SaveVMState persists an ad-hoc VM's spec to its state dir (spec.yaml), so
// VMs created by `microvm run --name` survive across terminals and reconnect
// via the adhoc config recipe. `microvm rm` removes the whole state dir.

func SaveVMState(name string, spec Spec) error {
	dir := paths.VMStateDir(name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := yaml.Marshal(spec)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "spec.yaml"), data, 0o600)
}

// decodeFlat decodes the top-level fields of a config document (everything
// except the section keys) into a Spec, for flat project configs. The bool
// reports whether any flat fields were present; a decode error (e.g. a
// mistyped flat field) is returned instead of silently dropping the fields.

func decodeFlat(data []byte) (Spec, bool, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil || root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return Spec{}, false, nil
	}
	top := root.Content[0]
	if top.Kind != yaml.MappingNode {
		return Spec{}, false, nil
	}
	sections := map[string]bool{"version": true, "defaults": true, "vms": true, "templates": true, "artifacts_url": true, "profiles": true, "groups": true}
	flat := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	any := false
	for i := 0; i+1 < len(top.Content); i += 2 {
		if !sections[top.Content[i].Value] {
			flat.Content = append(flat.Content, top.Content[i], top.Content[i+1])
			any = true
		}
	}
	if !any {
		return Spec{}, false, nil
	}
	var spec Spec
	if err := flat.Decode(&spec); err != nil {
		return Spec{}, true, fmt.Errorf("flat config: %w", err)
	}
	return spec, true, nil
}

func loadFile(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f := &File{Path: path, VMs: map[string]Spec{}, Templates: map[string]Spec{}}
	if err := yaml.Unmarshal(data, f); err != nil {
		return nil, err
	}
	// Legacy `layers:` was removed in favour of `templates:`.
	if hasKey(data, "layers") {
		return nil, fmt.Errorf("`layers:` is no longer supported — rename the block to `templates:`")
	}
	if err := checkRemovedVPNKeys(data); err != nil {
		return nil, err
	}
	// Only schema version 1 exists; a future version must be rejected
	// loudly instead of being silently misread. Absent (0) is the default.
	if f.Version < 0 || f.Version > 1 {
		return nil, fmt.Errorf("unsupported config version %d (supported: 1; omit version for the default)", f.Version)
	}
	// Flat config: top-level fields (outside the section keys) act as
	// defaults, so a project microvm.yaml can be 4 lines long. Mixing
	// flat fields with an explicit defaults: block is ambiguous — pick
	// one style instead of silently letting defaults: win.
	if flat, ok, ferr := decodeFlat(data); ferr != nil {
		return nil, ferr
	} else if ok {
		if hasKey(data, "defaults") {
			return nil, fmt.Errorf("flat top-level fields and defaults: are mixed — use flat fields or a defaults: block, not both")
		}
		f.Defaults = flat
	}
	dir := filepath.Dir(path)
	for name, t := range f.Templates {
		resolveSpecPaths(&t, dir)
		f.Templates[name] = t
	}
	resolveSpecPaths(&f.Defaults, dir)
	for name, v := range f.VMs {
		resolveSpecPaths(&v, dir)
		f.VMs[name] = v
	}
	for name, g := range f.Groups {
		resolveSpecPaths(&g, dir)
		f.Groups[name] = g
	}
	for _, u := range unknownKeys(data) {
		f.Warnings = append(f.Warnings, "unknown key: "+u)
	}
	for _, n := range f.sortedVMNames() {
		if !paths.ValidName(n) {
			f.Warnings = append(f.Warnings, fmt.Sprintf("invalid VM name %q (must be a single path segment, no '/', '..' or leading '-')", n))
		}
	}
	for n := range f.Templates {
		if !paths.ValidName(n) {
			f.Warnings = append(f.Warnings, fmt.Sprintf("invalid template name %q (must be a single path segment)", n))
		}
	}
	f.collectWarnings()
	return f, nil
}

// checkRemovedVPNKeys rejects the pre-nesting top-level VPN blocks:
// their parameters now live under the `vpn:` mapping, keyed by kind.
func checkRemovedVPNKeys(data []byte) error {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil || root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return nil
	}
	top := root.Content[0]
	if top.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(top.Content); i += 2 {
		key, val := top.Content[i].Value, top.Content[i+1]
		// Flat configs put Spec fields at the top level.
		if key == "gateway" || key == "tailscale" || key == "vpn_conf" {
			return fmt.Errorf("`%s:` was removed — use `vpn.%s:`", key, removedVPNKeyTarget(key))
		}
		if key != "defaults" && key != "templates" && key != "vms" {
			continue
		}
		if val.Kind != yaml.MappingNode {
			continue
		}
		// defaults is a single Spec; templates/vms map names to Specs.
		checkSpec := func(specNode *yaml.Node, where string) error {
			if specNode == nil || specNode.Kind != yaml.MappingNode {
				return nil
			}
			for j := 0; j+1 < len(specNode.Content); j += 2 {
				switch specNode.Content[j].Value {
				case "gateway":
					return fmt.Errorf("%s: `gateway:` was removed — use `vpn.openconnect:`", where)
				case "tailscale":
					return fmt.Errorf("%s: `tailscale:` was removed — use `vpn.tailscale:`", where)
				case "vpn_conf":
					return fmt.Errorf("%s: `vpn_conf:` was removed — use `vpn.wg.vpn_conf:`", where)
				}
			}
			return nil
		}
		if key == "defaults" {
			if err := checkSpec(val, "defaults"); err != nil {
				return err
			}
			continue
		}
		for k := 0; k+1 < len(val.Content); k += 2 {
			if err := checkSpec(val.Content[k+1], key+":"+val.Content[k].Value); err != nil {
				return err
			}
		}
	}
	return nil
}

func removedVPNKeyTarget(key string) string {
	switch key {
	case "gateway":
		return "openconnect"
	case "tailscale":
		return "tailscale"
	}
	return "wg.vpn_conf"
}

func hasKey(data []byte, key string) bool {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil || root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return false
	}
	top := root.Content[0]
	if top.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(top.Content); i += 2 {
		if top.Content[i].Value == key {
			return true
		}
	}
	return false
}

// resolveSpecPaths makes host paths in a spec absolute relative to the
// config file directory (`~` expands via ExpandPath), recording the
// directory on each mount for later resolution. `To` is deliberately
// left in `~/…` form: it expands against the *guest* user at start.

func resolveSpecPaths(t *Spec, dir string) {
	t.dir = dir
	resolveHostPath := func(p string) string {
		if p == "" {
			return p
		}
		if strings.HasPrefix(p, "~") {
			if abs, err := ExpandPath(p); err == nil {
				return abs
			}
			return p
		}
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	for i := range t.Mounts {
		t.Mounts[i].baseDir = dir
		if t.Mounts[i].Host == "~" || strings.HasPrefix(t.Mounts[i].Host, "~/") {
			t.Mounts[i].origHome = true
			if t.Mounts[i].To == "" {
				t.Mounts[i].To = t.Mounts[i].Host
			}
		}
		if t.Mounts[i].Host != "" {
			t.Mounts[i].Host = resolveHostPath(t.Mounts[i].Host)
		}
	}
}

// unknownKeys walks the raw document and reports keys outside the schema.

func unknownKeys(data []byte) []string {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil || root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return nil
	}
	top := root.Content[0]
	if top.Kind != yaml.MappingNode {
		return nil
	}
	var out []string
	topKnown := specKeys()
	topKnown["version"] = true
	topKnown["defaults"] = true
	topKnown["vms"] = true
	topKnown["templates"] = true
	topKnown["artifacts_url"] = true
	topKnown["profiles"] = true
	topKnown["groups"] = true
	specKnown := specKeys()
	sshKnown := map[string]bool{"user": true, "port": true, "keys": true}
	kernKnown := map[string]bool{"version": true, "config": true, "url": true, "source": true}
	egressSecretKnown := map[string]bool{"hosts": true, "prefix": true, "substitute": true, "on_mismatch": true}
	fwdKnown := map[string]bool{"host": true, "guest": true, "proto": true}

	check := func(n *yaml.Node, known map[string]bool, prefix string) {
		if n == nil || n.Kind != yaml.MappingNode {
			return
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i].Value
			if !known[k] {
				out = append(out, fmt.Sprintf("%s%s (line %d)", prefix, k, n.Content[i].Line))
			}
		}
	}
	value := func(n *yaml.Node, key string) *yaml.Node {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				return n.Content[i+1]
			}
		}
		return nil
	}
	mountKnown := map[string]bool{"host": true, "to": true, "mode": true, "optional": true, "inline": true, "keyring": true, "secret": true, "ro": true, "patch": true, "json": true}
	checkMounts := func(parent *yaml.Node, prefix string) {
		if m := value(parent, "mounts"); m != nil && m.Kind == yaml.SequenceNode {
			for _, item := range m.Content {
				if item.Kind == yaml.MappingNode {
					check(item, mountKnown, prefix+"mounts.")
				}
			}
		}
	}
	// checkSpecBody validates one Spec-shaped mapping (defaults, a
	// template, or a VM) including its nested ssh/kernel/mounts/forwards.
	checkSpecBody := func(body *yaml.Node, prefix string) {
		check(body, specKnown, prefix)
		if ssh := value(body, "ssh"); ssh != nil {
			check(ssh, sshKnown, prefix+"ssh.")
		}
		if k := value(body, "kernel"); k != nil {
			check(k, kernKnown, prefix+"kernel.")
		}
		if es := value(body, "egress_secrets"); es != nil && es.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(es.Content); i += 2 {
				if es.Content[i+1].Kind == yaml.MappingNode {
					check(es.Content[i+1], egressSecretKnown, prefix+"egress_secrets."+es.Content[i].Value+".")
				}
			}
		}
		checkMounts(body, prefix)
		if fw := value(body, "forwards"); fw != nil && fw.Kind == yaml.SequenceNode {
			for _, item := range fw.Content {
				if item.Kind == yaml.MappingNode {
					check(item, fwdKnown, prefix+"forwards.")
				}
			}
		}
	}
	check(top, topKnown, "")
	checkMounts(top, "")
	if d := value(top, "defaults"); d != nil {
		checkSpecBody(d, "defaults.")
	}
	if tmpls := value(top, "templates"); tmpls != nil && tmpls.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(tmpls.Content); i += 2 {
			checkSpecBody(tmpls.Content[i+1], fmt.Sprintf("templates.%s.", tmpls.Content[i].Value))
		}
	}
	if vms := value(top, "vms"); vms != nil && vms.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(vms.Content); i += 2 {
			checkSpecBody(vms.Content[i+1], fmt.Sprintf("vms.%s.", vms.Content[i].Value))
		}
	}
	if groups := value(top, "groups"); groups != nil && groups.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(groups.Content); i += 2 {
			checkSpecBody(groups.Content[i+1], fmt.Sprintf("groups.%s.", groups.Content[i].Value))
		}
	}
	return out
}

// specKeys lists the valid keys of a VM definition.

func specKeys() map[string]bool {
	return map[string]bool{
		"template": true, "base": true, "from": true, "image_url": true, "image_source": true, "source": true, "cpus": true, "mem": true, "max_mem": true,
		"shared": true, "shared_mode": true, "share_driver": true, "shared_at_host": true, "mounts": true, "autostart": true, "forwards": true, "ssh": true, "vpn": true, "ts_authkey": true, "command": true, "init": true,
		"use": true, "packages": true, "mise": true, "run": true, "env": true,
		"kernel": true, "machine": true, "memory_mode": true, "disk": true, "ephemeral": true,
		"env_file": true, "group": true, "allow_sensitive": true,
		"gui": true, "window_color": true, "apps": true, "group_apps": true, "audio_capture": true,
		"egress": true, "egress_allow": true, "egress_deny": true, "egress_http_deny": true, "egress_dlp_secrets": true, "egress_udp": true, "egress_udp_allow": true, "egress_secrets": true, "guest_sudo": true, "host_services": true, "idle_timeout": true, "slirp_subnet": true, "ca_certs": true, "oauth": true, "via": true, "egress_routes": true, "ssh_agent_keys": true, "description": true,
		"compose": true, "k3s": true, "k3s_manifests": true,
	}
}

func (f *File) collectWarnings() {
	for _, name := range f.sortedVMNames() {
		vm := f.VMs[name]
		if vm.Init != nil {
			i := *vm.Init
			if i != "auto" && i != "busybox" && i != "systemd" && !strings.HasPrefix(i, "/") {
				f.Warnings = append(f.Warnings,
					fmt.Sprintf("VM %q: init %q is not auto|busybox|systemd nor an absolute path", name, i))
			}
		}
		for _, a := range vm.Apps {
			if strings.TrimSpace(a.Name) == "" {
				f.Warnings = append(f.Warnings, fmt.Sprintf("VM %q: apps entry without a name (use a string like 'foot' or the name:/wm_class:/icon: keys)", name))
			}
		}
		if len(vm.Apps) > 0 && (vm.GUI == nil || !*vm.GUI) {
			f.Warnings = append(f.Warnings,
				fmt.Sprintf("VM %q: apps are host GUI launchers — they need gui: true", name))
		}
		if vm.WindowColor != nil {
			if _, ok := ResolveWindowColor(*vm.WindowColor); !ok {
				f.Warnings = append(f.Warnings,
					fmt.Sprintf("VM %q: unknown window_color %q (use a name like 'red'/'blue'/… or a hex like '#e01b24')", name, *vm.WindowColor))
			} else if vm.GUI == nil || !*vm.GUI {
				f.Warnings = append(f.Warnings,
					fmt.Sprintf("VM %q: window_color set but gui is off — the headerbar tint needs a GUI VM", name))
			}
		}
		if vm.AudioCapture != nil && *vm.AudioCapture && (vm.GUI == nil || !*vm.GUI) {
			f.Warnings = append(f.Warnings,
				fmt.Sprintf("VM %q: audio_capture set but gui is off — microphone capture needs a GUI VM", name))
		}
		if vm.TsAuthkey != nil {
			f.Warnings = append(f.Warnings,
				fmt.Sprintf("VM %q: deprecated ts_authkey: — store it with `microvm secret set TS_AUTHKEY` (stdin → keyring) instead", name))
		}
	}
	if f.Defaults.TsAuthkey != nil {
		f.Warnings = append(f.Warnings,
			"deprecated: defaults.ts_authkey: — store it with `microvm secret set TS_AUTHKEY` (stdin → keyring) instead")
	}
}

func (f *File) sortedVMNames() []string {
	names := make([]string, 0, len(f.VMs))
	for n := range f.VMs {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// VMNames returns all VM names defined across the config sources (adhoc VMs
// created by `microvm run --name` included), sorted.

func (l *Loaded) VMNames() []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range []*File{l.Adhoc, l.Global, l.Project} {
		if f == nil {
			continue
		}
		for _, n := range f.sortedVMNames() {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	return out
}

// DefaultArtifactsURL is where prebuilt kernels and base images are
// downloaded when no config sets artifacts_url. It is this repository's
// GitHub Releases; a global config artifacts_url overrides it, and
// `source: local` opts out of downloads entirely.

func (l *Loaded) ArtifactsURL() string {
	if l.Project != nil && l.Project.ArtifactsURL != "" {
		return l.Project.ArtifactsURL
	}
	if l.Global != nil && l.Global.ArtifactsURL != "" {
		return l.Global.ArtifactsURL
	}
	return DefaultArtifactsURL
}

// findTemplate returns the named preset (project config wins over global,
// then built-in presets).

func (l *Loaded) findTemplate(name string) (Spec, bool) {
	if l.Project != nil {
		if t, ok := l.Project.Templates[name]; ok {
			return t, true
		}
	}
	if t, ok := l.ProjectDropins[name]; ok {
		return t, true
	}
	if l.Global != nil {
		if t, ok := l.Global.Templates[name]; ok {
			return t, true
		}
	}
	if t, ok := l.GlobalDropins[name]; ok {
		return t, true
	}
	if t, ok := BuiltinTemplates()[name]; ok {
		return t, true
	}
	return Spec{}, false
}

// FindTemplate is the exported form of findTemplate (for CLI lookups).

func (l *Loaded) FindTemplate(name string) (Spec, bool) { return l.findTemplate(name) }

// BuildStepsForTemplate resolves a template's `from:` chain and `use:`
// mixins into ordered BuildSteps (root-first), plus the root base name.
// Used by `template build`.

func ExpandPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if p == "." || p == "./" {
		return os.Getwd()
	}
	if strings.HasPrefix(p, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	if !filepath.IsAbs(p) {
		wd, _ := os.Getwd()
		p = filepath.Join(wd, p)
	}
	return filepath.Clean(p), nil
}
