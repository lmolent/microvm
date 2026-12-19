// Package config loads and merges microvm VM definitions from YAML files.
//
// Two config layers are merged:
//
//  1. global  ~/.config/microvm/config.yaml   (defaults + shared VMs)
//  2. project ./microvm.yaml | ./microvm.yml (project-local definitions)
//
// Merge order (later wins): global defaults -> project defaults ->
// global vms -> project vms.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"microvm/internal/paths"
)

// Defaults applied when neither layer sets a value.
const (
	DefaultTemplate = "debian"
	DefaultCPUs     = 2
	DefaultMem      = 512 * 1024 * 1024 // 512M
	DefaultMaxMem   = 4 * 1024 * 1024 * 1024
	DefaultVPN      = "none"
	DefaultInit     = "auto"
	DefaultMachine  = "q35"
	DefaultUser     = "guest"
	DefaultMemMode  = "virtio-mem"
)

// Spec is a (possibly partial) VM definition.
type Spec struct {
	Template     string      `yaml:"template"`
	ImageURL     string      `yaml:"image_url"` // optional: download a prebuilt rootfs image from here
	CPUs         *int        `yaml:"cpus"`
	Mem          *Size       `yaml:"mem"`
	MaxMem       *Size       `yaml:"max_mem"`
	Shared       *string     `yaml:"shared"`
	Forwards     []Forward   `yaml:"forwards"`
	SSH          *SSHSpec    `yaml:"ssh"`
	VPN          *string     `yaml:"vpn"`
	Init         *string     `yaml:"init"`
	Apps         []AppSpec   `yaml:"apps"` // gui: launcher apps auto-tagged on the host
	Kernel       *KernelSpec `yaml:"kernel"`
	Machine      *string     `yaml:"machine"`
	MemMode      *string     `yaml:"memory_mode"`   // balloon | virtio-mem
	GUI          *bool       `yaml:"gui"`           // gui profile: virtio-gpu + sound + GUI kernel
	WindowColor  *string     `yaml:"window_color"`  // gui: per-VM headerbar tint (palette name or #hex)
	GroupApps    *bool       `yaml:"group_apps"`    // gui: group this VM's launchers in an app-grid folder (default true)
	AudioCapture *bool       `yaml:"audio_capture"` // gui: microphone capture (hda-duplex); default false = playback only (hda-output, no host mic indicator)
	Restart      *string     `yaml:"restart"`
}

// AppSpec names a guest app whose launcher microvm creates on the host.
// Accepts a shorthand string ("gnome-calculator") or a mapping to override
// the WM_CLASS the guest window presents on the host (usually the binary
// basename) and/or the host icon name ("org.gnome.Calculator").
type AppSpec struct {
	Name    string // guest app (binary basename; WM_CLASS defaults to it)
	WMClass string // host WM_CLASS override ("") — what waypipe presents
	Icon    string // host icon name override ("") — resolved automatically
}

func (a *AppSpec) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		var s string
		if err := n.Decode(&s); err != nil {
			return err
		}
		a.Name = s
		return nil
	}
	var m struct {
		Name    string `yaml:"name"`
		WMClass string `yaml:"wm_class"`
		Icon    string `yaml:"icon"`
	}
	if err := n.Decode(&m); err != nil {
		return err
	}
	*a = AppSpec{Name: m.Name, WMClass: m.WMClass, Icon: m.Icon}
	return nil
}

// WindowColorNames maps friendly per-VM names to Qubes-style headerbar colors,
// so each VM's windows are visually attributable like in Qubes.
var WindowColorNames = map[string]string{
	"red":     "#c01c28",
	"green":   "#26a269",
	"blue":    "#1a5fb4",
	"yellow":  "#e5a50a",
	"orange":  "#e66100",
	"magenta": "#9141ac",
	"cyan":    "#1a7c8e",
	"brown":   "#865e32",
	"black":   "#3d3846",
}

// ResolveWindowColor normalizes a window_color setting to a safe CSS color to
// write into the guest's GTK config and pass to the kernel on the command line.
// Accepted forms: a name from WindowColorNames, or a "#rgb"/"#rrggbb" hex
// literal. Anything else is rejected (ok=false) — values flow into a generated
// CSS file and a boot parameter, so only these injection-proof forms pass. When
// ok is false the returned string is "" (no tint applied).
func ResolveWindowColor(raw string) (css string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if c, found := WindowColorNames[strings.ToLower(s)]; found {
		return c, true
	}
	if strings.HasPrefix(s, "#") && (len(s) == 4 || len(s) == 7) && isHexDigits(s[1:]) {
		return s, true
	}
	return "", false
}

func isHexDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
			return false
		}
	}
	return true
}

// SSHSpec configures ssh access to the VM.
type SSHSpec struct {
	User string   `yaml:"user"`
	Port Port     `yaml:"port"` // 0 = auto (assigned from pool at start)
	Keys []string `yaml:"keys"`
}

// Port is an ssh port: a number, a numeric string, or "auto".
type Port int

func (p *Port) UnmarshalYAML(n *yaml.Node) error {
	var v any
	if err := n.Decode(&v); err != nil {
		return err
	}
	switch t := v.(type) {
	case int:
		*p = Port(t)
	case float64:
		*p = Port(int(t))
	case string:
		s := strings.TrimSpace(t)
		if s == "" || s == "auto" {
			*p = 0
			return nil
		}
		i, err := strconv.Atoi(s)
		if err != nil {
			return fmt.Errorf("invalid port %q (number or \"auto\")", t)
		}
		*p = Port(i)
	default:
		return fmt.Errorf("invalid port %v", v)
	}
	return nil
}

// KernelSpec identifies the guest kernel.
type KernelSpec struct {
	Version string `yaml:"version"` // "latest" or e.g. "6.18.9"
	Config  string `yaml:"config"`  // optional extra config fragment file
	URL     string `yaml:"url"`     // optional: download a prebuilt bzImage ({version} placeholder ok)
}

// Forward is a host:guest port mapping. Accepts shorthand "8080:80"
// or a mapping {host: 8080, guest: 80, proto: tcp|udp}.
type Forward struct {
	Host  int
	Guest int
	Proto string // "tcp" (default) or "udp"
}

func (f *Forward) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		var s string
		if err := n.Decode(&s); err != nil {
			return err
		}
		proto := "tcp"
		core := s
		if i := strings.IndexByte(s, '/'); i >= 0 {
			core, proto = s[:i], s[i+1:]
			if proto != "tcp" && proto != "udp" {
				return fmt.Errorf("forward %q: proto must be tcp or udp", s)
			}
		}
		parts := strings.SplitN(core, ":", 2)
		if len(parts) != 2 {
			return fmt.Errorf("forward %q: want <host>:<guest>[/<proto>]", s)
		}
		h, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
		g, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err1 != nil || err2 != nil {
			return fmt.Errorf("forward %q: ports must be numbers", s)
		}
		*f = Forward{Host: h, Guest: g, Proto: proto}
		return nil
	}
	var m struct {
		Host  *int   `yaml:"host"`
		Guest *int   `yaml:"guest"`
		Proto string `yaml:"proto"`
	}
	if err := n.Decode(&m); err != nil {
		return err
	}
	if m.Host == nil || m.Guest == nil {
		return fmt.Errorf("forward mapping needs both host and guest ports")
	}
	if m.Proto == "" {
		m.Proto = "tcp"
	}
	if m.Proto != "tcp" && m.Proto != "udp" {
		return fmt.Errorf("forward proto %q must be tcp or udp", m.Proto)
	}
	*f = Forward{Host: *m.Host, Guest: *m.Guest, Proto: m.Proto}
	return nil
}

// Size is a memory quantity: bytes, or strings like 512M / 4G / 1024K.
type Size int64

func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	var v any
	if err := n.Decode(&v); err != nil {
		return err
	}
	switch t := v.(type) {
	case int:
		*s = Size(t)
	case int64:
		*s = Size(t)
	case float64:
		*s = Size(int64(t))
	case string:
		b, err := ParseSize(t)
		if err != nil {
			return err
		}
		*s = Size(b)
	default:
		return fmt.Errorf("invalid size %v", v)
	}
	return nil
}

var sizeRe = regexp.MustCompile(`(?i)^([0-9]+)([kmg]?)b?$`)

