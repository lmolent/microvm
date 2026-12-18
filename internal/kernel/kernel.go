// Package kernel builds and caches the monolithic guest kernel used by
// microvm VMs. No modules: everything the guest needs (virtio, 9p, tun,
// wireguard, ...) is compiled in, giving fast boots and a tiny surface.
package kernel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"microvm/internal/config"
)

// DefaultFragment is compiled into every guest kernel build.
const DefaultFragment = `CONFIG_VIRTIO=y
CONFIG_VIRTIO_PCI=y
CONFIG_VIRTIO_MMIO=y
CONFIG_VIRTIO_MMIO_CMDLINE_DEVICES=y
CONFIG_VIRTIO_BLK=y
CONFIG_VIRTIO_NET=y
CONFIG_VIRTIO_CONSOLE=y
CONFIG_VIRTIO_BALLOON=y
CONFIG_VIRTIO_MEM=y
CONFIG_MEMORY_HOTPLUG=y
CONFIG_MEMORY_HOTREMOVE=y
CONFIG_HW_RANDOM_VIRTIO=y
CONFIG_9P_FS=y
CONFIG_NET_9P=y
CONFIG_NET_9P_VIRTIO=y
CONFIG_TUN=y
CONFIG_WIREGUARD=y
CONFIG_IPV6=y
CONFIG_SERIAL_8250=y
CONFIG_SERIAL_8250_CONSOLE=y
CONFIG_EXT4_FS=y
CONFIG_DEVTMPFS=y
CONFIG_DEVTMPFS_MOUNT=y
CONFIG_TMPFS=y
CONFIG_BLOCK=y
# keep the build lean & fast (no modules / BTF / debug info; objtool still runs
# for mitigations support — libelf is auto-provisioned when missing)
CONFIG_STACK_VALIDATION=n
CONFIG_DEBUG_INFO_NONE=y
CONFIG_DEBUG_INFO_BTF=n
CONFIG_MODULES=n
`

// pinnedFallbackVersion is used when releases.json cannot be fetched.
const pinnedFallbackVersion = "6.18.9"

var releasesCacheTTL = 12 * time.Hour

// Meta describes a cached kernel build.
type Meta struct {
	Version  string    `json:"version"`
	Hash     string    `json:"hash"`
	Fragment string    `json:"fragment"`
	Built    time.Time `json:"built"`
	BzImage  string    `json:"bzimage"`
}

// Dep is a build dependency.
type Dep struct {
	Cmd      string // binary to look up ("" = header/lib check only)
	Path     string // header path when Cmd == ""
	PkgHint  string // apt package that provides it
	Required bool
}

// Deps lists kernel build dependencies, marking missing ones.
type DepsResult struct {
	Missing []Dep
	Soft    []Dep
}

func deps() []Dep {
	return []Dep{
		{Cmd: "gcc", PkgHint: "build-essential", Required: true},
		{Cmd: "make", PkgHint: "build-essential", Required: true},
		{Cmd: "flex", PkgHint: "flex", Required: true},
		{Cmd: "bison", PkgHint: "bison", Required: true},
		{Cmd: "bc", PkgHint: "bc", Required: true},
		{Path: "/usr/include/openssl/ssl.h", PkgHint: "libssl-dev", Required: true},
		{Cmd: "xz", PkgHint: "xz-utils", Required: true},
	}
}

// CheckDeps verifies build dependencies. Returns missing required ones.
func CheckDeps() (*DepsResult, error) {
	res := &DepsResult{}
	for _, d := range deps() {
		missing := false
		switch {
		case d.Cmd != "":
			_, err := exec.LookPath(d.Cmd)
			missing = err != nil
		case d.Path != "":
			_, err := os.Stat(d.Path)
			missing = err != nil
		}
		if missing {
			if d.Required {
				res.Missing = append(res.Missing, d)
			} else {
				res.Soft = append(res.Soft, d)
			}
		}
	}
	return res, nil
}

