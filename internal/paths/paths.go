// Package paths resolves the XDG base directories microvm uses. It is a leaf
// package (no microvm imports) so every package can reach the cache/state/config
// locations without depending on the config loader.
package paths

import (
	"os"
	"path/filepath"
	"strings"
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

// ValidName reports whether name is a single path segment that cannot
// escape its parent directory (no separators, no ".", "..", or leading "-").
func ValidName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.HasPrefix(name, "-") &&
		!strings.ContainsAny(name, "/\\\x00")
}

// safeSegment returns name unchanged when safe, else a fixed placeholder
// inside the parent dir — a last-resort defence so a hostile VM name
// ("..", "../../etc") can never make VMStateDir/BootstrapDir escape.
// Callers must validate names earlier (requireVM/validateName); this
// only guarantees no path traversal through the filesystem helpers.
func safeSegment(name string) string {
	if ValidName(name) {
		return name
	}
	return "_invalid"
}

// VMStateDir returns the per-VM runtime state directory.
func VMStateDir(name string) string { return filepath.Join(StateDir(), safeSegment(name)) }

// configHome is $XDG_CONFIG_HOME, falling back to ~/.config.
func configHome() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return xdg
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config")
}

// BootstrapDir holds ssh public keys for runtime injection into a VM,
// served read-only into the guest via 9p.
func BootstrapDir(name string) string {
	return filepath.Join(configHome(), "microvm", "bootstrap", safeSegment(name))
}

// MicrovmKeyPath is the host-private ed25519 keypair microvm manages for
// itself (id_ed25519 / id_ed25519.pub): one global key used by every VM
// that has no explicit ssh.keys configured. The private key never leaves
// the host; only the .pub is injected into guests at boot.
func MicrovmKeyPath() string {
	return filepath.Join(configHome(), "microvm", "id_ed25519")
}

// SSHConfigPath is the generated ssh_config included by ~/.ssh/config after
// `microvm ssh config-install`.
func SSHConfigPath() (string, error) {
	return filepath.Join(configHome(), "microvm", "ssh_config"), nil
}

// GlobalConfig is the global config file path
// ($XDG_CONFIG_HOME/microvm/config.yaml, default ~/.config/...).
func GlobalConfig() string {
	return filepath.Join(configHome(), "microvm", "config.yaml")
}

// SecretsDir holds host-side agent secrets (mode 0600): global
// ~/.config/microvm/secrets/<NAME>, plus VM-scoped secrets/vm/<name>/<NAME>
// and group-scoped secrets/group/<name>/<NAME>. Values never enter the
// guest except as session env for the variables the agent config asks for.
func SecretsDir() string {
	return filepath.Join(configHome(), "microvm", "secrets")
}
