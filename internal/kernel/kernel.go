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
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"microvm/internal/fetch"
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

// pinnedFallback is used when releases.json cannot be fetched. It is read
// from the embedded kernel.version (a copy of the repo-root pin, kept in
// sync by TestPinnedFallbackMatchesRootPin) so the fallback cannot drift
// from the LTS line the project tracks.
var (
	//go:embed kernel.version
	pinnedVersionFile []byte
)

func pinnedFallback() string {
	if v := strings.TrimSpace(string(pinnedVersionFile)); v != "" {
		return v
	}
	return "6.18.71"
}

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
// Must match scripts/build-kernel.sh. The version comes from config /
// kernel.version, so reject path separators and traversal segments before
// it is interpolated into a filesystem path.
func cachePath(version, hash string) (string, error) {
	if version == "" || version == "." || version == ".." ||
		strings.ContainsAny(version, `/\`) || strings.Contains(version, "..") {
		return "", fmt.Errorf("invalid kernel version %q", version)
	}
	return filepath.Join(paths.CacheDir(), fmt.Sprintf("kernel-%s-%s", version, hash[:12])), nil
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

// Opts describes a kernel resolution request.
type Opts struct {
	Version       string // "" or "latest" → newest LTS (kernel.version line)
	ExtraFragment string // extra config fragment file (part of the hash)
	GUI           bool   // gui kernel variant (kernel-gui.fragment on top)
	URL           string // explicit prebuilt bzImage URL ({version}/{hash} placeholders ok)
	Source        string // auto|local|download ("" = auto)
	ArtifactsBase string // prebuilt artifacts base URL: <base>/k-<version>-<hash12>/bzImage
	Logf          func(string, ...any)
}

// Ensure returns the path to the guest bzImage for version (+ optional extra
// fragment file), finding it in the cache or downloading it. It never builds;
// when neither is available it points the user at `make kernel`.
//
// Source selects the miss behaviour: "auto" (default) tries the explicit URL
// and then the artifacts base, falling back to the build hint; "local" never
// downloads; "download" requires a URL. Downloads are verified against their
// .sha256 sidecar when one is published.
//
// gui adds the embedded GUI overlay (kernel-gui.fragment) on top of the base
// fragment, selecting the GUI kernel variant.
func Ensure(o Opts) (string, error) {
	logf := o.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	version := o.Version
	if version == "" || version == "latest" {
		v, err := LatestStable(logf)
		if err != nil {
			return "", err
		}
		version = v
	}
	content := ""
	if o.GUI {
		content += string(guiFragment)
	}
	if o.ExtraFragment != "" {
		b, err := os.ReadFile(o.ExtraFragment)
		if err != nil {
			return "", fmt.Errorf("extra fragment %s: %w", o.ExtraFragment, err)
		}
		content += string(b)
	}
	hash := hashOf(version, content)
	dir, err := cachePath(version, hash)
	if err != nil {
		return "", err
	}
	bz := filepath.Join(dir, "bzImage")

	if fileExists(bz) {
		logf("kernel cache hit: %s %s", version, dir)
		return bz, nil
	}

	// Serialize concurrent cache misses for this kernel: a second
	// process waits on the per-target flock, then re-checks the cache
	// instead of downloading the same bzImage twice.
	return withKernelLock(bz, func() (string, error) {
		if fileExists(bz) {
			logf("kernel cache hit (downloaded by another process): %s %s", version, dir)
			return bz, nil
		}
		return ensureDownload(o, version, hash, dir, bz, logf)
	})
}

// ensureDownload handles a cache miss (called under withKernelLock).
func ensureDownload(o Opts, version, hash, dir, bz string, logf func(string, ...any)) (string, error) {
	source := o.Source
	if source == "" {
		source = "auto"
	}
	if source == "local" {
		return "", fmt.Errorf("guest kernel %s not cached (%s); source=local forbids downloading — "+
			"build it with `make kernel`", version, dir)
	}

	dl := downloadURL(o, version, hash)
	if dl == "" {
		if source == "download" {
			return "", fmt.Errorf("kernel source=download but neither kernel.url nor artifacts_url is configured")
		}
		return "", fmt.Errorf("guest kernel %s not cached (%s).\n"+
			"Build it with `make kernel` (or `make kernel VERSION=%s`), or set kernel.url / artifacts_url.",
			version, dir, version)
	}
	logf("downloading guest kernel %s ...", dl)
	// Artifacts-base downloads (the default artifacts_url) must ship a
	// .sha256 sidecar; an explicit kernel.url keeps the optional sidecar.
	var ferr error
	if o.URL == "" {
		ferr = fetch.GetRequired(dl, bz, logf)
	} else {
		ferr = fetch.Get(dl, bz, logf)
	}
	if err := ferr; err != nil {
		// a corrupted/tampered artifact is fatal; a missing one falls through
		// to the build hint in auto mode.
		if errors.Is(err, fetch.ErrChecksum) || source == "download" {
			return "", fmt.Errorf("download kernel: %w", err)
		}
		return "", fmt.Errorf("guest kernel %s not cached and download failed (%v).\n"+
			"Build it with `make kernel` (or `make kernel VERSION=%s`).", version, err, version)
	}
	writeMeta(dir, Meta{Version: version, Hash: hash, Fragment: hash[:12], Built: time.Now(), BzImage: bz})
	logf("kernel ready: %s", bz)
	return bz, nil
}

// withKernelLock runs fn holding an flock on <bz>.lock (released on
// return). The lock file is never deleted: unlinking it would let a
// second process open a fresh inode and race the holder.
func withKernelLock(bz string, fn func() (string, error)) (string, error) {
	if err := os.MkdirAll(filepath.Dir(bz), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(bz+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return "", err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return fn()
}

// downloadURL resolves the explicit kernel.url (with {version}/{hash}
// placeholders) or the artifacts pattern k-<version>-<hash12>[-gui]/bzImage.
// The GUI variant is published under a `-gui` suffix (see
// .github/workflows/artifacts.yml), so it must be appended here too.
func downloadURL(o Opts, version, hash string) string {
	if o.URL != "" {
		u := strings.ReplaceAll(o.URL, "{version}", version)
		return strings.ReplaceAll(u, "{hash}", hash[:12])
	}
	if o.ArtifactsBase != "" {
		suffix := ""
		if o.GUI {
			suffix = "-gui"
		}
		return strings.TrimRight(o.ArtifactsBase, "/") + "/k-" + version + "-" + hash[:12] + suffix + "/bzImage"
	}
	return ""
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
				logf("releases.json: %v (using pinned fallback %s)", ferr, pinnedFallback())
			}
			return pinnedFallback(), nil
		}
		if data, err = os.ReadFile(cache); err != nil {
			if logf != nil {
				logf("releases.json: %v (using pinned fallback %s)", err, pinnedFallback())
			}
			return pinnedFallback(), nil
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
		return pinnedFallback(), nil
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
		return pinnedFallback(), nil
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
var httpClient = &http.Client{Timeout: 10 * time.Minute}

func fetchFile(url, path string, logf func(string, ...any)) error {
	if logf != nil {
		logf("downloading %s", url)
	}
	resp, err := httpClient.Get(url) //nolint:gosec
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
