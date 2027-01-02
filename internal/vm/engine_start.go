package vm

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"microvm/internal/config"
	"microvm/internal/egress"
	"microvm/internal/hosttags"
	"microvm/internal/image"
	"microvm/internal/kernel"
	"microvm/internal/paths"
	"microvm/internal/qemu"
	"microvm/internal/recipe"
	"microvm/internal/secrets"
	"microvm/internal/sshkey"
	"microvm/internal/virtiofs"
)

// startWork carries the mutable state of one Engine.Start across its
// phases (preflight -> prepareArtifacts -> stageMounts -> buildCmdline
// -> setupNetwork -> launchAndWaitQMP).
type startWork struct {
	name        string
	vm          *config.VM
	logf        func(string, ...any)
	t0          time.Time
	kernelPath  string
	diskPath    string
	snapshot    bool
	initMode    string
	kernelInit  string
	keys        []string
	stateDir    string
	qmpPath     string
	qgaPath     string
	pidFile     string
	serialLog   string
	sshPort     int
	forwards    []qemu.PortForward
	shares      []qemu.Share
	vfs         *qemu.VirtioFS
	shareDriver string
	mountParams []string
	allocClaims []string
	machine     string
	vsockCID    int
	launched    bool
	egressSock  string
	portHold    net.Listener // bound SSH-port reservation (slirp path only)
}

func (w *startWork) releaseAllocClaims() {
	for _, c := range w.allocClaims {
		os.Remove(c)
	}
	w.allocClaims = nil
}

// Start boots (or rebuilds+boots) a named VM.
func (e *Engine) Start(name string, opt StartOptions) (st *State, err error) {
	w := &startWork{name: name, logf: e.Logf}
	if err := e.preflightStart(w); err != nil {
		return nil, err
	}
	w.t0 = time.Now()
	if err := e.prepareArtifacts(w); err != nil {
		return nil, err
	}
	// Best-effort housekeeping: drop recipe generations no VM overlay
	// references anymore (older than recipe.DefaultPruneMinAge). The
	// just-built chain is referenced by this VM's overlay (or young, if
	// ephemeral). A prune failure must never fail the start.
	if _, _, perr := recipe.Prune(w.logf, recipe.PruneOpts{MinAge: recipe.DefaultPruneMinAge}); perr != nil {
		w.logf("recipe prune: %v (continuing)", perr)
	}
	if err := e.stageMounts(w); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			w.releaseAllocClaims()
			if w.portHold != nil {
				_ = w.portHold.Close()
				w.portHold = nil
			}
		}
	}()
	appendCmd, err := e.buildCmdline(w)
	if err != nil {
		return nil, err
	}
	if err := e.setupNetwork(w); err != nil {
		return nil, err
	}
	return e.launchAndWaitQMP(w, appendCmd, opt)
}

func (e *Engine) preflightStart(w *startWork) error {
	name := w.name
	// Preflight: the only host runtime dependencies. Fail with an install
	// hint before building recipes or touching state.
	for _, bin := range []string{"qemu-system-x86_64", "qemu-img"} {
		if _, lerr := exec.LookPath(bin); lerr != nil {
			return fmt.Errorf("%s not found on PATH — install QEMU (e.g. `sudo apt install qemu-system qemu-utils`)", bin)
		}
	}
	vm, err := e.Loaded.Merge(w.name)
	if err != nil {
		return err
	}
	if err := egressGate(vm); err != nil {
		return err
	}
	if st := LoadState(name); st.Running() {
		return fmt.Errorf("VM %q already running (pid %d) — stop it first or use another name", name, st.PID)
	}
	// Sensitive-workspace guard (Docker Sandboxes rejects these by default):
	// a workspace that is the host home or contains microvm's state/config
	// or the ssh credential dir would expose secrets and runtime state to
	// the guest. Opt out explicitly with allow_sensitive: true.
	if vm.Shared != "" && !vm.AllowSensitive {
		if bad := sensitiveOverlap(vm.Shared); bad != "" {
			return fmt.Errorf("VM %q: workspace %s overlaps host %s — choose a narrower project directory, or set allow_sensitive: true", name, vm.Shared, bad)
		}
	}
	// The same guard applies to mounts: (directory and single-file
	// host mounts alike). Project configs already drop mounts outside
	// the project dir at load time; this catches global/adhoc specs
	// and any mount that resolves into a sensitive dir via symlink.
	if !vm.AllowSensitive {
		if bad := sensitiveMountOverlap(vm.Mounts); bad != "" {
			return fmt.Errorf("VM %q: %s — remove the mount, or set allow_sensitive: true", name, bad)
		}
	}
	// The shared dir must already exist: silently creating it here hid
	// typos in `shared:` and bypassed `run --create` gating. Fail early,
	// before kernel/recipe builds.
	if vm.Shared != "" {
		if fi, err := os.Stat(vm.Shared); err != nil {
			return fmt.Errorf("VM %q: shared dir %s does not exist: %w (create it first, or pass --create to `microvm run`)", name, vm.Shared, err)
		} else if !fi.IsDir() {
			return fmt.Errorf("VM %q: shared dir %s is not a directory", name, vm.Shared)
		}
	}
	w.vm = vm
	return nil

}

