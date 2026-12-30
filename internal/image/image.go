// Package image locates and downloads guest rootfs images.
//
// It does NOT build them — that lives in scripts/build-image.sh (run via
// `make image`). The binary only finds a cached image or fetches a prebuilt
// one from a configured URL.
package image

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"microvm/internal/fetch"
	"microvm/internal/paths"
)

// fileSHA256 streams a file and returns its hex SHA-256 digest.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Spec describes the desired guest image. VPN clients are recipes, not base
// image variants (see internal/recipe BuiltinVPNRecipe), so a template has one
// base image regardless of VPN use.
type Spec struct {
	Template string // template name (debian, ubuntu, alpine, ...)
	SSHUser  string // guest user name (default guest)
	HostUID  int    // host user uid — part of the cache identity
	ImageURL string // optional: download a prebuilt rootfs image from here
	// ImageSource selects the cache-miss behaviour: "auto" (default) tries
	// ImageURL then the artifacts base; "local" never downloads; "download"
	// requires a URL.
	ImageSource string
	// ArtifactsBase is the prebuilt artifacts base URL. On a cache miss the
	// image is discovered at <base>/i-<tmpl>[-gui]-latest/{meta.json,
	// base.qcow2, base.qcow2.sha256} (the CI publishes a moving -latest tag).
	ArtifactsBase string
	GUI           bool // gui profile: GUI packages baked in (separate cache entry)
	Logf          func(string, ...any)
}

// Built describes a cached guest image ready for QEMU.
type Built struct {
	RootfsTar string // exported rootfs tar (empty for qcow2 bases and downloads)
	DiskImg   string // immutable base image (qcow2) the per-VM overlay is backed by
	InitMode  string // busybox | systemd | auto
	CacheDir  string
	BaseID    string
	Template  string
	// VirtualSize is the base image's virtual disk size in bytes (0 = unknown).
	// A VM's `disk:` config may grow its overlay beyond this (online resize2fs).
	VirtualSize int64
	// SourceHash is the build-input hash recorded by scripts/build-image.sh;
	// a mismatch forces a rebuild. Empty for downloaded images.
	SourceHash string
}

// cacheDir computes the image cache directory. Must match scripts/build-image.sh:
//
//	<cache>/images/<template>-<user>[-gui]/
//
// UID-independent: the guest user is baked at a fixed uid and remapped to the
// host uid at boot, so one cached image serves every host user. VPN is a
// recipe, not a base variant, so it never enters the cache key.
func cacheDir(spec Spec) string {
	name := fmt.Sprintf("%s-%s", san(spec.Template), san(spec.SSHUser))
	if spec.GUI {
		name += "-gui"
	}
	return filepath.Join(paths.CacheDir(), "images", name)
}

// san replaces characters outside [a-zA-Z0-9._-] with '-' (matches the build
// script's `tr -c 'a-zA-Z0-9._-' '-'`).
func san(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
			return r
		}
		return '-'
	}, s)
}

// Ensure finds the guest image in the cache, or downloads it from spec.ImageURL
// / the artifacts base (verified against .sha256 sidecars). It never builds;
// when neither is available it points the user at `make image`.
func Ensure(spec Spec) (*Built, error) {
	logf := spec.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if spec.Template == "" {
		return nil, fmt.Errorf("image spec needs Template")
	}
	dir := cacheDir(spec)
	metaPath := filepath.Join(dir, "meta.json")

	if b, err := os.ReadFile(metaPath); err == nil {
		var built Built
		if json.Unmarshal(b, &built) == nil && fileExists(built.DiskImg) {
			built.CacheDir = dir
			logf("image cache hit: %s", dir)
			return &built, nil
		}
	}

	// Serialize concurrent cache misses for this target: a second
	// process waits on the per-target flock, then re-checks the cache
	// instead of downloading the same artifact twice.
	return withImageLock(dir, func() (*Built, error) {
		if b, err := os.ReadFile(metaPath); err == nil {
			var built Built
			if json.Unmarshal(b, &built) == nil && fileExists(built.DiskImg) {
				built.CacheDir = dir
				logf("image cache hit (downloaded by another process): %s", dir)
				return &built, nil
			}
		}
		return ensureMiss(spec, dir, logf)
	})
}

