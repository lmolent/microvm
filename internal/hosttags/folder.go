package hosttags

import (
	"fmt"
	"math"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// This file maintains the per-VM app-grid folder that groups a VM's launchers
// Qubes-style, through GNOME's own org.gnome.desktop.app-folders GSettings
// (the same storage the drag-and-drop grid folders and the App Grid Wizard
// extension use — no private Shell APIs, no extension required).
//
// Only our namespaced folder (microvm-<vm>) is ever read or written; the
// user's own folders are left untouched. Everything is best-effort: a missing
// gsettings, a absent session bus, or a failed write degrades to a warning so
// launcher generation never fails VM start.

const appFoldersSchema = "org.gnome.desktop.app-folders"

// syncAppFolder ensures the VM's app-grid folder exists with the given launchers
// (group=true), or removes it (group=false, or no apps). appIDs are the asset
// ids of the VM's launchers (without the .desktop suffix). color is the resolved
// window color, used only to pick the folder-name dot emoji.
func syncAppFolder(vmName, color string, appIDs []string, group bool, warn func(string, ...any)) {
	if _, err := exec.LookPath("gsettings"); err != nil {
		if group && len(appIDs) > 0 {
			warn("hosttags: VM %q: gsettings not found — skipping app-grid folder", vmName)
		}
		return
	}
	folderID := namespace(vmName)
	folderSchema := appFoldersSchema + ".folder:/org/gnome/desktop/app-folders/folders/" + folderID + "/"

	children, err := gsettingsGetList(appFoldersSchema, "folder-children")
	if err != nil {
		warn("hosttags: VM %q: reading app-folders: %v", vmName, err)
		return
	}
	listed := slices.Contains(children, folderID)

	// group off (or nothing to group): drop our folder, leave the rest alone.
	if !group || len(appIDs) == 0 {
		if listed {
			idx := slices.Index(children, folderID)
			kept := slices.Delete(slices.Clone(children), idx, idx+1)
			if err := gsettingsSetList(appFoldersSchema, "folder-children", kept); err != nil {
				warn("hosttags: VM %q: removing app-grid folder: %v", vmName, err)
				return
			}
			_ = exec.Command("gsettings", "reset-recursively", folderSchema).Run()
		}
		return
	}

	desired := make([]string, len(appIDs))
	for i, id := range appIDs {
		desired[i] = id + ".desktop"
	}
	slices.Sort(desired)

	if !listed {
		if err := gsettingsSetList(appFoldersSchema, "folder-children", append(slices.Clone(children), folderID)); err != nil {
			warn("hosttags: VM %q: adding app-grid folder: %v", vmName, err)
			return
		}
	}

	// Folder name carries a colored dot emoji matching the VM's window color,
	// so the grid shows which VM a folder belongs to at a glance.
	name := vmName
	if dot := colorDot(color); dot != "" {
		name = dot + " " + vmName
	}
	curName, _ := gsettingsGetString(folderSchema, "name")
	curApps, _ := gsettingsGetList(folderSchema, "apps")
	if curName == name && slices.Equal(curApps, desired) {
		return // already in place — keep the grid quiet
	}
	if err := gsettingsSet(folderSchema, "name", gvString(name)); err != nil {
		warn("hosttags: VM %q: setting folder name: %v", vmName, err)
		return
	}
	_ = gsettingsSet(folderSchema, "translate", "false") // literal name, not a .directory
	if err := gsettingsSetList(folderSchema, "apps", desired); err != nil {
		warn("hosttags: VM %q: setting folder apps: %v", vmName, err)
		return
	}
	_ = gsettingsSetList(folderSchema, "categories", nil) // only our explicit apps
}

// --- GSettings (gsettings CLI) helpers --------------------------------------

func gsettingsGetList(schema, key string) ([]string, error) {
	out, err := gsettingsGet(schema, key)
	if err != nil {
		return nil, err
	}
	return parseGVariantStrings(out)
}

func gsettingsGetString(schema, key string) (string, error) {
	out, err := gsettingsGet(schema, key)
	if err != nil {
		return "", err
	}
	return unquoteGVariant(out), nil
}

func gsettingsGet(schema, key string) (string, error) {
	cmd := exec.Command("gsettings", "get", schema, key)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("gsettings get %s %s: %w", schema, key, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func gsettingsSet(schema, key, value string) error {
	cmd := exec.Command("gsettings", "set", schema, key, value)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gsettings set %s %s: %s", schema, key, strings.TrimSpace(string(out)))
	}
	return nil
}

func gsettingsSetList(schema, key string, items []string) error {
	return gsettingsSet(schema, key, gvList(items))
}

// parseGVariantStrings parses the array-of-strings literal gsettings prints
// ("['a', 'b']", or "@as []" / "[]" when empty). Our ids never contain commas
// or quotes, so a comma split is sufficient here.
func parseGVariantStrings(out string) ([]string, error) {
	s := strings.TrimSpace(out)
	s = strings.TrimSpace(strings.TrimPrefix(s, "@as"))
	if s == "" || s == "[]" {
		return nil, nil
	}
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") {
		return nil, fmt.Errorf("unexpected gvariant list: %q", out)
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return nil, nil
	}
	parts := strings.Split(inner, ",")
	res := make([]string, 0, len(parts))
	for _, p := range parts {
		res = append(res, unquoteGVariant(strings.TrimSpace(p)))
	}
	return res, nil
}

func unquoteGVariant(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '\'' || s[0] == '"') && s[len(s)-1] == s[0] {
		q := s[0] // capture before slicing: the inner string may be empty ("''")
		s = s[1 : len(s)-1]
		s = strings.ReplaceAll(s, `\`+string(q), string(q))
	}
	return s
}

// gvList renders items as a GVariant array-of-strings literal.
func gvList(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	q := make([]string, len(items))
	for i, it := range items {
		q[i] = gvString(it)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// gvString renders s as a GVariant single-quoted string literal.
func gvString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return "'" + s + "'"
}

// --- folder-name dot emoji ---------------------------------------------------

// colorDot maps a resolved CSS hex color to the closest colored-circle emoji
// for the app-grid folder name. Returns "" when the color is absent or
// unparseable (the folder then just carries the VM name).
func colorDot(hex string) string {
	r, g, b, ok := parseHexRGB(hex)
	if !ok {
		return ""
	}
	h, s, v := rgbToHSV(r, g, b)
	switch {
	case s < 0.25: // achromatic: white vs black/gray
		if v > 0.65 {
			return "⚪"
		}
		return "⚫"
	case v < 0.35: // very dark chromatic reads as black
		return "⚫"
	case h >= 15 && h < 70 && v < 0.65: // dark orange/yellow reads as brown
		return "🟤"
	}
	switch {
	case h < 15 || h >= 345:
		return "🔴"
	case h < 38:
		return "🟠"
	case h < 70:
		return "🟡"
	case h < 165:
		return "🟢"
	case h < 255:
		return "🔵"
	default:
		return "🟣"
	}
}

func parseHexRGB(hex string) (r, g, b uint8, ok bool) {
	s := strings.TrimPrefix(strings.TrimSpace(hex), "#")
	if len(s) == 3 {
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	}
	if len(s) != 6 {
		return 0, 0, 0, false
	}
	n, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, 0, 0, false
	}
	return uint8(n >> 16), uint8(n >> 8), uint8(n), true
}

func rgbToHSV(r, g, b uint8) (h, s, v float64) {
	rf, gf, bf := float64(r)/255, float64(g)/255, float64(b)/255
	mx := math.Max(rf, math.Max(gf, bf))
	mn := math.Min(rf, math.Min(gf, bf))
	v = mx
	delta := mx - mn
	if delta == 0 {
		return 0, 0, v
	}
	s = delta / mx
	switch mx {
	case rf:
		h = 60 * math.Mod((gf-bf)/delta, 6)
	case gf:
		h = 60 * ((bf-rf)/delta + 2)
	default:
		h = 60 * ((rf-gf)/delta + 4)
	}
	if h < 0 {
		h += 360
	}
	return h, s, v
}
