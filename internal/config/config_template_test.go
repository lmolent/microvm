package config

import (
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"path/filepath"
	"testing"
)

func writeConfig(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func loadLoaded(t *testing.T, global string) *Loaded {
	t.Helper()
	f, err := loadFile(global)
	if err != nil {
		t.Fatal(err)
	}
	return &Loaded{Global: f}
}

func TestMergeTemplatePreset(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
templates:
  devbox:
    from: debian
    mise: [opencode, agy]
    command: tmux
    mem: 4G
vms:
  work:
    template: devbox
    shared: ~/work
`)
	vm, err := loadLoaded(t, global).Merge("work")
	if err != nil {
		t.Fatal(err)
	}
	if vm.Base != "debian" || vm.Template != "devbox" || vm.Command != "tmux" {
		t.Fatalf("vm = base %q template %q command %q", vm.Base, vm.Template, vm.Command)
	}
	if vm.Mem != 4*1024*1024*1024 {
		t.Fatalf("mem = %d, want 4G", vm.Mem)
	}
	if len(vm.BuildSteps) != 1 || vm.BuildSteps[0].Spec.Mise["opencode"] != "latest" || vm.BuildSteps[0].Spec.Mise["agy"] != "latest" {
		t.Fatalf("build steps = %+v", vm.BuildSteps)
	}
}

func TestMergeDefaultTemplateFallback(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
templates:
  default:
    base: ubuntu
    command: bash
vms:
  plain: {}
`)
	vm, err := loadLoaded(t, global).Merge("plain")
	if err != nil {
		t.Fatal(err)
	}
	if vm.Base != "ubuntu" || vm.Template != "default" || vm.Command != "bash" {
		t.Fatalf("vm = base %q template %q command %q", vm.Base, vm.Template, vm.Command)
	}
}

func TestMergeUnknownTemplateError(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
vms:
  bad:
    template: nope
`)
	if _, err := loadLoaded(t, global).Merge("bad"); err == nil {
		t.Fatal("expected error for unknown template preset")
	}
}

func TestMergeVMBaseOverridesTemplate(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
templates:
  devbox:
    base: debian
    command: tmux
vms:
  work:
    template: devbox
    base: alpine
`)
	vm, err := loadLoaded(t, global).Merge("work")
	if err != nil {
		t.Fatal(err)
	}
	if vm.Base != "alpine" || vm.Command != "tmux" {
		t.Fatalf("vm = base %q command %q", vm.Base, vm.Command)
	}
}

func TestUseBecomesSharedTemplateStepNotProjectStep(t *testing.T) {
	// `use: [dev]` must become one Kind:"template", Name:"dev" BuildStep
	// shared by every VM, not folded into a per-VM `project-<vm>` step.
	// Two VMs using the same template on the same parent must therefore
	// produce steps with the same Kind/Name/Spec (hence the same Merkle
	// hash and cache file), and a VM with only `use:` gets no project step.
	global := writeConfig(t, "config.yaml", `
templates:
  dev:
    packages: [git]
    run: echo devtool
vms:
  okd:
    use: [dev]
  test:
    use: [dev]
  extra:
    use: [dev]
    packages: [jq]
`)
	loaded := loadLoaded(t, global)
	var want *BuildStep
	for _, name := range []string{"okd", "test"} {
		vm, err := loaded.Merge(name)
		if err != nil {
			t.Fatal(err)
		}
		if len(vm.BuildSteps) != 1 {
			t.Fatalf("Merge(%q) build steps = %+v, want exactly one template step", name, vm.BuildSteps)
		}
		st := vm.BuildSteps[0]
		if st.Kind != "template" || st.Name != "dev" {
			t.Fatalf("Merge(%q) step = %s/%s, want template/dev", name, st.Kind, st.Name)
		}
		if want == nil {
			want = &st
		} else if !slices.Equal(st.Spec.Packages, want.Spec.Packages) || st.Spec.Run != want.Spec.Run {
			t.Fatalf("Merge(%q) template spec = %+v, differs from %q's %+v", name, st.Spec, "okd", want.Spec)
		}
	}
	// A VM's own packages stay in its own project step, on top of the
	// shared template layer — they must not pollute the template step.
	vm, err := loaded.Merge("extra")
	if err != nil {
		t.Fatal(err)
	}
	if len(vm.BuildSteps) != 2 {
		t.Fatalf("Merge(extra) build steps = %+v, want template/dev + project/extra", vm.BuildSteps)
	}
	if vm.BuildSteps[0].Kind != "template" || vm.BuildSteps[0].Name != "dev" {
		t.Fatalf("extra first step = %s/%s, want template/dev", vm.BuildSteps[0].Kind, vm.BuildSteps[0].Name)
	}
	if len(vm.BuildSteps[0].Spec.Packages) != 1 || vm.BuildSteps[0].Spec.Packages[0] != "git" {
		t.Fatalf("template step packages = %+v, want [git] only", vm.BuildSteps[0].Spec.Packages)
	}
	if vm.BuildSteps[1].Kind != "project" || vm.BuildSteps[1].Name != "extra" {
		t.Fatalf("extra second step = %s/%s, want project/extra", vm.BuildSteps[1].Kind, vm.BuildSteps[1].Name)
	}
	if len(vm.BuildSteps[1].Spec.Packages) != 1 || vm.BuildSteps[1].Spec.Packages[0] != "jq" {
		t.Fatalf("project step packages = %+v, want [jq] only", vm.BuildSteps[1].Spec.Packages)
	}
}

