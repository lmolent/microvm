// Package virtiofs manages the virtiofsd daemon that serves a host directory
// to the guest over vhost-user-fs — the faster alternative to virtio-9p for
// the workspace share. virtiofsd runs rootless (as the invoking user), so the
// guest sees exactly the host user's files; after the boot-time UID remap the
// guest user owns them too.
//
// The daemon is a per-VM process (like qemu itself): started detached at VM
// start with its pid recorded in the VM state dir, killed at stop/rm. No
// system daemon, no sudo — consistent with microvm's no-daemon DNA.
package virtiofs

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// knownPaths are the usual virtiofsd locations across distros, probed when it
// is not on PATH.
var knownPaths = []string{
	"/usr/libexec/virtiofsd",
	"/usr/lib/virtiofsd",
	"/usr/libexec/virtiofsd/virtiofsd",
	"/usr/lib/virtiofsd/virtiofsd",
	"/usr/bin/virtiofsd",
	"/usr/local/bin/virtiofsd",
}

// Find returns the path to the virtiofsd binary, or "" when none exists.
func Find() string {
	if p, err := exec.LookPath("virtiofsd"); err == nil {
		return p
	}
	for _, p := range knownPaths {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0111 != 0 {
			return p
		}
	}
	return ""
}

// Start launches virtiofsd detached (new session, survives the CLI exiting),
// serving sharedDir at socketPath. The listening socket is created here and
// handed to virtiofsd via --fd: the daemon inherits an already-listening
// socket, so there is no bind/listen race and no probe connection (virtiofsd
// shuts down as soon as its single client disconnects — a dial test would kill
// it before qemu connects). Returns the daemon's pid. Daemon output goes to
// logPath (the VM state dir).
func Start(bin, sharedDir, socketPath, logPath string) (int, error) {
	_ = os.Remove(socketPath) // stale socket from a crashed daemon
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		return 0, fmt.Errorf("virtiofsd socket %s: %w", socketPath, err)
	}
	f, err := l.File() // dup of the listening fd for the child (fd 3)
	if err != nil {
		l.Close()
		os.Remove(socketPath)
		return 0, fmt.Errorf("virtiofsd socket fd: %w", err)
	}
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		f.Close()
		l.Close()
		os.Remove(socketPath)
		return 0, fmt.Errorf("virtiofsd log: %w", err)
	}
	defer lf.Close()

	cmd := exec.Command(bin, //nolint:gosec
		"--shared-dir", sharedDir,
		"--fd", "3", // ExtraFiles[0] lands on fd 3 in the child
	)
	cmd.ExtraFiles = []*os.File{f}
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		f.Close()
		l.Close()
		os.Remove(socketPath)
		return 0, fmt.Errorf("virtiofsd start: %w", err)
	}
	// The child holds its own dup of the listener; the parent's dup can go.
	// The listener itself must stay open: Go's UnixListener.Close() unlinks
	// the socket path, and qemu connects by path. The fd dies with the CLI
	// process (libvirt keeps its management-process listener the same way).
	f.Close()
	return cmd.Process.Pid, nil
}

// Stop kills the virtiofsd whose pid is recorded in pidFile and removes the
// file. Missing file / dead pid are not errors (best-effort cleanup).
func Stop(pidFile string) {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	var pid int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid); err != nil || pid <= 0 {
		os.Remove(pidFile)
		return
	}
	// Never signal a stale PID: after virtiofsd exits the PID can be
	// reused by an unrelated process.
	if cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil && strings.Contains(string(cmdline), "virtiofsd") {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Signal(syscall.SIGTERM)
		}
	}
	os.Remove(pidFile)
	sock := SocketPath(filepath.Dir(pidFile))
	os.Remove(sock)
	os.Remove(sock + ".pid") // virtiofsd's own pid sidecar
}

// PidFile is the conventional location of the daemon pid inside a VM state dir.
func PidFile(stateDir string) string {
	return filepath.Join(stateDir, "virtiofsd.pid")
}

// SocketPath is the conventional vhost-user socket location inside a VM state dir.
func SocketPath(stateDir string) string {
	return filepath.Join(stateDir, "virtiofsd.sock")
}