func (e *Engine) prepareArtifacts(w *startWork) error {
	vm := w.vm
	logf := w.logf
	// kernel (found in cache or downloaded; never built here)
	extraFrag := ""
	if vm.Kernel.Config != "" {
		p, err := resolveRelativeToConfigs(vm.Kernel.Config, e.Loaded)
		if err != nil {
			return err
		}
		extraFrag = p
	}
	kernelPath, err := kernel.Ensure(kernel.Opts{
		Version: vm.Kernel.Version, ExtraFragment: extraFrag, GUI: vm.GUI,
		URL: vm.Kernel.URL, Source: vm.Kernel.Source,
		ArtifactsBase: e.Loaded.ArtifactsURL(), Logf: w.logf,
	})
	if err != nil {
		return err
	}

	// SSH keys: explicit keys win; otherwise microvm's own global keypair
	// (generated on first use — the private key never leaves the host) plus
	// the user's ~/.ssh/*.pub keys. Only .pub contents are injected via the
	// hostbootstrap share.
	keys := vm.SSH.Keys
	if len(keys) == 0 {
		if _, _, kerr := sshkey.Ensure(); kerr != nil {
			return kerr
		}
	}
	keys = sshkey.EffectiveKeys(keys)
	// bootstrap writes key *contents* into keyN.pub files
	keyContents, err := sshKeyContents(keys)
	if err != nil {
		return err
	}
	keys = keyContents
	// Resolve the base disk, then stack BuildSteps (templates, global,
	// project) and the VPN recipe on top of it.
	built, err := image.Ensure(image.Spec{
		Template: vm.Base, SSHUser: vm.SSH.User,
		HostUID: os.Getuid(), ImageURL: vm.ImageURL, GUI: vm.GUI,
		ImageSource: vm.ImageSource, ArtifactsBase: e.Loaded.ArtifactsURL(),
		Logf: w.logf,
	})
	if err != nil {
		return err
	}
	diskImg, topHash := built.DiskImg, built.BaseID
	for _, step := range vm.BuildSteps {
		top, th, err := recipe.Stack(step.Kind, step.Name, step.Spec, diskImg, topHash, kernelPath, logf)
		if err != nil {
			return err
		}
		diskImg, topHash = top, th
	}
	for _, vpnKind := range vm.VPN {
		top, th, verr := recipe.StackVPN(vpnKind, diskImg, topHash, kernelPath, logf)
		if verr != nil {
			return verr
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
		overlay, oerr := image.EnsureVMOverlay(w.name, built, vm.Disk, w.logf)
		if oerr != nil {
			return oerr
		}
		diskPath = overlay
	}

	// init mode resolution
	initMode, kernelInit := ResolveInit(vm.Init, built.InitMode)
	w.kernelPath = kernelPath
	w.diskPath = diskPath
	w.snapshot = snapshot
	w.initMode = initMode
	w.kernelInit = kernelInit
	w.keys = keys
	return nil

}

func (e *Engine) stageMounts(w *startWork) (err error) {
	vm := w.vm
	logf := w.logf
	name := w.name
	keys := w.keys
	// state dir + bootstrap keys (0700: the dir holds QMP/serial sockets —
	// another local user must not reach a guest console)
	stateDir := paths.VMStateDir(name)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	qmpPath := filepath.Join(stateDir, "qmp.sock")
	os.Remove(qmpPath)
	qgaPath := filepath.Join(stateDir, "qga.sock")
	os.Remove(qgaPath)
	pidFile := filepath.Join(stateDir, "qemu.pid")
	os.Remove(pidFile)
	serialLog := filepath.Join(stateDir, "serial.log")
	// fresh serial log
	os.WriteFile(serialLog, nil, 0o600) //nolint:errcheck
	// On any error after this point, never leave an orphaned virtiofsd or
	// QEMU behind: kill the daemon / QEMU pid and drop the half-written state.
	defer func() {
		if err != nil {
			virtiofs.Stop(virtiofs.PidFile(stateDir))
		}
	}()

	sshPort := int(vm.SSH.Port)
	var forwards []qemu.PortForward
	usedPorts := map[int]bool{}
	usedForwards := map[string]bool{}
	for _, f := range vm.Forwards {
		if f.Host == sshPort && sshPort != 0 {
			usedPorts[sshPort] = true
			usedForwards[forwardKey("tcp", sshPort)] = true
		}
		if f.Host < 1024 || f.Host > 65535 {
			return fmt.Errorf("VM %q: forward host port %d out of range", name, f.Host)
		}
		proto := f.Proto
		if proto == "" {
			proto = "tcp"
		}
		if usedForwards[forwardKey(proto, f.Host)] {
			return fmt.Errorf("VM %q: duplicate forward %s:%d", name, proto, f.Host)
		}
		usedForwards[forwardKey(proto, f.Host)] = true
		usedPorts[f.Host] = true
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
			if w.portHold != nil {
				_ = w.portHold.Close()
				w.portHold = nil
			}
		}
	}()
	if sshPort != 0 {
		if !portFree(sshPort) {
			return fmt.Errorf("VM %q: ssh port %d already in use on host", name, sshPort)
		}
		forwards = append(forwards, qemu.PortForward{Proto: "tcp", Host: sshPort, Guest: 22})
	} else if vm.Egress != "" && vm.Egress != "open" {
		// Broker VMs bind the SSH port in setupNetwork (the broker
		// holds it); no reservation needed here.
		p, err := allocLockedPort(name, 2200, usedPorts)
		if err != nil {
			return err
		}
		sshPort = p
		allocClaims = append(allocClaims, filepath.Join(paths.StateDir(), ".alloc", "ports", strconv.Itoa(p)))
		forwards = append(forwards, qemu.PortForward{Proto: "tcp", Host: p, Guest: 22})
	} else {
		// Slirp path: reserve the port with a bound listener held
		// until QEMU launches, so no other process can take it in
		// between allocation and the hostfwd bind.
		ln, p, err := reserveSSHPort(name, 2200, usedPorts)
		if err != nil {
			return err
		}
		sshPort = p
		w.portHold = ln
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
			return fmt.Errorf("VM %q: shared dir %s does not exist or is not a directory", name, vm.Shared)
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
				return fmt.Errorf("VM %q: share_driver=virtiofs but virtiofsd not found "+
					"(install virtiofsd, or set share_driver: 9p)", name)
			}
		}
		if bin != "" {
			sock := virtiofs.SocketPath(stateDir)
			pid, verr := virtiofs.Start(bin, vm.Shared, sock, filepath.Join(stateDir, "virtiofsd.log"))
			if verr != nil {
				return fmt.Errorf("VM %q: %w", name, verr)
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
		// refresh bootstrap keys: configured keys plus whatever `ssh key add`
		// staged earlier (read before the directory is recreated).
		final, kerr := bootstrapKeyContents(bootDir, keys)
		if kerr != nil {
			return kerr
		}
		os.RemoveAll(bootDir)
		if err := os.MkdirAll(bootDir, 0o755); err != nil {
			return err
		}
		for i, k := range final {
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
	// The two kinds stage independently: a merged VM can carry
	// both (defaults wg + group tailscale), and an else-if would
	// silently drop the Tailscale key/flags.
	vpnDir := filepath.Join(stateDir, "vpn")
	vpnWrote := false
	if slices.Contains(vm.VPN, "wg") && vm.VpnConf != "" {
		if fi, err := os.Stat(vm.VpnConf); err != nil || fi.IsDir() {
			return fmt.Errorf("VM %q: vpn_conf %s is not a file", name, vm.VpnConf)
		}
		if err := os.MkdirAll(vpnDir, 0o700); err != nil {
			return err
		}
		data, err := os.ReadFile(vm.VpnConf)
		if err != nil {
			return fmt.Errorf("VM %q: read vpn_conf: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(vpnDir, "wg0.conf"), data, 0o600); err != nil {
			return err
		}
		vpnWrote = true
	}
	if slices.Contains(vm.VPN, "tailscale") {
		if key := resolveTsAuthkey(w); key != "" {
			if err := os.MkdirAll(vpnDir, 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(vpnDir, "ts-authkey"), []byte(key), 0o600); err != nil {
				return err
			}
			vpnWrote = true
		}
		if ts := vm.Tailscale; ts != nil {
			if flags := ts.TailscaleFlags(); len(flags) > 0 {
				if err := os.MkdirAll(vpnDir, 0o700); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(vpnDir, "ts-flags"), []byte(strings.Join(flags, "\n")+"\n"), 0o600); err != nil {
					return err
				}
				vpnWrote = true
			}
		}
	}
	if vpnWrote {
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
	// stageMask stages a file init bind-mounts over an existing guest
	// path (e.g. /workspace/.env) without touching the host file.
	stageMask := func(guestPath string, data []byte, mode os.FileMode) error {
		staged := fmt.Sprintf("file%d", len(manifest))
		if err := stageFile(filesDir, staged, data, mode); err != nil {
			return err
		}
		manifest = append(manifest, fmt.Sprintf("%s|%s|%04o|mask", staged, expandGuestPath(guestPath, vm.SSH.User), mode.Perm()))
		return nil
	}
	// stageSeed stages a file init installs only when the guest
	// target does not exist yet (first-boot seed; guest edits survive).
	stageSeed := func(guestPath string, data []byte, mode os.FileMode) error {
		staged := fmt.Sprintf("file%d", len(manifest))
		if err := stageFile(filesDir, staged, data, mode); err != nil {
			return err
		}
		manifest = append(manifest, fmt.Sprintf("%s|%s|%04o|seed", staged, expandGuestPath(guestPath, vm.SSH.User), mode.Perm()))
		return nil
	}
	if vm.IdleTimeout != "" {
		if err := stage("/usr/local/sbin/microvm-idle-watchdog.sh", []byte(idleWatchdogScript), 0o755); err != nil {
			return err
		}
	}
	if vm.Gateway != nil {
		if slices.Contains(vm.VPN, "tailscale") {
			// Subnet router: forward tailnet traffic into the
			// gateway tunnel (tailscaled installs the routes and
			// firewall rules; only forwarding itself is needed).
			if err := stage("/usr/local/sbin/microvm-gw-forward", []byte("#!/bin/sh\n# microvm gateway subnet router: allow forwarding\nsysctl -w net.ipv4.ip_forward=1\n"), 0o755); err != nil {
				return err
			}
		}
		if err := stage("/usr/local/sbin/microvm-vpnc-script", []byte(gatewayVPNCScript(vm.Gateway, vmSlirpCIDR(name, vm.SlirpSubnet))), 0o755); err != nil {
			return err
		}
		if err := stage("/usr/local/sbin/microvm-gw-connect", []byte(gatewayConnectScript(vm.Gateway)), 0o755); err != nil {
			return err
		}
		// microvm-gateway-proxy is a small static binary built next
		// to the microvm binary (make microvm-gateway-proxy); stage
		// it so the guest can serve SOCKS5 on tailscale0 for egress
		// `via:` routing.
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("VM %q: locate microvm-gateway-proxy binary: %w", name, err)
		}
		gwProxy, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "microvm-gateway-proxy"))
		if err != nil {
			return fmt.Errorf("VM %q: microvm-gateway-proxy binary not found next to microvm (build it with `make microvm-gateway-proxy`): %w", name, err)
		}
		if err := stage("/usr/local/sbin/microvm-gateway-proxy", gwProxy, 0o755); err != nil {
			return err
		}
	}
	type dirMount struct{ host, to, mode string }
	var dirMounts []dirMount
	for _, m := range vm.Mounts {
		switch {
		case m.Patch != "":
			if m.PatchValue == nil {
				return fmt.Errorf("VM %q: patch mount %q without json:", name, m.Patch)
			}
			patchBytes, err := json.Marshal(m.PatchValue)
			if err != nil {
				return fmt.Errorf("VM %q: patch mount %q: %w", name, m.Patch, err)
			}
			var base []byte
			if staged := stagedFileFor(manifest, expandGuestPath(m.Patch, vm.SSH.User)); staged != "" {
				base, err = os.ReadFile(filepath.Join(filesDir, staged))
				if err != nil {
					return fmt.Errorf("VM %q: patch mount %q: read staged base: %w", name, m.Patch, err)
				}
			} else if m.Host != "" {
				hostPath := expandHostPath(m.Host, home)
				if !filepath.IsAbs(hostPath) {
					if p, xerr := config.ExpandPath(hostPath); xerr == nil {
						hostPath = p
					}
				}
				base, err = os.ReadFile(hostPath)
				if err != nil {
					return fmt.Errorf("VM %q: patch mount %q: read host base %s: %w", name, m.Patch, m.Host, err)
				}
			} else {
				return fmt.Errorf("VM %q: patch mount %q has no staged target or host source", name, m.Patch)
			}
			merged, err := mergeJSONPatch(base, patchBytes)
			if err != nil {
				return fmt.Errorf("VM %q: patch mount %q: %w", name, m.Patch, err)
			}
			perm := os.FileMode(0o644)
			if m.Mode == "ro" {
				perm = 0o444
			}
			if err := stage(m.Patch, merged, perm); err != nil {
				return err
			}
		case m.Secret != "":
			if m.To == "" {
				return fmt.Errorf("VM %q: secret mount %s without to:", name, m.Secret)
			}
			var scopes []secrets.Scope
			if name != "" {
				scopes = append(scopes, secrets.Scope{Kind: "vm", Name: name})
			}
			if vm.Group != "" {
				scopes = append(scopes, secrets.Scope{Kind: "group", Name: vm.Group})
			}
			if vm.InheritGlobalSecrets == nil || *vm.InheritGlobalSecrets {
				scopes = append(scopes, secrets.Scope{})
			}
			value, _, found := secrets.Lookup(m.Secret, scopes)
			if !found {
				if m.Optional {
					continue
				}
				return fmt.Errorf("VM %q: secret mount %s: no secret stored (set it with `microvm secret set %s`)", name, m.Secret, m.Secret)
			}
			if m.Mode == "seed" {
				if err := stageSeed(m.To, []byte(value), 0o600); err != nil {
					return err
				}
			} else if m.Mode == "mask" {
				if err := stageMask(m.To, []byte(value), 0o600); err != nil {
					return err
				}
			} else if err := stage(m.To, []byte(value), 0o600); err != nil {
				return err
			}
		case m.InlineSet || m.Inline != "":
			if m.To == "" {
				return fmt.Errorf("VM %q: inline mount without to:", name)
			}
			perm := os.FileMode(0o644)
			if m.Mode == "ro" {
				perm = 0o444
			}
			if m.Mode == "mask" {
				if err := stageMask(m.To, []byte(m.Inline), perm); err != nil {
					return err
				}
				continue
			}
			if err := stage(m.To, []byte(m.Inline), perm); err != nil {
				return err
			}
		case m.Keyring != "":
			if m.To == "" {
				return fmt.Errorf("VM %q: keyring mount without to:", name)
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
				return err
			}
			if strings.HasSuffix(username, "-unified") {
				alt := m.To + "-unified"
				if strings.HasSuffix(m.To, "-unified") {
					alt = strings.TrimSuffix(m.To, "-unified")
				}
				if err := stage(alt, doc, 0o600); err != nil {
					return err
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
				return err
			}
			if skip {
				continue
			}
			fi, err := os.Stat(hostPath)
			if err != nil {
				return fmt.Errorf("VM %q: mount %s: %w", name, m.Host, err)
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
						return fmt.Errorf("VM %q: mount %s (copy dir): %w", name, m.Host, err)
					}
				default:
					return fmt.Errorf("VM %q: mount %s: unknown mode %q (want rw|ro|copy)", name, m.Host, m.Mode)
				}
			} else {
				if !fi.Mode().IsRegular() {
					return fmt.Errorf("VM %q: mount %s: not a regular file (FIFO/device/socket are not mounted)", name, m.Host)
				}
				mode := m.Mode
				if mode == "" {
					mode = "copy"
				}
				if mode == "rw" {
					return fmt.Errorf("VM %q: mount %s: single file cannot use mode: rw (9p mounts directories only; use mode: copy or mode: ro)", name, m.Host)
				}
				data, rerr := os.ReadFile(hostPath)
				if rerr != nil {
					return fmt.Errorf("VM %q: mount %s: %w", name, m.Host, rerr)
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
				if mode == "seed" {
					if err := stageSeed(guestTarget, data, perm); err != nil {
						return err
					}
				} else if mode == "mask" {
					if err := stageMask(guestTarget, data, perm); err != nil {
						return err
					}
				} else if err := stage(guestTarget, data, perm); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("VM %q: mount has neither host, inline, keyring, nor secret", name)
		}
	}
	// Customer ca_certs (independent of egress): staged under
	// /etc/microvm/ca-certs/ and merged into the CA bundle by init.
	for _, certPath := range vm.CaCerts {
		if expanded, err := config.ExpandPath(certPath); err == nil {
			certPath = expanded
		}
		data, err := os.ReadFile(certPath)
		if err != nil {
			return fmt.Errorf("VM %q: read ca_certs %s: %w", name, certPath, err)
		}
		staged := fmt.Sprintf("file%d", len(manifest))
		if err := stageFile(filesDir, staged, data, 0o644); err != nil {
			return err
		}
		manifest = append(manifest, fmt.Sprintf("%s|/etc/microvm/ca-certs/%s|0644", staged, filepath.Base(certPath)))
	}
	if len(manifest) > 0 {
		if err := os.WriteFile(filepath.Join(filesDir, "manifest"), []byte(strings.Join(manifest, "\n")+"\n"), 0o600); err != nil {
			return err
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
			return fmt.Errorf("VM %q: mount %d: %w", name, i, err)
		}
	}
	w.stateDir = stateDir
	w.qmpPath = qmpPath
	w.qgaPath = qgaPath
	w.pidFile = pidFile
	w.serialLog = serialLog
	w.sshPort = sshPort
	w.forwards = forwards
	w.shares = shares
	w.vfs = vfs
	w.shareDriver = shareDriver
	w.mountParams = mountParams
	w.allocClaims = allocClaims
	return nil

}

func (e *Engine) buildCmdline(w *startWork) (string, error) {
	vm := w.vm
	name := w.name
	kernelInit := w.kernelInit
	initMode := w.initMode
	shareDriver := w.shareDriver
	mountParams := w.mountParams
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
			return "", fmt.Errorf("VM %q: shared_at_host requires a workspace path without spaces (got %q)", name, vm.Shared)
		}
		appendCmd += " microvm.workspace=" + vm.Shared
	}
	if len(vm.VPN) > 0 {
		// VPN kinds for boot-time connect in init (tools come from the VPN
		// recipes; credentials come via the hostvpn share when configured).
		appendCmd += " microvm.vpn=" + strings.Join(vm.VPN, ",")
	}
	// VM name for guest-side identity (e.g. Tailscale hostname) and the
	// initial kernel hostname (systemd reads it; busybox init also
	// honors microvm.name=).
	appendCmd += " microvm.name=" + name
	appendCmd += " hostname=" + name
	if w.vm.IdleTimeout != "" {
		if d, err := time.ParseDuration(w.vm.IdleTimeout); err == nil {
			appendCmd += fmt.Sprintf(" microvm.idle_timeout=%d", int64(d.Seconds()))
		}
	}
	if vm.Compose != "" {
		// Guest compose file for busybox-init autostart (init starts
		// dockerd + `docker compose up -d`). Validated whitespace-free
		// at config load; re-check here so a cmdline can never be
		// word-split into injected params.
		if strings.ContainsAny(vm.Compose, " \t\r\n") {
			return "", fmt.Errorf("VM %q: compose %q must be whitespace-free", name, vm.Compose)
		}
		appendCmd += " microvm.compose=" + vm.Compose
	}
	if vm.K3s {
		// Busybox-init autostart (init starts `k3s server` in the
		// background). Bare flag, no value: nothing to inject.
		appendCmd += " microvm.k3s=1"
	}
	if vm.K3sManifests != "" {
		// YAML file/dir for busybox-init autostart (init applies it
		// with kubectl once the API is Ready). Validated
		// whitespace-free at config load; re-check here so a cmdline
		// can never be word-split into injected params.
		if strings.ContainsAny(vm.K3sManifests, " \t\r\n") {
			return "", fmt.Errorf("VM %q: k3s_manifests %q must be whitespace-free", name, vm.K3sManifests)
		}
		appendCmd += " microvm.k3s_manifests=" + vm.K3sManifests
	}
	for _, mp := range mountParams {
		// extra workspace: TAG,TARGET,rw|ro (init mounts the 9p share)
		appendCmd += " microvm.mount=" + mp
	}
	return appendCmd, nil

}

