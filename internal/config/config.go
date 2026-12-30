// Package config loads and merges microvm VM definitions from YAML files.
//
// Two config sources are merged:
//
//  1. global  $XDG_CONFIG_HOME/microvm/config.yaml (defaults + shared VMs)
//  2. project microvm.yaml | microvm.yml nearest to the project dir,
//     searched upward from it (project-local definitions)
//
// An explicit config (--config / $MICROVM_CONFIG) replaces both sources:
// it is loaded as the sole config file. Otherwise merge order (later
// wins): built-in defaults -> global defaults -> project defaults ->
// global vms -> project vms (ad-hoc spec.yaml VMs sit below global).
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
	"microvm/internal/recipe"
)

// Defaults applied when neither source sets a value.
const (
	DefaultBase    = "debian"
	DefaultCPUs    = 2
	DefaultMem     = 2 * 1024 * 1024 * 1024 // 2G (512M OOMs Bun/Node agents)
	DefaultMaxMem  = 4 * 1024 * 1024 * 1024
	DefaultVPN     = "none"
	DefaultInit    = "auto"
	DefaultMachine = "q35"
	DefaultUser    = "guest"
	// balloon is the default: the guest sees the full mem (no hard OOM cap)
	// and returns idle pages to the host automatically via free-page
	// reporting. virtio-mem's requested-size is a host-side QOM property —
	// the guest cannot grow into max_mem on its own (needs QMP qom-set),
	// so it is opt-in via `microvm mem` / memory_mode: virtio-mem.
	DefaultMemMode = "balloon"
)

// Spec is a (possibly partial) VM definition — and also a template
// definition (`templates:` entries use the same type). A template builds
// one recipe on top of its `from:` parent and declares runtime fields
// (mounts, command, env, ...) that merge into VMs referencing it.
type Spec struct {
	// Template names a config template (a `templates:` preset) to expand.
	// It is never a rootfs name — use From/Base for that.
	Template string `yaml:"template"`
	// From is a rootfs base image (debian|ubuntu|alpine|custom
	// Containerfile) or another template name (template chain). Defaults
	// to debian when empty.
	From string `yaml:"from"`
	// Base is the legacy alias for From (rootfs name only).
	Base         string            `yaml:"base"`
	ImageURL     string            `yaml:"image_url"` // optional: download a prebuilt rootfs image from here
	Use          StringList        `yaml:"use"`       // templates to compose (mixins); `use: []` clears inherited uses
	Packages     []string          `yaml:"packages"`  // OS packages installed via microvm-pkg at build time
	Mise         MiseList          `yaml:"mise"`      // tools installed via mise at build time
	Run          string            `yaml:"run"`       // shell run at the end of the build
	Env          map[string]string `yaml:"env"`       // session env (lowest priority)
	CPUs         *int              `yaml:"cpus"`
	Mem          *Size             `yaml:"mem"`
	MaxMem       *Size             `yaml:"max_mem"`
	Shared       *string           `yaml:"shared"`
	SharedMode   *string           `yaml:"shared_mode"`    // rw | ro | clone (how /workspace relates to the host dir)
	ShareDriver  *string           `yaml:"share_driver"`   // auto | virtiofs | 9p (workspace share transport)
	SharedAtHost *bool             `yaml:"shared_at_host"` // mount shared at the same absolute path as on the host instead of /workspace
	Mounts       []Mount           `yaml:"mounts"`         // host paths provisioned into the guest (see Mount)
	Autostart    *bool             `yaml:"autostart"`      // start this VM automatically at boot (systemd user service)
	ImageSource  *string           `yaml:"image_source"`   // auto | local | download (rootfs cache-miss behaviour; legacy, prefer `source:`)
	Source       *string           `yaml:"source"`         // auto | local | download — common cache-miss policy for kernel + image (overrides kernel.source / image_source)
	Forwards     []Forward         `yaml:"forwards"`
	SSH          *SSHSpec          `yaml:"ssh"`
	VPN          *string           `yaml:"vpn"`        // none | wg | tailscale | openconnect (selects a built-in VPN recipe)
	VpnConf      *string           `yaml:"vpn_conf"`   // wg: host path to a wg*.conf, delivered read-only into the guest
	TsAuthkey    *string           `yaml:"ts_authkey"` // tailscale: auth key for boot-time `tailscale up`
	// Command is the default session command (from a template or the VM);
	// empty means an interactive shell.
	Command        *string                 `yaml:"command"`
	Init           *string                 `yaml:"init"`
	Apps           []AppSpec               `yaml:"apps"` // gui: launcher apps auto-tagged on the host
	Kernel         *KernelSpec             `yaml:"kernel"`
	Machine        *string                 `yaml:"machine"`
	MemMode        *string                 `yaml:"memory_mode"`      // balloon | virtio-mem
	Disk           *Size                   `yaml:"disk"`             // per-VM virtual disk ceiling (qcow2); default = base image size (20G)
	EnvFiles       []string                `yaml:"env_file"`         // env files for sessions (defaults + VM; CLI --env-file/-e override)
	Group          *string                 `yaml:"group"`            // VM group: group-scoped secrets apply to all VMs in it (defaults + VM)
	AllowSensitive *bool                   `yaml:"allow_sensitive"`  // permit a workspace overlapping host state/config/credential dirs
	Egress         *string                 `yaml:"egress"`           // open | balanced | deny (default open)
	EgressAllow    []string                `yaml:"egress_allow"`     // append-merge; bare host = port 443 only
	EgressDeny     []string                `yaml:"egress_deny"`      // append-merge; always wins over allow
	EgressUDP      *bool                   `yaml:"egress_udp"`       // permit UDP only to egress_udp_allow entries
	EgressUDPAllow []string                `yaml:"egress_udp_allow"` // host:port entries; requires egress_udp: true
	EgressSecrets  map[string]EgressSecret `yaml:"egress_secrets"`   // declarative secret->host bindings (values stay host-side)
	GuestSudo      *bool                   `yaml:"guest_sudo"`       // default true; false drops /etc/sudoers.d/90-microvm at boot
	Ephemeral      *bool                   `yaml:"ephemeral"`        // true = run on a snapshot of the base image; disk changes are discarded on stop
	GUI            *bool                   `yaml:"gui"`              // gui profile: virtio-gpu + sound + GUI kernel
	WindowColor    *string                 `yaml:"window_color"`     // gui: per-VM headerbar tint (palette name or #hex)
	GroupApps      *bool                   `yaml:"group_apps"`       // gui: group this VM's launchers in an app-grid folder (default true)
	AudioCapture   *bool                   `yaml:"audio_capture"`    // gui: microphone capture (hda-duplex); default false = playback only (hda-output, no host mic indicator)
	// resolved template preset (not from YAML): set by Merge expansion.
	recipe     *Spec
	presetName string
	dir        string // config file directory (relative host paths resolve here)
}