// ensureMiss handles a cache miss (called under withImageLock).
func ensureMiss(spec Spec, dir string, logf func(string, ...any)) (*Built, error) {
	source := spec.ImageSource
	if source == "" {
		source = "auto"
	}
	if source == "local" {
		return nil, fmt.Errorf("guest image not found (%s); image source=local forbids downloading — "+
			"build it with `make image` (TEMPLATE=%s)", dir, spec.Template)
	}

	if spec.ImageURL != "" {
		img := filepath.Join(dir, "rootfs.img")
		logf("downloading guest image ...")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if err := fetch.Get(spec.ImageURL, img, logf); err != nil {
			// In auto mode try the artifacts base next (below); a
			// checksum failure is tampering and stays fatal, and
			// source=download requires the explicit URL to succeed.
			if errors.Is(err, fetch.ErrChecksum) || source == "download" {
				return nil, fmt.Errorf("download image: %w", err)
			}
			logf("image_url unavailable (%v); trying artifacts base", err)
		} else {
			// Root the Merkle chain on the downloaded bytes: without a
			// BaseID, recipes stacked on two different image_url bases
			// would share parentHash "" and collide in the recipe cache.
			baseID, herr := fileSHA256(img)
			if herr != nil {
				return nil, fmt.Errorf("hash downloaded image: %w", herr)
			}
			built := &Built{
				DiskImg:  img,
				InitMode: "auto", // unknown for a downloaded image; engine probes
				CacheDir: dir,
				BaseID:   baseID,
				Template: spec.Template,
			}
			writeMeta(dir, built)
			logf("image ready: %s", img)
			return built, nil
		}
	}

	if spec.ArtifactsBase != "" {
		b, err := fetchArtifact(spec, dir, logf)
		if err == nil {
			return b, nil
		}
		// a corrupted/tampered artifact is fatal; a missing one falls through
		// to the build hint in auto mode.
		if errors.Is(err, fetch.ErrChecksum) || source == "download" {
			return nil, fmt.Errorf("download image: %w", err)
		}
		logf("artifacts image unavailable (%v)", err)
	}

	if source == "download" {
		return nil, fmt.Errorf("image source=download but neither image_url nor artifacts_url is configured")
	}
	return nil, fmt.Errorf("guest image not found (%s).\n"+
		"Build it with `make image` (TEMPLATE=%s), or set image_url / artifacts_url to a prebuilt image.",
		dir, spec.Template)
}

// withImageLock runs fn holding an flock on <dir>.lock (released on
// return). The lock file is never deleted: unlinking it would let a
// second process open a fresh inode and race the holder.
func withImageLock(dir string, fn func() (*Built, error)) (*Built, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(dir+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return fn()
}

// artifactMeta is the meta.json contract published next to prebuilt base
// images (keys match the local Built meta so a downloaded image is a drop-in
// cache entry).
type artifactMeta struct {
	BaseID      string `json:"BaseID"`
	InitMode    string `json:"InitMode"`
	Template    string `json:"Template"`
	GUI         bool   `json:"GUI"`
	VirtualSize int64  `json:"VirtualSize"`
}

// fetchArtifact downloads the newest prebuilt base image for this
// template/gui from the artifacts base (moving -latest release tag),
// verifying it against its .sha256 sidecar, and caches it as a Built entry.
func fetchArtifact(spec Spec, dir string, logf func(string, ...any)) (*Built, error) {
	base := strings.TrimRight(spec.ArtifactsBase, "/")
	guiSuf := ""
	if spec.GUI {
		guiSuf = "-gui"
	}
	rel := fmt.Sprintf("i-%s%s-latest", san(spec.Template), guiSuf)

	// 1. meta.json — identity (BaseID), init mode, virtual size
	metaF, err := os.CreateTemp("", "microvm-artifact-meta-")
	if err != nil {
		return nil, err
	}
	metaPath := metaF.Name()
	metaF.Close()
	defer os.Remove(metaPath)
	if err := fetch.GetRequired(base+"/"+rel+"/meta.json", metaPath, logf); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, err
	}
	var m artifactMeta
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("artifact meta.json: %w", err)
	}
	if m.BaseID == "" {
		return nil, fmt.Errorf("artifact meta.json: missing BaseID")
	}

	// 2. base.qcow2 — immutable, verified, cached like a local build
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	img := filepath.Join(dir, "base.qcow2")
	if err := fetch.GetRequired(base+"/"+rel+"/base.qcow2", img, logf); err != nil {
		return nil, err
	}
	_ = os.Chmod(img, 0o444)
	initMode := m.InitMode
	if initMode == "" {
		initMode = "auto"
	}
	built := &Built{
		DiskImg:     img,
		BaseID:      m.BaseID,
		InitMode:    initMode,
		CacheDir:    dir,
		Template:    spec.Template,
		VirtualSize: m.VirtualSize,
	}
	writeMeta(dir, built)
	logf("image ready (artifact %s): %s", m.BaseID, img)
	return built, nil
}

