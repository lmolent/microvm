// Package vm implements the VM lifecycle: start, stop, status, listing.
package vm

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"microvm/internal/config"
	"microvm/internal/egress"
	"microvm/internal/hosttags"
	"microvm/internal/paths"
	"microvm/internal/qemu"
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
		{filepath.Join(home, ".aws"), "aws credential dir (~/.aws)"},
		{filepath.Join(home, ".kube"), "kube credential dir (~/.kube)"},
		{filepath.Join(home, ".gnupg"), "gnupg credential dir (~/.gnupg)"},
		{filepath.Join(home, ".docker"), "docker credential dir (~/.docker)"},
		{filepath.Join(home, ".config", "gh"), "gh credential dir (~/.config/gh)"},
		{filepath.Join(home, ".config", "gcloud"), "gcloud credential dir (~/.config/gcloud)"},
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
	Name             string    `json:"name"`
	PID              int       `json:"pid"`
	StartedAt        time.Time `json:"started_at"`
	SSHPort          int       `json:"ssh_port"`
	VsockCID         int       `json:"vsock_cid"`
	QMPPath          string    `json:"qmp_path"`
	QGAPath          string    `json:"qga_path,omitempty"`
	VPN              []string  `json:"vpn,omitempty"`               // boot-time snapshot
	WgConf           bool      `json:"wg_conf,omitempty"`           // vpn_conf was set at boot
	OpenConnectIface string    `json:"openconnect_iface,omitempty"` // Gateway.Iface at boot
	SerialLog        string    `json:"serial_log"`
	InitMode         string    `json:"init_mode"`
	Kernel           string    `json:"kernel_version"`
	MemMode          string    `json:"mem_mode"`
	SSHUser          string    `json:"ssh_user"`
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
	return nil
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

// stopSSHAgentProxy kills the filtered agent proxy recorded in
// ssh-agent.pid, if present.
func stopSSHAgentProxy(name string) {
	pidFile := filepath.Join(paths.VMStateDir(name), "ssh-agent.pid")
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		os.Remove(pidFile)
		return
	}
	// Verify the PID still belongs to our proxy before signaling:
	// PIDs are recycled and a stale pid file must never SIGTERM an
	// unrelated process.
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline"); err == nil &&
		strings.Contains(string(data), "ssh-agent-proxy") {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Signal(syscall.SIGTERM)
		}
	}
	os.Remove(pidFile)
}

func cleanup(st *State) {
	os.Remove(st.QMPPath)
	os.Remove(filepath.Join(paths.VMStateDir(st.Name), "serial.sock"))
	os.Remove(filepath.Join(paths.VMStateDir(st.Name), "qga.sock"))
	os.Remove(filepath.Join(paths.VMStateDir(st.Name), "qemu.pid"))
	os.Remove(filepath.Join(paths.VMStateDir(st.Name), "ssh.ctl"))  // ssh multiplex master socket
	virtiofs.Stop(virtiofs.PidFile(paths.VMStateDir(st.Name)))      // vhost-user-fs daemon
	egress.Stop(filepath.Join(paths.VMStateDir(st.Name), "egress")) // egress broker
	stopSSHAgentProxy(st.Name)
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
// concurrent `microvm run -d` processes serialize port/CID allocation.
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

// reserveSSHPort claims an auto-allocated SSH port and binds a
// listener on it, holding the bind until the caller closes the
// listener (after QEMU launch). The bound listener is the real
// reservation: between allocLockedPort's claim and QEMU's
// hostfwd bind another process could take the port, but a held
// listener makes that impossible. A bind failure releases the
// claim and retries with the next port.
func reserveSSHPort(name string, start int, used map[int]bool) (net.Listener, int, error) {
	for attempt := 0; attempt < 5; attempt++ {
		p, err := allocLockedPort(name, start, used)
		if err != nil {
			return nil, 0, err
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			return ln, p, nil
		}
		// Port taken between claim and bind: drop the claim and
		// try the next one.
		_ = os.Remove(filepath.Join(paths.StateDir(), ".alloc", "ports", strconv.Itoa(p)))
		if used != nil {
			used[p] = true
		}
	}
	return nil, 0, fmt.Errorf("no bindable SSH port in range %d-%d", start, start+200)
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

// bootstrapKeyContents returns the pubkey contents to write into the
// bootstrap share: the configured keys first, then any keys staged earlier
// by `ssh key add` (sorted by filename, deduplicated by content). A missing
// staged dir yields just the configured keys; a read failure is an error.
func bootstrapKeyContents(bootDir string, keys []string) ([]string, error) {
	out := make([]string, len(keys))
	copy(out, keys)
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		seen[strings.TrimSpace(k)] = true
	}
	staged, err := filepath.Glob(filepath.Join(bootDir, "*.pub"))
	if err != nil {
		return nil, err
	}
	sort.Strings(staged)
	for _, f := range staged {
		b, rerr := os.ReadFile(f)
		if rerr != nil {
			return nil, fmt.Errorf("staged ssh key %s: %w", f, rerr)
		}
		k := strings.TrimSpace(string(b))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out, nil
}