// StringList is a YAML list of names with presence tracking: `use: []`
// (explicit empty) is distinguishable from an absent key (UseSet=false),
// so a VM can clear inherited `use` from defaults.
type StringList struct {
	Items []string
	Set   bool
}

// MarshalYAML emits the sequence form, or null when unset (so a
// round-trip through spec.yaml preserves "absent" vs explicit `use: []`).
func (l StringList) MarshalYAML() (any, error) {
	if !l.Set {
		return nil, nil
	}
	if l.Items == nil {
		return []string{}, nil
	}
	return l.Items, nil
}

func (l *StringList) UnmarshalYAML(n *yaml.Node) error {
	if n.Tag == "!!null" {
		l.Set = false
		l.Items = nil
		return nil
	}
	l.Set = true
	switch n.Kind {
	case yaml.ScalarNode:
		l.Items = []string{n.Value}
		return nil
	case yaml.SequenceNode:
		for _, c := range n.Content {
			if c.Kind != yaml.ScalarNode {
				return fmt.Errorf("use: entries must be plain names")
			}
			l.Items = append(l.Items, c.Value)
		}
		return nil
	default:
		return fmt.Errorf("use: want a name or a list of names")
	}
}

// MiseList is the tool list installed with mise at build time. It accepts
// all three YAML forms: a list (`[node@22, opencode]`), a map
// (`{node: "22"}`), or a map with a `use` list (`{use: [opencode]}`).
// Entries without `@ver` mean `@latest`.
type MiseList struct {
	Tools map[string]string
}

func (m *MiseList) UnmarshalYAML(n *yaml.Node) error {
	m.Tools = map[string]string{}
	add := func(name, ver string) {
		if ver == "" {
			ver = "latest"
		}
		m.Tools[name] = ver
	}
	switch n.Kind {
	case yaml.SequenceNode:
		for _, c := range n.Content {
			name, ver, _ := strings.Cut(c.Value, "@")
			add(name, ver)
		}
		return nil
	case yaml.MappingNode:
		// {use: [..]} form, possibly mixed with {tool: version} entries
		// (e.g. `mise: {use: [opencode], python: "3.12"}`): both apply.
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == "use" && n.Content[i+1].Kind == yaml.SequenceNode {
				for _, c := range n.Content[i+1].Content {
					name, ver, _ := strings.Cut(c.Value, "@")
					add(name, ver)
				}
			}
		}
		// {tool: version} entries (all keys except `use`).
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == "use" {
				continue
			}
			var ver string
			if err := n.Content[i+1].Decode(&ver); err != nil {
				return fmt.Errorf("mise %s: %w", n.Content[i].Value, err)
			}
			add(n.Content[i].Value, ver)
		}
		return nil
	default:
		return fmt.Errorf("mise: want a list of tools or a tool: version map")
	}
}

func (m MiseList) MarshalYAML() (any, error) {
	if len(m.Tools) == 0 {
		return []string{}, nil
	}
	names := make([]string, 0, len(m.Tools))
	for n := range m.Tools {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, n := range names {
		if m.Tools[n] == "latest" {
			out = append(out, n)
		} else {
			out = append(out, n+"@"+m.Tools[n])
		}
	}
	return out, nil
}

// Empty reports whether the spec has no build-time recipe.
func (s *Spec) Empty() bool {
	return s == nil || (len(s.Mise.Tools) == 0 && len(s.Packages) == 0 && strings.TrimSpace(s.Run) == "")
}

// Mount provisions one host path (or inline content, or a keyring
// credential) into the guest. Two YAML forms:
//
//	String: "HOST[:TO][:rw|:ro|:copy][?]" — host defaults to the same
//	        ~ path in the guest; "?" marks the entry optional.
//	Map:    host: <path>   directory -> 9p mount (default rw);
//	                        file -> copy at every Start (default).
//	        inline: <text>  written at Start (mode: ro -> 0444, else 0644).
//	        keyring: svc/user   Secret Service credential -> guest file
//	                            (0600). For unified accounts (username
//	                            ending "-unified") the document is also
//	                            staged under the legacy name and the
//	                            unified marker is created.
//	        to: <guest path>, mode: rw|ro|copy, optional: bool
//
// Relative host paths resolve against the config file directory.
type Mount struct {
	Host     string `yaml:"host,omitempty"`
	To       string `yaml:"to,omitempty"`
	Mode     string `yaml:"mode,omitempty"` // "rw" | "ro" | "copy" (default: dir rw, file copy)
	Optional bool   `yaml:"optional,omitempty"`
	Inline   string `yaml:"inline,omitempty"`
	Keyring  string `yaml:"keyring,omitempty"`
	RO       *bool  `yaml:"ro,omitempty"` // legacy alias: true -> "ro", false -> "rw"

	// internal metadata set while loading a config file:
	baseDir  string // directory of the config file (relative host paths resolve here)
	origHome bool   // original Host started with "~/" or was "~"
	raw      string
}

// EffectiveTo resolves the guest target of the mount: an explicit `to:`,
// the same `~/…` path for home mounts, the host path itself for
// shared_at_host VMs, or "" (caller derives /workspace/<basename>).
func (m Mount) EffectiveTo(sharedAtHost bool) string {
	if m.To != "" {
		return m.To
	}
	if m.Host != "" && (m.origHome || strings.HasPrefix(m.Host, "~/") || m.Host == "~") {
		return m.Host
	}
	if m.Host != "" && sharedAtHost {
		return m.Host
	}
	return ""
}

func (m *Mount) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		parsed, err := ParseMountString(n.Value)
		if err != nil {
			return err
		}
		*m = parsed
		return nil
	}
	// Legacy `ro:` bool maps onto Mode (true -> "ro", false -> "rw").
	var aux struct {
		Host     string `yaml:"host,omitempty"`
		To       string `yaml:"to,omitempty"`
		Mode     string `yaml:"mode,omitempty"`
		Optional bool   `yaml:"optional,omitempty"`
		Inline   string `yaml:"inline,omitempty"`
		Keyring  string `yaml:"keyring,omitempty"`
		RO       *bool  `yaml:"ro,omitempty"`
	}
	if err := n.Decode(&aux); err != nil {
		return err
	}
	*m = Mount{Host: aux.Host, To: aux.To, Mode: aux.Mode, Optional: aux.Optional, Inline: aux.Inline, Keyring: aux.Keyring, RO: aux.RO, raw: n.Value}
	if m.Host == "~" || strings.HasPrefix(m.Host, "~/") {
		m.origHome = true
		// A home host path without an explicit `to:` targets the same
		// ~/… path in the guest (never the host user's home).
		if m.To == "" {
			m.To = m.Host
		}
	}
	if m.Mode == "" && aux.RO != nil {
		if *aux.RO {
			m.Mode = "ro"
		} else {
			m.Mode = "rw"
		}
	}
	if m.Mode != "" && m.Mode != "rw" && m.Mode != "ro" && m.Mode != "copy" {
		return fmt.Errorf("mount mode %q (want rw|ro|copy)", m.Mode)
	}
	return nil
}

