package image

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// serveArtifacts starts an httptest server serving the given path→content map.
func serveArtifacts(t *testing.T, files map[string]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	for p, c := range files {
		content := []byte(c)
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(content)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func sha256sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

const fakeMeta = `{"BaseID":"abc123def456","InitMode":"busybox","Template":"faketmpl","GUI":false,"VirtualSize":21474836480}`

// TestEnsureFetchesArtifact covers Fáza 6.3: cache miss discovers the prebuilt
// image at <base>/i-<tmpl>[-gui]-latest/, verifies the .sha256 sidecar
// and caches it as a drop-in Built entry.
func TestEnsureFetchesArtifact(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	qcow := "fake-qcow2-content-for-test"
	srv := serveArtifacts(t, map[string]string{
		"/i-faketmpl-latest/meta.json":         fakeMeta,
		"/i-faketmpl-latest/meta.json.sha256":  sha256sum([]byte(fakeMeta)) + "  meta.json\n",
		"/i-faketmpl-latest/base.qcow2":        qcow,
		"/i-faketmpl-latest/base.qcow2.sha256": sha256sum([]byte(qcow)) + "  base.qcow2\n",
	})
	b, err := Ensure(Spec{Template: "faketmpl", SSHUser: "guest", ArtifactsBase: srv.URL})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if b.BaseID != "abc123def456" {
		t.Fatalf("BaseID = %q, want abc123def456", b.BaseID)
	}
	if b.InitMode != "busybox" {
		t.Fatalf("InitMode = %q, want busybox", b.InitMode)
	}
	if b.VirtualSize != 21474836480 {
		t.Fatalf("VirtualSize = %d", b.VirtualSize)
	}
	data, rerr := os.ReadFile(b.DiskImg)
	if rerr != nil || string(data) != qcow {
		t.Fatalf("downloaded content mismatch: %q %v", string(data), rerr)
	}
	if fi, serr := os.Stat(b.DiskImg); serr == nil && fi.Mode().Perm() != 0o444 {
		t.Fatalf("base image not immutable: %v", fi.Mode().Perm())
	}
	// second call must be a cache hit (unreachable artifacts base proves it)
	b2, err := Ensure(Spec{Template: "faketmpl", SSHUser: "guest", ArtifactsBase: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("cache hit failed: %v", err)
	}
	if b2.DiskImg != b.DiskImg {
		t.Fatalf("cache hit returned different image: %s != %s", b2.DiskImg, b.DiskImg)
	}
}

// TestEnsureArtifactChecksumMismatch verifies a corrupted artifact is rejected.
func TestEnsureArtifactChecksumMismatch(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	srv := serveArtifacts(t, map[string]string{
		"/i-faketmpl-latest/meta.json":         fakeMeta,
		"/i-faketmpl-latest/meta.json.sha256":  sha256sum([]byte(fakeMeta)) + "  meta.json\n",
		"/i-faketmpl-latest/base.qcow2":        "corrupted-content",
		"/i-faketmpl-latest/base.qcow2.sha256": sha256sum([]byte("other")) + "  base.qcow2\n",
	})
	_, err := Ensure(Spec{Template: "faketmpl", SSHUser: "guest", ArtifactsBase: srv.URL})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got: %v", err)
	}
}

// setupPruneCache creates an image cache with one reachable base (claimed by
// meta.json) and one orphan base, and returns their paths.
func setupPruneCache(t *testing.T) (live, orphan string) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "microvm", "images", "faketmpl-guest")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	live = filepath.Join(dir, "base-live.qcow2")
	orphan = filepath.Join(dir, "base-orphan.qcow2")
	if err := os.WriteFile(live, []byte("live"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("orphan"), 0o444); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(Built{DiskImg: live, InitMode: "busybox", BaseID: "abc", Template: "faketmpl"})
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), meta, 0o600); err != nil {
		t.Fatal(err)
	}
	return live, orphan
}