// MissingHint formats the missing-deps error with an install suggestion.
func MissingHint(missing []Dep) string {
	pkgs := make([]string, 0, len(missing))
	for _, d := range missing {
		pkgs = append(pkgs, d.PkgHint)
	}
	return "missing build dependencies: " + strings.Join(missingDeps(missing), ", ") +
		"\nhint: sudo apt install " + strings.Join(pkgs, " ")
}

func missingDeps(m []Dep) []string {
	var out []string
	for _, d := range m {
		if d.Cmd != "" {
			out = append(out, d.Cmd)
		} else {
			out = append(out, d.Path)
		}
	}
	return out
}

// LatestStable resolves the newest stable kernel version from
// kernel.org/releases.json (cached for 12h). Falls back to a pinned version
// when offline.
func LatestStable(logf func(string, ...any)) (string, error) {
	cache := filepath.Join(config.CacheDir(), "releases.json")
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
		Installments []struct {
			Releases map[string]json.RawMessage `json:"releases"`
		} `json:"installments"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		if logf != nil {
			logf("releases.json parse error: %v (using pinned fallback)", err)
		}
		return pinnedFallbackVersion, nil
	}
	type ver struct {
		maj, min, patch int
		s               string
	}
	var best *ver
	verRe := regexp.MustCompile(`^v(\d+)\.(\d+)(?:\.(\d+))?$`)
	for _, in := range doc.Installments {
		for k := range in.Releases {
			m := verRe.FindStringSubmatch(k)
			if m == nil {
				continue // rc versions have suffixes like -rc1 and are skipped
			}
			v := ver{s: strings.TrimPrefix(k, "v")}
			v.maj, _ = strconv.Atoi(m[1])
			v.min, _ = strconv.Atoi(m[2])
			if m[3] != "" {
				v.patch, _ = strconv.Atoi(m[3])
			}
			if best == nil ||
				v.maj > best.maj ||
				(v.maj == best.maj && v.min > best.min) ||
				(v.maj == best.maj && v.min == best.min && v.patch > best.patch) {
				bb := v
				best = &bb
			}
		}
	}
	if best == nil {
		return pinnedFallbackVersion, nil
	}
	return best.s, nil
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

// Spec describes which kernel to build.
type Spec struct {
	Version string // "" or "latest" or "6.18.9"
	// FragmentFiles are extra config fragments (contents already concatenated
	// into FragmentContent by the caller when known, or resolved here).
	FragmentContent string
}

// Path returns the cache directory for the built kernel of this spec.
func cachePath(version, hash string) string {
	return filepath.Join(config.CacheDir(), fmt.Sprintf("kernel-%s-%s", version, hash[:12]))
}

func hashOf(version, content string) string {
	h := sha256.Sum256([]byte(version + "\n" + DefaultFragment + "\n" + content))
	return hex.EncodeToString(h[:])
}

// Build returns the path to bzImage for the spec, building (and caching) if
// necessary. logf receives progress lines.
func Build(version, fragmentFile, extraFragment string, logf func(string, ...any)) (string, error) {
	if version == "" || version == "latest" {
		v, err := LatestStable(logf)
		if err != nil {
			return "", err
		}
		version = v
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	content := ""
	if extraFragment != "" {
		b, err := os.ReadFile(extraFragment)
		if err != nil {
			return "", fmt.Errorf("extra fragment %s: %w", extraFragment, err)
		}
		content = string(b)
	}
	hash := hashOf(version, content)
	dir := cachePath(version, hash)
	meta := filepath.Join(dir, "meta.json")
	if _, err := os.Stat(meta); err == nil {
		var m Meta
		if json.Unmarshal(mustRead(meta), &m) == nil && m.BzImage != "" {
			if _, err := os.Stat(m.BzImage); err == nil {
				logf("kernel cache hit: %s %s", version, dir)
				return m.BzImage, nil
			}
		}
	}

	deps, err := CheckDeps()
	if err != nil {
		return "", err
	}
	if len(deps.Missing) > 0 {
		return "", fmt.Errorf("%s", MissingHint(deps.Missing))
	}

	// simple lock to avoid concurrent builds of the same kernel
	lockDir := dir + ".lock"
	if err := acquireLock(lockDir, 90*time.Minute); err != nil {
		return "", err
	}
	defer os.RemoveAll(lockDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}

	srcDir := filepath.Join(config.CacheDir(), "src", "linux-"+version)
	if err := ensureSource(version, srcDir, logf); err != nil {
		return "", err
	}

	if err := configure(srcDir, content, logf); err != nil {
		return "", err
	}

	logf("building kernel %s (this takes a few minutes)...", version)
	env, lerr := elfDeps()
	if lerr != nil {
		return "", lerr
	}
	cmd := exec.Command("make", "-j"+strconv.Itoa(numCPU()), "bzImage")
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = logWriter{logf}
	cmd.Stderr = logWriter{logf}
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("kernel build failed: %w", err)
	}
	bz := filepath.Join(srcDir, "arch/x86/boot/bzImage")
	dst := filepath.Join(dir, "bzImage")
	if err := copyFile(bz, dst); err != nil {
		return "", err
	}
	m := Meta{
		Version:  version,
		Hash:     hash,
		Fragment: hashOf("", content),
		Built:    time.Now(),
		BzImage:  dst,
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(meta, b, 0o644) //nolint:errcheck
	logf("kernel ready: %s", dst)
	return dst, nil
}

func ensureSource(version, srcDir string, logf func(string, ...any)) error {
	marker := filepath.Join(srcDir, ".microvm-src-ok")
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	tarball := filepath.Join(config.CacheDir(), "downloads", "linux-"+version+".tar.xz")
	url := fmt.Sprintf("https://cdn.kernel.org/pub/linux/kernel/v%s.x/linux-%s.tar.xz",
		majorOf(version), version)
	if _, err := os.Stat(tarball); err != nil {
		if err := fetchFile(url, tarball, logf); err != nil {
			return fmt.Errorf("download %s: %w\n(you can also place the tarball manually at %s)", url, err, tarball)
		}
	}
	if err := os.MkdirAll(filepath.Dir(srcDir), 0o755); err != nil {
		return err
	}
	logf("extracting kernel source...")
	cmd := exec.Command("tar", "-xJf", tarball, "-C", filepath.Dir(srcDir))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("extract %s: %w\n%s", tarball, err, out)
	}
	os.WriteFile(marker, []byte(version), 0o644) //nolint:errcheck
	return nil
}

func majorOf(version string) string {
	parts := strings.SplitN(version, ".", 2)
	return parts[0]
}

func configure(srcDir, content string, logf func(string, ...any)) error {
	cfg := filepath.Join(srcDir, ".config")
	frag := filepath.Join(srcDir, ".microvm-fragment")
	if err := os.WriteFile(frag, []byte(DefaultFragment+"\n"+content), 0o644); err != nil {
		return err
	}
	// fresh configure unless we already configured with the same fragment
	sum, _ := os.ReadFile(frag)
	sumHash := sha256.Sum256(sum)
	stamp := filepath.Join(srcDir, ".microvm-fragment-hash")
	old, _ := os.ReadFile(stamp)
	if _, err := os.Stat(cfg); err != nil || string(old) != hex.EncodeToString(sumHash[:]) {
		logf("configuring kernel (defconfig + fragment)...")
		for _, args := range [][]string{
			{"defconfig"},
		} {
			if out, err := runIn(srcDir, args...); err != nil {
				return fmt.Errorf("make %s: %w\n%s", args, err, out)
			}
		}
		// apply fragment symbols: =y -> enable, =n -> disable; olddefconfig resolves deps
		var syms []string
		for _, line := range strings.Split(DefaultFragment+"\n"+content, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "CONFIG_") &&
				(strings.HasSuffix(line, "=y") || strings.HasSuffix(line, "=n")) {
				syms = append(syms, line)
			}
		}
		sort.Strings(syms)
		for _, line := range syms {
			parts := strings.SplitN(line, "=", 2)
			name := strings.TrimPrefix(parts[0], "CONFIG_")
			flag := "--enable"
			if len(parts) == 2 && parts[1] == "n" {
				flag = "--disable"
			}
			cmd := exec.Command(filepath.Join(srcDir, "scripts/config"), "--file", ".config", flag, name)
			cmd.Dir = srcDir
			out, err := cmd.CombinedOutput()
			if err != nil {
				return fmt.Errorf("scripts/config %s %s: %v\n%s", flag, name, err, out)
			}
		}
		if out, err := runIn(srcDir, "olddefconfig"); err != nil {
			return fmt.Errorf("make olddefconfig: %v\n%s", err, out)
		}
		// verify =y symbols actually landed in .config (deps may downgrade)
		if b, rerr := os.ReadFile(cfg); rerr == nil {
			var missing []string
			for _, line := range syms {
				if strings.HasSuffix(line, "=y") && !strings.Contains(string(b), line+"\n") {
					missing = append(missing, line)
				}
			}
			if len(missing) > 0 {
				logf("warning: %d fragment symbol(s) not applied (unmet deps?): %s",
					len(missing), strings.Join(missing, " "))
			}
		}
		os.WriteFile(stamp, sumHash[:], 0o644) //nolint:errcheck
	}
	return nil
}

func runIn(dir string, args ...string) (string, error) {
	cmd := exec.Command("make", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func numCPU() int {
	if n := os.Getenv("MICROVM_BUILD_JOBS"); n != "" {
		if i, err := strconv.Atoi(n); err == nil && i > 0 {
			return i
		}
	}
	return numCPUDefault()
}

var once sync.Once
var cpus int

func numCPUDefault() int {
	once.Do(func() {
		cpus = runtime.NumCPU()
		if cpus < 2 {
			cpus = 2
		}
		if cpus > 64 {
			cpus = 64
		}
	})
	return cpus
}

func acquireLock(dir string, staleTime time.Duration) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		err := os.Mkdir(dir, 0o755)
		if err == nil {
			return nil
		}
		if !os.IsExist(err) {
			return err
		}
		if st, err := os.Stat(dir); err == nil && time.Since(st.ModTime()) > staleTime {
			os.RemoveAll(dir)
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("another build seems to be running (lock %s); remove it if stale", dir)
		}
		time.Sleep(2 * time.Second)
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

func mustRead(p string) []byte {
	b, _ := os.ReadFile(p)
	return b
}

// logWriter adapts a logf to io.Writer.
type logWriter struct{ f func(string, ...any) }

func (w logWriter) Write(p []byte) (int, error) {
	w.f("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// elfDeps ensures libelf (gelf.h + libelf.so) is available for objtool.
// If the system dev package is missing, it is provisioned from .deb packages
// into the cache (apt-get download + dpkg-deb -x, no root needed) and exposed
// via C_INCLUDE_PATH/LIBRARY_PATH for the host tools build.
func elfDeps() ([]string, error) {
	if _, err := os.Stat("/usr/include/gelf.h"); err == nil {
		return nil, nil // system dev headers already present
	}
	deps := filepath.Join(config.CacheDir(), "deps")
	inc := filepath.Join(deps, "usr", "include")
	lib := filepath.Join(deps, "usr", "lib", "x86_64-linux-gnu")
	hdr := filepath.Join(inc, "gelf.h")
	if _, err := os.Stat(hdr); err != nil || !fileExists(lib) {
		dl := filepath.Join(config.CacheDir(), "downloads")
		if err := os.MkdirAll(dl, 0o755); err != nil {
			return nil, err
		}
		// download dev+runtime packages (names differ across releases:
		// libelf1 vs libelf1t64). Try t64 first, then legacy.
		cmd := exec.Command("bash", "-c",
			"cd '"+dl+"' && (apt-get download -y libelf1t64 libelf-dev 2>/dev/null || apt-get download -y libelf1 libelf-dev)")
		cmd.Stdout = nil
		cmd.Stderr = nil
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("libelf provisioning failed (apt-get download): %v\n%s\nhint: sudo apt install libelf-dev", err, out)
		}
		matches, _ := filepath.Glob(filepath.Join(dl, "libelf*.deb"))
		if len(matches) == 0 {
			return nil, fmt.Errorf("libelf provisioning failed: no .deb downloaded\nhint: sudo apt install libelf-dev")
		}
		for _, deb := range matches {
			x := exec.Command("dpkg-deb", "-x", deb, deps)
			if out, err := x.CombinedOutput(); err != nil {
				return nil, fmt.Errorf("dpkg-deb -x %s: %v\n%s", deb, err, out)
			}
		}
	}
	// ensure a linker-visible libelf.so exists (dev deb ships it; normalize)
	libSO := findLibelf(lib)
	if libSO == "" {
		return nil, fmt.Errorf("libelf provisioning failed: libelf.so not found under %s\nhint: sudo apt install libelf-dev", lib)
	}
	link := filepath.Join(lib, "libelf.so")
	if !fileExists(link) {
		os.Symlink(filepath.Base(libSO), link) //nolint:errcheck
	}
	return []string{
		"C_INCLUDE_PATH=" + inc,
		"LIBRARY_PATH=" + lib,
	}, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// findLibelf locates libelf.so* under libdir.
func findLibelf(libdir string) string {
	matches, _ := filepath.Glob(filepath.Join(libdir, "libelf.so*"))
	for _, m := range matches {
		if filepath.Base(m) == "libelf.so" {
			return m
		}
	}
	if len(matches) > 0 {
		return matches[0]
	}
	return ""
}

// Ensure returns the bzImage path for version/extraFragment, applying the
// autobuild policy when the cache misses. policy: prompt|always|never.
// interactive indicates a TTY is attached (governs prompting).
func Ensure(version, extraFragment, policy string, interactive bool, logf func(string, ...any)) (string, error) {
	if policy == "" {
		policy = "prompt"
	}
	cached, need := cacheHit(version, extraFragment)
	if need {
		switch policy {
		case "never":
			return "", fmt.Errorf("kernel not cached (version %q): run `microvm kernel build` first, or set kernel.autobuild", version)
		case "prompt":
			if interactive {
				fmt.Fprintf(os.Stderr, "microvm: guest kernel not built yet (version %q). Build now? this downloads ~%s and takes several minutes. [Y/n] ",
					version, "~150MB")
				var ans string
				fmt.Fscanln(os.Stdin, &ans)
				if ans != "" && ans != "y" && ans != "Y" && ans != "yes" {
					return "", fmt.Errorf("kernel build cancelled; run `microvm kernel build` when ready")
				}
			} else {
				logf("warning: guest kernel not cached (version %q) — autobuilding (prompt policy, non-interactive)", version)
			}
		case "always":
			// build quietly below
		}
	}
	_ = cached
	return Build(version, "", extraFragment, logf)
}

func cacheHit(version, extraFragment string) (bool, bool) {
	// cheap probe: resolve latest only when needed
	if version == "" || version == "latest" {
		v, err := LatestStable(nil)
		if err != nil {
			return false, true
		}
		version = v
	}
	content := ""
	if extraFragment != "" {
		if b, err := os.ReadFile(extraFragment); err == nil {
			content = string(b)
		}
	}
	hash := hashOf(version, content)
	metaPath := filepath.Join(cachePath(version, hash), "meta.json")
	b, err := os.ReadFile(metaPath)
	if err != nil {
		return false, true
	}
	var m Meta
	if json.Unmarshal(b, &m) != nil || m.BzImage == "" {
		return false, true
	}
	if _, err := os.Stat(m.BzImage); err != nil {
		return false, true
	}
	return true, false
}

// Cached lists built kernels (for `microvm kernel status`).
type Cached struct {
	Meta Meta
	Dir  string
}

func CachedKernels() ([]Cached, error) {
	root := config.CacheDir()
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
