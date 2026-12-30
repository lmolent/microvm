// Package vm implements the VM lifecycle: start, stop, status, listing.
package vm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"microvm/internal/config"
	"microvm/internal/hosttags"
	"microvm/internal/image"
	"microvm/internal/kernel"
	"microvm/internal/paths"
	"microvm/internal/qemu"
	"microvm/internal/recipe"
	"microvm/internal/secrets"
	"microvm/internal/virtiofs"
)

// sensitiveOverlap reports whether workspace is the host home or contains a
// host directory that must stay out of the guest (microvm state/config/cache
// and ~/.ssh credentials). Returns a human label for the overlap, or "".
func sensitiveOverlap(workspace string) string {
	ws, err := filepath.Abs(workspace)
	if err != nil {
		return ""
	}
	// Resolve symlinks before comparing: a workspace symlink pointing
	// at ~/.ssh (or another sensitive dir) must not slip past the
	// guard, because the share server follows the top-level link.
	// Fail closed on resolution errors other than "not there yet"
	// (the missing-dir check in Start reports those separately).
	if resolved, rerr := filepath.EvalSymlinks(ws); rerr == nil {
		ws = resolved
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return "unresolvable workspace path " + ws
	}
	home, _ := os.UserHomeDir()
	rawCandidates := []struct{ path, label string }{
		{paths.StateDir(), "microvm state dir"},
		{filepath.Dir(paths.GlobalConfig()), "microvm config dir"},
		{paths.CacheDir(), "microvm cache dir"},
		{filepath.Join(home, ".ssh"), "ssh credential dir (~/.ssh)"},
	}
	var candidates []struct{ path, label string }
	for _, c := range rawCandidates {
		if resolved, rerr := filepath.EvalSymlinks(c.path); rerr == nil {
			c.path = resolved
		}
		candidates = append(candidates, c)
	}
	// flag when workspace == candidate, workspace contains it, or vice versa
	within := func(parent, child string) bool {
		rel, err := filepath.Rel(parent, child)
		return err == nil && (rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel)))
	}
	for _, c := range candidates {
		if c.path != "" && (within(ws, c.path) || within(c.path, ws)) {
			return c.label + " " + c.path
		}
	}
	if home != "" && ws == home {
		return "host home directory"
	}
	return ""
}

// sensitiveMountOverlap reports the first host mount (directory or
// single file) whose host path overlaps a sensitive host directory,
// or "" when none does. Inline and keyring mounts have no host path
// and are skipped. This is the mounts: counterpart of the shared-dir
// guard in Start: a project config may not smuggle ~/.ssh or the
// secrets store into the guest as a mount either.
func sensitiveMountOverlap(mounts []config.Mount) string {
	home, _ := os.UserHomeDir()
	for _, m := range mounts {
		if m.Host == "" {
			continue
		}
		hostPath := expandHostPath(m.Host, home)
		if !filepath.IsAbs(hostPath) {
			if p, err := config.ExpandPath(hostPath); err == nil {
				hostPath = p
			}
		}
		if bad := sensitiveOverlap(hostPath); bad != "" {
			return fmt.Sprintf("mount %s overlaps host %s", m.Host, bad)
		}
	}
	return ""
}