func (e *Engine) setupNetwork(w *startWork) error {
	vm := w.vm
	// Egress broker (balanced|deny): pre-bind the stream socket and spawn
	// the detached broker child with the listener as fd 3, so QEMU's
	// -netdev stream connects immediately with no bind/listen race.
	// Fail-closed: if the broker cannot start, Start fails before QEMU.
	if vm.Egress != "" && vm.Egress != "open" {
		if err := startEgressBroker(w); err != nil {
			return err
		}
	}
	// Filtered SSH agent proxy: only when keys are listed and a host
	// agent is present. Sessions forward it over SSH (ForwardAgent),
	// since Unix sockets cannot cross a 9p/virtiofs boundary.
	if len(vm.SSHAgentKeys) > 0 {
		if err := startSSHAgentProxy(w); err != nil {
			return err
		}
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
		cid, err := allocLockedVsockCID(w.name)
		if err != nil {
			return err
		}
		vsockCID = cid
		w.allocClaims = append(w.allocClaims, filepath.Join(paths.StateDir(), ".alloc", "cids", strconv.Itoa(cid)))
	}
	w.machine = machine
	w.vsockCID = vsockCID
	return nil

}

// snapshotVPN captures the boot-time VPN expectations for State: a copy
// of vm.VPN, whether a WireGuard conf was set, and the openconnect
// gateway interface ("" when no gateway is configured).
func snapshotVPN(vm *config.VM) (vpn []string, wgConf bool, ocIface string) {
	if vm == nil {
		return nil, false, ""
	}
	if len(vm.VPN) > 0 {
		vpn = slices.Clone(vm.VPN)
	}
	wgConf = vm.VpnConf != ""
	if vm.Gateway != nil {
		ocIface = vm.Gateway.Iface
	}
	return vpn, wgConf, ocIface
}

