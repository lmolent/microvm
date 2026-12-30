// Package secrets is the host-side secret store: values live in the OS
// keyring (Secret Service) when a session bus is available, falling back
// to 0600 files under ~/.config/microvm/secrets/ on headless systems.
// Reads try the keyring first, then the file store, so pre-keyring file
// secrets keep working.
//
// Scopes, most specific first:
//
//	global: secrets/<NAME> (keyring username "global:<NAME>")
//	vm:     secrets/vm/<vm-name>/<NAME> ("vm:<vm-name>:<NAME>")
//	group:  secrets/group/<group-name>/<NAME> ("group:<name>:<NAME>")
//
// Lookup tries the scopes in the order given by the caller.
package secrets

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"microvm/internal/paths"
)

// Scope selects a secret namespace: global (Kind ""), a single VM, or a
// VM group.
type Scope struct {
	Kind string // "", "vm", or "group"
	Name string // vm/group name ("" for global)
}

// Label renders the scope as used in listings and keyring usernames.
func (s Scope) Label() string {
	if s.Kind == "" {
		return "global"
	}
	return s.Kind + ":" + s.Name
}

func validSegment(kind, v string) error {
	if v == "" || strings.ContainsAny(v, "/\\") || v == "." || v == ".." {
		return fmt.Errorf("invalid %s %q", kind, v)
	}
	return nil
}

// ParseScope validates --vm/--group style selectors into a Scope.
func ParseScope(vm, group string) (Scope, error) {
	switch {
	case vm != "" && group != "":
		return Scope{}, fmt.Errorf("--vm and --group are mutually exclusive")
	case vm != "":
		if err := validSegment("vm name", vm); err != nil {
			return Scope{}, err
		}
		return Scope{Kind: "vm", Name: vm}, nil
	case group != "":
		if err := validSegment("group name", group); err != nil {
			return Scope{}, err
		}
		return Scope{Kind: "group", Name: group}, nil
	default:
		return Scope{}, nil
	}
}

func pathFor(sc Scope, name string) (string, error) {
	if err := validSegment("secret name", name); err != nil {
		return "", err
	}
	if sc.Kind != "" {
		if err := validSegment(sc.Kind+" name", sc.Name); err != nil {
			return "", err
		}
		return filepath.Join(paths.SecretsDir(), sc.Kind, sc.Name, name), nil
	}
	return filepath.Join(paths.SecretsDir(), name), nil
}

// Set stores value in the OS keyring, falling back to a 0600 file when
// the keyring is unavailable.
func Set(sc Scope, name, value string) error {
	p, err := pathFor(sc, name)
	if err != nil {
		return err
	}
	value = strings.TrimRight(value, "\n")
	if stored, _ := keyringSet(sc, name, value); stored {
		// Drop any stale file copy from an earlier fallback, so it
		// cannot resurface if the keyring later becomes unavailable.
		_ = os.Remove(p)
		return nil
	}
	// No keyring (headless) or keyring write failed: fall back to the
	// file store. Remove a stale keyring entry first — reads prefer
	// the keyring, so an old keyring value would shadow the new file
	// value written below.
	_, _ = keyringDelete(sc, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(value), 0o600)
}

// Get returns the secret for (sc, name), trying the keyring first.
func Get(sc Scope, name string) (string, bool) {
	if v, ok := keyringGet(sc, name); ok {
		return v, true
	}
	p, err := pathFor(sc, name)
	if err != nil {
		return "", false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	return strings.TrimRight(string(b), "\n"), true
}

// Delete removes a secret from the keyring and/or the file store.
func Delete(sc Scope, name string) error {
	removed, _ := keyringDelete(sc, name)
	p, err := pathFor(sc, name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	} else if err != nil && os.IsNotExist(err) && !removed {
		return fmt.Errorf("secret %q not found (%s)", name, sc.Label())
	}
	return nil
}

// Lookup returns the first hit across scopes, in order.
func Lookup(name string, scopes []Scope) (string, Scope, bool) {
	for _, sc := range scopes {
		if v, ok := Get(sc, name); ok {
			return v, sc, true
		}
	}
	return "", Scope{}, false
}

// List returns "scope NAME" entries for every stored secret, sorted.
func List() ([]string, error) {
	var out []string
	addDir := func(dir string, sc Scope) error {
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !e.IsDir() {
				out = append(out, sc.Label()+" "+e.Name())
			}
		}
		return nil
	}
	if err := addDir(paths.SecretsDir(), Scope{}); err != nil {
		return nil, err
	}
	for _, kind := range []string{"vm", "group"} {
		parents, err := os.ReadDir(filepath.Join(paths.SecretsDir(), kind))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, p := range parents {
			if p.IsDir() {
				if err := addDir(filepath.Join(paths.SecretsDir(), kind, p.Name()), Scope{Kind: kind, Name: p.Name()}); err != nil {
					return nil, err
				}
			}
		}
	}
	if entries, ok := keyringList(); ok {
		seen := map[string]bool{}
		for _, e := range out {
			seen[e] = true
		}
		for _, e := range entries {
			if !seen[e] {
				out = append(out, e)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}
