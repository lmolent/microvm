// Package recipe implements microvm's multi-recipe OS model: reusable, content-
// addressed qcow2 deltas stacked on a base image (recipe 0) and on each other,
// built by ephemeral KVM microVMs and composed under a VM's per-VM overlay.
//
// A recipe is identified by a Merkle hash — sha256(parentHash + canonical spec) —
// so the same recipe on a different parent (or with a different package list) is
// a distinct, independently cacheable artifact. Recipes are immutable (0444) and
// shared; a VM writes only through its own disk.qcow2 overlay on top.
package recipe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"microvm/internal/paths"
	"microvm/internal/qemu"
)

// reBuildExit picks the builder's exit code off the serial console.
var reBuildExit = regexp.MustCompile(`MICROVM_BUILD_EXIT=(\d+)`)

// Spec is one recipe's declarative recipe (a `templates:` entry in config).
type Spec struct {
	From     string            `yaml:"from"`     // base template (debian/ubuntu/alpine) or another recipe name
	Packages []string          `yaml:"packages"` // installed via microvm-pkg
	Mise     map[string]string `yaml:"mise"`     // tool: version, installed into /opt/mise
	Env      map[string]string `yaml:"env"`      // build-time environment
	User     string            `yaml:"user"`     // root|guest (default root)
	Run      string            `yaml:"run"`      // shell run at the end of the build
}

// Hash is the Merkle identity of a recipe: sha256(parentHash + "\n" + canonical
// JSON of the spec). Go's json.Marshal sorts map keys; Packages is sorted
// and de-duplicated on a copy first, so [git, jq] and [jq, git, git] are
// the same recipe and hash identically.
func Hash(spec Spec, parentHash string) string {
	if len(spec.Packages) > 0 {
		seen := make(map[string]bool, len(spec.Packages))
		pkgs := make([]string, 0, len(spec.Packages))
		for _, p := range spec.Packages {
			if !seen[p] {
				seen[p] = true
				pkgs = append(pkgs, p)
			}
		}
		sort.Strings(pkgs)
		spec.Packages = pkgs
	}
	canon, _ := json.Marshal(spec)
	h := sha256.New()
	h.Write([]byte(parentHash))
	h.Write([]byte("\n"))
	h.Write(canon)
	return hex.EncodeToString(h.Sum(nil))
}

// CachePath is the immutable qcow2 for a recipe of this name+hash.
func CachePath(name, hash string) string {
	return filepath.Join(paths.CacheDir(), "templates", fmt.Sprintf("%s-%s.qcow2", san(name), hash[:12]))
}

func san(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
			return r
		}
		return '-'
	}, s)
}

// RootBase resolves the recipe-0 base image a recipe chain is built on. baseFor is
// supplied by the caller (it knows the VM's vpn/user/gui) and maps the root
// template name to the cached base image.
type RootBase struct {
	Qcow2  string // base image qcow2 (the recipe chain's parent)
	BaseID string // base image identity hash (roots the Merkle chain)
}

// BuiltinVPNLayer returns the built-in recipe for a VPN kind, meant to be
// stacked on top of whatever image a VM resolves (template or user recipe
// chain). The spec's From is unused for stacking — the parent is given by the
// caller — so it is left empty and the Merkle hash is rooted on the parent's
// hash only.
func BuiltinVPNRecipe(kind string) (Spec, bool) {
	switch kind {
	case "wg":
		return Spec{Packages: []string{"wireguard-tools"}}, true
	case "tailscale":
		return Spec{
			Packages: []string{"curl", "ca-certificates"},
			Run:      "curl -fsSL https://tailscale.com/install.sh -o /tmp/ts-install.sh && sh /tmp/ts-install.sh",
		}, true
	case "openconnect":
		return Spec{Packages: []string{"openconnect", "vpnc-scripts", "ca-certificates"}}, true
	case "ocserv":
		return Spec{Packages: []string{"ocserv", "gnutls-bin", "python3", "ca-certificates"}}, true
	}
	return Spec{}, false
}

