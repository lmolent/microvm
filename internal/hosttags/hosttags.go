// Package hosttags creates visible GNOME-shell launcher entries for a VM's
// apps, so the user can start them by clicking — the intended workflow on
// this desktop: each configured app becomes an entry in the user's
// applications directory whose wrapper boots the VM (if needed) and then
// runs `microvm gui <vm> -- <app>`.
//
// It also handles host window identity: a window forwarded via waypipe
// reaches mutter as an anonymous surface known only by WM_CLASS (the guest
// app's app id), so a .desktop entry whose StartupWMClass matches is what
// lets the shell attribute it — including the Icon resolution below. With a
// window_color configured, each icon is stamped with a corner dot in the VM's
// color (Qubes-style cue), written as size variants under the user icon theme
// when ImageMagick is available.
//
// Everything is generated strictly under the user's XDG data directories
// (never root, never system paths): launchers in <XDG_DATA_HOME>/applications,
// wrapper scripts in <XDG_DATA_HOME>/microvm/bin, stamped icons under
// <XDG_DATA_HOME>/icons/hicolor/<size>/apps. Assets are content-diffed before
// writing (caches refresh only on real change), entries whose apps were
// removed from the config are pruned — strictly within the VM's
// microvm namespace — and every failure (missing icon, missing ImageMagick,
// read-only home) degrades to a warning so launcher generation never fails
// VM start.
package hosttags

import (
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"microvm/internal/config"
)

// launcherPrefix namespaces everything generated under the user data home;
// matching, pruning and cleaning only ever act inside this VM's namespace.
const launcherPrefix = "microvm-"

// Sync creates the visible launcher entries (plus color-stamped icons) for
// one VM's configured apps. vmName identifies the VM namespace, color is the
// resolved window color ("" skips stamping), group toggles the Qubes-style
// app-grid folder that collects the VM's launchers, apps come from the merged
// config, projectDir is the directory of the project config defining the VM (""
// when the VM comes from the global config — launchers then need no cd), and
// warn receives non-fatal diagnostics. It never aborts — VM start must not fail
// because of missing desktop tools or unknown icons. It runs synchronously:
// the CLI may exit right after start returns, so a backgrounded sync would be
// killed mid-write.
func Sync(vmName, color string, group bool, apps []config.AppSpec, exePath, projectDir string, warn func(string, ...any)) {
	// Best-effort by contract: a panic anywhere in launcher/icon/folder
	// generation must never take down VM start. Sync runs in a goroutine
	// alongside boot, where an unrecovered panic would crash the whole
	// process — so recover and degrade to a warning.
	defer func() {
		if r := recover(); r != nil {
			warn("hosttags: VM %q: launcher sync panicked (ignored): %v", vmName, r)
		}
	}()
	if vmName == "" || len(apps) == 0 {
		return
	}
	dataHome, err := userDataHome()
	if err != nil {
		warn("hosttags: VM %q: skipping launchers: %v", vmName, err)
		return
	}

	vmPrefix := namespace(vmName)
	desk := filepath.Join(dataHome, "applications")
	bin := filepath.Join(dataHome, "microvm", "bin")
	iconBase := filepath.Join(dataHome, "icons", "hicolor")

	magick, magickErr := exec.LookPath("magick")
	if magickErr != nil && color != "" {
		if alt, e2 := exec.LookPath("convert"); e2 == nil {
			magick = alt
		} else {
			warn("hosttags: VM %q: ImageMagick not found — install it for color dots", vmName)
		}
	}

	wanted := make(map[string]bool, len(apps))
	var appIDs []string
	changed := false
	for _, app := range apps {
		name := strings.TrimSpace(app.Name)
		if name == "" {
			warn("hosttags: VM %q: apps entry without name skipped", vmName)
			continue
		}
		base := baseName(name)
		id := assetID(vmName, base)
		wanted[id] = true
		appIDs = append(appIDs, id)

		// resolve the icon name: explicit `icon:` wins, else probe installed
		// host .desktop files launched via the same binary name.
		icon := strings.TrimSpace(app.Icon)
		if icon == "" {
			icon, _ = findHostIcon(dataHome, name, base)
			if icon == "" {
				warn("hosttags: VM %q: no host icon matched %q — generic launcher icon", vmName, base)
			}
		}

		// optional color dot stamp; the stamped file becomes its own icon
		if color != "" && magick != "" && icon != "" {
			stamped, ok, wrote := stampIcon(color, icon, id, dataHome, magick, iconBase, warn)
			if ok {
				icon = stamped
				if wrote {
					changed = true
				}
			}
		}

		// wrapper script: ensure the VM is up, then exec microvm gui
		w := wrapperScript(exePath, vmName, name, projectDir)
		wrote, werr := writeFile(bin, id+".sh", []byte(w), 0o755)
		if werr != nil {
			warn("hosttags: VM %q: writing wrapper %s.sh: %v", vmName, id, werr)
		} else if wrote {
			changed = true
		}

		// visible launcher entry
		e, lerr := launcherEntry(wrapperPath(bin, id), vmName, name, icon, app)
		if lerr != nil {
			warn("hosttags: VM %q: %v", vmName, lerr)
			continue
		}
		wrote, werr = writeFile(desk, id+".desktop", []byte(e), 0o644)
		if werr != nil {
			warn("hosttags: VM %q: writing launcher %s.desktop: %v", vmName, id, werr)
		} else if wrote {
			changed = true
		}
	}

	// Qubes-style grouping: collect this VM's launchers into their own
	// app-grid folder (namespaced, reversible, best-effort).
	syncAppFolder(vmName, color, appIDs, group, warn)

	// stale cleanup inside this VM's namespace (apps removed/renamed)
	removed, perr := prune(vmPrefix, [][2]string{{"desktop", desk}, {"script", bin}}, wanted)
	if perr != nil {
		warn("hosttags: VM %q: pruning: %v", vmName, perr)
	}
	if removed {
		changed = true
	}
	if rm, perr := pruneIcons(namespace(vmName), iconBase, wanted); perr != nil {
		warn("hosttags: VM %q: pruning icon stamps: %v", vmName, perr)
	} else if rm {
		changed = true
	}

	if changed {
		_ = exec.Command("update-desktop-database", desk).Run()
		if err := exec.Command("gtk-update-icon-cache", "-f", "-t", iconBase).Run(); err != nil {
			// icon cache absent in an older theme dir — cosmetic only
			_ = err
		}
	}
}