func (e *Engine) launchAndWaitQMP(w *startWork, appendCmd string, opt StartOptions) (st *State, err error) {
	vm := w.vm
	logf := w.logf
	t0 := w.t0
	name := w.name
	kernelPath := w.kernelPath
	diskPath := w.diskPath
	snapshot := w.snapshot
	initMode := w.initMode
	sshPort := w.sshPort
	vsockCID := w.vsockCID
	stateDir := w.stateDir
	qmpPath := w.qmpPath
	qgaPath := w.qgaPath
	pidFile := w.pidFile
	serialLog := w.serialLog
	forwards := w.forwards
	shares := w.shares
	vfs := w.vfs
	machine := w.machine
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
	launch := qemu.Launch{
		NetCIDR:      vmSlirpCIDR(name, vm.SlirpSubnet),
		Name:         qemuInstName(name),
		Kernel:       kernelPath,
		Append:       appendCmd,
		EgressSock:   w.egressSock,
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
	// QGA needs virtio-serial, which the microvm machine's 8-slot
	// virtio-mmio budget cannot spare: q35 only.
	if machine == "q35" {
		launch.QGAPath = qgaPath
		os.Remove(qgaPath)
	}
	if launch.SerialSock != "" {
		os.Remove(launch.SerialSock)
	}
	// Release the port reservation only now, immediately before
	// QEMU binds the hostfwd rule: the holder would block QEMU's
	// own bind, and holding it through staging (seconds) is what
	// made the claim race lose. The remaining window is the exec
	// spawn itself.
	if w.portHold != nil {
		_ = w.portHold.Close()
		w.portHold = nil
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

	vpn, wgConf, ocIface := snapshotVPN(vm)
	stateQGAPath := ""
	if machine == "q35" {
		stateQGAPath = qgaPath
	}
	st = &State{
		Name:             name,
		PID:              0, // real pid discovered below via qemu -pidfile; 0 = not yet known
		StartedAt:        time.Now(),
		SSHPort:          sshPort,
		VsockCID:         vsockCID,
		QMPPath:          qmpPath,
		QGAPath:          stateQGAPath,
		VPN:              vpn,
		WgConf:           wgConf,
		OpenConnectIface: ocIface,
		SerialLog:        serialLog,
		InitMode:         initMode,
		Kernel:           vm.Kernel.Version,
		MemMode:          launch.MemMode,
		SSHUser:          vm.SSH.User,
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
	if machine == "q35" {
		os.Chmod(qgaPath, 0o600) //nolint:errcheck
	}

	if opt.Time {
		logf("boot: QMP ready in %v", time.Since(t0).Round(time.Millisecond))
	}
	// state.json now records the port/CID; release the alloc reservations.
	w.releaseAllocClaims()
	return st, nil
}

// idleWatchdogScript powers the guest off after microvm.idle_timeout
// seconds with no active SSH session (guest-side, no host daemon).
const idleWatchdogScript = `#!/bin/sh
# microvm idle watchdog: power off after $1 seconds without an SSH
# session. Activity = an sshd child (guest session) present.
IDLE=${1:-900}
last=$(busybox date +%s)
while true; do
  busybox sleep 30
  if busybox ps | busybox grep -q "sshd: .*@"; then
    last=$(busybox date +%s)
  elif [ $(( $(busybox date +%s) - last )) -ge "$IDLE" ]; then
    echo "[idle] no SSH session for ${IDLE}s, powering off"
    busybox poweroff -f
  fi
done
`

// gatewayVPNCScript builds the vpnc-script wrapper for a gateway:
// split-include routes from gateway.routes, guest subnet + Headscale
// prefixes preserved on eth0, VPN DNS written to
// /run/microvm-gw/resolv.conf (never /etc/resolv.conf).
func gatewayVPNCScript(g *config.GatewaySpec, guestSubnet string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n# microvm gateway vpnc-script (generated from vpn.openconnect:)\n")
	b.WriteString("mkdir -p /run/microvm-gw\n")
	b.WriteString("RESOLV_CONF=/run/microvm-gw/resolv.conf\n")
	if len(g.Routes) > 0 {
		fmt.Fprintf(&b, "export CISCO_SPLIT_INC=%d\n", len(g.Routes))
		for i, cidr := range g.Routes {
			_, ipnet, err := net.ParseCIDR(cidr)
			if err != nil {
				continue
			}
			ones, _ := ipnet.Mask.Size()
			fmt.Fprintf(&b, "export CISCO_SPLIT_INC_%d_ADDR=%s\n", i, ipnet.IP.To4().String())
			fmt.Fprintf(&b, "export CISCO_SPLIT_INC_%d_MASK=%s\n", i, net.IP(ipnet.Mask).String())
			fmt.Fprintf(&b, "export CISCO_SPLIT_INC_%d_MASKLEN=%d\n", i, ones)
		}
	}
	b.WriteString(". /usr/share/vpnc-scripts/vpnc-script\n")
	// Preserve guest subnet + Headscale prefixes on eth0 after the
	// tunnel routes are installed.
	if guestSubnet != "" {
		fmt.Fprintf(&b, "ip r replace %s dev eth0\n", guestSubnet)
	}
	b.WriteString("ip r replace 100.64.0.0/10 dev eth0\n")
	return b.String()
}

// forwardKey identifies a host forward for duplicate detection:
// tcp and udp forwards may share a host port, tcp/udp pairs are distinct.
func forwardKey(proto string, host int) string {
	if proto == "" {
		proto = "tcp"
	}
	return fmt.Sprintf("%s:%d", proto, host)
}

// slirpCIDR gives each VM its own QEMU user-net subnet inside
// 172.16.0.0/12 (172.<16..31>.<n>.0/24), derived deterministically
// from the VM name. QEMU's default 10.0.2.0/24 for every instance
// collides when several VMs run concurrently, and a 10.x subnet is
// inside the gateway prefixes (10.0.0.0/8) that tailscale accepts —
// replies to the slirp gateway then leave via tailscale0 and hostfwd
// hangs. 172.16/12 avoids both.
func slirpCIDR(name string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	v := h.Sum32()
	return fmt.Sprintf("172.%d.%d.0/24", 16+int(v%16), int((v/16)%256))
}

// vmSlirpCIDR resolves the effective user-net subnet for a VM: the
// explicit slirp_subnet: override, else the hash-derived default.
func vmSlirpCIDR(name, override string) string {
	if override != "" {
		return override
	}
	return slirpCIDR(name)
}

// gatewayConnectScript builds the interactive openconnect launcher for
// a gateway VM (flags from the vpn.openconnect: block).
func gatewayConnectScript(g *config.GatewaySpec) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n# microvm gateway connect (generated from vpn.openconnect:)\n")
	args := []string{"openconnect", "--syslog", "--no-deflate"}
	if g.PasswordStdin {
		args = append(args, "--passwd-on-stdin")
	}
	if g.Protocol != "" && g.Protocol != "wg" {
		args = append(args, "--protocol="+g.Protocol)
	}
	if g.ReconnectTimeout > 0 {
		args = append(args, fmt.Sprintf("--reconnect-timeout %d", g.ReconnectTimeout))
	}
	if g.ForceDPD != nil && *g.ForceDPD {
		args = append(args, "--force-dpd=9")
	}
	if g.User != "" {
		args = append(args, "-u", g.User)
	}
	if g.AuthGroup != "" {
		args = append(args, "--authgroup="+g.AuthGroup)
	}
	if g.OS != "" {
		args = append(args, "--os="+g.OS)
	}
	for _, pin := range g.ServerCertPins {
		args = append(args, "--servercert", "pin-sha256:"+pin)
	}
	args = append(args, "-i", g.Iface, "-s", "/usr/local/sbin/microvm-vpnc-script", "-b")
	args = append(args, g.Server)
	b.WriteString(strings.Join(args, " ") + " \"$@\"\n")
	return b.String()
}

// stagedFileFor returns the staged filename whose manifest entry
// targets guestPath, or "" when nothing was staged there yet.
func stagedFileFor(manifest []string, guestPath string) string {
	for i := len(manifest) - 1; i >= 0; i-- {
		parts := strings.Split(manifest[i], "|")
		if len(parts) >= 2 && parts[1] == guestPath {
			return parts[0]
		}
	}
	return ""
}

// startEgressBroker writes the policy, pre-binds <stateDir>/egress/net.sock
// and spawns the detached `microvm egress-broker` child (fd 3 = listener,
// fd 4 = secret bindings pipe, fd 5 = CA pipe). Secret values travel only
// over the pipe; placeholders go to placeholders.json for session env.
// The broker's PID is recorded in broker.pid for cleanup().
func startEgressBroker(w *startWork) error {
	dir := filepath.Join(paths.VMStateDir(w.name), "egress")
	policy, err := egress.FromVM(w.vm)
	if err != nil {
		return fmt.Errorf("VM %q: egress policy: %w", w.name, err)
	}
	// The SSH hostfwd is synthesized in stageMounts, not in vm.Forwards;
	// the broker serves it as an ingress forward instead.
	if w.sshPort > 0 {
		policy.Forwards = append(policy.Forwards, egress.Forward{Host: w.sshPort, Guest: 22, Proto: "tcp"})
	}
	if err := egress.WritePolicyFile(dir, policy); err != nil {
		return fmt.Errorf("VM %q: write egress policy: %w", w.name, err)
	}
	// Resolve secret values host-side (VM -> group -> global -> host env)
	// and mint a per-Start placeholder for each.
	var bindings []egress.SecretBinding
	placeholders := map[string]string{}
	if len(w.vm.EgressSecrets) > 0 {
		var scopes []secrets.Scope
		if w.vm.Name != "" {
			scopes = append(scopes, secrets.Scope{Kind: "vm", Name: w.vm.Name})
		}
		if w.vm.Group != "" {
			scopes = append(scopes, secrets.Scope{Kind: "group", Name: w.vm.Group})
		}
		scopes = append(scopes, secrets.Scope{})
		for name, sec := range w.vm.EgressSecrets {
			value, _, found := secrets.Lookup(name, scopes)
			if !found {
				value, found = os.LookupEnv(name)
			}
			if !found {
				return fmt.Errorf("VM %q: egress_secrets %s has no host-side value (secret store or environment)", w.name, name)
			}
			ph, err := egress.GeneratePlaceholder(sec.Prefix)
			if err != nil {
				return err
			}
			placeholders[name] = ph
			bindings = append(bindings, egress.SecretBinding{
				Name: name, Hosts: sec.Hosts, Prefix: sec.Prefix,
				Substitute: sec.Substitute, OnMismatch: sec.OnMismatch,
				Placeholder: ph, Value: value,
			})
		}
		data, err := json.Marshal(placeholders)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "placeholders.json"), data, 0o600); err != nil {
			return fmt.Errorf("VM %q: write placeholders: %w", w.name, err)
		}
	}
	// DLP protected values: resolve host-side and ship over the
	// secrets pipe marked DLP (never disk/argv).
	if len(w.vm.EgressDLPSecrets) > 0 {
		var scopes []secrets.Scope
		if w.vm.Name != "" {
			scopes = append(scopes, secrets.Scope{Kind: "vm", Name: w.vm.Name})
		}
		if w.vm.Group != "" {
			scopes = append(scopes, secrets.Scope{Kind: "group", Name: w.vm.Group})
		}
		scopes = append(scopes, secrets.Scope{})
		for _, name := range w.vm.EgressDLPSecrets {
			value, _, found := secrets.Lookup(name, scopes)
			if !found {
				value, found = os.LookupEnv(name)
			}
			if !found {
				return fmt.Errorf("VM %q: egress_dlp_secrets %s has no host-side value", w.name, name)
			}
			bindings = append(bindings, egress.SecretBinding{Name: name, Value: value, DLP: true})
		}
	}
	// OAuth bindings: resolve refresh tokens host-side, mint
	// placeholders (same placeholders.json as egress_secrets).
	var oauthBindings []egress.OAuthBinding
	if len(w.vm.OAuth) > 0 {
		var scopes []secrets.Scope
		if w.vm.Name != "" {
			scopes = append(scopes, secrets.Scope{Kind: "vm", Name: w.vm.Name})
		}
		if w.vm.Group != "" {
			scopes = append(scopes, secrets.Scope{Kind: "group", Name: w.vm.Group})
		}
		scopes = append(scopes, secrets.Scope{})
		for name, spec := range w.vm.OAuth {
			refresh, _, found := secrets.Lookup(spec.RefreshSecret, scopes)
			if !found {
				refresh, found = os.LookupEnv(spec.RefreshSecret)
			}
			if !found {
				return fmt.Errorf("VM %q: oauth %s has no refresh token (secret %s)", w.name, name, spec.RefreshSecret)
			}
			ph, err := egress.GeneratePlaceholder("")
			if err != nil {
				return err
			}
			placeholders[name] = ph
			oauthBindings = append(oauthBindings, egress.OAuthBinding{
				Name: name, TokenURL: spec.TokenURL, ClientID: spec.ClientID,
				RefreshToken: refresh, APIHosts: spec.APIHosts, Placeholder: ph,
			})
		}
		// Placeholders file may need (re)writing with OAuth entries.
		if data, err := json.Marshal(placeholders); err == nil {
			_ = os.WriteFile(filepath.Join(dir, "placeholders.json"), data, 0o600)
		}
	}
	// Ephemeral MITM CA: public cert staged into the guest via hostfiles
	// (init merges it into the CA bundle); key goes only over the pipe.
	var ca *egress.VMCA
	if len(bindings) > 0 || len(oauthBindings) > 0 || len(w.vm.EgressHTTPDeny) > 0 {
		ca, err = egress.NewVMCA()
		if err != nil {
			return fmt.Errorf("VM %q: generate egress CA: %w", w.name, err)
		}
		if err := stageEgressCA(w, ca); err != nil {
			return err
		}
	}
	// OAuth bindings pipe (fd 7); always created so fd numbering
	// stays stable for the broker.
	oauthR, oauthW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("VM %q: oauth pipe: %w", w.name, err)
	}
	// closePipes closes every pipe end created so far; used on all
	// error paths so no FD leaks (including oauthR/oauthW).
	closePipes := func() {
		oauthR.Close()
		oauthW.Close()
	}
	secretR, secretW, err := os.Pipe()
	if err != nil {
		closePipes()
		return fmt.Errorf("VM %q: egress secrets pipe: %w", w.name, err)
	}
	caR, caW, err := os.Pipe()
	if err != nil {
		secretR.Close()
		secretW.Close()
		closePipes()
		return fmt.Errorf("VM %q: egress CA pipe: %w", w.name, err)
	}
	// tsnet via config (fd 6): always created (empty when the VM
	// does not route via a gateway) so fd numbering stays stable.
	viaR, viaW, err := os.Pipe()
	if err != nil {
		secretR.Close()
		secretW.Close()
		caR.Close()
		caW.Close()
		closePipes()
		return fmt.Errorf("VM %q: egress via pipe: %w", w.name, err)
	}
	var viaCfg *viaPipeConfig
	if needsVia(w.vm) {
		authKey, ok := resolveViaAuthKey(w.vm)
		if !ok {
			viaR.Close()
			viaW.Close()
			secretR.Close()
			secretW.Close()
			caR.Close()
			caW.Close()
			closePipes()
			return fmt.Errorf("VM %q: via: headscale requires TS_AUTHKEY (secret store or environment)", w.name)
		}
		controlURL := resolveViaControlURL(w.vm)
		if controlURL == "" {
			viaR.Close()
			viaW.Close()
			secretR.Close()
			secretW.Close()
			caR.Close()
			caW.Close()
			closePipes()
			return fmt.Errorf("VM %q: via: headscale requires a control URL (vpn.tailscale.login_server, TS_CONTROL_URL or TS_LOGIN_SERVER)", w.name)
		}
		viaCfg = &viaPipeConfig{ControlURL: controlURL, AuthKey: authKey}
	}
	sockPath := filepath.Join(dir, "net.sock")
	os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("VM %q: bind egress socket: %w", w.name, err)
	}
	uf, ok := ln.(*net.UnixListener)
	if !ok {
		ln.Close()
		return fmt.Errorf("VM %q: egress listener is not a Unix listener", w.name)
	}
	// The child inherits the fd; closing the parent copy must not
	// unlink the socket path QEMU connects to.
	uf.SetUnlinkOnClose(false)
	lf, err := uf.File()
	if err != nil {
		ln.Close()
		return fmt.Errorf("VM %q: egress listener fd: %w", w.name, err)
	}
	logFile, err := os.OpenFile(filepath.Join(dir, "broker.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		lf.Close()
		ln.Close()
		return fmt.Errorf("VM %q: egress broker log: %w", w.name, err)
	}
	exe, _ := os.Executable()
	cmd := exec.Command(exe, "egress-broker", dir)
	cmd.ExtraFiles = []*os.File{lf, secretR, caR, viaR, oauthR}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		lf.Close()
		secretR.Close()
		secretW.Close()
		caR.Close()
		caW.Close()
		oauthR.Close()
		oauthW.Close()
		closeVia(viaR, viaW)
		logFile.Close()
		ln.Close()
		return fmt.Errorf("VM %q: start egress broker: %w", w.name, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broker.pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		_ = cmd.Process.Kill()
		lf.Close()
		secretR.Close()
		secretW.Close()
		caR.Close()
		caW.Close()
		oauthR.Close()
		oauthW.Close()
		closeVia(viaR, viaW)
		logFile.Close()
		ln.Close()
		return fmt.Errorf("VM %q: write broker pid: %w", w.name, err)
	}
	lf.Close()
	logFile.Close()
	ln.Close()
	// Hand secrets + CA to the broker over the pipes, then close the
	// write ends so its reads see EOF. Pipes are written in a goroutine
	// so a full pipe buffer cannot block Start.
	go func() {
		defer secretW.Close()
		defer caW.Close()
		defer closeVia(nil, viaW)
		defer oauthW.Close()
		_ = egress.WriteSecretPipe(secretW, bindings)
		if ca != nil {
			_ = ca.WriteCAPipe(caW)
		}
		if viaCfg != nil {
			data, _ := json.Marshal(viaCfg)
			_, _ = viaW.Write(append(data, '\n'))
		}
		if len(oauthBindings) > 0 {
			data, _ := json.Marshal(oauthBindings)
			_, _ = oauthW.Write(append(data, '\n'))
		}
	}()
	secretR.Close()
	caR.Close()
	oauthR.Close()
	closeVia(viaR, nil)
	w.egressSock = sockPath
	return nil
}