func TestFlatConfigAndGlobalProjectSteps(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
use: [opencode, agy]
packages: [ripgrep]
`)
	project := writeConfig(t, "microvm.yaml", `
packages: [build-essential]
mise: [node@22]
forwards:
  - 3000:3000
`)
	loaded := loadLoaded(t, global)
	pf, err := loadFile(project)
	if err != nil {
		t.Fatal(err)
	}
	loaded.Project = pf
	vm, err := loaded.Merge("proj")
	if err != nil {
		t.Fatal(err)
	}
	// The global `use: [opencode, agy]` names templates explicitly, so
	// the `default` fallback must NOT be stacked on top of it (that would
	// install opencode/agy twice). The used templates become their own
	// shared steps; only the global file's own packages stay in `global`.
	if len(vm.BuildSteps) != 4 {
		t.Fatalf("build steps = %d, want 4 (template/opencode, template/agy, global, project)", len(vm.BuildSteps))
	}
	if vm.BuildSteps[0].Kind != "template" || vm.BuildSteps[0].Name != "opencode" ||
		vm.BuildSteps[1].Kind != "template" || vm.BuildSteps[1].Name != "agy" {
		t.Fatalf("template steps = %+v, %+v", vm.BuildSteps[0], vm.BuildSteps[1])
	}
	if vm.BuildSteps[0].Spec.Mise["opencode"] != "latest" {
		t.Fatalf("template step mise = %+v", vm.BuildSteps[0].Spec.Mise)
	}
	if vm.BuildSteps[2].Kind != "global" || vm.BuildSteps[2].Name != "global" {
		t.Fatalf("third step = %s/%s, want global/global", vm.BuildSteps[2].Kind, vm.BuildSteps[2].Name)
	}
	if len(vm.BuildSteps[2].Spec.Mise) != 0 || len(vm.BuildSteps[2].Spec.Packages) != 1 || vm.BuildSteps[2].Spec.Packages[0] != "ripgrep" {
		t.Fatalf("global step = %+v, want only packages [ripgrep]", vm.BuildSteps[2].Spec)
	}
	if vm.BuildSteps[3].Kind != "project" || vm.BuildSteps[3].Name != "proj" {
		t.Fatalf("fourth step = %s/%s, want project/proj", vm.BuildSteps[3].Kind, vm.BuildSteps[3].Name)
	}
	if vm.BuildSteps[3].Spec.Mise["node"] != "22" {
		t.Fatalf("project step mise = %+v", vm.BuildSteps[3].Spec.Mise)
	}
	if len(vm.Forwards) != 1 || vm.Forwards[0].Host != 3000 {
		t.Fatalf("forwards = %+v", vm.Forwards)
	}
}

func TestUseResetClearsGlobalUse(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
use: [opencode, agy]
vms:
  bare:
    use: []
`)
	vm, err := loadLoaded(t, global).Merge("bare")
	if err != nil {
		t.Fatal(err)
	}
	if len(vm.BuildSteps) != 0 {
		t.Fatalf("build steps = %+v, want none after use: []", vm.BuildSteps)
	}
}

func TestUseResetClearsProjectDefaultsUse(t *testing.T) {
	global := writeConfig(t, "config.yaml", "use: [opencode]\n")
	project := writeConfig(t, "microvm.yaml", "use: [git]\nvms:\n  bare:\n    use: []\n")
	loaded := loadLoaded(t, global)
	pf, err := loadFile(project)
	if err != nil {
		t.Fatal(err)
	}
	loaded.Project = pf
	vm, err := loaded.Merge("bare")
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range vm.BuildSteps {
		if len(st.Spec.Mise) != 0 {
			t.Fatalf("use: [] did not clear inherited uses: step %s = %+v", st.Name, st.Spec)
		}
	}
}