// ParseSize parses "512M", "4G", "1024K", "1024" (bytes).
func ParseSize(s string) (int64, error) {
	m := sizeRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("invalid size %q (examples: 512M, 4G, 1024)", s)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", s, err)
	}
	switch strings.ToUpper(m[2]) {
	case "K":
		n *= 1024
	case "M":
		n *= 1024 * 1024
	case "G":
		n *= 1024 * 1024 * 1024
	}
	if n <= 0 {
		return 0, fmt.Errorf("size %q must be positive", s)
	}
	return n, nil
}

// File is one parsed config file with merge/validate warnings.
type File struct {
	Path     string
	Version  int
	Defaults Spec
	VMs      map[string]Spec
	Warnings []string
}

// Loaded is the merge result for all known VMs.
type Loaded struct {
	Global   *File
	Project  *File
	Warnings []string
}

// VM is a fully resolved (merged + defaulted) VM definition.
type VM struct {
	Name string
	// Effective definition
	Template     string
	ImageURL     string
	CPUs         int
	Mem          int64
	MaxMem       int64
	Shared       string // resolved absolute host path ("" = none)
	Forwards     []Forward
	SSH          SSHSpec
	VPN          string
	Init         string // auto|busybox|systemd|/path
	Kernel       KernelSpec
	Machine      string
	MemMode      string    // balloon | virtio-mem
	GUI          bool      // gui profile: virtio-gpu + sound + GUI kernel variant
	WindowColor  string    // resolved CSS headerbar tint ("") when window_color set
	Apps         []AppSpec // visible host launchers created for guest apps
	GroupApps    bool      // gui: group this VM's launchers in an app-grid folder
	AudioCapture bool      // gui: microphone capture enabled (hda-duplex); false = playback only (hda-output)
	Restart      string    // "" (never)|on-failure
	Source       string    // human provenance of the merged fields
}

// projectCandidates returns candidate project config files for dir.
func ProjectCandidates(dir string) []string {
	return []string{
		filepath.Join(dir, "microvm.yaml"),
		filepath.Join(dir, "microvm.yml"),
	}
}

// Load parses global + project configs (project dir defaults to cwd).
// Missing files are not an error.
func Load(projectDir string) (*Loaded, error) {
	if projectDir == "" {
		projectDir, _ = os.Getwd()
	}
	l := &Loaded{}
	gp := paths.GlobalConfig()
	if _, err := os.Stat(gp); err == nil {
		g, err := loadFile(gp)
		if err != nil {
			return nil, fmt.Errorf("global config %s: %w", gp, err)
		}
		l.Global = g
	}
	for _, c := range ProjectCandidates(projectDir) {
		if _, err := os.Stat(c); err == nil {
			p, err := loadFile(c)
			if err != nil {
				return nil, fmt.Errorf("project config %s: %w", c, err)
			}
			l.Project = p
			break
		}
	}
	if l.Global == nil && l.Project == nil {
		l.Warnings = append(l.Warnings,
			"no config found: create one with `microvm config init`")
	}
	return l, nil
}

func loadFile(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f := &File{Path: path, VMs: map[string]Spec{}}
	if err := yaml.Unmarshal(data, f); err != nil {
		return nil, err
	}
	for _, u := range unknownKeys(data) {
		f.Warnings = append(f.Warnings, "unknown key: "+u)
	}
	f.collectWarnings()
	return f, nil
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
	topKnown := map[string]bool{"version": true, "defaults": true, "vms": true}
	specKnown := specKeys()
	sshKnown := map[string]bool{"user": true, "port": true, "keys": true}
	kernKnown := map[string]bool{"version": true, "config": true, "url": true}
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
	check(top, topKnown, "")
	if d := value(top, "defaults"); d != nil {
		check(d, specKnown, "defaults.")
	}
	if vms := value(top, "vms"); vms != nil && vms.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(vms.Content); i += 2 {
			name, body := vms.Content[i].Value, vms.Content[i+1]
			check(body, specKnown, fmt.Sprintf("vms.%s.", name))
			if ssh := value(body, "ssh"); ssh != nil {
				check(ssh, sshKnown, fmt.Sprintf("vms.%s.ssh.", name))
			}
			if k := value(body, "kernel"); k != nil {
				check(k, kernKnown, fmt.Sprintf("vms.%s.kernel.", name))
			}
			if fw := value(body, "forwards"); fw != nil && fw.Kind == yaml.SequenceNode {
				for _, item := range fw.Content {
					if item.Kind == yaml.MappingNode {
						check(item, fwdKnown, fmt.Sprintf("vms.%s.forwards.", name))
					}
				}
			}
		}
	}
	return out
}

