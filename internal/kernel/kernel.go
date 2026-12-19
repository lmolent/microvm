// Package kernel locates and downloads the monolithic guest kernel used by
// microvm VMs. It does NOT build the kernel — that lives in
// scripts/build-kernel.sh (run via `make kernel`). The binary only finds a
// cached build or fetches a prebuilt one from a configured URL.
//
// The guest kernel is monolithic: virtio (blk/net/9p/balloon/mem/rng), 9P,
// TUN, WireGuard, ext4 — all built-in (=y), no modules.
package kernel

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"microvm/internal/paths"
)

// defaultFragment is the guest kernel config fragment. scripts/build-kernel.sh
// builds with this same file; the binary embeds it only to hash the cache path
// (it never builds).
//
//go:embed kernel.fragment
var defaultFragment []byte

// guiFragment is the GUI overlay (kernel-gui.fragment), concatenated on top of
// defaultFragment for the `gui: true` profile. Embedded only to hash the cache
// path; scripts/build-kernel.sh builds the GUI kernel with the same file.
//
//go:embed kernel-gui.fragment
var guiFragment []byte

// pinnedFallbackVersion is used when releases.json cannot be fetched. It is a
// current LTS (longterm) release; keep it in the LTS line tracked by
// kernel.version.
const pinnedFallbackVersion = "6.18.68"

var releasesCacheTTL = 12 * time.Hour

// Meta describes a cached kernel build.
type Meta struct {
	Version  string    `json:"version"`
	Hash     string    `json:"hash"`
	Fragment string    `json:"fragment"`
	Built    time.Time `json:"built"`
	BzImage  string    `json:"bzImage"`
}

// Cached is a built kernel found in the cache.
type Cached struct {
	Meta Meta
	Dir  string
}

// cachePath returns the cache directory for a kernel of this version+hash.
// Must match scripts/build-kernel.sh.
func cachePath(version, hash string) string {
	return filepath.Join(paths.CacheDir(), fmt.Sprintf("kernel-%s-%s", version, hash[:12]))
}

// hashOf hashes the kernel identity. Must match scripts/build-kernel.sh:
// sha256(version + "\n" + kernel.fragment + extraFragment).
func hashOf(version, content string) string {
	h := sha256.New()
	h.Write([]byte(version + "\n"))
	h.Write(defaultFragment)
	h.Write([]byte(content))
	return hex.EncodeToString(h.Sum(nil))
}

// Ensure returns the path to the guest bzImage for version (+ optional extra
// fragment file), finding it in the cache or downloading it from url. It never
// builds; when neither is available it points the user at `make kernel`.
//
// gui adds the embedded GUI overlay (kernel-gui.fragment) on top of the base
// fragment, selecting the GUI kernel variant.
//
// url may contain a {version} placeholder. An empty url disables downloading.
func Ensure(version, extraFragment string, gui bool, url string, logf func(string, ...any)) (string, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if version == "" || version == "latest" {
		v, err := LatestStable(logf)
		if err != nil {
			return "", err
		}
		version = v
	}
	content := ""
	if gui {
		content += string(guiFragment)
	}
	if extraFragment != "" {
		b, err := os.ReadFile(extraFragment)
		if err != nil {
			return "", fmt.Errorf("extra fragment %s: %w", extraFragment, err)
		}
		content += string(b)
	}
	hash := hashOf(version, content)
	dir := cachePath(version, hash)
	bz := filepath.Join(dir, "bzImage")

	if fileExists(bz) {
		logf("kernel cache hit: %s %s", version, dir)
		return bz, nil
	}
	if url != "" {
		dl := strings.ReplaceAll(url, "{version}", version)
		logf("downloading guest kernel %s ...", dl)
		if err := fetchFile(dl, bz, logf); err != nil {
			return "", fmt.Errorf("download kernel: %w", err)
		}
		writeMeta(dir, Meta{Version: version, Hash: hash, Fragment: hash[:12], Built: time.Now(), BzImage: bz})
		logf("kernel ready: %s", bz)
		return bz, nil
	}
	return "", fmt.Errorf("guest kernel %s not cached (%s).\n"+
		"Build it with `make kernel` (or `make kernel VERSION=%s`), or set kernel.url to a prebuilt bzImage.",
		version, dir, version)
}

// LatestStable resolves the newest LTS (longterm maintenance) kernel version
// from kernel.org/releases.json (cached for 12h). Only non-EOL longterm
// releases are considered, so the result is always an LTS kernel — matching the
// LTS line the project tracks (see kernel.version). Falls back to a pinned
// version when offline.
func LatestStable(logf func(string, ...any)) (string, error) {
	cache := filepath.Join(paths.CacheDir(), "releases.json")
	data, err := os.ReadFile(cache)
	if err != nil || stale(cache, releasesCacheTTL) {
		url := "https://www.kernel.org/releases.json"
		if ferr := fetchFile(url, cache, logf); ferr != nil {
			if logf != nil {
				logf("releases.json: %v (using pinned fallback %s)", ferr, pinnedFallbackVersion)
			}
			return pinnedFallbackVersion, nil
		}
		if data, err = os.ReadFile(cache); err != nil {
			if logf != nil {
				logf("releases.json: %v (using pinned fallback %s)", err, pinnedFallbackVersion)
			}
			return pinnedFallbackVersion, nil
		}
	}
	var doc struct {
		Releases []struct {
			Moniker string `json:"moniker"`
			Version string `json:"version"`
			Iseol   bool   `json:"iseol"`
		} `json:"releases"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		if logf != nil {
			logf("releases.json parse error: %v (using pinned fallback)", err)
		}
		return pinnedFallbackVersion, nil
	}
	var best string
	var bestKey []int
	for _, r := range doc.Releases {
		if r.Moniker != "longterm" || r.Iseol {
			continue
		}
		key, ok := versionKey(r.Version)
		if !ok {
			continue
		}
		if best == "" || compareKeys(key, bestKey) > 0 {
			best, bestKey = r.Version, key
		}
	}
	if best == "" {
		return pinnedFallbackVersion, nil
	}
	return best, nil
}

// versionKey parses a plain "6.18.68" version into [6 18 68]. It returns
// ok=false for pre-release or non-numeric versions (e.g. "6.19-rc1"), which are
// never LTS releases.
func versionKey(v string) ([]int, bool) {
	parts := strings.Split(v, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return nil, false
	}
	key := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		key = append(key, n)
	}
	return key, true
}

// compareKeys orders two version keys; returns >0 if a is newer than b.
func compareKeys(a, b []int) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] - b[i]
		}
	}
	return len(a) - len(b)
}

func stale(path string, ttl time.Duration) bool {
	st, err := os.Stat(path)
	return err != nil || time.Since(st.ModTime()) > ttl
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
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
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

func writeMeta(dir string, m Meta) {
	os.MkdirAll(dir, 0o755) //nolint:errcheck
	b, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o644) //nolint:errcheck
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// CachedKernels lists built kernels (for `microvm kernel status`).
func CachedKernels() ([]Cached, error) {
	root := paths.CacheDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, nil
	}
	var out []Cached
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "kernel-") {
			continue
		}
		metaPath := filepath.Join(root, e.Name(), "meta.json")
		b, err := os.ReadFile(metaPath)
		if err != nil {
			continue
		}
		var m Meta
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		out = append(out, Cached{Meta: m, Dir: filepath.Join(root, e.Name())})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Meta.Built.After(out[j].Meta.Built) })
	return out, nil
}
