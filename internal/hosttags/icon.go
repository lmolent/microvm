package hosttags

import (
	"os"
	"path/filepath"
	"strings"
)

// iconSearchExts are the file formats probed when turning an icon name into a
// stamped icon: rasterize the first one that exists under the user icon theme.
var iconSearchExts = []string{"svg", "png", "xpm", "ico"}

// sizeSearch lists icon theme sizes from largest to smallest — probing the
// biggest available raster source first keeps down-scaling sharp. The final
// "scalable" entry catches vector-only sources last.
var sizeSearch = []string{
	"256x256", "128x128", "96x96", "72x72", "64x64", "48x48",
	"40x40", "36x36", "32x32", "24x24", "22x22", "16x16", "scalable",
}

// findHostIcon returns the name of the icon installed host .desktop files use
// for this binary: the user's applications directory first (a local install
// shadows the system one, matching XDG ordering), then system directories.
// Match is case-insensitive on the binary's own basename; generated
// microvm entries never participate.
func findHostIcon(dataHome, appName, bin string) (icon string, found bool) {
	want := strings.ToLower(bin)
	if want == "" {
		return "", false
	}
	appDirs := [][2]string{
		{filepath.Join(dataHome, "applications"), ""},
		{"/usr/share/applications", ""},
		{"/usr/local/share/applications", ""},
	}
	for _, pair := range appDirs {
		dir := pair[0]
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue // absent or unreadable dir simply contributes nothing
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".desktop") || strings.HasPrefix(e.Name(), launcherPrefix) {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			if entryLaunches(string(data), want) {
				// return whichever icon this entry names (may be empty if
				// none — caller then warns about a generic icon)
				if ico := desktopIconValue(string(data)); ico != "" {
					return ico, true
				}
				return "", true
			}
		}
	}
	return "", false
}

// entryLaunches reports whether a desktop file's Exec lines launch the given
// binary (basename comparison, ignoring env wrappers and field codes).
func entryLaunches(data, want string) bool {
	for _, line := range strings.Split(data, "\n") {
		rest, ok := cutPrefixTrimmed(line, "Exec=")
		if !ok {
			continue
		}
		for _, tok := range strings.Fields(rest) {
			tok = strings.TrimPrefix(tok, "env ")
			if strings.HasPrefix(tok, "%") {
				continue
			}
			if base, ok := lastPathElem(tok); ok && strings.EqualFold(base, want) {
				return true
			}
		}
	}
	return false
}

// desktopIconValue extracts the primary Icon= value of a desktop file.
func desktopIconValue(data string) string {
	for _, line := range strings.Split(data, "\n") {
		if v, ok := cutPrefixTrimmed(line, "Icon="); ok && v != "" {
			// multi-form icons ("a;name;b") rarely occur; take the first form
			return v
		}
	}
	return ""
}

func lastPathElem(tok string) (string, bool) {
	for i := len(tok) - 1; i >= 0; i-- {
		if tok[i] == '/' {
			return tok[i+1:], true
		}
	}
	return tok, tok != ""
}

// cutPrefixTrimmed strips a "Key=" prefix from a desktop-file line, ignoring
// trailing whitespace.
func cutPrefixTrimmed(line, key string) (string, bool) {
	trimmed := strings.TrimRight(line, " \t")
	if strings.HasPrefix(trimmed, key) {
		return strings.TrimSpace(trimmed[len(key):]), true
	}
	return "", false
}

// themeRoots lists installed icon theme directories beyond hicolor (XDG data
// icons, ~/.icons, system icon directories) — the fallback pool for icons
// hicolor doesn't carry.
func themeRoots(dataHome string) []string {
	bases := []string{
		filepath.Join(dataHome, "icons"),
		"/usr/share/icons",
		"/usr/local/share/icons",
	}
	if h, err := os.UserHomeDir(); err == nil {
		bases = append(bases, filepath.Join(h, ".icons"))
	}
	var roots []string
	for _, base := range bases {
		themes, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, t := range themes {
			if !t.IsDir() || t.Name() == "hicolor" || t.Name() == "default" {
				continue
			}
			roots = append(roots, filepath.Join(base, t.Name()))
		}
	}
	return roots
}

// locateIconSrc resolves an icon name to the first source file present in the
// installed themes, probing sizes largest-first. hicolor is searched
// completely before any other theme: it is the fallback theme every icon
// should live in, and its scalable SVG is the crispest stamp source. Only
// icons missing from hicolor fall through to other themes (Yaru, Adwaita,
// …), which may hold the only copy. Returns "" when nothing can be found or
// stamped — the caller then falls back to naming the plain icon.
func locateIconSrc(icon, dataHome string) string {
	// explicit user override wins only if already an existing file path
	if strings.HasPrefix(icon, "/") || strings.HasPrefix(icon, "./") || strings.HasPrefix(icon, "../") {
		if st, err := os.Stat(icon); err == nil && !st.IsDir() {
			return icon
		}
	}
	exts := iconSearchExts
	hicolor := []string{
		filepath.Join(dataHome, "icons", "hicolor"),
		"/usr/share/icons/hicolor",
		"/usr/local/share/icons/hicolor",
	}
	for _, roots := range [][]string{hicolor, themeRoots(dataHome)} {
		for _, size := range sizeSearch {
			for _, ext := range exts {
				for _, root := range roots {
					p := filepath.Join(root, size, "apps", icon+"."+ext)
					if st, err := os.Stat(p); err == nil && !st.IsDir() {
						return p
					}
				}
			}
		}
	}
	// pixmaps is flat but sometimes holds unique app icon names
	for _, ext := range exts {
		for _, p := range []string{
			"/usr/share/pixmaps/" + icon + "." + ext,
			filepath.Join(dataHome, "pixmaps", icon+"."+ext),
		} {
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}