// specKeys lists the valid keys of a VM definition.
func specKeys() map[string]bool {
	return map[string]bool{
		"template": true, "image_url": true, "cpus": true, "mem": true, "max_mem": true,
		"shared": true, "forwards": true, "ssh": true, "vpn": true, "init": true,
		"kernel": true, "machine": true, "memory_mode": true, "restart": true,
		"gui": true, "window_color": true, "apps": true, "group_apps": true, "audio_capture": true,
	}
}

func (f *File) collectWarnings() {
	for _, name := range f.sortedVMNames() {
		vm := f.VMs[name]
		switch vm.VPN {
		case nil:
		default:
			switch *vm.VPN {
			case "none", "wg", "tailscale":
			default:
				f.Warnings = append(f.Warnings,
					fmt.Sprintf("VM %q: unknown vpn %q (none|wg|tailscale)", name, *vm.VPN))
			}
		}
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
		if vm.Restart != nil && *vm.Restart != "" && *vm.Restart != "on-failure" {
			f.Warnings = append(f.Warnings,
				fmt.Sprintf("VM %q: restart %q not supported yet (on-failure)", name, *vm.Restart))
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
	}
	if f.Defaults.VPN != nil {
		switch *f.Defaults.VPN {
		case "none", "wg", "tailscale":
		default:
			f.Warnings = append(f.Warnings, fmt.Sprintf("defaults: unknown vpn %q", *f.Defaults.VPN))
		}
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

// VMNames returns all VM names defined across both files, sorted.
func (l *Loaded) VMNames() []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range []*File{l.Global, l.Project} {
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

// Merge resolves one VM to its effective definition.
func (l *Loaded) Merge(name string) (*VM, error) {
	// base defaults
	spec := Spec{
		Template:  DefaultTemplate,
		CPUs:      intPtr(DefaultCPUs),
		Mem:       sizePtr(DefaultMem),
		MaxMem:    sizePtr(DefaultMaxMem),
		SSH:       &SSHSpec{User: DefaultUser},
		VPN:       strPtr(DefaultVPN),
		Init:      strPtr(DefaultInit),
		GroupApps: boolPtr(true),
	}
	for _, f := range []*File{l.Global, l.Project} {
		if f != nil {
			mergeSpec(&spec, f.Defaults)
		}
	}
	srcs := []string{"defaults"}
	for _, f := range []*File{l.Global, l.Project} {
		if f != nil {
			if vm, ok := f.VMs[name]; ok {
				mergeSpec(&spec, vm)
				srcs = append(srcs, "VM '"+name+"' @ "+f.Path)
			}
		}
	}
	if err := validate(name, &spec); err != nil {
		return nil, err
	}
	vm := &VM{
		Name:     name,
		Template: spec.Template,
		ImageURL: spec.ImageURL,
		CPUs:     *spec.CPUs,
		Mem:      int64(*spec.Mem),
		MaxMem:   int64(*spec.MaxMem),
		Forwards: spec.Forwards,
		SSH:      *spec.SSH,
		VPN:      *spec.VPN,
		Init:     *spec.Init,
		Kernel:   KernelSpec{},
		Machine:  DefaultMachine,
		MemMode:  DefaultMemMode,
		Restart:  "",
		Source:   strings.Join(srcs, " + "),
	}
	if spec.Shared != nil {
		p, err := ExpandPath(*spec.Shared)
		if err != nil {
			return nil, err
		}
		vm.Shared = p
	}
	if spec.Kernel != nil {
		vm.Kernel = *spec.Kernel
	}
	if spec.Machine != nil {
		vm.Machine = *spec.Machine
	}
	if spec.MemMode != nil {
		vm.MemMode = *spec.MemMode
	} else if vm.Machine == "microvm" {
		// virtio-mem does not work on the microvm machine (QEMU: no
		// hotplug support there); fall back to the only mode it supports.
		vm.MemMode = "balloon"
	}
	if spec.Restart != nil {
		vm.Restart = *spec.Restart
	}
	if spec.GUI != nil {
		vm.GUI = *spec.GUI
	}
	if spec.WindowColor != nil {
		vm.WindowColor, _ = ResolveWindowColor(*spec.WindowColor)
	}
	if spec.GroupApps != nil {
		vm.GroupApps = *spec.GroupApps
	}
	if spec.AudioCapture != nil {
		vm.AudioCapture = *spec.AudioCapture
	}
	vm.Apps = spec.Apps
	for i := range vm.SSH.Keys {
		p, err := ExpandPath(vm.SSH.Keys[i])
		if err != nil {
			return nil, err
		}
		vm.SSH.Keys[i] = p
	}
	return vm, nil
}

func mergeSpec(dst *Spec, src Spec) {
	if src.Template != "" {
		dst.Template = src.Template
	}
	if src.ImageURL != "" {
		dst.ImageURL = src.ImageURL
	}
	if src.CPUs != nil {
		dst.CPUs = src.CPUs
	}
	if src.Mem != nil {
		dst.Mem = src.Mem
	}
	if src.MaxMem != nil {
		dst.MaxMem = src.MaxMem
	}
	if src.Shared != nil {
		dst.Shared = src.Shared
	}
	if len(src.Forwards) > 0 {
		dst.Forwards = append(dst.Forwards, src.Forwards...)
	}
	if src.SSH != nil {
		if dst.SSH == nil {
			dst.SSH = &SSHSpec{}
		}
		if src.SSH.User != "" {
			dst.SSH.User = src.SSH.User
		}
		if src.SSH.Port != 0 {
			dst.SSH.Port = src.SSH.Port
		}
		dst.SSH.Keys = append(dst.SSH.Keys, src.SSH.Keys...)
	}
	if src.VPN != nil {
		dst.VPN = src.VPN
	}
	if src.Init != nil {
		dst.Init = src.Init
	}
	if src.Kernel != nil {
		dst.Kernel = src.Kernel
	}
	if src.Machine != nil {
		dst.Machine = src.Machine
	}
	if src.MemMode != nil {
		dst.MemMode = src.MemMode
	}
	if src.Apps != nil {
		dst.Apps = src.Apps
	}
	if src.Restart != nil {
		dst.Restart = src.Restart
	}
	if src.GUI != nil {
		dst.GUI = src.GUI
	}
	if src.WindowColor != nil {
		dst.WindowColor = src.WindowColor
	}
	if src.GroupApps != nil {
		dst.GroupApps = src.GroupApps
	}
	if src.AudioCapture != nil {
		dst.AudioCapture = src.AudioCapture
	}
}

func validate(name string, s *Spec) error {
	if s.Mem != nil && s.MaxMem != nil && int64(*s.Mem) > int64(*s.MaxMem) {
		return fmt.Errorf("VM %q: mem (%v) must be <= max_mem (%v)", name, *s.Mem, *s.MaxMem)
	}
	if s.CPUs != nil && *s.CPUs < 1 {
		return fmt.Errorf("VM %q: cpus must be >= 1", name)
	}
	for _, f := range s.Forwards {
		if f.Host < 1 || f.Host > 65535 || f.Guest < 1 || f.Guest > 65535 {
			return fmt.Errorf("VM %q: invalid forward %d:%d", name, f.Host, f.Guest)
		}
	}
	if s.Template == "" {
		return fmt.Errorf("VM %q: needs template (e.g. debian, ubuntu, alpine)", name)
	}
	if s.Machine != nil {
		switch *s.Machine {
		case "microvm", "q35":
		default:
			return fmt.Errorf("VM %q: machine must be microvm or q35", name)
		}
	}
	if s.MemMode != nil {
		switch *s.MemMode {
		case "balloon", "virtio-mem":
		default:
			return fmt.Errorf("VM %q: memory_mode must be balloon or virtio-mem", name)
		}
		if *s.MemMode == "virtio-mem" && s.Machine != nil && *s.Machine == "microvm" {
			return fmt.Errorf("VM %q: virtio-mem needs a machine type other than microvm "+
				"(QEMU limitation: microvm supports no hotplug); use machine: q35 or memory_mode: balloon", name)
		}
	}
	return nil
}

// ExpandPath resolves ~ and relative paths against the current working dir.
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

func intPtr(v int) *int       { return &v }
func sizePtr(v int64) *Size   { s := Size(v); return &s }
func strPtr(v string) *string { return &v }
func boolPtr(v bool) *bool    { return &v }
