// Package sshkey owns microvm's own global SSH keypair: one ed25519 key
// generated once, host-side only, used as the default identity for every VM
// without explicitly configured ssh keys. The private key never enters a
// guest; only the .pub is injected into the guest's authorized_keys at boot.
package sshkey

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"microvm/internal/paths"
)

// Ensure returns the global keypair paths, generating the pair on first use.
// Idempotent: an existing private key is never regenerated. A missing .pub
// is restored from the private key (ssh-keygen -y). Failures (including a
// missing ssh-keygen) are propagated — callers fail closed rather than
// falling back to the user's own keys.
func Ensure() (priv, pub string, err error) {
	priv = paths.MicrovmKeyPath()
	pub = priv + ".pub"
	if err := os.MkdirAll(filepath.Dir(priv), 0o700); err != nil {
		return "", "", fmt.Errorf("microvm ssh key dir: %w", err)
	}
	_, privErr := os.Stat(priv)
	if privErr != nil {
		if !os.IsNotExist(privErr) {
			return "", "", fmt.Errorf("microvm ssh key %s: %w", priv, privErr)
		}
		out, err := exec.Command("ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-f", priv).CombinedOutput()
		if err != nil {
			return "", "", fmt.Errorf("ssh-keygen generate %s: %w (%s)", priv, err, strings.TrimSpace(string(out)))
		}
	}
	if err := os.Chmod(priv, 0o600); err != nil {
		return "", "", fmt.Errorf("chmod %s: %w", priv, err)
	}
	if _, err := os.Stat(pub); err != nil {
		if !os.IsNotExist(err) {
			return "", "", fmt.Errorf("microvm ssh key %s: %w", pub, err)
		}
		out, err := exec.Command("ssh-keygen", "-y", "-f", priv).Output()
		if err != nil {
			return "", "", fmt.Errorf("ssh-keygen derive %s: %w", pub, err)
		}
		if err := os.WriteFile(pub, out, 0o644); err != nil {
			return "", "", fmt.Errorf("write %s: %w", pub, err)
		}
	}
	return priv, pub, nil
}

// EffectiveKeys returns the pubkey refs to inject into a guest: the
// configured keys when there are any, otherwise microvm's own global key
// plus the user's ~/.ssh/*.pub keys (sorted, so the order is stable).
func EffectiveKeys(keys []string) []string {
	if len(keys) == 0 {
		return append([]string{paths.MicrovmKeyPath() + ".pub"}, UserPubKeys()...)
	}
	return keys
}

// UserPubKeys returns the user's ~/.ssh/*.pub paths, sorted. A missing or
// unreadable ~/.ssh yields no keys (the global key still applies).
func UserPubKeys() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	sshDir := filepath.Join(home, ".ssh")
	entries, err := os.ReadDir(sshDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, en := range entries {
		if strings.HasSuffix(en.Name(), ".pub") {
			out = append(out, filepath.Join(sshDir, en.Name()))
		}
	}
	sort.Strings(out)
	return out
}

// Identities maps pubkey refs to the private key paths an ssh client should
// offer (".pub" stripped). Non-".pub" entries (inline key material) are not
// file identities and are dropped.
func Identities(pubKeys []string) []string {
	var out []string
	for _, k := range pubKeys {
		if strings.HasSuffix(k, ".pub") {
			out = append(out, strings.TrimSuffix(k, ".pub"))
		}
	}
	return out
}