func TestPruneDryRunDoesNotDelete(t *testing.T) {
	live, orphan := setupPruneCache(t)
	count, bytes, err := Prune(nil, true)
	if err != nil {
		t.Fatalf("Prune dry-run: %v", err)
	}
	if count != 1 || bytes != int64(len("orphan")) {
		t.Fatalf("dry-run Prune = %d, %d; want 1, %d", count, bytes, len("orphan"))
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("dry-run deleted the orphan: %v", err)
	}
	count, _, err = Prune(nil, false)
	if err != nil || count != 1 {
		t.Fatalf("Prune = %d, %v; want 1, nil", count, err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan still present after Prune (stat err=%v)", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("reachable base was deleted: %v", err)
	}
}

func TestPruneAbortsOnUnreadableBackingChain(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img not available")
	}
	_, orphan := setupPruneCache(t)
	vmDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "microvm", "vm1")
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A directory named disk.qcow2: `qemu-img info --backing-chain` fails.
	// Prune must abort instead of treating the overlay's bases as
	// unreferenced (a plain text file would pass as a raw image).
	if err := os.MkdirAll(filepath.Join(vmDir, "disk.qcow2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Prune(nil, false); err == nil || !strings.Contains(err.Error(), "backing chain") {
		t.Fatalf("Prune err = %v, want backing-chain abort", err)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("Prune deleted despite abort: %v", err)
	}
}

func TestPruneAbortsOnMissingMeta(t *testing.T) {
	_, orphan := setupPruneCache(t)
	dir := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "microvm", "images", "broken")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "base-x.qcow2"), []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Prune(nil, false); err == nil {
		t.Fatal("Prune succeeded despite missing meta.json, want abort")
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("Prune deleted despite abort: %v", err)
	}
}

// TestEnsureImageURLFailureFallsBackToArtifacts verifies auto mode tries
// the artifacts base when the explicit image_url fails (non-checksum).
func TestEnsureImageURLFailureFallsBackToArtifacts(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	qcow := "fake-qcow2-content-for-test"
	srv := serveArtifacts(t, map[string]string{
		"/i-faketmpl-latest/meta.json":         fakeMeta,
		"/i-faketmpl-latest/meta.json.sha256":  sha256sum([]byte(fakeMeta)) + "  meta.json\n",
		"/i-faketmpl-latest/base.qcow2":        qcow,
		"/i-faketmpl-latest/base.qcow2.sha256": sha256sum([]byte(qcow)) + "  base.qcow2\n",
	})
	b, err := Ensure(Spec{Template: "faketmpl", SSHUser: "guest",
		ImageURL: "http://127.0.0.1:1/missing.img", ArtifactsBase: srv.URL})
	if err != nil {
		t.Fatalf("Ensure with bad image_url: %v", err)
	}
	if b.BaseID != "abc123def456" {
		t.Fatalf("BaseID = %q, want artifacts fallback", b.BaseID)
	}
	// source=download must not fall through.
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if _, err := Ensure(Spec{Template: "faketmpl", SSHUser: "guest",
		ImageURL: "http://127.0.0.1:1/missing.img", ArtifactsBase: srv.URL, ImageSource: "download"}); err == nil {
		t.Fatal("source=download with bad image_url: expected error")
	}
}

// TestEnsureImageURLSetsBaseID verifies an image_url download roots the
// Merkle chain on the file hash (not the empty parent hash).
func TestEnsureImageURLSetsBaseID(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	payload := "fake-rootfs-image"
	srv := serveArtifacts(t, map[string]string{
		"/rootfs.qcow2":        payload,
		"/rootfs.qcow2.sha256": sha256sum([]byte(payload)) + "  rootfs.qcow2\n",
	})
	b, err := Ensure(Spec{Template: "faketmpl", SSHUser: "guest", ImageURL: srv.URL + "/rootfs.qcow2"})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if b.BaseID != sha256sum([]byte(payload)) {
		t.Fatalf("BaseID = %q, want file sha256 %q", b.BaseID, sha256sum([]byte(payload)))
	}
}

// TestEnsureImageSourceLocal verifies source=local refuses to download.
func TestEnsureImageSourceLocal(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	_, err := Ensure(Spec{Template: "faketmpl", SSHUser: "guest",
		ImageSource: "local", ArtifactsBase: "http://127.0.0.1:1"})
	if err == nil || !strings.Contains(err.Error(), "source=local") {
		t.Fatalf("expected source=local policy error, got: %v", err)
	}
}