// stageEgressCA appends the broker CA cert and a profile.d snippet to
// the hostfiles share (stateDir/files + manifest), so init installs
// them at boot without touching /etc ownership.
func stageEgressCA(w *startWork, ca *egress.VMCA) error {
	filesDir := filepath.Join(paths.VMStateDir(w.name), "files")
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return err
	}
	manifestPath := filepath.Join(filesDir, "manifest")
	next := 0
	if data, err := os.ReadFile(manifestPath); err == nil {
		next = strings.Count(string(data), "\n")
	}
	profile := "# microvm egress CA (P2 MITM)\n" +
		"export SSL_CERT_FILE=/run/microvm-ca-bundle.crt\n" +
		"export REQUESTS_CA_BUNDLE=/run/microvm-ca-bundle.crt\n" +
		"export CURL_CA_BUNDLE=/run/microvm-ca-bundle.crt\n" +
		"export GIT_SSL_CAINFO=/run/microvm-ca-bundle.crt\n" +
		"export NODE_EXTRA_CA_CERTS=/run/microvm-ca-bundle.crt\n"
	entries := []struct {
		guest string
		data  []byte
		mode  os.FileMode
	}{
		{"/etc/microvm/egress-ca.crt", ca.CertPEM(), 0o644},
		{"/etc/profile.d/microvm-egress-ca.sh", []byte(profile), 0o644},
	}
	var lines []string
	for _, e := range entries {
		staged := fmt.Sprintf("file%d", next)
		next++
		if err := stageFile(filesDir, staged, e.data, e.mode); err != nil {
			return err
		}
		lines = append(lines, fmt.Sprintf("%s|%s|%04o", staged, expandGuestPath(e.guest, w.vm.SSH.User), e.mode.Perm()))
	}
	f, err := os.OpenFile(manifestPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(strings.Join(lines, "\n") + "\n")
	return err
}

