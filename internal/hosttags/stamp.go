package hosttags

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// quote renders a value for the desktop Exec= field: paths with spaces or
// shell metacharacters get double quotes (desktop-entry quoting rules).
func quote(s string) string {
	if s == "" {
		return `""`
	}
	if strings.ContainsAny(s, " \"'") {
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	return s
}

// wrapperPath is the on-disk location of an app's wrapper script.
func wrapperPath(binDir, id string) string {
	return filepath.Join(binDir, id+".sh")
}

// stampIcon renders every standard hicolor size of the resolved icon with a
// corner dot in the VM color, writing them under the user icon theme as the
// private asset name. Returns the stamped icon name (== id) and true when the
// stamp is in place, false when stamping is impossible (no source file,
// magick failure) — the caller then keeps the plain icon. wrote reports
// whether any file actually changed on disk; that is what triggers the
// icon-cache refresh, so unchanged starts stay quiet.
func stampIcon(color, icon, id, dataHome, magick, iconBase string, warn func(string, ...any)) (string, bool, bool) {
	src := locateIconSrc(icon, dataHome)
	if src == "" {
		warn("hosttags: VM icon %q has no installed file to stamp — plain icon kept", icon)
		return "", false, false
	}
	wrote := false
	// The sizes are independent renders: run them concurrently so stamping
	// one icon costs roughly a single magick invocation, not eleven.
	var mu sync.Mutex
	var wg sync.WaitGroup
	var firstErr error
	for _, size := range stampSizes {
		wg.Add(1)
		go func(size int) {
			defer wg.Done()
			out := filepath.Join(iconBase, fmt.Sprintf("%dx%d", size, size), "apps", id+".png")
			w, err := renderStamp(magick, src, color, size, out)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			wrote = wrote || w
		}(size)
	}
	wg.Wait()
	if firstErr != nil {
		warn("hosttags: stamping %q failed: %v", icon, firstErr)
		return "", false, false
	}
	return id, true, wrote
}

// stampSizes are the hicolor sizes emitted for a color-dotted icon: taskbar,
// grid and alt-tab each pick their nearest, so covering the band keeps the
// dot crisp everywhere it appears.
var stampSizes = []int{16, 22, 24, 32, 36, 40, 48, 64, 72, 96, 128}

// renderStamp rasterizes src at size×size and composites a filled color dot
// in the bottom-right corner. The render goes to a buffer and is compared
// byte-for-byte with what is already on disk, so an unchanged icon (and an
// unchanged color) is never rewritten — while a changed window_color, source
// icon, or renderer always yields a fresh stamp. Returns whether anything was
// written.
//
// Two ImageMagick quirks are handled explicitly:
//   - `-background none` must precede the source and the output forced through
//     PNG, or the internal SVG renderer fills the canvas white (every stamped
//     icon would sit on a white box);
//   - `-strip` drops the date:create/modify/timestamp tEXt chunks ImageMagick
//     embeds by default — those carry a per-run timestamp, which would make
//     the bytes differ on every run and defeat the idempotence check below.
func renderStamp(magick, src, color string, size int, out string) (bool, error) {
	// A polished badge rather than a bare blob: a solid color dot ringed by a
	// thin white border, lifted by a soft drop shadow and given a glossy
	// highlight, inset slightly from the corner so it reads as a deliberate
	// marker that stays legible on any icon background.
	ringW := size / 32
	if ringW < 1 {
		ringW = 1
	}
	totalR := size / 5 // outer radius, white ring included
	if totalR < 3 {
		totalR = 3
	}
	r := totalR - ringW/2 // draw radius; the stroke straddles this path
	if r < 2 {
		r = 2
	}
	margin := size / 32
	if margin < 1 {
		margin = 1
	}
	cx := size - margin - totalR
	cy := size - margin - totalR

	// Drop shadow: the badge silhouette offset down-right and blurred.
	shadowOff := size / 32
	if shadowOff < 1 {
		shadowOff = 1
	}
	shadowBlur := size / 40
	if shadowBlur < 1 {
		shadowBlur = 1
	}
	sx, sy := cx+shadowOff, cy+shadowOff

	// Glossy highlight: a soft white ellipse hugging the top of the dot, kept
	// clear of the centre so the body stays a rich solid colour underneath.
	gx := cx
	gy := cy - r*45/100
	grx := r * 58 / 100
	if grx < 1 {
		grx = 1
	}
	gry := r * 30 / 100
	if gry < 1 {
		gry = 1
	}

	cmd := exec.Command(magick,
		"-background", "none",
		src,
		"-alpha", "set",
		"-resize", fmt.Sprintf("%dx%d", size, size),
		"-strip",
		"(", "-size", fmt.Sprintf("%dx%d", size, size), "xc:none",
		"-stroke", "none", "-fill", "rgba(0,0,0,0.35)",
		"-draw", fmt.Sprintf("circle %d,%d %d,%d", sx, sy, sx+totalR, sy),
		"-blur", fmt.Sprintf("0x%d", shadowBlur),
		"-fill", color, "-stroke", "white", "-strokewidth", fmt.Sprint(ringW),
		"-draw", fmt.Sprintf("circle %d,%d %d,%d", cx, cy, cx+r, cy),
		"-stroke", "none", "-fill", "rgba(255,255,255,0.45)",
		"-draw", fmt.Sprintf("ellipse %d,%d %d,%d 0,360", gx, gy, grx, gry),
		")", "-composite", "PNG:-",
	)
	var img, errb bytes.Buffer
	cmd.Stdout = &img
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return false, fmt.Errorf("%s: %s", strings.TrimSpace(errb.String()), err)
	}
	if old, err := os.ReadFile(out); err == nil && bytes.Equal(old, img.Bytes()) {
		return false, nil // identical stamp already on disk
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(out, img.Bytes(), 0o644)
}

// prune removes this VM's generated launchers and wrapper scripts whose apps
// are no longer configured. dirs are (kind, path) pairs; only entries inside
// the VM's namespace (prefix) are ever considered. Returns whether anything
// was removed.
func prune(vmPrefix string, dirs [][2]string, wanted map[string]bool) (bool, error) {
	removed := false
	var firstErr error
	for _, d := range dirs {
		kind, dir := d[0], d[1]
		suffix := ".desktop"
		if kind == "script" {
			suffix = ".sh"
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue // nothing of ours there
		}
		for _, e := range entries {
			n := e.Name()
			if e.IsDir() || !strings.HasPrefix(n, vmPrefix+"-") || !strings.HasSuffix(n, suffix) {
				continue
			}
			id := strings.TrimSuffix(n, suffix)
			if wanted[id] {
				continue
			}
			if err := os.Remove(filepath.Join(dir, n)); err != nil && firstErr == nil {
				firstErr = err
			}
			removed = true
		}
	}
	return removed, firstErr
}

// pruneIcons removes stale color-dot stamps of this VM's namespace from every
// known icon size directory.
func pruneIcons(vmPrefix, iconBase string, wanted map[string]bool) (bool, error) {
	removed := false
	var firstErr error
	for _, size := range stampSizes {
		dir := filepath.Join(iconBase, fmt.Sprintf("%dx%d", size, size), "apps")
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			n := e.Name()
			if e.IsDir() || !strings.HasPrefix(n, vmPrefix+"-") || !strings.HasSuffix(n, ".png") {
				continue
			}
			id := strings.TrimSuffix(n, ".png")
			if wanted[id] {
				continue
			}
			if err := os.Remove(filepath.Join(dir, n)); err != nil && firstErr == nil {
				firstErr = err
			}
			removed = true
		}
	}
	return removed, firstErr
}