func writeMeta(dir string, b *Built) {
	os.MkdirAll(dir, 0o700) //nolint:errcheck
	data, _ := json.MarshalIndent(b, "", "  ")
	os.WriteFile(filepath.Join(dir, "meta.json"), data, 0o600) //nolint:errcheck
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// EnsureVMOverlay creates (or returns) the per-VM writable qcow2 overlay for a
// VM, backed by the shared immutable base image (built.DiskImg). Writes go to
// the overlay; the base is never modified, so any number of VMs can share one
// base safely and a rebuild never corrupts existing VMs.
//
// desiredSize, when greater than the base's VirtualSize, grows the overlay
// (qemu-img resize); the guest expands the filesystem online at boot. 0 leaves
// the overlay at the base size.
func EnsureVMOverlay(vmName string, built *Built, desiredSize int64, logf func(string, ...any)) (string, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	dir := paths.VMStateDir(vmName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	overlay := filepath.Join(dir, "disk.qcow2")
	if fileExists(overlay) && overlayBacking(overlay) == built.DiskImg {
		logf("vm disk overlay: %s", overlay)
	} else {
		if fileExists(overlay) {
			// Stale overlay: its backing file is a previous base/recipe
			// generation (or the image is unreadable). Reusing it boots
			// the old filesystem — and a same-path rebuild can corrupt
			// it under a running VM. Discard and re-back it.
			logf("vm disk overlay backing changed — recreating: %s (base %s)", overlay, built.DiskImg)
			if err := os.Remove(overlay); err != nil {
				return "", err
			}
		}
		format := "qcow2"
		if !strings.HasSuffix(built.DiskImg, ".qcow2") {
			format = "raw" // downloaded prebuilt rootfs.img (Phase 6 will ship qcow2)
		}
		if err := qemuImgCreate(overlay, built.DiskImg, format); err != nil {
			return "", err
		}
		logf("vm disk overlay created: %s (base %s)", overlay, built.DiskImg)
	}
	if desiredSize > 0 && built.VirtualSize > 0 && desiredSize > built.VirtualSize {
		if err := qemuImgResize(overlay, desiredSize); err != nil {
			return "", err
		}
		logf("vm disk overlay grown to %d bytes", desiredSize)
	}
	return overlay, nil
}

// overlayBacking returns the backing file recorded in a qcow2 image
// ("" when the image is unreadable or has no backing file).
func overlayBacking(overlay string) string {
	out, err := exec.Command("qemu-img", "info", "--output=json", overlay).Output() //nolint:gosec
	if err != nil {
		return ""
	}
	var info struct {
		BackingFilename string `json:"backing-filename"`
	}
	if json.Unmarshal(out, &info) != nil {
		return ""
	}
	return info.BackingFilename
}

// qemuImgCreate makes a qcow2 overlay backed by base (format = base's format).
func qemuImgCreate(overlay, base, format string) error {
	cmd := exec.Command("qemu-img", "create", "-f", "qcow2", "-b", base, "-F", format, overlay) //nolint:gosec
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("qemu-img create %s: %w (%s)", overlay, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// qemuImgResize grows a qcow2 image to size bytes (never shrinks).
func qemuImgResize(overlay string, size int64) error {
	cmd := exec.Command("qemu-img", "resize", overlay, strconv.FormatInt(size, 10)) //nolint:gosec
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("qemu-img resize %s: %w (%s)", overlay, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Prune removes cached base images that nothing references anymore — a
// mark-and-sweep over the set of "live" images. Reachable = the current
// DiskImg of every image cache meta.json, plus every backing file in the chain
// of any VM's disk.qcow2 (running, stopped, or ephemeral-overlay holders).
// Unreferenced base-*.qcow2 files are deleted; returns count + bytes freed.
//
// This reclaims space after an image rebuild (the previous base-<oldhash> is
// superseded) without ever touching a base a stopped VM still boots from.
//
// Fail-closed: if reachability cannot be determined (unreadable meta.json,
// failing `qemu-img info --backing-chain`), Prune aborts before deleting
// anything instead of treating unknown bases as unreferenced. With dryRun it
// only reports what would be deleted.
func Prune(logf func(string, ...any), dryRun bool) (int, int64, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	reachable := map[string]bool{}

	imgRoot := filepath.Join(paths.CacheDir(), "images")
	// 1. current bases claimed by any cache meta.json
	entries, err := os.ReadDir(imgRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil // no cache yet: nothing to prune
		}
		return 0, 0, fmt.Errorf("image prune: read image cache %s: %w", imgRoot, err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(imgRoot, e.Name(), "meta.json"))
		if err != nil {
			return 0, 0, fmt.Errorf("image prune: read meta.json for %s: %w — aborting to avoid deleting a referenced base", e.Name(), err)
		}
		var built Built
		if err := json.Unmarshal(b, &built); err != nil {
			return 0, 0, fmt.Errorf("image prune: parse meta.json for %s: %w — aborting to avoid deleting a referenced base", e.Name(), err)
		}
		if built.DiskImg != "" {
			reachable[absPath(built.DiskImg)] = true
		}
	}
	// 2. bases referenced by any VM disk overlay's backing chain
	sentries, err := os.ReadDir(paths.StateDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, 0, fmt.Errorf("image prune: read state dir %s: %w", paths.StateDir(), err)
	}
	for _, e := range sentries {
		overlay := filepath.Join(paths.StateDir(), e.Name(), "disk.qcow2")
		if !fileExists(overlay) {
			continue
		}
		chain, err := backingChain(overlay)
		if err != nil {
			return 0, 0, fmt.Errorf("image prune: cannot inspect backing chain of %s: %w — aborting to avoid deleting a referenced base", overlay, err)
		}
		for _, bf := range chain {
			reachable[absPath(bf)] = true
		}
	}

	// 3. collect sweep candidates first, so a read error aborts before
	// any deletion happens.
	type candidate struct {
		full string
		size int64
	}
	var candidates []candidate
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(imgRoot, e.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			return 0, 0, fmt.Errorf("image prune: read %s: %w", dir, err)
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasPrefix(f.Name(), "base-") || !strings.HasSuffix(f.Name(), ".qcow2") {
				continue
			}
			full := filepath.Join(dir, f.Name())
			if reachable[absPath(full)] {
				continue
			}
			fi, err := f.Info()
			if err != nil {
				return 0, 0, fmt.Errorf("image prune: stat %s: %w", full, err)
			}
			candidates = append(candidates, candidate{full: full, size: fi.Size()})
		}
	}
	count := 0
	var bytes int64
	var errs []error
	for _, c := range candidates {
		if dryRun {
			count++
			bytes += c.size
			logf("would prune %s", c.full)
			continue
		}
		if err := os.Remove(c.full); err != nil {
			errs = append(errs, fmt.Errorf("image prune: remove %s: %w", c.full, err))
			continue
		}
		count++
		bytes += c.size
		logf("pruned %s", c.full)
	}
	if len(errs) > 0 {
		return count, bytes, errors.Join(errs...)
	}
	return count, bytes, nil
}

// backingChain returns the backing-file paths of a qcow2 image (following the
// whole chain), parsed from `qemu-img info --backing-chain`. Any failure is
// reported as an error: callers must not treat it as an empty chain.
func backingChain(overlay string) ([]string, error) {
	out, err := exec.Command("qemu-img", "info", "--backing-chain", overlay).Output() //nolint:gosec
	if err != nil {
		return nil, fmt.Errorf("qemu-img info --backing-chain %s: %w", overlay, err)
	}
	var paths []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "backing file:"); ok {
			if p := strings.TrimSpace(rest); p != "" {
				paths = append(paths, p)
			}
		}
	}
	return paths, nil
}

func absPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}