// StackVPN builds (or reuses from cache) the built-in VPN recipe on top of
// parent and returns the new top image + its hash. parentHash roots the
// Merkle chain, so the same VPN recipe on a different parent is a distinct
// artifact. The recipe is named vpn-<kind>.
func StackVPN(kind, parentQcow2, parentHash, kernelPath string, logf func(string, ...any)) (string, string, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	spec, ok := BuiltinVPNRecipe(kind)
	if !ok {
		return "", "", fmt.Errorf("unknown vpn %q (none|wg|tailscale|openconnect|ocserv)", kind)
	}
	name := "vpn-" + kind
	h := Hash(spec, parentHash)
	p := CachePath(name, h)
	if err := ensureRecipe("vpn recipe", name, spec, parentQcow2, parentHash, h, p, kernelPath, logf); err != nil {
		return "", "", fmt.Errorf("vpn %s recipe: %w", kind, err)
	}
	return p, h, nil
}

// recipeNameFor is the artifact name for a BuildStep: kind + "-" + name,
// except when name already is the kind (the global bucket), which would
// double it into "global-global".
func recipeNameFor(kind, name string) string {
	if name == kind {
		return kind
	}
	return kind + "-" + name
}

// StackRecipe builds (or reuses from cache) one recipe recipe on top of
// parent and returns the new top image + its hash. The recipe is named
// recipeNameFor(kind, name) and is Merkle-rooted on the parent, like
// StackVPN. An empty recipe (no packages/mise/run) is a no-op.
func Stack(kind, name string, spec Spec, parentQcow2, parentHash, kernelPath string, logf func(string, ...any)) (string, string, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if len(spec.Packages) == 0 && len(spec.Mise) == 0 && strings.TrimSpace(spec.Run) == "" {
		return parentQcow2, parentHash, nil
	}
	recipeName := recipeNameFor(kind, name)
	h := Hash(spec, parentHash)
	p := CachePath(recipeName, h)
	if err := ensureRecipe(kind+" recipe", recipeName, spec, parentQcow2, parentHash, h, p, kernelPath, logf); err != nil {
		return "", "", fmt.Errorf("%s %s recipe: %w", kind, name, err)
	}
	return p, h, nil
}

// ensureRecipe reuses the cached artifact at outPath, or builds it under an
// exclusive cross-process lock (outPath+".lock"). Concurrent `microvm run`
// invocations for the same hash serialize here instead of racing two builder
// VMs and renaming over each other's artifact while another VM boots from it.
func ensureRecipe(kind, name string, spec Spec, parentQcow2, parentHash, hash, outPath, kernelPath string, logf func(string, ...any)) error {
	if fileExists(outPath) {
		logf("%s cache hit: %s (%s)", kind, name, hash[:12])
		return nil
	}
	logf("building %s %s (%s) on parent %s ...", kind, name, hash[:12], parentHash[:12])
	return withRecipeLock(outPath, func() error {
		if fileExists(outPath) {
			logf("%s cache hit (built by another process): %s (%s)", kind, name, hash[:12])
			return nil
		}
		if err := Build(name, spec, parentQcow2, parentHash, hash, outPath, kernelPath, logf); err != nil {
			return err
		}
		logf("%s built: %s", kind, outPath)
		return nil
	})
}

