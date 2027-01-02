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
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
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
	SSHAgentKeys []string          `yaml:"ssh_agent_keys"` // pubkey files exposed via filtered SSH agent proxy
	VPN          *VPNConfig        `yaml:"vpn"`            // per-kind config: openconnect | wg | tailscale | ocserv
	TsAuthkey    *string           `yaml:"ts_authkey"`     // tailscale: auth key for boot-time `tailscale up` (deprecated; use secret store)
	// Command is the default session command (from a template or the VM);
	// empty means an interactive shell.
	Command              *string                 `yaml:"command"`
	Init                 *string                 `yaml:"init"`
	Apps                 []AppSpec               `yaml:"apps"` // gui: launcher apps auto-tagged on the host
	Kernel               *KernelSpec             `yaml:"kernel"`
	Machine              *string                 `yaml:"machine"`
	MemMode              *string                 `yaml:"memory_mode"`            // balloon | virtio-mem
	Disk                 *Size                   `yaml:"disk"`                   // per-VM virtual disk ceiling (qcow2); default = base image size (20G)
	EnvFiles             []string                `yaml:"env_file"`               // env files for sessions (defaults + VM; CLI --env-file/-e override)
	Group                *string                 `yaml:"group"`                  // VM group: group-scoped secrets apply to all VMs in it (defaults + VM)
	AllowSensitive       *bool                   `yaml:"allow_sensitive"`        // permit a workspace overlapping host state/config/credential dirs
	InheritGlobalSecrets *bool                   `yaml:"inherit_global_secrets"` // auto-inject global-scope secrets into sessions (default true)
	Egress               *string                 `yaml:"egress"`                 // open | balanced | deny (default open)
	EgressAllow          []string                `yaml:"egress_allow"`           // append-merge; bare host = port 443 only
	EgressDeny           []string                `yaml:"egress_deny"`            // append-merge; always wins over allow
	EgressHTTPDeny       []EgressHTTPDenyRule    `yaml:"egress_http_deny"`       // append-merge; L7 path deny/sinkhole
	EgressDLPSecrets     []string                `yaml:"egress_dlp_secrets"`     // secret names whose values must never leave in MITM'd requests
	Description          string                  `yaml:"description,omitempty"`  // human one-liner for templates
	EgressUDP            *bool                   `yaml:"egress_udp"`             // permit UDP only to egress_udp_allow entries
	EgressUDPAllow       []string                `yaml:"egress_udp_allow"`       // host:port entries; requires egress_udp: true
	HostServices         []string                `yaml:"host_services"`          // host:port services reachable as 10.0.2.100:<port> (explicit opt-in)
	EgressSecrets        map[string]EgressSecret `yaml:"egress_secrets"`         // declarative secret->host bindings (values stay host-side)
	GuestSudo            *bool                   `yaml:"guest_sudo"`             // default true; false drops /etc/sudoers.d/90-microvm at boot
	IdleTimeout          *string                 `yaml:"idle_timeout"`           // e.g. "15m": power off after this long with no SSH session
	Compose              *string                 `yaml:"compose"`                // guest compose file (workspace-relative or absolute) autostarted at boot via dockerd + docker compose up -d
	K3s                  *bool                   `yaml:"k3s"`                    // true = autostart `k3s server` at boot (busybox init; preset k3s installs the binaries)
	K3sManifests         *string                 `yaml:"k3s_manifests"`          // workspace-relative or absolute YAML file/dir staged into k3s's manifests dir at boot (k3s applies it as AddOns)
	SlirpSubnet          *string                 `yaml:"slirp_subnet"`           // user-net /24 (e.g. 172.20.5.0/24); default = hash-derived 172.16/12
	CaCerts              []string                `yaml:"ca_certs"`               // host PEM files trusted upstream + delivered to guest
	OAuth                map[string]OAuthSpec    `yaml:"oauth"`                  // host-side OAuth refresh bindings (refresh token stays host-side)
	Via                  *string                 `yaml:"via"`                    // headscale:<gateway VM name> — route via a gateway VM
	EgressRoutes         []EgressRoute           `yaml:"egress_routes"`          // per-domain/CIDR routing via gateways
	Ephemeral            *bool                   `yaml:"ephemeral"`              // true = run on a snapshot of the base image; disk changes are discarded on stop
	GUI                  *bool                   `yaml:"gui"`                    // gui profile: virtio-gpu + sound + GUI kernel
	WindowColor          *string                 `yaml:"window_color"`           // gui: per-VM headerbar tint (palette name or #hex)
	GroupApps            *bool                   `yaml:"group_apps"`             // gui: group this VM's launchers in an app-grid folder (default true)
	AudioCapture         *bool                   `yaml:"audio_capture"`          // gui: microphone capture (hda-duplex); default false = playback only (hda-output, no host mic indicator)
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
	Host      string `yaml:"host,omitempty"`
	To        string `yaml:"to,omitempty"`
	Mode      string `yaml:"mode,omitempty"` // "rw" | "ro" | "copy" | "seed" (default: dir rw, file copy)
	Optional  bool   `yaml:"optional,omitempty"`
	Inline    string `yaml:"inline,omitempty"`
	InlineSet bool   // `inline:` was present (even empty) in YAML
	Keyring   string `yaml:"keyring,omitempty"`
	Secret    string `yaml:"secret,omitempty"` // secret-store name staged as a 0600 file
	RO        *bool  `yaml:"ro,omitempty"`     // legacy alias: true -> "ro", false -> "rw"
	// Patch applies an RFC 7396 JSON Merge Patch (PatchValue) to the
	// already-staged file at the guest path Patch (or to Host when set).
	Patch      string `yaml:"patch,omitempty"`
	PatchValue any    `yaml:"json,omitempty"`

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
		Host       string `yaml:"host,omitempty"`
		To         string `yaml:"to,omitempty"`
		Mode       string `yaml:"mode,omitempty"`
		Optional   bool   `yaml:"optional,omitempty"`
		Inline     string `yaml:"inline,omitempty"`
		Keyring    string `yaml:"keyring,omitempty"`
		Secret     string `yaml:"secret,omitempty"`
		RO         *bool  `yaml:"ro,omitempty"`
		Patch      string `yaml:"patch,omitempty"`
		PatchValue any    `yaml:"json,omitempty"`
	}
	if err := n.Decode(&aux); err != nil {
		return err
	}
	*m = Mount{Host: aux.Host, To: aux.To, Mode: aux.Mode, Optional: aux.Optional, Inline: aux.Inline, Keyring: aux.Keyring, Secret: aux.Secret, RO: aux.RO, Patch: aux.Patch, PatchValue: aux.PatchValue, raw: n.Value}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "inline" {
			m.InlineSet = true
		}
	}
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
	if m.Mode != "" && m.Mode != "rw" && m.Mode != "ro" && m.Mode != "copy" && m.Mode != "seed" && m.Mode != "mask" {
		return fmt.Errorf("mount mode %q (want rw|ro|copy|seed|mask)", m.Mode)
	}
	if m.Patch != "" && m.PatchValue == nil {
		return fmt.Errorf("patch mount %q needs a json: merge patch", m.Patch)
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
		case p == "rw" || p == "ro" || p == "copy" || p == "seed" || p == "mask":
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
	Groups    map[string]Spec `yaml:"groups"` // named run profiles (global only)
	// ArtifactsURL is the base URL of prebuilt artifacts (GitHub Releases of
	// the microvm-artifacts repo). On a kernel/image cache miss, "auto" mode
	// downloads from <ArtifactsURL>/k-<version>-<hash12>/bzImage and
	// <ArtifactsURL>/i-<tmpl>-<vpn>[-gui]-latest/{meta.json,base.qcow2}.
	ArtifactsURL string    `yaml:"artifacts_url"`
	Profiles     []Profile `yaml:"profiles"` // global-only directory profiles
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
	Adhoc *File
	// Drop-in template dirs: project (.microvm/templates) beats
	// global (config-home/microvm/templates), both below inline
	// templates: and above builtins.
	ProjectDropins map[string]Spec
	GlobalDropins  map[string]Spec
	Warnings       []string
	// ProjectDir is the directory Load was asked about (for profile
	// glob matching).
	ProjectDir string
}

