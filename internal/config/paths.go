package config

import (
	"os"
	"path/filepath"
)

// CacheDir is the shared build cache: kernels, rootfs images. ~/.cache/microvm
func CacheDir() string {
	base := os.Getenv("XDG_CACHE_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".cache")
	}
	return filepath.Join(base, "microvm")
}

// StateDir is the per-VM runtime state: ~/.local/state/microvm
func StateDir() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "microvm")
}

// VMStateDir returns the per-VM runtime state directory.
func VMStateDir(name string) string { return filepath.Join(StateDir(), name) }

// BootstrapDir holds ssh public keys for runtime injection into a VM,
// served read-only into the guest via 9p.
func BootstrapDir(name string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "microvm", "bootstrap", name)
}

// SSHConfigPath is the generated ssh_config included by ~/.ssh/config after
// `microvm ssh config-install`.
func SSHConfigPath() (string, error) {
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		home, _ := os.UserHomeDir()
		xdg = filepath.Join(home, ".config")
	}
	return filepath.Join(xdg, "microvm", "ssh_config"), nil
}