// ParseMountString parses "HOST[:TO][:rw|:ro|:copy][?]" into a Mount.
func ParseMountString(s string) (Mount, error) {
	var m Mount
	if strings.HasSuffix(s, "?") {
		m.Optional = true
		s = strings.TrimSuffix(s, "?")
	}
	parts := strings.Split(s, ":")
	if len(parts) == 0 || parts[0] == "" {
		return Mount{}, fmt.Errorf("empty host path in mount spec %q", s)
	}
	m.Host = parts[0]
	for _, p := range parts[1:] {
		switch {
		case p == "rw" || p == "ro" || p == "copy":
			m.Mode = p
		case p == "~" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~/"):
			m.To = p
		default:
			return Mount{}, fmt.Errorf("unknown segment %q in mount %q (want /guest/path, ~/guest/path, rw, ro, or copy)", p, s)
		}
	}
	if m.To == "" && strings.HasPrefix(m.Host, "~") {
		m.To = m.Host
	}
	if m.Host == "~" || strings.HasPrefix(m.Host, "~/") {
		m.origHome = true
	}
	m.raw = s
	return m, nil
}

// isOSBase reports whether name is a known rootfs base image (not a
// `templates:` entry) — used to keep `template: debian` working as a
// legacy alias for `from: debian`.
func isOSBase(name string) bool {
	switch name {
	case "debian", "ubuntu", "alpine":
		return true
	}
	return false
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
	URL     string `yaml:"url"`     // optional: download a prebuilt bzImage ({version}/{hash} placeholder ok)
	Source  string `yaml:"source"`  // auto|local|download cache-miss behaviour (default auto)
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
	var factor int64
	switch strings.ToUpper(m[2]) {
	case "K":
		factor = 1024
	case "M":
		factor = 1024 * 1024
	case "G":
		factor = 1024 * 1024 * 1024
	}
	if factor > 0 && n > (1<<63-1)/factor {
		return 0, fmt.Errorf("size %q overflows int64", s)
	}
	n *= factor
	if n <= 0 {
		return 0, fmt.Errorf("size %q must be positive", s)
	}
	return n, nil
}

// File is one parsed config file with merge/validate warnings.
type File struct {
	Path      string
	Version   int `yaml:"version"`
	Defaults  Spec
	VMs       map[string]Spec
	Templates map[string]Spec // named environment presets (name → preset)
	// ArtifactsURL is the base URL of prebuilt artifacts (GitHub Releases of
	// the microvm-artifacts repo). On a kernel/image cache miss, "auto" mode
	// downloads from <ArtifactsURL>/k-<version>-<hash12>/bzImage and
	// <ArtifactsURL>/i-<tmpl>-<vpn>[-gui]-latest/{meta.json,base.qcow2}.
	ArtifactsURL string `yaml:"artifacts_url"`
	Warnings     []string
}

// Loaded is the merge result for all known VMs.
type Loaded struct {
	// Explicit is true when Global holds an explicit --config /
	// $MICROVM_CONFIG file (the sole config, no project source).
	Explicit bool
	Global   *File
	Project  *File
	// Adhoc holds VMs created by `microvm run --name`: each persists as
	// spec.yaml in its state dir (lowest-priority source) while running,
	// so reconnect / ssh / ls work across terminals — until stopped,
	// when ad-hoc VMs are removed entirely.
	Adhoc    *File
	Warnings []string
}

// VM is a fully resolved (merged + defaulted) VM definition.
type VM struct {
	Name string
	// Effective definition
	Template       string // preset name used ("" = no template)
	Base           string // rootfs template (debian | ubuntu | alpine | custom)
	From           string // a template name ("" → boot on Base)
	ImageURL       string
	BuildSteps     []BuildStep       // cached recipes to stack on the base image, in order
	SessionEnv     map[string]string // template env for sessions (lowest priority)
	CPUs           int
	Mem            int64
	MaxMem         int64
	Shared         string  // resolved absolute host path ("" = none)
	SharedMode     string  // rw | ro | clone (default rw)
	ShareDriver    string  // auto | virtiofs | 9p (default auto)
	SharedAtHost   bool    // mount shared at the host's absolute path
	Mounts         []Mount // host paths provisioned into the guest (see Mount)
	Autostart      bool    // start at boot (systemd user service)
	ImageSource    string  // auto | local | download (default auto)
	Forwards       []Forward
	SSH            SSHSpec
	VPN            string
	VpnConf        string // wg: host path to the WireGuard config ("" = none)
	TsAuthkey      string // tailscale: auth key for boot-time `tailscale up` ("" = none)
	Command        string // default session command ("" = interactive shell)
	Init           string // auto|busybox|systemd|/path
	Kernel         KernelSpec
	Machine        string
	MemMode        string    // balloon | virtio-mem
	Disk           int64     // per-VM virtual disk ceiling (qcow2 bytes); 0 = base image default
	Ephemeral      bool      // run on a snapshot of the base image; disk changes discarded on stop
	GUI            bool      // gui profile: virtio-gpu + sound + GUI kernel variant
	WindowColor    string    // resolved CSS headerbar tint ("") when window_color set
	Apps           []AppSpec // visible host launchers created for guest apps
	GroupApps      bool      // gui: group this VM's launchers in an app-grid folder
	AudioCapture   bool      // gui: microphone capture enabled (hda-duplex); false = playback only (hda-output)
	EnvFiles       []string  // env files for sessions (defaults + VM)
	Group          string    // VM group name ("" = none); group-scoped secrets apply
	AllowSensitive bool      // workspace may overlap host state/config/credential dirs
	Egress         string    // open | balanced | deny (default open)
	EgressAllow    []string  // VM's own allow rules (preset folded in by EgressEffectiveAllow)
	EgressDeny     []string
	EgressUDP      bool
	EgressUDPAllow []string
	EgressSecrets  map[string]EgressSecret
	GuestSudo      bool   // default true
	Source         string // human provenance of the merged fields
}