// Clean removes every host asset (launcher entry, wrapper script, stamped icon)
// in the VM's namespace. Used by `microvm rm` so a removed VM leaves nothing
// behind on the host desktop. Best-effort: never fails the caller.
func Clean(vmName string, warn func(string, ...any)) {
	if vmName == "" {
		return
	}
	dataHome, err := userDataHome()
	if err != nil {
		return
	}
	vmPrefix := namespace(vmName)
	desk := filepath.Join(dataHome, "applications")
	bin := filepath.Join(dataHome, "microvm", "bin")
	iconBase := filepath.Join(dataHome, "icons", "hicolor")
	empty := map[string]bool{}
	removed, _ := prune(vmPrefix, [][2]string{{"desktop", desk}, {"script", bin}}, empty)
	if rm, _ := pruneIcons(vmPrefix, iconBase, empty); rm {
		removed = true
	}
	if removed {
		_ = exec.Command("update-desktop-database", desk).Run()
		_ = exec.Command("gtk-update-icon-cache", "-f", "-t", iconBase).Run()
	}
}

// launcherEntry renders the visible .desktop content. StartupWMClass carries
// the host window identity so the shell attributes forwarded windows to it.
func launcherEntry(wrapper, vmName, name, icon string, app config.AppSpec) (string, error) {
	// .desktop values are written verbatim on single lines; a newline
	// (or other control char) in name/icon/WM class would inject new
	// keys or a Desktop Action with an attacker Exec.
	for _, v := range []string{name, icon, app.WMClass} {
		for _, r := range v {
			if r <= ' ' || r == 0x7f {
				return "", fmt.Errorf("hosttags: VM %q: app %q has a control character in name/icon/wm_class", vmName, app.Name)
			}
		}
	}
	wm := strings.TrimSpace(app.WMClass)
	if wm == "" {
		wm = strings.TrimSpace(app.Name)
	}
	lines := []string{
		"[Desktop Entry]",
		"Version=1.5",
		"Type=Application",
		fmt.Sprintf("Name=%s (VM)", name),
		"Terminal=false",
		"Exec=" + quote(wrapper),
	}
	if icon != "" {
		lines = append(lines, "Icon="+icon)
	}
	if wm != "" {
		lines = append(lines, "StartupWMClass="+wm)
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// namespace maps a VM name to its owned asset namespace. The hash suffix
// is always included: normalization (lowercase, _ → -) is lossy, so a
// plain prefix (microvm-foo) would also match the hashed namespace of a
// case/underscore variant (microvm-foo-<hash>) and pruning one VM would
// delete the other's launchers.
func namespace(vmName string) string {
	n := strings.ToLower(strings.ReplaceAll(vmName, "_", "-"))
	h := fnv.New32a()
	_, _ = h.Write([]byte(vmName))
	return fmt.Sprintf("%s%s-%06x", launcherPrefix, n, h.Sum32())
}

// assetID is the stable asset name for one app under its VM namespace.
func assetID(vmName, bin string) string {
	return namespace(vmName) + "-" + binName(bin)
}

// baseName / binName reduce a configured app to its binary basename.
func baseName(s string) string {
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// binName makes the basename usable in filenames: lowercase, everything
// outside [a-z0-9-] collapsed to a dash.
func binName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// wrapperScript returns the executable script behind each launcher entry:
// cd into the project config directory (so `microvm` resolves the VM's SSH
// keys from there — launchers run from an arbitrary cwd, e.g. $HOME when
// clicked in the grid), boot the VM when it is not running yet (quietly),
// then exec microvm gui.
func wrapperScript(exePath, vmName, name, projectDir string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# Generated by microvm — do not edit.\n")
	if projectDir != "" {
		fmt.Fprintf(&b, "cd %s 2>/dev/null || true\n", shQuote(projectDir))
	}
	fmt.Fprintf(&b, "%s run -d --name %s >/dev/null 2>&1 || true\n", shQuote(exePath), shQuote(vmName))
	fmt.Fprintf(&b, "exec %s gui %s -- %s\n", shQuote(exePath), shQuote(vmName), shQuote(name))
	return b.String()
}

// shQuote single-quotes s for safe inclusion in a POSIX shell command.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// writeFile writes path only when the content changed, returning whether it
// wrote. This is what keeps host caches quiet across unchanged starts.
func writeFile(dir, name string, data []byte, perm os.FileMode) (bool, error) {
	full := filepath.Join(dir, name)
	if old, err := os.ReadFile(full); err == nil && string(old) == string(data) {
		return false, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(full, data, perm); err != nil {
		return false, err
	}
	return true, nil
}

// userDataHome honors XDG_DATA_HOME with a ~/.local/share fallback.
func userDataHome() (string, error) {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return d, nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".local", "share"), nil
}