// State is the persisted runtime state of a running (or last run) VM.
type State struct {
	Name      string    `json:"name"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
	SSHPort   int       `json:"ssh_port"`
	VsockCID  int       `json:"vsock_cid"`
	QMPPath   string    `json:"qmp_path"`
	SerialLog string    `json:"serial_log"`
	InitMode  string    `json:"init_mode"`
	Kernel    string    `json:"kernel_version"`
	MemMode   string    `json:"mem_mode"`
	SSHUser   string    `json:"ssh_user"`
}

// Engine ties configs to build/run machinery.
type Engine struct {
	Loaded *config.Loaded
	Logf   func(string, ...any)
}

// StatePath returns the persisted state file for a VM.
func StatePath(name string) string {
	return filepath.Join(paths.VMStateDir(name), "state.json")
}

// LoadState reads the VM state (nil when absent).
func LoadState(name string) *State {
	b, err := os.ReadFile(StatePath(name))
	if err != nil {
		return nil
	}
	var s State
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	return &s
}

func saveState(s *State) error {
	dir := paths.VMStateDir(s.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	return os.WriteFile(StatePath(s.Name), b, 0o600)
}

// Running reports whether the VM's qemu process is alive. The PID must be
// a live process whose cmdline names this VM's QEMU instance: a bare
// Signal(0) would accept a recycled PID (or PID -1, which kill(-1, 0)
// treats as "any process") and block start/rm forever.
func (s *State) Running() bool {
	if s == nil || s.PID <= 0 {
		return false
	}
	p, err := os.FindProcess(s.PID)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil && pidIsQEMU(s.PID, qemuInstName(s.Name))
}

// qemuInstName is the -name value QEMU is launched with for a VM. QEMU
// cmdline checks must compare against this prefixed form, not the bare
// VM name, or they never match.
func qemuInstName(name string) string { return "microvm-" + name }

// StartOptions tune a start.
type StartOptions struct {
	Time bool // print boot timing
}

// egressGate rejects egress policies the host broker does not implement
// yet (P0 is model + validation only). Failing here, before any build or
// launch, keeps `check` from ever claiming protection that is not running.
func egressGate(vm *config.VM) error {
	if vm.Egress != "" && vm.Egress != "open" {
		return fmt.Errorf("egress: %s is not yet implemented (host egress broker lands in P1; use egress: open for now)", vm.Egress)
	}
	return nil
}

// Start boots (or rebuilds+boots) a named VM.
func (e *Engine) Start(name string, opt StartOptions) (st *State, err error) {
	logf := e.Logf
	// Preflight: the only host runtime dependencies. Fail with an install
	// hint before building recipes or touching state.
	for _, bin := range []string{"qemu-system-x86_64", "qemu-img"} {
		if _, lerr := exec.LookPath(bin); lerr != nil {
			return nil, fmt.Errorf("%s not found on PATH — install QEMU (e.g. `sudo apt install qemu-system qemu-utils`)", bin)
		}
	}
	vm, err := e.Loaded.Merge(name)
	if err != nil {
		return nil, err
	}
	if err := egressGate(vm); err != nil {
		return nil, err
	}
	if st := LoadState(name); st.Running() {
		return nil, fmt.Errorf("VM %q already running (pid %d) — stop it first or use another name", name, st.PID)
	}
	// Sensitive-workspace guard (Docker Sandboxes rejects these by default):
	// a workspace that is the host home or contains microvm's state/config
	// or the ssh credential dir would expose secrets and runtime state to
	// the guest. Opt out explicitly with allow_sensitive: true.
	if vm.Shared != "" && !vm.AllowSensitive {
		if bad := sensitiveOverlap(vm.Shared); bad != "" {
			return nil, fmt.Errorf("VM %q: workspace %s overlaps host %s — choose a narrower project directory, or set allow_sensitive: true", name, vm.Shared, bad)
		}
	}
	// The same guard applies to mounts: (directory and single-file
	// host mounts alike). Project configs already drop mounts outside
	// the project dir at load time; this catches global/adhoc specs
	// and any mount that resolves into a sensitive dir via symlink.
	if !vm.AllowSensitive {
		if bad := sensitiveMountOverlap(vm.Mounts); bad != "" {
			return nil, fmt.Errorf("VM %q: %s — remove the mount, or set allow_sensitive: true", name, bad)
		}
	}
	// The shared dir must already exist: silently creating it here hid
	// typos in `shared:` and bypassed `run --create` gating. Fail early,
	// before kernel/recipe builds.
	if vm.Shared != "" {
		if fi, err := os.Stat(vm.Shared); err != nil {
			return nil, fmt.Errorf("VM %q: shared dir %s does not exist: %w (create it first, or pass --create to `microvm run`)", name, vm.Shared, err)
		} else if !fi.IsDir() {
			return nil, fmt.Errorf("VM %q: shared dir %s is not a directory", name, vm.Shared)
		}
	}
	// kernel (found in cache or downloaded; never built here)
	extraFrag := ""
	if vm.Kernel.Config != "" {
		p, err := resolveRelativeToConfigs(vm.Kernel.Config, e.Loaded)
		if err != nil {
			return nil, err
		}
		extraFrag = p
	}
	t0 := time.Now()
	kernelPath, err := kernel.Ensure(kernel.Opts{
		Version: vm.Kernel.Version, ExtraFragment: extraFrag, GUI: vm.GUI,
		URL: vm.Kernel.URL, Source: vm.Kernel.Source,
		ArtifactsBase: e.Loaded.ArtifactsURL(), Logf: logf,
	})
	if err != nil {
		return nil, err
	}

	// SSH keys: auto-detect ~/.ssh/*.pub when none are configured.
	keys := vm.SSH.Keys
	if len(keys) == 0 {
		if home, herr := os.UserHomeDir(); herr == nil {
			if entries, rerr := os.ReadDir(filepath.Join(home, ".ssh")); rerr == nil {
				for _, en := range entries {
					if strings.HasSuffix(en.Name(), ".pub") {
						keys = append(keys, filepath.Join(home, ".ssh", en.Name()))
					}
				}
			}
		}
		if len(keys) == 0 {
			fmt.Fprintf(os.Stderr, "warning: no ssh public key found — pass --ssh-key <pub> for ssh access\n")
		}
	}
	// bootstrap writes key *contents* into keyN.pub files
	keyContents, err := sshKeyContents(keys)
	if err != nil {
		return nil, err
	}
	keys = keyContents
	// Resolve the base disk, then stack BuildSteps (templates, global,
	// project) and the VPN recipe on top of it.
	built, err := image.Ensure(image.Spec{
		Template: vm.Base, SSHUser: vm.SSH.User,
		HostUID: os.Getuid(), ImageURL: vm.ImageURL, GUI: vm.GUI,
		ImageSource: vm.ImageSource, ArtifactsBase: e.Loaded.ArtifactsURL(),
		Logf: logf,
	})
	if err != nil {
		return nil, err
	}
	diskImg, topHash := built.DiskImg, built.BaseID
	for _, step := range vm.BuildSteps {
		top, th, err := recipe.Stack(step.Kind, step.Name, step.Spec, diskImg, topHash, kernelPath, logf)
		if err != nil {
			return nil, err
		}
		diskImg, topHash = top, th
	}
	if vm.VPN != "" && vm.VPN != "none" {
		top, th, verr := recipe.StackVPN(vm.VPN, diskImg, topHash, kernelPath, logf)
		if verr != nil {
			return nil, verr
		}
		diskImg, topHash = top, th
	}
	built.DiskImg = diskImg
	_ = topHash

	// Per-VM writable qcow2 overlay backed by the shared immutable base image:
	// writes land in the overlay, the base is never touched, so many VMs share
	// one base and rebuilds never corrupt existing VMs. Ephemeral VMs skip the
	// overlay and run on a QEMU snapshot of the base (changes discarded on stop).
	diskPath := built.DiskImg
	snapshot := vm.Ephemeral
	if !snapshot {
		overlay, oerr := image.EnsureVMOverlay(name, built, vm.Disk, logf)
		if oerr != nil {
			return nil, oerr
		}
		diskPath = overlay
	}

	// init mode resolution
	initMode, kernelInit := ResolveInit(vm.Init, built.InitMode)

	// state dir + bootstrap keys (0700: the dir holds QMP/serial sockets —
	// another local user must not reach a guest console)
	stateDir := paths.VMStateDir(name)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	qmpPath := filepath.Join(stateDir, "qmp.sock")
	os.Remove(qmpPath)
	pidFile := filepath.Join(stateDir, "qemu.pid")
	os.Remove(pidFile)
	serialLog := filepath.Join(stateDir, "serial.log")
	// fresh serial log
	os.WriteFile(serialLog, nil, 0o600) //nolint:errcheck
	// On any error after this point, never leave an orphaned virtiofsd or
	// QEMU behind: kill the daemon / QEMU pid and drop the half-written state.
	launched := false
	defer func() {
		if err == nil {
			return
		}
		virtiofs.Stop(virtiofs.PidFile(stateDir))
		if launched {
			if pid := readPidFile(pidFile); pid > 0 {
				if p, ferr := os.FindProcess(pid); ferr == nil {
					_ = p.Kill()
				}
			} else if pid := findQEMUPID(qemuInstName(name)); pid > 0 {
				if p, ferr := os.FindProcess(pid); ferr == nil {
					_ = p.Kill()
				}
			}
			os.Remove(StatePath(name))
		}
	}()

	sshPort := int(vm.SSH.Port)
	var forwards []qemu.PortForward
	usedPorts := map[int]bool{}
	for _, f := range vm.Forwards {
		if f.Host == sshPort && sshPort != 0 {
			usedPorts[sshPort] = true
		}
		if f.Host < 1024 || f.Host > 65535 {
			return nil, fmt.Errorf("VM %q: forward host port %d out of range", name, f.Host)
		}
		if usedPorts[f.Host] {
			return nil, fmt.Errorf("VM %q: duplicate forward host port %d", name, f.Host)
		}
		usedPorts[f.Host] = true
		proto := f.Proto
		if proto == "" {
			proto = "tcp"
		}
		forwards = append(forwards, qemu.PortForward{Proto: proto, Host: f.Host, Guest: f.Guest})
	}
	// allocClaims are .alloc reservations (port/CID) held until Start
	// either fails or writes the final state.json; the Running() state
	// scan then takes over as the uniqueness source.
	var allocClaims []string
	releaseAllocClaims := func() {
		for _, c := range allocClaims {
			os.Remove(c)
		}
		allocClaims = nil
	}
	defer func() {
		if err != nil {
			releaseAllocClaims()
		}
	}()
	if sshPort != 0 {
		if !portFree(sshPort) {
			return nil, fmt.Errorf("VM %q: ssh port %d already in use on host", name, sshPort)
		}
		forwards = append(forwards, qemu.PortForward{Proto: "tcp", Host: sshPort, Guest: 22})
	} else {
		p, err := allocLockedPort(name, 2200, usedPorts)
		if err != nil {
			return nil, err
		}
		sshPort = p
		allocClaims = append(allocClaims, filepath.Join(paths.StateDir(), ".alloc", "ports", strconv.Itoa(p)))
		forwards = append(forwards, qemu.PortForward{Proto: "tcp", Host: p, Guest: 22})
	}

	// shares
	var shares []qemu.Share
	var vfs *qemu.VirtioFS // virtiofs workspace share (nil = 9p)
	shareDriver := "9p"
	if vm.Shared != "" {
		// Existence was checked in preflight; re-check cheaply so a dir
		// removed mid-start still fails instead of sharing a bad path.
		if fi, err := os.Stat(vm.Shared); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("VM %q: shared dir %s does not exist or is not a directory", name, vm.Shared)
		}
		// Workspace transport: virtiofs (vhost-user-fs served by a rootless
		// virtiofsd — same uid as the host user, no 9p protocol overhead) when
		// available, else virtio-9p. share_driver overrides: "9p" forces the
		// legacy path, "virtiofs" fails hard when the daemon is missing,
		// "auto" (default) picks virtiofs when installed.
		driver := vm.ShareDriver
		if driver == "" {
			driver = "auto"
		}
		bin := ""
		if driver != "9p" {
			bin = virtiofs.Find()
			if bin == "" && driver == "virtiofs" {
				return nil, fmt.Errorf("VM %q: share_driver=virtiofs but virtiofsd not found "+
					"(install virtiofsd, or set share_driver: 9p)", name)
			}
		}
		if bin != "" {
			sock := virtiofs.SocketPath(stateDir)
			pid, verr := virtiofs.Start(bin, vm.Shared, sock, filepath.Join(stateDir, "virtiofsd.log"))
			if verr != nil {
				return nil, fmt.Errorf("VM %q: %w", name, verr)
			}
			os.WriteFile(virtiofs.PidFile(stateDir), []byte(strconv.Itoa(pid)), 0o600) //nolint:errcheck
			vfs = &qemu.VirtioFS{Socket: sock, Tag: "hostshare"}
			shareDriver = "virtiofs"
			logf("workspace share: virtiofs (virtiofsd pid %d)", pid)
		} else {
			shareDriver = "9p"
			if driver == "auto" {
				logf("workspace share: 9p (virtiofsd not found)")
			}
			shares = append(shares, qemu.Share{HostPath: vm.Shared, Tag: "hostshare"})
		}
	}
	bootDir := paths.BootstrapDir(name)
	if hasPubKeys(bootDir) || len(keys) > 0 {
		// refresh bootstrap keys
		os.RemoveAll(bootDir)
		if err := os.MkdirAll(bootDir, 0o755); err != nil {
			return nil, err
		}
		for i, k := range keys {
			os.WriteFile(filepath.Join(bootDir, fmt.Sprintf("key%d.pub", i)), []byte(k+"\n"), 0o644) //nolint:errcheck
		}
		shares = append(shares, qemu.Share{HostPath: bootDir, Tag: "hostbootstrap"})
	}
	// NOTE: no hostpkgcache share for runtime VMs. The shared pkg cache
	// (~/.cache/microvm/pkg-cache) is mounted only by recipe builder VMs
	// (internal/recipe), which need it writable; a runtime guest sharing
	// it RW could poison cached toolchains for every other VM. Runtime
	// VMs use prebuilt mise layers; MISE_CACHE_DIR falls back to a local
	// /var/cache/microvm in the overlay when the share is absent.
	// VPN credentials share (hostvpn, read-only): WireGuard conf and/or a
	// Tailscale auth key, staged into the state dir and mounted at
	// /run/microvm-vpn in the guest for boot-time connect (see init). Keys
	// never touch the image or recipe artifacts.
	if vm.VPN == "wg" && vm.VpnConf != "" {
		if fi, err := os.Stat(vm.VpnConf); err != nil || fi.IsDir() {
			return nil, fmt.Errorf("VM %q: vpn_conf %s is not a file", name, vm.VpnConf)
		}
		vpnDir := filepath.Join(stateDir, "vpn")
		if err := os.MkdirAll(vpnDir, 0o700); err != nil {
			return nil, err
		}
		data, err := os.ReadFile(vm.VpnConf)
		if err != nil {
			return nil, fmt.Errorf("VM %q: read vpn_conf: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(vpnDir, "wg0.conf"), data, 0o600); err != nil {
			return nil, err
		}
		shares = append(shares, qemu.Share{HostPath: vpnDir, Tag: "hostvpn"})
	} else if vm.VPN == "tailscale" && vm.TsAuthkey != "" {
		vpnDir := filepath.Join(stateDir, "vpn")
		if err := os.MkdirAll(vpnDir, 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(vpnDir, "ts-authkey"), []byte(vm.TsAuthkey), 0o600); err != nil {
			return nil, err
		}
		shares = append(shares, qemu.Share{HostPath: vpnDir, Tag: "hostvpn"})
	}
	// Mounts: one list provisions everything into the guest — directory
	// mounts (9p), host file copies, inline content and keyring
	// credentials. Staged files go through the hostfiles share with a
	// manifest; init copies each entry at every Start (file/keyring:
	// 0600; inline: 0644). State is never synced back.
	home, _ := os.UserHomeDir()
	filesDir := filepath.Join(stateDir, "files")
	var manifest []string
	stage := func(guestPath string, data []byte, mode os.FileMode) error {
		staged := fmt.Sprintf("file%d", len(manifest))
		if err := stageFile(filesDir, staged, data, mode); err != nil {
			return err
		}
		manifest = append(manifest, fmt.Sprintf("%s|%s|%04o", staged, expandGuestPath(guestPath, vm.SSH.User), mode.Perm()))
		return nil
	}
	type dirMount struct{ host, to, mode string }
	var dirMounts []dirMount
	for _, m := range vm.Mounts {
		switch {
		case m.Inline != "":
			if m.To == "" {
				return nil, fmt.Errorf("VM %q: inline mount without to:", name)
			}
			perm := os.FileMode(0o644)
			if m.Mode == "ro" {
				perm = 0o444
			}
			if err := stage(m.To, []byte(m.Inline), perm); err != nil {
				return nil, err
			}
		case m.Keyring != "":
			if m.To == "" {
				return nil, fmt.Errorf("VM %q: keyring mount without to:", name)
			}
			service, username, _ := strings.Cut(m.Keyring, "/")
			fallback := ""
			if strings.HasSuffix(username, "-unified") {
				fallback = strings.TrimSuffix(username, "-unified")
			}
			doc, ok := secrets.ReadKeyringToken(service, username, fallback)
			if !ok {
				continue
			}
			if err := stage(m.To, doc, 0o600); err != nil {
				return nil, err
			}
			if strings.HasSuffix(username, "-unified") {
				alt := m.To + "-unified"
				if strings.HasSuffix(m.To, "-unified") {
					alt = strings.TrimSuffix(m.To, "-unified")
				}
				if err := stage(alt, doc, 0o600); err != nil {
					return nil, err
				}
				if strings.Contains(m.To, "antigravity-cli/") {
					if err := stage("~/.gemini/antigravity-unified-session", nil, 0o600); err != nil {
						return nil, err
					}
				}
			}
		case m.Host != "":
			hostPath := expandHostPath(m.Host, home)
			if !filepath.IsAbs(hostPath) {
				if p, xerr := config.ExpandPath(hostPath); xerr == nil {
					hostPath = p
				}
			}
			// Resolve symlinks to their target: dotfiles-managed
			// paths (e.g. ~/.local/share/opencode/auth.json ->
			// ~/dotfiles/...) are symlinks by design, and the
			// user explicitly named the path. Inner symlinks
			// inside a copied dir are still never followed
			// (see the WalkDir guard below).
			origHostPath := hostPath
			var skip bool
			hostPath, skip, err = resolveMountHostPath(name, m.Host, hostPath, m.Optional)
			if err != nil {
				return nil, err
			}
			if skip {
				continue
			}
			fi, err := os.Stat(hostPath)
			if err != nil {
				return nil, fmt.Errorf("VM %q: mount %s: %w", name, m.Host, err)
			}
			// Guest target: explicit `to:`, the same ~/… path for home
			// mounts, or /workspace/<basename> as a last resort.
			guestTarget := m.EffectiveTo(vm.SharedAtHost)
			if guestTarget == "" {
				// Guest name follows the path as written, not the
				// resolved symlink target.
				guestTarget = "/workspace/" + filepath.Base(origHostPath)
			}
			if fi.IsDir() {
				switch m.Mode {
				case "", "rw", "ro":
					mode := m.Mode
					if mode == "" {
						mode = "rw"
					}
					dirMounts = append(dirMounts, dirMount{host: hostPath, to: expandGuestPath(guestTarget, vm.SSH.User), mode: mode})
				case "copy":
					if err := filepath.WalkDir(hostPath, func(path string, d fs.DirEntry, err error) error {
						if err != nil {
							return err
						}
						// Never follow symlinks (a repo symlink could
						// stage host credentials like ~/.ssh/id_rsa
						// into the guest) and never block on
						// non-regular files (FIFOs, devices, sockets).
						// WalkDir reports DirEntry types via Lstat.
						if d.IsDir() || !d.Type().IsRegular() {
							return nil
						}
						rel, rerr := filepath.Rel(hostPath, path)
						if rerr != nil {
							return rerr
						}
						data, rerr := os.ReadFile(path)
						if rerr != nil {
							return rerr
						}
						perm := d.Type().Perm() | 0o200
						return stage(filepath.Join(expandGuestPath(guestTarget, vm.SSH.User), rel), data, perm)
					}); err != nil {
						return nil, fmt.Errorf("VM %q: mount %s (copy dir): %w", name, m.Host, err)
					}
				default:
					return nil, fmt.Errorf("VM %q: mount %s: unknown mode %q (want rw|ro|copy)", name, m.Host, m.Mode)
				}
			} else {
				if !fi.Mode().IsRegular() {
					return nil, fmt.Errorf("VM %q: mount %s: not a regular file (FIFO/device/socket are not mounted)", name, m.Host)
				}
				mode := m.Mode
				if mode == "" {
					mode = "copy"
				}
				if mode == "rw" {
					return nil, fmt.Errorf("VM %q: mount %s: single file cannot use mode: rw (9p mounts directories only; use mode: copy or mode: ro)", name, m.Host)
				}
				data, rerr := os.ReadFile(hostPath)
				if rerr != nil {
					return nil, fmt.Errorf("VM %q: mount %s: %w", name, m.Host, rerr)
				}
				var perm os.FileMode
				if mode == "ro" {
					perm = 0o444
					if fi.Mode()&0o111 != 0 {
						perm = 0o555
					}
				} else {
					perm = fi.Mode().Perm() | 0o200
				}
				if err := stage(guestTarget, data, perm); err != nil {
					return nil, err
				}
			}
		default:
			return nil, fmt.Errorf("VM %q: mount has neither host, inline, nor keyring", name)
		}
	}
	if len(manifest) > 0 {
		if err := os.WriteFile(filepath.Join(filesDir, "manifest"), []byte(strings.Join(manifest, "\n")+"\n"), 0o600); err != nil {
			return nil, err
		}
		shares = append(shares, qemu.Share{HostPath: filesDir, Tag: "hostfiles"})
	}
	// Extra workspaces (--mount HOST[:TARGET][:ro]): served over 9p (one fsdev
	// each). The primary workspace may be virtiofs, but extras stay 9p to avoid
	// spawning a virtiofsd per share. init mounts each at its target.
	var mountParams []string
	addDirMount := func(host, target, mode string) error {
		if fi, err := os.Stat(host); err != nil || !fi.IsDir() {
			return fmt.Errorf("mount %s: not a directory", host)
		}
		tag := fmt.Sprintf("extrashare%d", len(mountParams))
		shares = append(shares, qemu.Share{HostPath: host, Tag: tag})
		mountParams = append(mountParams, fmt.Sprintf("%s,%s,%s", tag, target, mode))
		return nil
	}
	for i, dm := range dirMounts {
		if err := addDirMount(dm.host, dm.to, dm.mode); err != nil {
			return nil, fmt.Errorf("VM %q: mount %d: %w", name, i, err)
		}
	}

	// kernel cmdline
	// loglevel=4: print emerg..err to the console but suppress the info/notice
	// bulk (~15KB) that dominates serial output during boot. init still echoes
	// MICROVM_READY; panics always print. raid autodetect is off via
	// CONFIG_MD_AUTODETECT=n. psi=1 turns on Pressure Stall Information
	// (/proc/pressure/{cpu,io,memory}); the kernel carries CONFIG_PSI=y.
	// rootflags=discard: continuous ext4 TRIM so freed blocks punch holes back
	// into the host qcow2 overlay (elastic disk) instead of lingering as allocated.
	// microvm.uid=<uid>:<gid>: the image bakes the guest user at a fixed uid
	// (1000); init remaps it to the host user so the RW 9p share is owner-matched
	// and one cached image serves every host uid.
	appendCmd := "console=ttyS0 rw root=/dev/vda rootflags=discard panic=-1 loglevel=4 psi=1"
	appendCmd += fmt.Sprintf(" microvm.uid=%d:%d", os.Getuid(), os.Getgid())
	if !vm.GuestSudo {
		// init drops the baked-in NOPASSWD sudoers drop-in on boot.
		appendCmd += " microvm.guest_sudo=0"
	}
	if kernelInit != "" {
		appendCmd += " " + kernelInit
	}
	if initMode == "systemd" {
		appendCmd += " systemd.unit=multi-user.target"
	}
	if vm.MemMode == "virtio-mem" {
		// The guest kernel defaults to keeping hotplugged (virtio-mem)
		// blocks offline; online them as movable so the guest actually
		// uses the requested memory and can hand it back reliably.
		appendCmd += " memhp_default_state=online_movable"
	}
	if vm.GUI && vm.WindowColor != "" {
		// Per-VM headerbar tint for GUI VMs: the guest init reads this param
		// off the cmdline and seeds the GTK user stylesheet. Resolved to a
		// palette name or hex only (never contains spaces) so it survives the
		// cmdline word-split; empty/invalid colors never reach here.
		appendCmd += " microvm.window_color=" + vm.WindowColor
	}
	if vm.Shared != "" && vm.SharedMode != "" && vm.SharedMode != "rw" {
		// shared_mode ro|clone changes how the guest mounts the shared dir
		// (ro mount, or ro-mount + local git clone). rw is the default and
		// needs no cmdline param.
		appendCmd += " microvm.shared_mode=" + vm.SharedMode
	}
	if vm.Shared != "" {
		// transport the guest should prefer (virtiofs|9p); init falls back to
		// the other when the device is absent.
		appendCmd += " microvm.sharedriver=" + shareDriver
	}
	if vm.Shared != "" && vm.SharedAtHost {
		// same-path mount: the guest mounts the shared dir at the
		// host's absolute path (init reads microvm.workspace=). Paths with
		// spaces are not supported (the kernel cmdline is space-delimited).
		if strings.Contains(vm.Shared, " ") {
			return nil, fmt.Errorf("VM %q: shared_at_host requires a workspace path without spaces (got %q)", name, vm.Shared)
		}
		appendCmd += " microvm.workspace=" + vm.Shared
	}
	if vm.VPN != "" && vm.VPN != "none" {
		// VPN kind for boot-time connect in init (tools come from the VPN
		// recipe; credentials come via the hostvpn share when configured).
		appendCmd += " microvm.vpn=" + vm.VPN
	}
	// VM name for guest-side identity (e.g. Tailscale hostname).
	appendCmd += " microvm.name=" + name
	for _, mp := range mountParams {
		// extra workspace: TAG,TARGET,rw|ro (init mounts the 9p share)
		appendCmd += " microvm.mount=" + mp
	}

	// machine fallback: microvm machine may be missing on old QEMU builds
	machine := vm.Machine
	if machine == "microvm" && !qemu.SupportedMachine("microvm") {
		fmt.Fprintf(os.Stderr, "warning: QEMU has no 'microvm' machine type; falling back to q35\n")
		machine = "q35"
	}

	// GUI profile: vsock guest CID (waypipe display transport). CIDs must be
	// unique among running VMs; 0/1/2 are reserved (hypervisor/local/host).
	vsockCID := 0
	if vm.GUI {
		cid, err := allocLockedVsockCID(name)
		if err != nil {
			return nil, err
		}
		vsockCID = cid
		allocClaims = append(allocClaims, filepath.Join(paths.StateDir(), ".alloc", "cids", strconv.Itoa(cid)))
	}

	launch := qemu.Launch{
		Name:         qemuInstName(name),
		Kernel:       kernelPath,
		Append:       appendCmd,
		Machine:      machine,
		CPUs:         vm.CPUs,
		Mem:          vm.Mem,
		MaxMem:       vm.MaxMem,
		MemMode:      vm.MemMode,
		Disk:         diskPath,
		Snapshot:     snapshot,
		Forwards:     forwards,
		Shares:       shares,
		VirtioFS:     vfs,
		SerialLog:    serialLog,
		SerialSock:   filepath.Join(stateDir, "serial.sock"),
		QMPPath:      qmpPath,
		PidFile:      pidFile,
		GPU:          vm.GUI,
		Audio:        vm.GUI,
		AudioCapture: vm.AudioCapture,
		VsockCID:     vsockCID,
	}
	if launch.SerialSock != "" {
		os.Remove(launch.SerialSock)
	}
	if err := qemu.Run(launch); err != nil {
		return nil, e.diagFailure(launch, err)
	}
	launched = true

	// Host-side launcher/icon assets don't depend on the guest: generate them
	// concurrently with boot and join before returning, so start pays
	// max(boot, assets) instead of boot + assets. The deferred join also
	// covers the error paths below — the CLI exits right after Start returns,
	// so the sync must never outlive the call.
	var assets sync.WaitGroup
	if vm.GUI && len(vm.Apps) > 0 {
		exe, _ := os.Executable()
		if exe == "" {
			exe = "microvm"
		}
		projectDir := ""
		if e.Loaded.Project != nil {
			projectDir = filepath.Dir(e.Loaded.Project.Path)
		}
		assets.Add(1)
		go func() {
			defer assets.Done()
			hosttags.Sync(name, vm.WindowColor, vm.GroupApps, vm.Apps, exe, projectDir, func(f string, a ...any) {
				fmt.Fprintf(os.Stderr, f+"\n", a...)
			})
		}()
		defer assets.Wait()
	}

	st = &State{
		Name:      name,
		PID:       0, // real pid discovered below via qemu -pidfile; 0 = not yet known
		StartedAt: time.Now(),
		SSHPort:   sshPort,
		VsockCID:  vsockCID,
		QMPPath:   qmpPath,
		SerialLog: serialLog,
		InitMode:  initMode,
		Kernel:    vm.Kernel.Version,
		MemMode:   launch.MemMode,
		SSHUser:   vm.SSH.User,
	}
	if err := saveState(st); err != nil {
		return nil, err
	}

	// wait for QMP + record real pid
	ready := make(chan error, 1)
	go func() {
		stm, err := qemu.WaitReady(qmpPath, 30*time.Second)
		if err == nil {
			if run, _ := stm["running"].(bool); !run {
				err = fmt.Errorf("VM reported not running after boot")
			}
		}
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			// maybe qemu died: diagnose
			return nil, e.diagFailure(launch, err)
		}
	case <-time.After(35 * time.Second):
		return nil, e.diagFailure(launch, fmt.Errorf("timeout waiting for QEMU"))
	}
	st.PID = readPidFile(pidFile)
	if st.PID == 0 {
		st.PID = findQEMUPID(qemuInstName(name)) // fallback
	}
	saveState(st) //nolint:errcheck

	// QEMU creates its unix sockets world-accessible; tighten to owner-only
	// (qmp.sock allows poweroff/injection, serial.sock gives a guest shell).
	os.Chmod(qmpPath, 0o600)           //nolint:errcheck
	os.Chmod(launch.SerialSock, 0o600) //nolint:errcheck

	if opt.Time {
		logf("boot: QMP ready in %v", time.Since(t0).Round(time.Millisecond))
	}
	// state.json now records the port/CID; release the alloc reservations.
	releaseAllocClaims()
	return st, nil
}

// Stop powers the VM down (graceful, then signals, then kill). Ad-hoc VMs
// (created by `microvm run`, defined only in the Adhoc source) are removed
// entirely on every stop — config-defined VMs keep their state for the
// next start.
func (e *Engine) Stop(name string) error {
	err := e.stopVM(name)
	if st := LoadState(name); st != nil && st.Running() {
		return err // still alive — never remove a running VM
	}
	if e.isAdhoc(name) {
		if rerr := e.removeState(name); rerr != nil && err == nil {
			return rerr
		}
	}
	return err
}

// isAdhoc reports whether name is defined only by an ad-hoc spec.yaml in
// its state dir (not by global/project config).
func (e *Engine) isAdhoc(name string) bool {
	if e == nil || e.Loaded == nil || e.Loaded.Adhoc == nil {
		return false
	}
	if _, ok := e.Loaded.Adhoc.VMs[name]; !ok {
		return false
	}
	if e.Loaded.Global != nil {
		if _, ok := e.Loaded.Global.VMs[name]; ok {
			return false
		}
	}
	if e.Loaded.Project != nil {
		if _, ok := e.Loaded.Project.VMs[name]; ok {
			return false
		}
	}
	return true
}

func (e *Engine) stopVM(name string) error {
	st := LoadState(name)
	if st == nil {
		return fmt.Errorf("VM %q: no such VM (unknown or never started)", name)
	}
	if !st.Running() {
		cleanup(st)
		return fmt.Errorf("VM %q: not running (cleaned up state)", name)
	}
	if err := qemu.Powerdown(st.QMPPath); err != nil {
		fmt.Fprintf(os.Stderr, "QMP powerdown failed (%v) — signaling\n", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !st.Running() {
			cleanup(st)
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Never signal a stale PID: after QEMU exits the PID can be
	// reused by an unrelated process. Verify the cmdline is the
	// qemu instance for this VM before signaling.
	if !pidIsQEMU(st.PID, qemuInstName(st.Name)) {
		cleanup(st)
		return fmt.Errorf("VM %q: pid %d is not qemu for this VM (stale state); cleaned up", name, st.PID)
	}
	p, _ := os.FindProcess(st.PID)
	p.Signal(syscall.SIGTERM)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !st.Running() {
			cleanup(st)
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	p.Signal(syscall.SIGKILL)
	time.Sleep(500 * time.Millisecond)
	// Check first: never delete state for a VM that is still alive.
	if st.Running() {
		return fmt.Errorf("VM %q could not be stopped (pid %d)", name, st.PID)
	}
	cleanup(st)
	return nil
}

func cleanup(st *State) {
	os.Remove(st.QMPPath)
	os.Remove(filepath.Join(paths.VMStateDir(st.Name), "serial.sock"))
	os.Remove(filepath.Join(paths.VMStateDir(st.Name), "qemu.pid"))
	os.Remove(filepath.Join(paths.VMStateDir(st.Name), "ssh.ctl")) // ssh multiplex master socket
	virtiofs.Stop(virtiofs.PidFile(paths.VMStateDir(st.Name)))     // vhost-user-fs daemon
	os.Remove(StatePath(st.Name))
}

// Reset stops the VM (if running) and discards its per-VM disk overlay, so the
// next start boots a fresh filesystem on the current base image — a factory
// reset of guest state without touching the shared base or the VM's config.
// With force, deletion proceeds when the VM could not be stopped — but only
// after re-checking that it is actually no longer running.
func (e *Engine) Reset(name string, force bool) error {
	if st := LoadState(name); st != nil && st.Running() {
		if err := e.stopVM(name); err != nil {
			if !force {
				return fmt.Errorf("reset %q: stop failed — aborting (use --force to discard anyway): %w", name, err)
			}
			if st := LoadState(name); st != nil && st.Running() {
				return fmt.Errorf("reset %q: VM still running after stop attempt — aborting despite --force", name)
			}
		}
	}
	overlay := filepath.Join(paths.VMStateDir(name), "disk.qcow2")
	if _, err := os.Stat(overlay); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("reset %q: no disk overlay (never started?)", name)
		}
		return fmt.Errorf("reset %q: stat disk overlay: %w", name, err)
	}
	if err := os.Remove(overlay); err != nil {
		return fmt.Errorf("reset %q: remove disk overlay: %w", name, err)
	}
	return nil
}

// Rm stops the VM (if running) and removes all of its host-side state: the
// runtime state dir (disk overlay, sockets, state.json, serial log), the
// bootstrap ssh-key dir, and the generated desktop launchers/icons. The shared
// base image stays in the cache (reclaimed later by `microvm image prune`).
func (e *Engine) Rm(name string, force bool) error {
	if st := LoadState(name); st != nil && st.Running() {
		if err := e.stopVM(name); err != nil {
			if !force {
				return fmt.Errorf("rm %q: stop failed — aborting (use --force to remove anyway): %w", name, err)
			}
			if st := LoadState(name); st != nil && st.Running() {
				return fmt.Errorf("rm %q: VM still running after stop attempt — aborting despite --force", name)
			}
		}
	}
	return e.removeState(name)
}

// removeState deletes a VM's host-side state without touching the VM
// process (callers stop it first, or know it is already down).
func (e *Engine) removeState(name string) error {
	if _, err := os.Stat(paths.VMStateDir(name)); os.IsNotExist(err) {
		if _, err := os.Stat(paths.BootstrapDir(name)); os.IsNotExist(err) {
			// Nothing to remove: report it instead of claiming success.
			return fmt.Errorf("rm %q: no such VM (no host state)", name)
		}
	}
	if err := os.RemoveAll(paths.VMStateDir(name)); err != nil {
		return fmt.Errorf("rm %q: remove state dir: %w", name, err)
	}
	_ = os.RemoveAll(paths.BootstrapDir(name))
	hosttags.Clean(name, func(f string, a ...any) { e.Logf(f, a...) })
	return nil
}

// Status prints/handles status of one VM.
func (e *Engine) Status(name string) (*State, map[string]any, error) {
	st := LoadState(name)
	if st == nil {
		return nil, nil, fmt.Errorf("VM %q: no such VM (unknown or never started)", name)
	}
	qmp := map[string]any{}
	if st.Running() {
		if c, err := qemu.Dial(st.QMPPath, 2*time.Second); err == nil {
			if s, err := c.Call("query-status", nil); err == nil {
				qmp["status"] = s
			}
			if b, err := c.Call("query-balloon", nil); err == nil {
				qmp["balloon"] = b
			}
			c.Close()
		}
	}
	return st, qmp, nil
}

// ResolveInit maps the configured init mode + detected image mode to
// (effective mode, kernel init= parameter).
func ResolveInit(desired, detected string) (string, string) {
	switch desired {
	case "", "auto":
		if detected == "systemd" {
			return "systemd", ""
		}
		return "busybox", "init=/init"
	case "busybox":
		return "busybox", "init=/init"
	case "systemd":
		return "systemd", ""
	default: // absolute path or other
		return "custom", "init=" + desired
	}
}

// diagFailure prints helpful info when launch fails.
func (e *Engine) diagFailure(l qemu.Launch, cause error) error {
	msg := fmt.Sprintf("VM failed to start: %v", cause)
	if b, err := os.ReadFile(l.SerialLog); err == nil && len(b) > 0 {
		s := string(b)
		if idx := strings.LastIndex(s, "Kernel panic"); idx >= 0 {
			msg += "\n--- guest kernel panic (tail of serial log) ---\n" + tail(s, 1200)
		} else if len(s) < 4000 {
			msg += "\n--- serial log ---\n" + s
		} else {
			msg += "\n--- serial log (tail) ---\n" + tail(s, 1200)
		}
	} else {
		msg += "\n(no serial output; verify the guest artifacts with `microvm kernel status` and `microvm image show`)"
	}
	return fmt.Errorf("%s", msg)
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// allocPort finds a free TCP port from start upwards.
func allocPort(start int, used map[int]bool) (int, error) {
	for p := start; p < start+200; p++ {
		if used[p] {
			continue
		}
		if portFree(p) {
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free port in range %d-%d", start, start+200)
}

func portFree(p int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

// stageFile writes a staged mount file. Re-staging on every start must
// overwrite a previous (possibly read-only, 0444) staged file:
// os.WriteFile only applies the perm on creation and fails with EACCES
// when opening a read-only file for writing.
func stageFile(filesDir, name string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return err
	}
	p := filepath.Join(filesDir, name)
	_ = os.Remove(p)
	return os.WriteFile(p, data, mode)
}

// expandGuestPath expands a leading ~ in a guest path to the guest
// user's home.
func expandGuestPath(p, guestUser string) string {
	if p == "~" {
		return "/home/" + guestUser
	}
	if strings.HasPrefix(p, "~/") {
		return "/home/" + guestUser + p[1:]
	}
	return p
}

// resolveMountHostPath resolves a mount's host path, following symlinks
// to their target. It returns skip=true (no error) when the path does
// not exist and the mount is optional; a required missing path or a
// broken symlink loop is an error.
func resolveMountHostPath(name, display, hostPath string, optional bool) (string, bool, error) {
	resolved, err := filepath.EvalSymlinks(hostPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if optional {
				return "", true, nil
			}
			return "", false, fmt.Errorf("VM %q: mount %s: not found on host (append '?' or set optional: true if optional)", name, display)
		}
		return "", false, fmt.Errorf("VM %q: mount %s: %w", name, display, err)
	}
	return resolved, false, nil
}

// expandHostPath expands a leading ~ in a host path to the host home.
func expandHostPath(p, home string) string {
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// withStateLock runs fn holding an flock on <StateDir>/.alloc.lock, so
// concurrent `microvm start` processes serialize port/CID allocation.
// The lock file is never deleted (unlinking would let a second process
// open a fresh inode and race the holder).
func withStateLock(fn func() error) error {
	if err := os.MkdirAll(paths.StateDir(), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(paths.StateDir(), ".alloc.lock"), os.O_CREATE|os.O_RDWR, 0o600)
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

// claimAlloc reserves id in <StateDir>/.alloc/<kind>/<id> (O_EXCL), so a
// second Start cannot pick the same port/CID before the first one writes
// its state.json. Returns the claim path for later removal on failure.
func claimAlloc(kind string, id int, name string) (string, error) {
	dir := filepath.Join(paths.StateDir(), ".alloc", kind)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	p := filepath.Join(dir, strconv.Itoa(id))
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, _ = f.WriteString(name)
	return p, f.Close()
}

// allocLockedPort allocates a free SSH port and reserves it with a claim
// file under withStateLock.
func allocLockedPort(name string, start int, used map[int]bool) (int, error) {
	var port int
	err := withStateLock(func() error {
		for p := start; p < start+200; p++ {
			if used[p] {
				continue
			}
			if _, err := os.Stat(filepath.Join(paths.StateDir(), ".alloc", "ports", strconv.Itoa(p))); err == nil {
				continue // claimed by a concurrent Start
			}
			if !portFree(p) {
				continue
			}
			if _, err := claimAlloc("ports", p, name); err != nil {
				continue
			}
			port = p
			return nil
		}
		return fmt.Errorf("no free port in range %d-%d", start, start+200)
	})
	if err != nil {
		return 0, err
	}
	return port, nil
}

// allocLockedVsockCID allocates a free vsock CID and reserves it with a
// claim file under withStateLock.
func allocLockedVsockCID(name string) (int, error) {
	var cid int
	err := withStateLock(func() error {
		used := map[int]bool{}
		entries, err := os.ReadDir(paths.StateDir())
		if err == nil {
			for _, ent := range entries {
				if st := LoadState(ent.Name()); st.Running() && st.VsockCID > 0 {
					used[st.VsockCID] = true
				}
			}
		}
		for c := 3; c < 3+200; c++ {
			if used[c] {
				continue
			}
			if _, err := os.Stat(filepath.Join(paths.StateDir(), ".alloc", "cids", strconv.Itoa(c))); err == nil {
				continue // claimed by a concurrent Start
			}
			if _, err := claimAlloc("cids", c, name); err != nil {
				continue
			}
			cid = c
			return nil
		}
		return fmt.Errorf("no free vsock CID in range 3-%d", 3+200)
	})
	if err != nil {
		return 0, err
	}
	return cid, nil
}

// readPidFile reads a pid from a qemu -pidfile.
func readPidFile(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// pidIsQEMU reports whether pid is a qemu-system process whose cmdline
// names instName (the -name qemu argument, see qemuInstName). False when
// /proc is unreadable: callers fail closed rather than signal a stale PID.
func pidIsQEMU(pid int, instName string) bool {
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}
	return cmdlineMatchesQEMU(cmdline, instName)
}

// cmdlineMatchesQEMU reports whether a NUL-separated argv is a
// qemu-system process whose argv contains instName as a whole token.
func cmdlineMatchesQEMU(cmdline []byte, instName string) bool {
	if !strings.Contains(string(cmdline), "qemu-system") {
		return false
	}
	for _, tok := range strings.Split(string(cmdline), "\x00") {
		if tok == instName {
			return true
		}
	}
	return false
}

// processCmdlineContains reports whether pid's /proc cmdline contains needle.
func processCmdlineContains(pid int, needle string) bool {
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return err == nil && strings.Contains(string(cmdline), needle)
}

// findQEMUPID locates the qemu pid for an instance via /proc cmdline scan.
func findQEMUPID(instName string) int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, ent := range entries {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			continue
		}
		if cmdlineMatchesQEMU(cmdline, instName) {
			return pid
		}
	}
	return 0
}

// resolveRelativeToConfigs finds a file relative to config locations.
func resolveRelativeToConfigs(path string, l *config.Loaded) (string, error) {
	if filepath.IsAbs(path) {
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("fragment %s not found", path)
		}
		return path, nil
	}
	cands := []string{path}
	if l.Project != nil {
		cands = append(cands, filepath.Join(filepath.Dir(l.Project.Path), path))
	}
	if l.Global != nil {
		cands = append(cands, filepath.Join(filepath.Dir(l.Global.Path), path))
	}
	for _, c := range cands {
		if _, err := os.Stat(c); err == nil {
			abs, _ := filepath.Abs(c)
			return abs, nil
		}
	}
	return "", fmt.Errorf("fragment %s not found (looked in cwd and config dirs)", path)
}

// sshKeyContents resolves key refs: paths to pubkeys or inline key strings.
func sshKeyContents(keys []string) ([]string, error) {
	var out []string
	for _, k := range keys {
		if strings.Contains(k, " ") && (strings.HasPrefix(k, "ssh-") || strings.HasPrefix(k, "ecdsa-") ||
			strings.HasPrefix(k, "sk-")) {
			out = append(out, k)
			continue
		}
		b, err := os.ReadFile(k)
		if err != nil {
			return nil, fmt.Errorf("ssh key %s: %w", k, err)
		}
		out = append(out, strings.TrimSpace(string(b)))
	}
	return out, nil
}

func hasPubKeys(dir string) bool {
	m, _ := filepath.Glob(filepath.Join(dir, "*.pub"))
	return len(m) > 0
}