// withRecipeLock runs fn holding an flock on outPath+".lock" (released on
// return). The lock file itself is never deleted: unlinking it would let a
// second process open a fresh inode and race the holder.
func withRecipeLock(outPath string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(outPath+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return fn()
}

// Build produces one immutable recipe qcow2: it creates a throwaway overlay on
// the parent, boots an ephemeral KVM microVM running the recipe's build script,
// waits for it to power off, and freezes the overlay as the recipe artifact.
func Build(name string, spec Spec, parentQcow2, parentHash, hash, outPath, kernelPath string, logf func(string, ...any)) error {
	work, err := os.MkdirTemp("", "microvm-recipe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	overlay := filepath.Join(work, "overlay.qcow2")
	if err := qemuImg("create", "-f", "qcow2", "-b", parentQcow2, "-F", "qcow2", overlay); err != nil {
		return fmt.Errorf("create build overlay: %w", err)
	}

	// build script + 9p share for the builder VM
	scriptDir := filepath.Join(work, "buildctx")
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		return err
	}
	script, err := buildScript(name, spec)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(scriptDir, "build.sh"), []byte(script), 0o644); err != nil {
		return err
	}
	pkgCache := filepath.Join(paths.CacheDir(), "pkg-cache")
	_ = os.MkdirAll(pkgCache, 0o755)

	serialLog := filepath.Join(work, "build.log")
	os.WriteFile(serialLog, nil, 0o600) //nolint:errcheck

	appendCmd := "console=ttyS0 rw root=/dev/vda init=/init microvm.build=1 loglevel=4"
	launch := qemu.Launch{
		Name:        "microvm-recipebuild-" + san(name),
		Kernel:      kernelPath,
		Append:      appendCmd,
		Machine:     "q35",
		CPUs:        2,
		Mem:         1024 * 1024 * 1024,
		MemMode:     "balloon",
		Disk:        overlay,
		SerialLog:   serialLog,
		NoDaemonize: true,
		Shares: []qemu.Share{
			{HostPath: scriptDir, Tag: "hostrecipebuild"},
			{HostPath: pkgCache, Tag: "hostpkgcache"},
		},
	}
	logf("booting builder VM for recipe %s ...", name)
	if err := qemu.Run(launch); err != nil {
		return fmt.Errorf("builder VM: %w (serial: %s)", err, tailFile(serialLog, 800))
	}
	// qemu.Run with NoDaemonize blocks until the guest powers off; the build
	// exit code is reported on the serial console.
	rc, err := readBuildExit(serialLog)
	if err != nil {
		return err
	}
	if rc != 0 {
		return fmt.Errorf("recipe build failed (exit %d): %s", rc, tailFile(serialLog, 1200))
	}

	// freeze the overlay as the immutable recipe artifact
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	if err := os.Rename(overlay, outPath); err != nil {
		// cross-device fallback: stream the (potentially multi-GB)
		// overlay instead of loading it whole into memory.
		src, rerr := os.Open(overlay)
		if rerr != nil {
			return rerr
		}
		dst, werr := os.OpenFile(outPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if werr != nil {
			src.Close()
			return werr
		}
		_, cerr := io.Copy(dst, src)
		cerr2 := dst.Close()
		src.Close()
		if cerr != nil {
			os.Remove(outPath)
			return cerr
		}
		if cerr2 != nil {
			os.Remove(outPath)
			return cerr2
		}
		if err := os.Chmod(outPath, 0o444); err != nil {
			return err
		}
	} else {
		if err := os.Chmod(outPath, 0o444); err != nil {
			return err
		}
	}
	return nil
}

// buildScript renders the recipe recipe as a shell script run inside the builder.
// Every interpolated value is shell-quoted (shQuote) — packages, mise
// tool@version pairs and env values come from config, so a stray ';' or
// '$(...)' must not become root shell code in the builder VM. Env keys
// cannot be quoted (they are identifiers), so they are validated instead.
// spec.Run is intentionally verbatim: it is user-authored shell.
func buildScript(name string, spec Spec) (string, error) {
	var b strings.Builder
	b.WriteString("#!/bin/sh\nset -e\n")
	b.WriteString("export PATH=/opt/mise/shims:$PATH\n")
	// mise extracts downloads to $MISE_TMP_DIR (default $TMPDIR/mise), but
	// the guest /tmp is a tmpfs (~half of builder RAM) — large tools (agy,
	// podman, …) ENOSPC there. Extract on the disk-backed rootfs instead.
	b.WriteString("mkdir -p /var/tmp\n")
	b.WriteString("export TMPDIR=/var/tmp MISE_TMP_DIR=/var/tmp/mise\n")
	// env (sorted for determinism)
	if len(spec.Env) > 0 {
		keys := make([]string, 0, len(spec.Env))
		for k := range spec.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if !validShellIdent(k) {
				return "", fmt.Errorf("recipe %q: invalid env key %q (want [A-Za-z_][A-Za-z0-9_]*)", name, k)
			}
			fmt.Fprintf(&b, "export %s=%s\n", k, shQuote(spec.Env[k]))
		}
	}
	if len(spec.Packages) > 0 {
		quoted := make([]string, 0, len(spec.Packages))
		for _, p := range spec.Packages {
			quoted = append(quoted, shQuote(p))
		}
		fmt.Fprintf(&b, "microvm-pkg %s\n", strings.Join(quoted, " "))
	}
	if len(spec.Mise) > 0 {
		tools := make([]string, 0, len(spec.Mise))
		for t, v := range spec.Mise {
			tools = append(tools, t+"@"+v)
		}
		sort.Strings(tools)
		quoted := make([]string, 0, len(tools))
		for _, t := range tools {
			quoted = append(quoted, shQuote(t))
		}
		fmt.Fprintf(&b, "mise install %s\n", strings.Join(quoted, " "))
		b.WriteString("mise reshim 2>/dev/null || true\n")
		// Pin every installed tool in a global conf.d fragment so the
		// shims resolve system-wide without a project config. One file
		// per recipe: stacked recipes must not clobber each other.
		b.WriteString("mkdir -p /etc/mise/conf.d\n")
		conf := "/etc/mise/conf.d/microvm-" + san(name) + ".toml"
		fmt.Fprintf(&b, "printf '%%s\\n' '[tools]' > %s\n", conf)
		for _, t := range tools {
			toolName, ver, _ := strings.Cut(t, "@")
			// TOML basic string: escape backslash/quote/control chars,
			// then shell-quote the whole line for printf.
			line := tomlKey(toolName) + " = " + tomlBasicString(ver)
			fmt.Fprintf(&b, "printf '%%s\\n' %s >> %s\n", shQuote(line), conf)
		}
	}
	if strings.TrimSpace(spec.Run) != "" {
		b.WriteString(strings.TrimSpace(spec.Run) + "\n")
	}
	return b.String(), nil
}

func validShellIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// tomlKey renders a bare TOML key when possible, else a quoted basic string.
func tomlKey(s string) string {
	if s != "" {
		ok := true
		for i, r := range s {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			case i == 0:
				ok = false
			default:
				ok = false
			}
		}
		if ok {
			return s
		}
	}
	return tomlBasicString(s)
}

// tomlBasicString renders s as a TOML basic (double-quoted) string.
func tomlBasicString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// readBuildExit scans the builder serial log for MICROVM_BUILD_EXIT=<rc>.
func readBuildExit(serialLog string) (int, error) {
	data, err := os.ReadFile(serialLog)
	if err != nil {
		return -1, err
	}
	m := reBuildExit.FindSubmatch(data)
	if m == nil {
		return -1, fmt.Errorf("builder did not report MICROVM_BUILD_EXIT (serial: %s)", tailBytes(data, 800))
	}
	var rc int
	if _, err := fmt.Sscanf(string(m[1]), "%d", &rc); err != nil {
		return -1, err
	}
	return rc, nil
}

func qemuImg(args ...string) error {
	cmd := exec.Command("qemu-img", args...) //nolint:gosec
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("qemu-img %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func tailFile(p string, n int) string {
	data, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return tailBytes(data, n)
}

func tailBytes(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[len(b)-n:])
}