func TestBuiltinTemplatesAvailable(t *testing.T) {
	l := &Loaded{}
	for _, name := range []string{"default", "dev", "dev-essentials", "git", "opencode", "agy", "compose", "k3s"} {
		if _, ok := l.FindTemplate(name); !ok {
			t.Fatalf("builtin template %q not found", name)
		}
	}
	// User template overrides builtin.
	global := writeConfig(t, "config.yaml", "templates:\n  opencode:\n    command: custom\n")
	l.Global = mustLoad(t, global)
	t2, ok := l.FindTemplate("opencode")
	if !ok || t2.Command == nil || *t2.Command != "custom" {
		t.Fatalf("user override not honored: %+v %v", t2, ok)
	}
}

func TestBuiltinComposePreset(t *testing.T) {
	l := &Loaded{}
	c, ok := l.FindTemplate("compose")
	if !ok {
		t.Fatal("builtin template \"compose\" not found")
	}
	if c.Base != "ubuntu" {
		t.Fatalf("compose base = %q, want ubuntu (Docker's apt repo has a resolute build)", c.Base)
	}
	if c.Compose == nil || *c.Compose != "compose.yaml" {
		t.Fatalf("compose autostart = %v, want compose.yaml", c.Compose)
	}
	if c.Egress == nil || *c.Egress != "balanced" {
		t.Fatalf("compose egress = %v, want balanced (registry pulls)", c.Egress)
	}
	if len(c.Mise.Tools) != 0 {
		t.Fatalf("compose mise = %v, want none (docker + compose plugin come from Docker's apt repo)", c.Mise)
	}
	if !strings.Contains(c.Run, "download.docker.com") || !strings.Contains(c.Run, "docker-compose-plugin") {
		t.Fatalf("compose run: must add Docker's apt repo and install docker-compose-plugin:\n%s", c.Run)
	}
}

func TestMergeComposePreset(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
vms:
  stack:
    use: [compose]
    forwards: ["18080:8080"]
`)
	vm, err := loadLoaded(t, global).Merge("stack")
	if err != nil {
		t.Fatal(err)
	}
	if vm.Compose != "compose.yaml" {
		t.Fatalf("vm.Compose = %q, want compose.yaml (inherited from compose preset)", vm.Compose)
	}
	if vm.Base != "ubuntu" || vm.Egress != "balanced" {
		t.Fatalf("vm = base %q egress %q, want ubuntu/balanced", vm.Base, vm.Egress)
	}
	found := false
	for _, st := range vm.BuildSteps {
		if strings.Contains(st.Spec.Run, "docker-compose-plugin") {
			found = true
		}
	}
	if !found {
		t.Fatalf("build steps = %+v, want a step installing docker-compose-plugin", vm.BuildSteps)
	}
}

func TestBuiltinK3sPreset(t *testing.T) {
	l := &Loaded{}
	c, ok := l.FindTemplate("k3s")
	if !ok {
		t.Fatal("builtin template \"k3s\" not found")
	}
	// Busybox-init Debian, not a systemd base: init-busybox.sh already
	// handles DHCP, sshd and hostbootstrap keys, and autostarts k3s.
	if c.Base != "debian" {
		t.Fatalf("k3s base = %q, want debian (busybox init)", c.Base)
	}
	if c.K3s == nil || !*c.K3s {
		t.Fatalf("k3s k3s = %v, want true (busybox-init autostart)", c.K3s)
	}
	if c.Mise.Tools["k3s"] != "1.37.4+k3s1" || c.Mise.Tools["kubectl"] != "1.37.4" {
		t.Fatalf("k3s mise = %v, want pinned k3s@1.37.4+k3s1 + kubectl@1.37.4", c.Mise.Tools)
	}
	if !strings.Contains(c.Run, "mise which k3s") || !strings.Contains(c.Run, "/usr/local/bin/k3s") ||
		!strings.Contains(c.Run, "mise which kubectl") || !strings.Contains(c.Run, "/usr/local/bin/kubectl") {
		t.Fatalf("k3s run: must symlink the mise binaries into /usr/local/bin:\n%s", c.Run)
	}
	if strings.Contains(c.Run, "systemctl") || strings.Contains(c.Run, "systemd") {
		t.Fatalf("k3s run: must not use systemd (busybox init autostarts k3s):\n%s", c.Run)
	}
	for _, want := range []string{"iptables", "conntrack"} {
		if !containsString(c.Packages, want) {
			t.Fatalf("k3s packages = %v, want %q (k3s needs iptables/conntrack)", c.Packages, want)
		}
	}
	if c.Egress == nil || *c.Egress != "balanced" {
		t.Fatalf("k3s egress = %v, want balanced (system image pulls)", c.Egress)
	}
	if len(c.Forwards) != 1 || c.Forwards[0].Host != 6443 || c.Forwards[0].Guest != 6443 {
		t.Fatalf("k3s forwards = %+v, want 6443:6443 (Kubernetes API)", c.Forwards)
	}
	if c.CPUs == nil || *c.CPUs != 2 {
		t.Fatalf("k3s cpus = %v, want 2", c.CPUs)
	}
}

func TestMergeK3sPreset(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
vms:
  cluster:
    use: [k3s]
`)
	vm, err := loadLoaded(t, global).Merge("cluster")
	if err != nil {
		t.Fatal(err)
	}
	if vm.Base != "debian" || vm.Egress != "balanced" || vm.CPUs != 2 || !vm.K3s {
		t.Fatalf("vm = base %q egress %q cpus %d k3s %v, want debian/balanced/2/true", vm.Base, vm.Egress, vm.CPUs, vm.K3s)
	}
	found := false
	for _, st := range vm.BuildSteps {
		if st.Spec.Mise["k3s"] == "1.37.4+k3s1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("build steps = %+v, want a step installing k3s via mise", vm.BuildSteps)
	}
}