// startSSHAgentProxy spawns the detached filtered agent proxy. The
// host socket is forwarded into the guest over SSH agent forwarding
// (IdentityAgent + ForwardAgent in cmd_session); no 9p share, since
// Unix domain sockets do not work across the host/guest boundary.
func startSSHAgentProxy(w *startWork) error {
	if os.Getenv("SSH_AUTH_SOCK") == "" {
		return fmt.Errorf("VM %q: ssh_agent_keys set but SSH_AUTH_SOCK is not set on the host", w.name)
	}
	stateDir := paths.VMStateDir(w.name)
	agentDir := filepath.Join(stateDir, "ssh-agent")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return err
	}
	exe, _ := os.Executable()
	args := append([]string{"ssh-agent-proxy", stateDir}, w.vm.SSHAgentKeys...)
	cmd := exec.Command(exe, args...)
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("VM %q: start ssh-agent proxy: %w", w.name, err)
	}
	// Wait briefly for the socket to appear (forwarded over SSH).
	for i := 0; i < 50; i++ {
		if _, err := os.Stat(filepath.Join(agentDir, "agent.sock")); err == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func stagedCount(filesDir string) int {
	data, err := os.ReadFile(filepath.Join(filesDir, "manifest"))
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "\n")
}

// viaPipeConfig is the JSON handed to the broker on fd 6.
type viaPipeConfig struct {
	ControlURL string `json:"control_url,omitempty"`
	AuthKey    string `json:"auth_key"`
}