// projectCandidates returns candidate project config files for dir.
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
	l := &Loaded{}
	if gp := os.Getenv("MICROVM_CONFIG"); gp != "" {
		g, err := loadFile(gp)
		if err != nil {
			return nil, fmt.Errorf("config %s: %w", gp, err)
		}
		l.Explicit = true
		l.Global = g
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
func sanitizeProjectFile(f *File) {
	projectDir := filepath.Dir(f.Path)
	warn := func(name, field string) {
		f.Warnings = append(f.Warnings, fmt.Sprintf("project: ignored %s for %q (host-facing field; set it in the global config)", field, name))
	}
	drop := func(name string, spec *Spec) {
		if spec.AllowSensitive != nil {
			spec.AllowSensitive = nil
			warn(name, "allow_sensitive")
		}
		if spec.ImageURL != "" {
			spec.ImageURL = ""
			warn(name, "image_url")
		}
		if spec.Kernel != nil && spec.Kernel.URL != "" {
			spec.Kernel.URL = ""
			warn(name, "kernel.url")
		}
		if spec.VpnConf != nil {
			spec.VpnConf = nil
			warn(name, "vpn_conf")
		}
		if spec.TsAuthkey != nil {
			spec.TsAuthkey = nil
			warn(name, "ts_authkey")
		}
		if spec.Autostart != nil {
			spec.Autostart = nil
			warn(name, "autostart")
		}
		if len(spec.Apps) > 0 {
			spec.Apps = nil
			warn(name, "apps")
		}
		if len(spec.EnvFiles) > 0 {
			kept := spec.EnvFiles[:0]
			for _, p := range spec.EnvFiles {
				if projectPathWithin(projectDir, p) {
					kept = append(kept, p)
				} else {
					warn(name, "env_file "+p)
				}
			}
			spec.EnvFiles = kept
		}
		if len(spec.Mounts) > 0 {
			kept := spec.Mounts[:0]
			for _, m := range spec.Mounts {
				switch {
				case m.Keyring != "":
					warn(name, "keyring mount "+m.Keyring)
				case m.Host != "" && !projectPathWithin(projectDir, m.Host):
					warn(name, "mount "+m.Host)
				default:
					kept = append(kept, m)
				}
			}
			spec.Mounts = kept
		}
		if spec.SSH != nil && len(spec.SSH.Keys) > 0 {
			kept := spec.SSH.Keys[:0]
			for _, k := range spec.SSH.Keys {
				if isInlineSSHKey(k) || projectPathWithin(projectDir, k) {
					kept = append(kept, k)
				} else {
					warn(name, "ssh key "+k)
				}
			}
			spec.SSH.Keys = kept
		}
	}
	drop("defaults", &f.Defaults)
	for name := range f.Templates {
		t := f.Templates[name]
		drop(name, &t)
		f.Templates[name] = t
	}
	for name := range f.VMs {
		v := f.VMs[name]
		drop(name, &v)
		f.VMs[name] = v
	}
	if f.ArtifactsURL != "" {
		f.ArtifactsURL = ""
		f.Warnings = append(f.Warnings, "project: ignored artifacts_url (host-facing field; set it in the global config)")
	}
}

// isInlineSSHKey reports whether k is a literal public key rather than
// a host path (same prefixes sshKeyContents accepts in the engine).
func isInlineSSHKey(k string) bool {
	return strings.Contains(k, " ") &&
		(strings.HasPrefix(k, "ssh-") || strings.HasPrefix(k, "ecdsa-") || strings.HasPrefix(k, "sk-"))
}

// projectPathWithin reports whether host path p, as written in a
// project config (~, relative to the config dir, or absolute), resolves
// inside projectDir. Existing paths are symlink-resolved so a link
// inside the project pointing at ~/.ssh does not slip through.
func projectPathWithin(projectDir, p string) bool {
	if p == "" {
		return false
	}
	abs := p
	switch {
	case strings.HasPrefix(p, "~"):
		expanded, err := ExpandPath(p)
		if err != nil {
			return false
		}
		abs = expanded
	case !filepath.IsAbs(p):
		abs = filepath.Join(projectDir, p)
	}
	abs = filepath.Clean(abs)
	if !lexicallyWithin(filepath.Clean(projectDir), abs) {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		base := filepath.Clean(projectDir)
		if r, err := filepath.EvalSymlinks(projectDir); err == nil {
			base = r
		}
		if !lexicallyWithin(base, resolved) {
			return false
		}
	}
	return true
}

func lexicallyWithin(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}

// loadAdhoc scans the VM state root for per-VM spec.yaml files (written by
// `microvm run --name`) and returns them as one synthetic, lowest-priority
// config recipe. Returns nil when there are none.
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
	sections := map[string]bool{"version": true, "defaults": true, "vms": true, "templates": true, "artifacts_url": true}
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
	mountKnown := map[string]bool{"host": true, "to": true, "mode": true, "optional": true, "inline": true, "keyring": true, "ro": true}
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
	return out
}