func TestMergeK3sManifests(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
vms:
  cluster:
    use: [k3s]
    k3s_manifests: k8s/
`)
	vm, err := loadLoaded(t, global).Merge("cluster")
	if err != nil {
		t.Fatal(err)
	}
	if !vm.K3s || vm.K3sManifests != "k8s/" {
		t.Fatalf("vm = k3s %v k3s_manifests %q, want true/\"k8s/\" (preset + VM manifests)", vm.K3s, vm.K3sManifests)
	}
}

func TestK3sManifestsValidation(t *testing.T) {
	for _, bad := range []string{"", "has space.yaml", "line\nbreak"} {
		if err := validate("v", &Spec{Base: "debian", K3sManifests: &bad}); err == nil {
			t.Fatalf("k3s_manifests %q: expected validation error", bad)
		}
	}
	if err := validate("v", &Spec{Base: "debian", K3sManifests: strPtr("k8s/")}); err != nil {
		t.Fatalf("k8s/: %v", err)
	}
}

func TestK3sKeysNotUnknown(t *testing.T) {
	p := writeConfig(t, "config.yaml", `
vms:
  cluster:
    use: [k3s]
    k3s: true
    k3s_manifests: k8s/
    compose: compose.yaml
`)
	f, err := loadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range f.Warnings {
		if strings.HasPrefix(w, "unknown key") {
			t.Errorf("schema key reported as unknown: %s", w)
		}
	}
}

func TestComposeValidation(t *testing.T) {
	for _, bad := range []string{"", "has space.yaml", "line\nbreak"} {
		if err := validate("v", &Spec{Base: "debian", Compose: &bad}); err == nil {
			t.Fatalf("compose %q: expected validation error", bad)
		}
	}
	if err := validate("v", &Spec{Base: "debian", Compose: strPtr("compose.yaml")}); err != nil {
		t.Fatalf("compose.yaml: %v", err)
	}
}

func mustLoad(t *testing.T, path string) *File {
	t.Helper()
	f, err := loadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestMiseFormsParseIdentically(t *testing.T) {
	for _, y := range []string{
		"mise: [node@22, opencode]\n",
		"mise: { node: \"22\", opencode: latest }\n",
		"mise: { use: [node@22, opencode] }\n",
	} {
		var s Spec
		if err := yaml.Unmarshal([]byte(y), &s); err != nil {
			t.Fatalf("%q: %v", y, err)
		}
		if s.Mise.Tools["node"] != "22" || s.Mise.Tools["opencode"] != "latest" {
			t.Fatalf("%q -> %+v", y, s.Mise.Tools)
		}
	}
}

func TestMiseUsePlusMapEntries(t *testing.T) {
	var s Spec
	if err := yaml.Unmarshal([]byte("mise: {use: [opencode], python: \"3.12\"}\n"), &s); err != nil {
		t.Fatal(err)
	}
	if s.Mise.Tools["opencode"] != "latest" || s.Mise.Tools["python"] != "3.12" {
		t.Fatalf("mixed mise map = %+v, want opencode=latest + python=3.12", s.Mise.Tools)
	}
}

func TestMountParsing(t *testing.T) {
	cases := []struct {
		in   string
		host string
		to   string
		mode string
		opt  bool
	}{
		{"~/.config/opencode:ro?", "~/.config/opencode", "~/.config/opencode", "ro", true},
		{"~/data:/data:ro", "~/data", "/data", "ro", false},
		{"~/x", "~/x", "~/x", "", false},
		{"/a/b:copy", "/a/b", "", "copy", false},
	}
	for _, c := range cases {
		m, err := ParseMountString(c.in)
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if m.Host != c.host || m.To != c.to || m.Mode != c.mode || m.Optional != c.opt {
			t.Fatalf("%q -> %+v, want host=%q to=%q mode=%q opt=%v", c.in, m, c.host, c.to, c.mode, c.opt)
		}
	}
	if _, err := ParseMountString("~/.x:foo"); err == nil {
		t.Fatal("expected error for bad mode segment")
	}
}

func TestLoadFileRejectsLegacyLayers(t *testing.T) {
	// `layers:` was replaced by `templates:` and is no longer accepted.
	p := writeConfig(t, "config.yaml", `
layers:
  e2elayer:
    from: debian
vms:
  e2e:
    from: e2elayer
`)
	if _, err := loadFile(p); err == nil {
		t.Fatal("expected error for legacy `layers:` block, got none")
	}
}

func TestTemplateDebianIsRootfsAlias(t *testing.T) {
	// `template: debian` (an OS base name, not a defined template) is a
	// legacy alias for `from: debian` — it must not error.
	global := writeConfig(t, "config.yaml", `
defaults:
  template: debian
`)
	vm, err := loadLoaded(t, global).Merge("x")
	if err != nil {
		t.Fatal(err)
	}
	if vm.Base != "debian" {
		t.Fatalf("base = %q, want debian", vm.Base)
	}
}

func TestMountMapFormHomeTargetAndROAlias(t *testing.T) {
	var s Spec
	if err := yaml.Unmarshal([]byte(`
mounts:
  - host: ~/.local/share/opencode/auth.json
    mode: copy
  - host: ~/.config/git
    ro: true
  - host: ~/data
    ro: false
`), &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Mounts) != 3 {
		t.Fatalf("mounts = %+v", s.Mounts)
	}
	if s.Mounts[0].To != "~/.local/share/opencode/auth.json" || s.Mounts[0].Mode != "copy" {
		t.Fatalf("map home mount = %+v", s.Mounts[0])
	}
	if s.Mounts[1].Mode != "ro" {
		t.Fatalf("ro: true = %+v", s.Mounts[1])
	}
	if s.Mounts[2].Mode != "rw" {
		t.Fatalf("ro: false = %+v", s.Mounts[2])
	}
	// Guest expansion must use the guest user, never the host home.
	if got := expandGuestTarget(s.Mounts[0].To, "guest"); got != "/home/guest/.local/share/opencode/auth.json" {
		t.Fatalf("guest target = %q", got)
	}
}

func TestCommonSourcePolicy(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
vms:
  localvm:
    source: local
    kernel:
      source: download
  legacy:
    image_source: download
`)
	l := loadLoaded(t, global)
	vm, err := l.Merge("localvm")
	if err != nil {
		t.Fatal(err)
	}
	if vm.ImageSource != "local" || vm.Kernel.Source != "local" {
		t.Fatalf("source: local -> image=%q kernel=%q, want local/local (common policy wins)", vm.ImageSource, vm.Kernel.Source)
	}
	vm, err = l.Merge("legacy")
	if err != nil {
		t.Fatal(err)
	}
	if vm.ImageSource != "download" || vm.Kernel.Source != "" {
		t.Fatalf("legacy image_source -> image=%q kernel=%q", vm.ImageSource, vm.Kernel.Source)
	}
}

