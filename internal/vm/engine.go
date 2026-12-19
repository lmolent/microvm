// Package vm implements the VM lifecycle: start, stop, status, listing.
package vm

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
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
)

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

// Running reports whether the VM's qemu process is alive.
func (s *State) Running() bool {
	if s == nil || s.PID == 0 {
		return false
	}
	p, err := os.FindProcess(s.PID)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}

// StartOptions tune a start.
type StartOptions struct {
	Time bool // print boot timing
}

// Start boots (or rebuilds+boots) a named VM.
func (e *Engine) Start(name string, opt StartOptions) (*State, error) {
	logf := e.Logf
	vm, err := e.Loaded.Merge(name)
	if err != nil {
		return nil, err
	}
	if st := LoadState(name); st.Running() {
		return nil, fmt.Errorf("VM %q already running (pid %d) — stop it first or use another name", name, st.PID)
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
	kernelPath, err := kernel.Ensure(vm.Kernel.Version, extraFrag, vm.GUI, vm.Kernel.URL, logf)
	if err != nil {
		return nil, err
	}

	// image (found in cache or downloaded; never built here)
	keys, err := sshKeyContents(vm.SSH.Keys)
	if err != nil {
		return nil, err
	}
	built, err := image.Ensure(image.Spec{
		Template: vm.Template,
		VPN:      vm.VPN,
		SSHUser:  vm.SSH.User,
		HostUID:  os.Getuid(),
		ImageURL: vm.ImageURL,
		GUI:      vm.GUI,
		Logf:     logf,
	})
	if err != nil {
		return nil, err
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
	if sshPort != 0 {
		if !portFree(sshPort) {
			return nil, fmt.Errorf("VM %q: ssh port %d already in use on host", name, sshPort)
		}
		forwards = append(forwards, qemu.PortForward{Proto: "tcp", Host: sshPort, Guest: 22})
	} else {
		p, err := allocPort(2200, usedPorts)
		if err != nil {
			return nil, err
		}
		sshPort = p
		forwards = append(forwards, qemu.PortForward{Proto: "tcp", Host: p, Guest: 22})
	}

	// shares
	var shares []qemu.Share
	if vm.Shared != "" {
		if fi, err := os.Stat(vm.Shared); err != nil || !fi.IsDir() {
			if err := os.MkdirAll(vm.Shared, 0o755); err != nil {
				return nil, fmt.Errorf("shared dir %s: %w", vm.Shared, err)
			}
		}
		shares = append(shares, qemu.Share{HostPath: vm.Shared, Tag: "hostshare"})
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

	// kernel cmdline
	// loglevel=4: print emerg..err to the console but suppress the info/notice
	// bulk (~15KB) that dominates serial output during boot. init still echoes
	// MICROVM_READY; panics always print. raid autodetect is off via
	// CONFIG_MD_AUTODETECT=n.
	appendCmd := "console=ttyS0 rw root=/dev/vda panic=-1 loglevel=4"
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

	// machine fallback: microvm machine may be missing on old QEMU builds
	machine := vm.Machine
	if machine == "microvm" && !qemu.SupportedMachine("microvm") {
		logf("warning: QEMU has no 'microvm' machine type; falling back to q35")
		machine = "q35"
	}

	// GUI profile: vsock guest CID (waypipe display transport). CIDs must be
	// unique among running VMs; 0/1/2 are reserved (hypervisor/local/host).
	vsockCID := 0
	if vm.GUI {
		cid, err := allocVsockCID()
		if err != nil {
			return nil, err
		}
		vsockCID = cid
	}

	launch := qemu.Launch{
		Name:         "microvm-" + name,
		Kernel:       kernelPath,
		Append:       appendCmd,
		Machine:      machine,
		CPUs:         vm.CPUs,
		Mem:          vm.Mem,
		MaxMem:       vm.MaxMem,
		MemMode:      vm.MemMode,
		Disk:         built.DiskImg,
		Forwards:     forwards,
		Shares:       shares,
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
				logf(f, a...)
			})
		}()
		defer assets.Wait()
	}

	st := &State{
		Name:      name,
		PID:       -1, // real pid discovered below via qemu -pidfile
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
		st.PID = findQEMUPID("microvm-" + name) // fallback
	}
	saveState(st) //nolint:errcheck

	// QEMU creates its unix sockets world-accessible; tighten to owner-only
	// (qmp.sock allows poweroff/injection, serial.sock gives a guest shell).
	os.Chmod(qmpPath, 0o600)           //nolint:errcheck
	os.Chmod(launch.SerialSock, 0o600) //nolint:errcheck

	if opt.Time {
		logf("boot: QMP ready in %v", time.Since(t0).Round(time.Millisecond))
	}
	return st, nil
}

// Stop powers the VM down (graceful, then signals, then kill).
func (e *Engine) Stop(name string) error {
	st := LoadState(name)
	if st == nil {
		return fmt.Errorf("VM %q: no such VM (unknown or never started)", name)
	}
	if !st.Running() {
		cleanup(st)
		return fmt.Errorf("VM %q: not running (cleaned up state)", name)
	}
	if err := qemu.Powerdown(st.QMPPath); err != nil {
		e.Logf("QMP powerdown failed (%v) — signaling", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !st.Running() {
			cleanup(st)
			return nil
		}
		time.Sleep(200 * time.Millisecond)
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
	cleanup(st)
	if st.Running() {
		return fmt.Errorf("VM %q could not be stopped (pid %d)", name, st.PID)
	}
	return nil
}

func cleanup(st *State) {
	os.Remove(st.QMPPath)
	os.Remove(filepath.Join(paths.VMStateDir(st.Name), "serial.sock"))
	os.Remove(filepath.Join(paths.VMStateDir(st.Name), "qemu.pid"))
	os.Remove(StatePath(st.Name))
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

// allocVsockCID picks a vsock guest CID not used by any other running VM.
// CIDs 0-2 are reserved (hypervisor, local, host); guests start at 3.
func allocVsockCID() (int, error) {
	used := map[int]bool{}
	entries, err := os.ReadDir(paths.StateDir())
	if err == nil {
		for _, ent := range entries {
			if st := LoadState(ent.Name()); st.Running() && st.VsockCID > 0 {
				used[st.VsockCID] = true
			}
		}
	}
	for cid := 3; cid < 3+200; cid++ {
		if !used[cid] {
			return cid, nil
		}
	}
	return 0, fmt.Errorf("no free vsock CID in range 3-%d", 3+200)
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
		if err != nil || !strings.Contains(string(cmdline), "qemu-system") {
			continue
		}
		for _, tok := range strings.Split(string(cmdline), "\x00") {
			if tok == instName {
				return pid
			}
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