// VM is a fully resolved (merged + defaulted) VM definition.

type VM struct {
	Name string
	// Effective definition
	Template             string // preset name used ("" = no template)
	Base                 string // rootfs template (debian | ubuntu | alpine | custom)
	From                 string // a template name ("" → boot on Base)
	ImageURL             string
	BuildSteps           []BuildStep       // cached recipes to stack on the base image, in order
	SessionEnv           map[string]string // template env for sessions (lowest priority)
	CPUs                 int
	Mem                  int64
	MaxMem               int64
	Shared               string  // resolved absolute host path ("" = none)
	SharedMode           string  // rw | ro | clone (default rw)
	ShareDriver          string  // auto | virtiofs | 9p (default auto)
	SharedAtHost         bool    // mount shared at the host's absolute path
	Mounts               []Mount // host paths provisioned into the guest (see Mount)
	Autostart            bool    // start at boot (systemd user service)
	ImageSource          string  // auto | local | download (default auto)
	Forwards             []Forward
	SSH                  SSHSpec
	SSHAgentKeys         []string
	VPN                  []string // active VPN kinds in canonical order
	Tailscale            *TailscaleSpec
	VpnConf              string // wg: host path to the WireGuard config ("" = none)
	TsAuthkey            string // tailscale: auth key for boot-time `tailscale up` ("" = none)
	Command              string // default session command ("" = interactive shell)
	Init                 string // auto|busybox|systemd|/path
	Kernel               KernelSpec
	Machine              string
	MemMode              string    // balloon | virtio-mem
	Disk                 int64     // per-VM virtual disk ceiling (qcow2 bytes); 0 = base image default
	Ephemeral            bool      // run on a snapshot of the base image; disk changes discarded on stop
	GUI                  bool      // gui profile: virtio-gpu + sound + GUI kernel variant
	WindowColor          string    // resolved CSS headerbar tint ("") when window_color set
	Apps                 []AppSpec // visible host launchers created for guest apps
	GroupApps            bool      // gui: group this VM's launchers in an app-grid folder
	AudioCapture         bool      // gui: microphone capture enabled (hda-duplex); false = playback only (hda-output)
	EnvFiles             []string  // env files for sessions (defaults + VM)
	Group                string    // VM group name ("" = none); group-scoped secrets apply
	InheritGlobalSecrets *bool     // auto-inject global secrets (nil = true)
	AllowSensitive       bool      // workspace may overlap host state/config/credential dirs
	Egress               string    // open | balanced | deny (default open)
	EgressAllow          []string  // VM's own allow rules (preset folded in by EgressEffectiveAllow)
	EgressDeny           []string
	EgressHTTPDeny       []EgressHTTPDenyRule
	EgressDLPSecrets     []string
	EgressUDP            bool
	EgressUDPAllow       []string
	HostServices         []string
	EgressSecrets        map[string]EgressSecret
	GuestSudo            bool   // default true
	IdleTimeout          string // e.g. "15m" ("" = never idle-poweroff)
	Compose              string // guest compose file autostarted at boot ("" = none)
	K3s                  bool   // autostart `k3s server` at boot (busybox init)
	K3sManifests         string // YAML file/dir staged into /var/lib/rancher/k3s/server/manifests/microvm at boot ("" = none)
	Gateway              *GatewaySpec
	SlirpSubnet          string // user-net /24 ("" = hash-derived default)
	CaCerts              []string
	OAuth                map[string]OAuthSpec
	Via                  string
	EgressRoutes         []EgressRoute
	Source               string // human provenance of the merged fields
}

// projectCandidates returns candidate project config files for dir.

const DefaultArtifactsURL = "https://github.com/lmolent/microvm/releases/download"

// ArtifactsURL returns the prebuilt-artifacts base URL: the global
// config's artifacts_url when set, otherwise the built-in default.

func intPtr(v int) *int { return &v }

func sizePtr(v int64) *Size { s := Size(v); return &s }

func strPtr(v string) *string { return &v }

func boolPtr(v bool) *bool { return &v }