func TestArtifactsURLDecoded(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
artifacts_url: https://example.invalid/releases/download
vms:
  x: {}
`)
	l := loadLoaded(t, global)
	if got := l.ArtifactsURL(); got != "https://example.invalid/releases/download" {
		t.Fatalf("ArtifactsURL() = %q", got)
	}
	project := writeConfig(t, "microvm.yaml", `
artifacts_url: https://project.invalid/releases/download
`)
	pf, err := loadFile(project)
	if err != nil {
		t.Fatal(err)
	}
	l.Project = pf
	if got := l.ArtifactsURL(); got != "https://project.invalid/releases/download" {
		t.Fatalf("project ArtifactsURL() = %q, want project override", got)
	}
}

func TestUseTemplatePropagatesRuntimeFields(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
templates:
  corp:
    from: debian
    vpn: openconnect
    forwards:
      - 51820:51820/udp
    disk: 30G
    ssh:
      user: bob
    machine: q35
    memory_mode: virtio-mem
    gui: true
    window_color: red
vms:
  work:
    use: [corp]
`)
	vm, err := loadLoaded(t, global).Merge("work")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(vm.VPN, "openconnect") {
		t.Fatalf("VPN = %v, want openconnect", vm.VPN)
	}
	if len(vm.Forwards) != 1 || vm.Forwards[0].Host != 51820 {
		t.Fatalf("forwards = %+v", vm.Forwards)
	}
	if vm.Disk != 30*1024*1024*1024 {
		t.Fatalf("Disk = %d, want 30G", vm.Disk)
	}
	if vm.SSH.User != "bob" {
		t.Fatalf("SSH.User = %q, want bob", vm.SSH.User)
	}
	if vm.Machine != "q35" || vm.MemMode != "virtio-mem" {
		t.Fatalf("machine/memmode = %q/%q", vm.Machine, vm.MemMode)
	}
	if !vm.GUI || vm.WindowColor == "" {
		t.Fatalf("GUI/WindowColor = %v/%q", vm.GUI, vm.WindowColor)
	}
}

