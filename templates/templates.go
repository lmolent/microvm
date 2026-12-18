// Package templates provides guest image templates: Containerfiles that
// define the base image (and any pre-provisioning customization) for a
// microvm guest rootfs.
//
// Lookup order for a template name:
//
//  1. user dir   ~/.local/share/microvm/templates/Containerfile.<name>
//  2. system dir /usr/share/microvm/templates/Containerfile.<name>
//  3. embedded   the Containerfile.<name> shipped with this binary
//
// A user template with the same name overrides the system/embedded one.
package templates

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

//go:embed Containerfile.*
var embedded embed.FS

// SystemDir is the system-wide template directory.
const SystemDir = "/usr/share/microvm/templates"

// UserDir is the per-user template directory (XDG_DATA_HOME aware).
func UserDir() string {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "microvm", "templates")
}

var nameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// ValidateName rejects template names that are not safe file names.
func ValidateName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid template name %q (letters, digits, . _ -)", name)
	}
	return nil
}

// Resolve returns the Containerfile contents for a template name and the
// directory it came from ("embedded" for the built-in one).
func Resolve(name string) (content, source string, err error) {
	if err := ValidateName(name); err != nil {
		return "", "", err
	}
	file := "Containerfile." + name
	for _, dir := range []string{UserDir(), SystemDir} {
		b, err := os.ReadFile(filepath.Join(dir, file))
		if err == nil {
			return string(b), dir, nil
		}
	}
	b, err := embedded.ReadFile(file)
	if err != nil {
		return "", "", fmt.Errorf("unknown template %q (available: %s)", name, strings.Join(Names(), ", "))
	}
	return string(b), "embedded", nil
}

// Names lists all known template names (union of user, system and embedded).
func Names() []string {
	seen := map[string]bool{}
	var out []string
	add := func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			n, ok := strings.CutPrefix(e.Name(), "Containerfile.")
			if ok && n != "" && !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	add(UserDir())
	add(SystemDir)
	if entries, err := embedded.ReadDir("."); err == nil {
		for _, e := range entries {
			if n, ok := strings.CutPrefix(e.Name(), "Containerfile."); ok && n != "" && !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	sort.Strings(out)
	return out
}