// specKeys lists the valid keys of a VM definition.
func specKeys() map[string]bool {
	return map[string]bool{
		"template": true, "base": true, "from": true, "image_url": true, "image_source": true, "source": true, "cpus": true, "mem": true, "max_mem": true,
		"shared": true, "shared_mode": true, "share_driver": true, "shared_at_host": true, "mounts": true, "autostart": true, "forwards": true, "ssh": true, "vpn": true, "vpn_conf": true, "ts_authkey": true, "command": true, "init": true,
		"use": true, "packages": true, "mise": true, "run": true, "env": true,
		"kernel": true, "machine": true, "memory_mode": true, "disk": true, "ephemeral": true,
		"env_file": true, "group": true, "allow_sensitive": true,
		"gui": true, "window_color": true, "apps": true, "group_apps": true, "audio_capture": true,
		"egress": true, "egress_allow": true, "egress_deny": true, "egress_udp": true, "egress_udp_allow": true, "egress_secrets": true, "guest_sudo": true,
	}
}

func (f *File) collectWarnings() {
	for _, name := range f.sortedVMNames() {
		vm := f.VMs[name]
		switch vm.VPN {
		case nil:
		default:
			switch *vm.VPN {
			case "none", "wg", "tailscale", "openconnect":
			default:
				f.Warnings = append(f.Warnings,
					fmt.Sprintf("VM %q: unknown vpn %q (none|wg|tailscale|openconnect)", name, *vm.VPN))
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
	if f.Defaults.VPN != nil {
		switch *f.Defaults.VPN {
		case "none", "wg", "tailscale", "openconnect":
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
const DefaultArtifactsURL = "https://github.com/lmolent/microvm/releases/download"

// ArtifactsURL returns the prebuilt-artifacts base URL: the global
// config's artifacts_url when set, otherwise the built-in default.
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
	if l.Global != nil {
		if t, ok := l.Global.Templates[name]; ok {
			return t, true
		}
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
type namedTemplate struct {
	name string
	spec Spec
}

func (l *Loaded) BuildStepsForTemplate(name string) ([]BuildStep, string, error) {
	t, ok := l.findTemplate(name)
	if !ok {
		return nil, "", fmt.Errorf("unknown template %q", name)
	}
	var chain []namedTemplate
	seen := map[string]bool{}
	cur, curName := t, name
	for {
		if seen[curName] {
			return nil, "", fmt.Errorf("template cycle in from: chain at %q", curName)
		}
		seen[curName] = true
		chain = append([]namedTemplate{{name: curName, spec: cur}}, chain...)
		if cur.From == "" {
			if cur.Base != "" {
				steps, err := chainSteps(l, chain)
				return steps, cur.Base, err
			}
			break
		}
		next, ok := l.findTemplate(cur.From)
		if !ok {
			// Not a template: it is the root base image name.
			rootBase := cur.From
			if cur.Base != "" {
				rootBase = cur.Base
			}
			steps, err := chainSteps(l, chain)
			return steps, rootBase, err
		}
		cur, curName = next, cur.From
	}
	steps, err := chainSteps(l, chain)
	return steps, "debian", err
}

func chainSteps(l *Loaded, chain []namedTemplate) ([]BuildStep, error) {
	done := map[string]bool{}
	stack := map[string]bool{}
	var steps []BuildStep
	for _, nt := range chain {
		var step recipe.Spec
		if len(nt.spec.Use.Items) > 0 {
			if err := l.expandUse(&Spec{}, &step, nt.spec.Use.Items, done, stack); err != nil {
				return nil, err
			}
		}
		buildFields(&step, nt.spec)
		if !buildStepEmpty(step) {
			steps = append(steps, BuildStep{Kind: "template", Name: nt.name, Spec: step})
		}
	}
	return steps, nil
}

// BuildStep is one cached recipe to stack on top of the resolved base
// image, in order. Kind is "template" | "global" | "project".
type BuildStep struct {
	Kind string
	Name string
	Spec recipe.Spec
}

// mergeTemplateFields merges a template's runtime fields (not build
// fields, not From) into dst. It reuses mergeSpec so every runtime field
// a template may set — VPN, forwards, SSH, disk, kernel, machine, GUI,
// shared, sources, … — propagates through use:/from: expansion instead of
// only the handful previously copied by hand. Composition fields
// (Template/From/Use) are stripped first: the chain resolution already
// handled From, and Use is expanded by the caller before this runs.
func mergeTemplateFields(dst *Spec, t Spec) {
	t.Template, t.From, t.Use = "", "", StringList{}
	mergeSpec(dst, t)
}

// buildFields accumulates a spec's build recipe into a recipe.Spec.
func buildFields(acc *recipe.Spec, s Spec) {
	if len(s.Packages) > 0 {
		acc.Packages = append(acc.Packages, s.Packages...)
	}
	if len(s.Mise.Tools) > 0 {
		if acc.Mise == nil {
			acc.Mise = map[string]string{}
		}
		for k, v := range s.Mise.Tools {
			acc.Mise[k] = v
		}
	}
	if strings.TrimSpace(s.Run) != "" {
		if strings.TrimSpace(acc.Run) != "" {
			acc.Run += "\n"
		}
		acc.Run += strings.TrimSpace(s.Run)
	}
	if len(s.Env) > 0 {
		if acc.Env == nil {
			acc.Env = map[string]string{}
		}
		for k, v := range s.Env {
			acc.Env[k] = v
		}
	}
}

func buildStepEmpty(spec recipe.Spec) bool {
	return len(spec.Packages) == 0 && len(spec.Mise) == 0 && strings.TrimSpace(spec.Run) == ""
}

// expandUse recursively expands a `use:` list into runtime-field merges
// and build-recipe accumulation. visited guards against cycles.
// expandUse recursively expands a `use:` list into runtime-field merges
// and build-recipe accumulation. done tracks already-expanded templates
// (shared across the whole Merge, so a template used twice builds once);
// stack detects cycles.
func (l *Loaded) expandUse(dst *Spec, step *recipe.Spec, uses []string, done map[string]bool, stack map[string]bool) error {
	for _, name := range uses {
		if done[name] {
			continue
		}
		if stack[name] {
			return fmt.Errorf("template cycle in use: %q", name)
		}
		t, ok := l.findTemplate(name)
		if !ok {
			return fmt.Errorf("unknown template %q in use: (not defined in templates:)", name)
		}
		stack[name] = true
		if len(t.Use.Items) > 0 {
			if err := l.expandUse(dst, step, t.Use.Items, done, stack); err != nil {
				return err
			}
		}
		delete(stack, name)
		done[name] = true
		mergeTemplateFields(dst, t)
		buildFields(step, t)
	}
	return nil
}

// resolveFromChain walks a `from:` reference down to its root base image,
// returning the templates root-first plus the root base name.
func (l *Loaded) resolveFromChain(from string) ([]namedTemplate, string, error) {
	var chain []namedTemplate
	seen := map[string]bool{}
	cur := from
	for cur != "" {
		t, ok := l.findTemplate(cur)
		if !ok {
			// Not a template: it is the root base image name.
			return chain, cur, nil
		}
		if seen[cur] {
			return nil, "", fmt.Errorf("template cycle in from: chain at %q", cur)
		}
		seen[cur] = true
		chain = append([]namedTemplate{{name: cur, spec: t}}, chain...)
		cur = t.From
		if cur == "" {
			cur = t.Base
		}
	}
	return chain, "debian", nil
}

// applyRecipe expands a template's `template:` preset and `use:` mixins into
// dst, then merges the template's own fields and accumulates its build
// recipe into step.
func (l *Loaded) applyRecipe(dst *Spec, src Spec, step *recipe.Spec, done, stack map[string]bool) error {
	if src.Template != "" {
		t, ok := l.findTemplate(src.Template)
		if !ok {
			if isOSBase(src.Template) {
				// Legacy alias: `template: debian` means `from: debian`.
				if dst.From == "" {
					dst.From = src.Template
				}
				dst.Base = src.Template
			} else {
				return fmt.Errorf("template %q is not a defined preset — use base: for a rootfs template (debian|ubuntu|alpine)", src.Template)
			}
		} else {
			if len(t.Use.Items) > 0 {
				if err := l.expandUse(dst, step, t.Use.Items, done, stack); err != nil {
					return err
				}
			}
			mergeTemplateFields(dst, t)
			buildFields(step, t)
			dst.presetName = src.Template
		}
	}
	if len(src.Use.Items) > 0 {
		if err := l.expandUse(dst, step, src.Use.Items, done, stack); err != nil {
			return err
		}
	}
	mergeSpec(dst, src)
	buildFields(step, src)
	return nil
}

// Merge resolves one VM to its effective definition.
func (l *Loaded) Merge(name string) (*VM, error) {
	// base defaults
	spec := Spec{
		Base:      DefaultBase,
		CPUs:      intPtr(DefaultCPUs),
		Mem:       sizePtr(DefaultMem),
		MaxMem:    sizePtr(DefaultMaxMem),
		SSH:       &SSHSpec{User: DefaultUser},
		VPN:       strPtr(DefaultVPN),
		Init:      strPtr(DefaultInit),
		GroupApps: boolPtr(true),
		Egress:    strPtr("open"),
		EgressUDP: boolPtr(false),
		GuestSudo: boolPtr(true),
	}
	// Determine the effective `from:` before expanding: highest-priority source wins.
	var effectiveFrom string
	for _, f := range []*File{l.Adhoc, l.Global, l.Project} {
		if f == nil {
			continue
		}
		if f.Defaults.From != "" {
			effectiveFrom = f.Defaults.From
		} else if f.Defaults.Template != "" && isOSBase(f.Defaults.Template) {
			if _, ok := l.findTemplate(f.Defaults.Template); !ok {
				effectiveFrom = f.Defaults.Template
			}
		}
		if vm, ok := f.VMs[name]; ok && vm.From != "" {
			effectiveFrom = vm.From
		} else if vm, ok := f.VMs[name]; ok && vm.Template != "" && isOSBase(vm.Template) {
			if _, ok := l.findTemplate(vm.Template); !ok {
				effectiveFrom = vm.Template
			}
		}
	}
	done := map[string]bool{}
	stack := map[string]bool{}
	// 1. from: chain (root-first): runtime fields first, one BuildStep
	//    per template.
	var steps []BuildStep
	if effectiveFrom != "" {
		chain, rootBase, err := l.resolveFromChain(effectiveFrom)
		if err != nil {
			return nil, err
		}
		spec.Base = rootBase
		for _, nt := range chain {
			var step recipe.Spec
			if len(nt.spec.Use.Items) > 0 {
				if err := l.expandUse(&spec, &step, nt.spec.Use.Items, done, stack); err != nil {
					return nil, err
				}
			}
			mergeTemplateFields(&spec, nt.spec)
			buildFields(&step, nt.spec)
			if !buildStepEmpty(step) {
				steps = append(steps, BuildStep{Kind: "template", Name: nt.name, Spec: step})
			}
		}
	}
	// 2. Global defaults (one "global" BuildStep).
	useReset := false
	for _, f := range []*File{l.Project} {
		if f != nil && f.Defaults.Use.Set && len(f.Defaults.Use.Items) == 0 {
			useReset = true
		}
	}
	for _, f := range []*File{l.Global, l.Project} {
		if f == nil {
			continue
		}
		if vm, ok := f.VMs[name]; ok && vm.Use.Set && len(vm.Use.Items) == 0 {
			useReset = true
		}
	}
	if l.Adhoc != nil {
		if vm, ok := l.Adhoc.VMs[name]; ok && vm.Use.Set && len(vm.Use.Items) == 0 {
			useReset = true
		}
	}
	// templates.default fallback: lowest precedence, only when no source
	// names a template. An explicit non-empty `use:` counts as naming
	// something too — otherwise a global `use: [opencode, agy]` would
	// still get the `default` preset stacked on top, installing the same
	// tools twice and letting `default`'s command win over the ones the
	// user actually composed.
	namesTemplate := func(s Spec) bool {
		return s.Template != "" || (s.Use.Set && len(s.Use.Items) > 0)
	}
	hasTemplate := false
	for _, f := range []*File{l.Adhoc, l.Global, l.Project} {
		if f == nil {
			continue
		}
		if namesTemplate(f.Defaults) {
			hasTemplate = true
		}
		if vm, ok := f.VMs[name]; ok && namesTemplate(vm) {
			hasTemplate = true
		}
	}
	if !hasTemplate && !useReset {
		if t, ok := l.findTemplate("default"); ok {
			var defStep recipe.Spec
			if len(t.Use.Items) > 0 {
				if err := l.expandUse(&spec, &defStep, t.Use.Items, done, stack); err != nil {
					return nil, err
				}
			}
			mergeTemplateFields(&spec, t)
			buildFields(&defStep, t)
			spec.presetName = "default"
			if !buildStepEmpty(defStep) {
				steps = append(steps, BuildStep{Kind: "template", Name: "default", Spec: defStep})
			}
		}
	}
	var globalStep recipe.Spec
	if l.Global != nil {
		gd := l.Global.Defaults
		if useReset {
			gd.Use = StringList{}
		}
		if err := l.applyRecipe(&spec, gd, &globalStep, done, stack); err != nil {
			return nil, err
		}
	}
	if !buildStepEmpty(globalStep) {
		steps = append(steps, BuildStep{Kind: "global", Name: "global", Spec: globalStep})
	}
	// 3. Project defaults + VM specs (one "project" BuildStep).
	var projectStep recipe.Spec
	if l.Project != nil {
		pd := l.Project.Defaults
		// A VM-level `use: []` resets inherited uses from ALL lower
		// sources, not just global defaults.
		if useReset {
			pd.Use = StringList{}
		}
		if err := l.applyRecipe(&spec, pd, &projectStep, done, stack); err != nil {
			return nil, err
		}
	}
	for _, f := range []*File{l.Adhoc, l.Global, l.Project} {
		if f == nil {
			continue
		}
		if vm, ok := f.VMs[name]; ok {
			if err := l.applyRecipe(&spec, vm, &projectStep, done, stack); err != nil {
				return nil, err
			}
		}
	}
	if !buildStepEmpty(projectStep) {
		steps = append(steps, BuildStep{Kind: "project", Name: name, Spec: projectStep})
	}
	// Env precedence: MICROVM_CPUS / MICROVM_MEM / MICROVM_BASE sit above
	// global/project config, below flags. Flags are already encoded in
	// an adhoc spec (persisted by `run`), so adhoc VMs skip env —
	// otherwise MICROVM_CPUS would override an explicit --cpus.
	// MICROVM_TEMPLATE stays create-only: template expansion above is
	// already done by this point. Invalid values are ignored, matching
	// the `run` create path.
	var isAdhoc bool
	if l.Adhoc != nil {
		_, isAdhoc = l.Adhoc.VMs[name]
	}
	if !isAdhoc {
		if v := os.Getenv("MICROVM_CPUS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 1 {
				spec.CPUs = intPtr(n)
			}
		}
		if v := os.Getenv("MICROVM_MEM"); v != "" {
			if b, err := ParseSize(v); err == nil {
				spec.Mem = sizePtr(b)
			}
		}
		if v := os.Getenv("MICROVM_BASE"); v != "" {
			spec.Base = v
		}
	}
	if err := validate(name, &spec); err != nil {
		return nil, err
	}
	vm := &VM{
		Name:       name,
		Template:   spec.presetName,
		Base:       spec.Base,
		From:       "",
		ImageURL:   spec.ImageURL,
		CPUs:       *spec.CPUs,
		Mem:        int64(*spec.Mem),
		MaxMem:     int64(*spec.MaxMem),
		Forwards:   spec.Forwards,
		SSH:        *spec.SSH,
		VPN:        *spec.VPN,
		Init:       *spec.Init,
		Kernel:     KernelSpec{},
		Machine:    DefaultMachine,
		MemMode:    DefaultMemMode,
		Source:     "defaults + vms",
		BuildSteps: steps,
		SessionEnv: spec.Env,
	}
	if spec.Shared != nil {
		p, err := ExpandPath(*spec.Shared)
		if err != nil {
			return nil, err
		}
		vm.Shared = p
	}
	vm.SharedMode = "rw"
	if spec.SharedMode != nil {
		vm.SharedMode = *spec.SharedMode
	}
	vm.ShareDriver = "auto"
	if spec.ShareDriver != nil {
		vm.ShareDriver = *spec.ShareDriver
	}
	vm.ImageSource = "auto"
	if spec.ImageSource != nil {
		vm.ImageSource = *spec.ImageSource
	}
	if spec.SharedAtHost != nil {
		vm.SharedAtHost = *spec.SharedAtHost
	}
	if len(spec.Mounts) > 0 {
		vm.Mounts = dedupMounts(spec.Mounts, vm.SharedAtHost, vm.SSH.User)
	}
	if spec.Command != nil {
		vm.Command = *spec.Command
	}
	if spec.Autostart != nil {
		vm.Autostart = *spec.Autostart
	}
	if spec.VpnConf != nil {
		vm.VpnConf = *spec.VpnConf
	}
	if spec.TsAuthkey != nil {
		vm.TsAuthkey = *spec.TsAuthkey
	}
	if spec.Kernel != nil {
		vm.Kernel = *spec.Kernel
	}
	// Common `source:` policy overrides the legacy per-artifact fields.
	if spec.Source != nil {
		vm.ImageSource = *spec.Source
		vm.Kernel.Source = *spec.Source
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
	if spec.Disk != nil {
		vm.Disk = int64(*spec.Disk)
	}
	if spec.Ephemeral != nil {
		vm.Ephemeral = *spec.Ephemeral
	}
	vm.EnvFiles = spec.EnvFiles
	if spec.Group != nil {
		vm.Group = *spec.Group
	}
	if spec.AllowSensitive != nil {
		vm.AllowSensitive = *spec.AllowSensitive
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
	vm.Egress = egressModeOf(&spec)
	vm.EgressAllow = spec.EgressAllow
	vm.EgressDeny = spec.EgressDeny
	vm.EgressUDPAllow = spec.EgressUDPAllow
	vm.EgressSecrets = spec.EgressSecrets
	if spec.EgressUDP != nil {
		vm.EgressUDP = *spec.EgressUDP
	}
	if spec.GuestSudo != nil {
		vm.GuestSudo = *spec.GuestSudo
	} else {
		vm.GuestSudo = true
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

// dedupMounts drops earlier mounts whose guest target duplicates a later
// one (last wins), keeping order otherwise.
func dedupMounts(mounts []Mount, sharedAtHost bool, guestUser string) []Mount {
	targetOf := func(m Mount) string {
		if to := m.EffectiveTo(sharedAtHost); to != "" {
			return expandGuestTarget(to, guestUser)
		}
		if m.Host != "" {
			return "/workspace/" + baseOf(m.Host)
		}
		return ""
	}
	seen := map[string]bool{}
	out := make([]Mount, 0, len(mounts))
	for i := len(mounts) - 1; i >= 0; i-- {
		if t := targetOf(mounts[i]); t != "" && !seen[t] {
			seen[t] = true
			out = append([]Mount{mounts[i]}, out...)
		}
	}
	return out
}

func expandGuestTarget(p, guestUser string) string {
	if p == "~" {
		return "/home/" + guestUser
	}
	if strings.HasPrefix(p, "~/") {
		return "/home/" + guestUser + p[1:]
	}
	return p
}

func baseOf(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func mergeSpec(dst *Spec, src Spec) {
	if src.Template != "" {
		dst.Template = src.Template
	}
	if src.Base != "" {
		dst.Base = src.Base
	}
	if src.Use.Set {
		dst.Use = src.Use
	}
	if len(src.Env) > 0 {
		if dst.Env == nil {
			dst.Env = map[string]string{}
		}
		for k, v := range src.Env {
			dst.Env[k] = v
		}
	}
	if src.Command != nil {
		dst.Command = src.Command
	}
	if src.From != "" {
		dst.From = src.From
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
	if src.SharedMode != nil {
		dst.SharedMode = src.SharedMode
	}
	if src.ShareDriver != nil {
		dst.ShareDriver = src.ShareDriver
	}
	if src.SharedAtHost != nil {
		dst.SharedAtHost = src.SharedAtHost
	}
	if len(src.Mounts) > 0 {
		dst.Mounts = append(dst.Mounts, src.Mounts...)
	}
	if src.Autostart != nil {
		dst.Autostart = src.Autostart
	}
	if src.ImageSource != nil {
		dst.ImageSource = src.ImageSource
	}
	if src.Source != nil {
		dst.Source = src.Source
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
	if src.VpnConf != nil {
		dst.VpnConf = src.VpnConf
	}
	if src.TsAuthkey != nil {
		dst.TsAuthkey = src.TsAuthkey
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
	if src.Disk != nil {
		dst.Disk = src.Disk
	}
	if len(src.EnvFiles) > 0 {
		dst.EnvFiles = append(dst.EnvFiles, src.EnvFiles...)
	}
	if src.Group != nil {
		dst.Group = src.Group
	}
	if src.AllowSensitive != nil {
		dst.AllowSensitive = src.AllowSensitive
	}
	if src.Ephemeral != nil {
		dst.Ephemeral = src.Ephemeral
	}
	if src.Apps != nil {
		dst.Apps = src.Apps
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
	if src.Egress != nil {
		dst.Egress = src.Egress
	}
	if len(src.EgressAllow) > 0 {
		dst.EgressAllow = append(dst.EgressAllow, src.EgressAllow...)
	}
	if len(src.EgressDeny) > 0 {
		dst.EgressDeny = append(dst.EgressDeny, src.EgressDeny...)
	}
	if src.EgressUDP != nil {
		dst.EgressUDP = src.EgressUDP
	}
	if len(src.EgressUDPAllow) > 0 {
		dst.EgressUDPAllow = append(dst.EgressUDPAllow, src.EgressUDPAllow...)
	}
	if len(src.EgressSecrets) > 0 {
		if dst.EgressSecrets == nil {
			dst.EgressSecrets = map[string]EgressSecret{}
		}
		for k, v := range src.EgressSecrets {
			dst.EgressSecrets[k] = v
		}
	}
	if src.GuestSudo != nil {
		dst.GuestSudo = src.GuestSudo
	}
}

func validate(name string, s *Spec) error {
	if s.Mem != nil && s.MaxMem != nil && int64(*s.Mem) > int64(*s.MaxMem) {
		return fmt.Errorf("VM %q: mem (%v) must be <= max_mem (%v)", name, *s.Mem, *s.MaxMem)
	}
	if s.CPUs != nil && (*s.CPUs < 1 || *s.CPUs > 256) {
		return fmt.Errorf("VM %q: cpus must be 1..256", name)
	}
	// Upper bounds keep an auto-discovered project config from asking
	// QEMU for absurd host resources.
	if s.Mem != nil && int64(*s.Mem) > 1<<40 {
		return fmt.Errorf("VM %q: mem must be <= 1T", name)
	}
	if s.MaxMem != nil && int64(*s.MaxMem) > 1<<40 {
		return fmt.Errorf("VM %q: max_mem must be <= 1T", name)
	}
	for _, f := range s.Forwards {
		if f.Host < 1 || f.Host > 65535 || f.Guest < 1 || f.Guest > 65535 {
			return fmt.Errorf("VM %q: invalid forward %d:%d", name, f.Host, f.Guest)
		}
	}
	if s.Base == "" && s.From == "" {
		return fmt.Errorf("VM %q: needs base (e.g. debian) or from (a template)", name)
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
	if s.Disk != nil && (int64(*s.Disk) <= 0 || int64(*s.Disk) > 2<<40) {
		return fmt.Errorf("VM %q: disk must be positive and <= 2T (e.g. 20G)", name)
	}
	if s.SharedMode != nil {
		switch *s.SharedMode {
		case "rw", "ro", "clone":
		default:
			return fmt.Errorf("VM %q: shared_mode must be rw|ro|clone", name)
		}
	}
	if s.ShareDriver != nil {
		switch *s.ShareDriver {
		case "auto", "virtiofs", "9p":
		default:
			return fmt.Errorf("VM %q: share_driver must be auto|virtiofs|9p", name)
		}
	}
	if s.ImageSource != nil {
		switch *s.ImageSource {
		case "auto", "local", "download":
		default:
			return fmt.Errorf("VM %q: image_source must be auto|local|download", name)
		}
	}
	if s.Kernel != nil {
		switch s.Kernel.Source {
		case "", "auto", "local", "download":
		default:
			return fmt.Errorf("VM %q: kernel.source must be auto|local|download", name)
		}
	}
	if s.Source != nil {
		switch *s.Source {
		case "auto", "local", "download":
		default:
			return fmt.Errorf("VM %q: source must be auto|local|download", name)
		}
	}
	return validateEgress(name, s)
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