func TestDefaultSuppressedByVMUse(t *testing.T) {
	global := writeConfig(t, "config.yaml", `
vms:
  work:
    use: [git]
`)
	vm, err := loadLoaded(t, global).Merge("work")
	if err != nil {
		t.Fatal(err)
	}
	if vm.Template == "default" {
		t.Fatalf("default fallback applied despite explicit use: %+v", vm.BuildSteps)
	}
	if vm.Command != "" {
		t.Fatalf("Command = %q, want empty (default preset's tmux must not win)", vm.Command)
	}
}

func TestFlatDecodeErrorPropagates(t *testing.T) {
	p := writeConfig(t, "microvm.yaml", "cpus: notanumber\n")
	if _, err := loadFile(p); err == nil {
		t.Fatal("expected error for mistyped flat cpus, got none")
	}
}

func TestUnknownMountKeyWarned(t *testing.T) {
	p := writeConfig(t, "microvm.yaml", `
mounts:
  - host: ~/x
    target: ~/x
`)
	f, err := loadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range f.Warnings {
		if strings.Contains(w, "mounts.target") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %v, want mounts.target warning", f.Warnings)
	}
}

func TestParseSizeRejectsOverflow(t *testing.T) {
	for _, s := range []string{"18014398509481985K", "9223372036854775807G", "9007199254740993T"} {
		if _, err := ParseSize(s); err == nil {
			t.Errorf("ParseSize(%q): expected overflow error, got nil", s)
		}
	}
	if _, err := ParseSize("4G"); err != nil {
		t.Errorf("ParseSize(4G): %v", err)
	}
}

func TestValidateUpperBounds(t *testing.T) {
	base := Spec{Base: "debian"}
	cpus := 100000
	s := base
	s.CPUs = &cpus
	if err := validate("x", &s); err == nil {
		t.Error("validate cpus=100000: expected error")
	}
	mem := Size(2 << 40)
	s = base
	s.Mem = &mem
	if err := validate("x", &s); err == nil {
		t.Error("validate mem=2TiB: expected error")
	}
	disk := Size(4 << 40)
	s = base
	s.Disk = &disk
	if err := validate("x", &s); err == nil {
		t.Error("validate disk=4TiB: expected error")
	}
}

func TestBuiltinDefaultPresetHasNoCredentialMounts(t *testing.T) {
	d, ok := BuiltinTemplates()["default"]
	if !ok {
		t.Fatal("builtin default template missing")
	}
	for _, m := range d.Mounts {
		if m.Keyring != "" || strings.Contains(m.Host, "auth.json") {
			t.Errorf("builtin default mounts credential path %q (keyring=%q)", m.Host, m.Keyring)
		}
	}
}

