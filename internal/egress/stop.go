package egress

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Stop kills the broker recorded in <dir>/broker.pid (same pattern as
// virtiofs.Stop) and removes the pid file. No-op when absent.
func Stop(dir string) {
	pidFile := filepath.Join(dir, "broker.pid")
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		os.Remove(pidFile)
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Signal(syscall.SIGTERM)
	}
	os.Remove(pidFile)
}
