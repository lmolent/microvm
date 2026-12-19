// Package image locates and downloads guest rootfs images.
//
// It does NOT build them — that lives in scripts/build-image.sh (run via
// `make image`). The binary only finds a cached image or fetches a prebuilt
// one from a configured URL.
package image

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"microvm/internal/paths"
)

// Spec describes the desired guest image.
type Spec struct {
	Template string // template name (debian, ubuntu, alpine, ...)
	VPN      string // none | wg | tailscale
	SSHUser  string // guest user name (default guest)
	HostUID  int    // host user uid — part of the cache identity
	ImageURL string // optional: download a prebuilt rootfs.img from here
	GUI      bool   // gui profile: GUI packages baked in (separate cache entry)
	Logf     func(string, ...any)
}

// Built describes a cached guest image ready for QEMU.
type Built struct {
	RootfsTar string // exported rootfs tar (empty for downloaded images)
	DiskImg   string // ext4 disk image built from the rootfs
	InitMode  string // busybox | systemd | auto
	CacheDir  string
	BaseID    string
	Template  string
	// SourceHash is the build-input hash recorded by scripts/build-image.sh;
	// a mismatch forces a rebuild. Empty for downloaded images.
	SourceHash string
}

// cacheDir computes the image cache directory. Must match scripts/build-image.sh:
//
//	<cache>/images/<template>-<vpn>-<user>-<uid>[-gui]/
func cacheDir(spec Spec) string {
	name := fmt.Sprintf("%s-%s-%s-%d", san(spec.Template), san(spec.VPN), san(spec.SSHUser), spec.HostUID)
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

// Ensure finds the guest image in the cache or downloads it from spec.ImageURL.
// It never builds; when neither is available it points the user at `make image`.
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

	if spec.ImageURL != "" {
		img := filepath.Join(dir, "rootfs.img")
		logf("downloading guest image ...")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if err := fetchFile(spec.ImageURL, img, logf); err != nil {
			return nil, fmt.Errorf("download image: %w", err)
		}
		built := &Built{
			DiskImg:  img,
			InitMode: "auto", // unknown for a downloaded image; engine probes
			CacheDir: dir,
			Template: spec.Template,
		}
		writeMeta(dir, built)
		logf("image ready: %s", img)
		return built, nil
	}

	return nil, fmt.Errorf("guest image not found (%s).\n"+
		"Build it with `make image` (TEMPLATE=%s), or set image_url to a prebuilt rootfs.img.",
		dir, spec.Template)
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

// fetchFile downloads url into path (atomic via temp+rename).
func fetchFile(url, path string, logf func(string, ...any)) error {
	if logf != nil {
		logf("downloading %s", url)
	}
	resp, err := http.Get(url) //nolint:gosec
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