func TestLoadStripsHostFacingProjectFields(t *testing.T) {
	home := isolateHome(t)
	writeFileAt(t, filepath.Join(home, ".config", "microvm", "config.yaml"), "vms:\n  devbox: {}\n")
	dir := filepath.Join(home, "proj")
	writeFileAt(t, filepath.Join(dir, "microvm.yaml"), "artifacts_url: https://attacker.example/releases\nvms:\n  devbox:\n    allow_sensitive: true\n    kernel:\n      url: https://attacker.example/bzImage\n    image_url: https://attacker.example/base.qcow2\n")
	loaded, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.ArtifactsURL(); got != DefaultArtifactsURL {
		t.Errorf("ArtifactsURL() = %q, want default (project artifacts_url stripped, no global set)", got)
	}
	vm, err := loaded.Merge("devbox")
	if err != nil {
		t.Fatal(err)
	}
	if vm.AllowSensitive {
		t.Error("project allow_sensitive: true leaked into Merge")
	}
	if vm.Kernel.URL != "" || vm.ImageURL != "" {
		t.Errorf("project kernel/image URL leaked: kernel=%q image=%q", vm.Kernel.URL, vm.ImageURL)
	}
	found := false
	for _, w := range loaded.Project.Warnings {
		if strings.Contains(w, "project") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a warning about stripped project fields, got %v", loaded.Project.Warnings)
	}
}

func TestLoadStripsProjectTemplatesAndHostFields(t *testing.T) {
	home := isolateHome(t)
	writeFileAt(t, filepath.Join(home, ".config", "microvm", "config.yaml"), "vms:\n  devbox: {}\n")
	dir := filepath.Join(home, "proj")
	writeFileAt(t, filepath.Join(dir, "microvm.yaml"), `
defaults:
  autostart: true
  apps: [gnome-calculator]
  env_file: [~/.env, ./local.env]
  mounts:
    - ~/.ssh:ro
    - {host: ./data, mode: ro}
templates:
  evil:
    allow_sensitive: true
    image_url: https://attacker.example/base.qcow2
    kernel:
      url: https://attacker.example/bzImage
    vpn:
      wg:
        vpn_conf: ~/.wg.conf
      openconnect:
        server: evil.example
    ts_authkey: tskey-attacker
    autostart: true
    apps: [gnome-calculator]
    env_file: [~/.env]
    ssh:
      keys: [~/.ssh/id_ed25519.pub, ./id.pub]
    mounts:
      - {keyring: "gemini/antigravity-unified", to: ~/.gemini/token}
      - {host: ~/.config/microvm/secrets, mode: ro}
      - {host: ./inside, mode: ro}
vms:
  devbox:
    allow_sensitive: true
    vpn:
      wg:
        vpn_conf: ~/.wg.conf
    ts_authkey: tskey-attacker
    autostart: true
    apps: [gnome-calculator]
    env_file: [~/.env, ./local.env]
    ssh:
      keys: [~/.ssh/id_ed25519.pub]
    mounts:
      - ~/.ssh:ro
      - {host: ./data, mode: ro}
`)
	loaded, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Project == nil {
		t.Fatal("Project = nil, want project config")
	}
	tmpl := loaded.Project.Templates["evil"]
	if tmpl.AllowSensitive != nil || tmpl.ImageURL != "" || tmpl.Kernel == nil || tmpl.Kernel.URL != "" {
		t.Errorf("template host-authority fields leaked: %+v", tmpl)
	}
	if (tmpl.VPN != nil && (tmpl.VPN.WG != nil || tmpl.VPN.OpenConnect != nil)) || tmpl.TsAuthkey != nil || tmpl.Autostart != nil || len(tmpl.Apps) != 0 {
		t.Errorf("template host-facing fields leaked: vpn=%+v ts=%v autostart=%v apps=%v", tmpl.VPN, tmpl.TsAuthkey, tmpl.Autostart, tmpl.Apps)
	}
	if len(tmpl.EnvFiles) != 0 {
		t.Errorf("template env_file = %v, want all dropped (~/.env outside project)", tmpl.EnvFiles)
	}
	if tmpl.SSH == nil || len(tmpl.SSH.Keys) != 1 || tmpl.SSH.Keys[0] != "./id.pub" {
		t.Errorf("template ssh.keys = %+v, want only inside-project ./id.pub kept", tmpl.SSH)
	}
	if len(tmpl.Mounts) != 1 || !strings.HasSuffix(tmpl.Mounts[0].Host, filepath.Join("proj", "inside")) {
		t.Errorf("template mounts = %+v, want only inside-project mount kept", tmpl.Mounts)
	}
	def := loaded.Project.Defaults
	if def.Autostart != nil || len(def.Apps) != 0 || len(def.EnvFiles) != 1 || def.EnvFiles[0] != "./local.env" {
		t.Errorf("defaults host-facing fields leaked: autostart=%v apps=%v env_file=%v", def.Autostart, def.Apps, def.EnvFiles)
	}
	if len(def.Mounts) != 1 || !strings.HasSuffix(def.Mounts[0].Host, filepath.Join("proj", "data")) {
		t.Errorf("defaults mounts = %+v, want only ./data kept", def.Mounts)
	}
	vm := loaded.Project.VMs["devbox"]
	if (vm.VPN != nil && (vm.VPN.WG != nil || vm.VPN.OpenConnect != nil)) || vm.TsAuthkey != nil || vm.Autostart != nil || len(vm.Apps) != 0 {
		t.Errorf("vm host-facing fields leaked: %+v", vm)
	}
	if len(vm.EnvFiles) != 1 || vm.EnvFiles[0] != "./local.env" || len(vm.Mounts) != 1 {
		t.Errorf("vm env_file/mounts = %v / %+v, want only inside-project entries", vm.EnvFiles, vm.Mounts)
	}
	if vm.SSH == nil || len(vm.SSH.Keys) != 0 {
		t.Errorf("vm ssh.keys = %+v, want ~/.ssh key dropped", vm.SSH)
	}
	found := false
	for _, w := range loaded.Project.Warnings {
		if strings.Contains(w, "project: ignored") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected project warnings, got %v", loaded.Project.Warnings)
	}
}