func needsVia(vm *config.VM) bool {
	if vm.Via != "" {
		return true
	}
	for _, r := range vm.EgressRoutes {
		if strings.HasPrefix(r.Via, "headscale:") {
			return true
		}
	}
	return false
}

// resolveViaControlURL finds the Headscale control URL for the broker's
// tsnet node. Egress VMs cannot carry vpn.tailscale (mutual exclusion
// with egress), so the VM's own login_server is only a fallback for
// merged defaults; the host environment is the primary source.
func resolveViaControlURL(vm *config.VM) string {
	if vm != nil && vm.Tailscale != nil && vm.Tailscale.LoginServer != "" {
		return vm.Tailscale.LoginServer
	}
	if v := os.Getenv("TS_CONTROL_URL"); v != "" {
		return v
	}
	return os.Getenv("TS_LOGIN_SERVER")
}

// resolveTsAuthkey resolves the guest-login Tailscale auth key for
// w in scope order: VM, group, global (secret store), then host
// env, then the deprecated config ts_authkey field. Empty when no
// source has one (the guest then logs in interactively).
func resolveTsAuthkey(w *startWork) string {
	var scopes []secrets.Scope
	if w.name != "" {
		scopes = append(scopes, secrets.Scope{Kind: "vm", Name: w.name})
	}
	if w.vm != nil && w.vm.Group != "" {
		scopes = append(scopes, secrets.Scope{Kind: "group", Name: w.vm.Group})
	}
	scopes = append(scopes, secrets.Scope{})
	if v, _, ok := secrets.Lookup("TS_AUTHKEY", scopes); ok && v != "" {
		return v
	}
	if v, ok := os.LookupEnv("TS_AUTHKEY"); ok && v != "" {
		return v
	}
	if w.vm != nil {
		return w.vm.TsAuthkey
	}
	return ""
}

func resolveViaAuthKey(vm *config.VM) (string, bool) {
	var scopes []secrets.Scope
	if vm.Name != "" {
		scopes = append(scopes, secrets.Scope{Kind: "vm", Name: vm.Name})
	}
	if vm.Group != "" {
		scopes = append(scopes, secrets.Scope{Kind: "group", Name: vm.Group})
	}
	scopes = append(scopes, secrets.Scope{})
	if v, _, ok := secrets.Lookup("TS_AUTHKEY", scopes); ok {
		return v, true
	}
	return os.LookupEnv("TS_AUTHKEY")
}

func viaFiles(r *os.File) []*os.File {
	if r == nil {
		return nil
	}
	return []*os.File{r}
}

func closeVia(r, w *os.File) {
	if r != nil {
		r.Close()
	}
	if w != nil {
		w.Close()
	}
}