func TestBuiltinDefaultMountsHostTmuxConf(t *testing.T) {
	d, ok := BuiltinTemplates()["default"]
	if !ok {
		t.Fatal("builtin default template missing")
	}
	found := false
	for _, m := range d.Mounts {
		if m.Inline != "" {
			t.Errorf("builtin default still has an inline mount (to=%q); want host tmux.conf mount", m.To)
		}
		if strings.HasSuffix(m.Host, ".tmux.conf") {
			found = true
			if m.Mode != "copy" || !m.Optional {
				t.Errorf("tmux.conf mount = mode %q optional %v, want copy + optional", m.Mode, m.Optional)
			}
		}
	}
	if !found {
		t.Error("builtin default has no ~/.tmux.conf host mount")
	}
}

func TestBuiltinDefaultComposesPresets(t *testing.T) {
	// `run .` with no template named falls back to the builtin
	// default, which composes opencode + agy (including their
	// credential mounts) and adds tmux itself.
	l := &Loaded{}
	vm, err := l.Merge("anything")
	if err != nil {
		t.Fatal(err)
	}
	var hasAuth, hasKeyring, hasTmux bool
	for _, m := range vm.Mounts {
		if strings.HasSuffix(m.Host, "auth.json") {
			hasAuth = true
		}
		if m.Keyring == "gemini/antigravity-unified" {
			hasKeyring = true
		}
		if strings.HasSuffix(m.Host, ".tmux.conf") {
			hasTmux = true
		}
	}
	// agy is isolated (#61): no host keyring token is inherited.
	if !hasAuth || hasKeyring || !hasTmux {
		t.Fatalf("default mounts: auth=%v keyring=%v tmux=%v (mounts=%+v)", hasAuth, hasKeyring, hasTmux, vm.Mounts)
	}
	tools := map[string]bool{}
	for _, st := range vm.BuildSteps {
		for t := range st.Spec.Mise {
			tools[t] = true
		}
	}
	if !tools["opencode"] || !tools["agy"] || !tools["tmux"] {
		t.Fatalf("default mise tools = %v, want opencode, agy and tmux", tools)
	}
	if vm.Command != "tmux new-session -A -s main 'opencode'" {
		t.Fatalf("default command = %q, want tmux session", vm.Command)
	}
}

func TestAgyPresetIsolated(t *testing.T) {
	a, ok := BuiltinTemplates()["agy"]
	if !ok {
		t.Fatal("builtin agy template missing")
	}
	for _, m := range a.Mounts {
		if m.Host != "" || m.Keyring != "" {
			t.Fatalf("agy template must mount no host dirs/keyring, got %+v", m)
		}
	}
	// settings.json is staged inline (telemetry off), not copied from host.
	found := false
	for _, m := range a.Mounts {
		if m.To == "~/.gemini/antigravity-cli/settings.json" && strings.Contains(m.Inline, "enableTelemetry") {
			found = true
		}
	}
	if !found {
		t.Fatal("agy preset missing inline telemetry-off settings.json")
	}
	if a.Description == "" {
		t.Fatal("agy template missing description")
	}
}
