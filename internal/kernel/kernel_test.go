package kernel

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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

// TestEnsureDownloadsWithVerification covers Fáza 6.3: cache miss in auto mode
// downloads from the artifacts base (k-<version>-<hash12>/bzImage), verifies
// the .sha256 sidecar, and caches the result.
func TestEnsureDownloadsWithVerification(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	version := "6.18.70"
	hash := hashOf(version, "")
	fake := "fake-bzImage-content-for-test"
	srv := serveArtifacts(t, map[string]string{
		"/k-" + version + "-" + hash[:12] + "/bzImage":        fake,
		"/k-" + version + "-" + hash[:12] + "/bzImage.sha256": sha256sum([]byte(fake)) + "  bzImage\n",
	})
	got, err := Ensure(Opts{Version: version, ArtifactsBase: srv.URL})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	data, rerr := os.ReadFile(got)
	if rerr != nil || string(data) != fake {
		t.Fatalf("downloaded content mismatch: %q %v", string(data), rerr)
	}
	// second call must be a cache hit (unreachable artifacts base proves it)
	got2, err := Ensure(Opts{Version: version, ArtifactsBase: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("cache hit failed: %v", err)
	}
	if got2 != got {
		t.Fatalf("cache hit returned different path: %s != %s", got2, got)
	}
}

// TestEnsureConcurrentDownloadsOnce verifies concurrent cache misses for
// the same kernel serialize on the per-target flock: the bzImage is
// fetched exactly once and both callers get the cached path.
func TestEnsureConcurrentDownloadsOnce(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	version := "6.18.70"
	hash := hashOf(version, "")
	fake := "fake-bzImage-content-for-test"
	var hits int32
	mux := http.NewServeMux()
	mux.HandleFunc("/k-"+version+"-"+hash[:12]+"/bzImage", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(fake))
	})
	mux.HandleFunc("/k-"+version+"-"+hash[:12]+"/bzImage.sha256", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sha256sum([]byte(fake)) + "  bzImage\n"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	paths := make([]string, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			paths[i], errs[i] = Ensure(Opts{Version: version, ArtifactsBase: srv.URL})
		}(i)
	}
	wg.Wait()
	for i := range paths {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}
	}
	if paths[0] != paths[1] || paths[0] == "" {
		t.Fatalf("paths = %v, want identical non-empty", paths)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("bzImage fetched %d times, want exactly 1", got)
	}
}

// TestEnsureRejectsChecksumMismatch verifies a corrupted artifact is rejected.
func TestEnsureRejectsChecksumMismatch(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	version := "6.18.70"
	hash := hashOf(version, "")
	srv := serveArtifacts(t, map[string]string{
		"/k-" + version + "-" + hash[:12] + "/bzImage":        "corrupted-content",
		"/k-" + version + "-" + hash[:12] + "/bzImage.sha256": sha256sum([]byte("other-content")) + "  bzImage\n",
	})
	_, err := Ensure(Opts{Version: version, ArtifactsBase: srv.URL})
	if err == nil {
		t.Fatal("expected SHA-256 mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected mismatch error, got: %v", err)
	}
}

// TestEnsureSourceLocalNeverDownloads verifies source=local refuses to fetch
// (the error must be the policy error, not a network one).
func TestEnsureSourceLocalNeverDownloads(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	_, err := Ensure(Opts{Version: "6.18.70", Source: "local", ArtifactsBase: "http://127.0.0.1:1"})
	if err == nil {
		t.Fatal("expected source=local error, got nil")
	}
	if !strings.Contains(err.Error(), "source=local") {
		t.Fatalf("expected source=local policy error, got: %v", err)
	}
}

// TestEnsureSourceDownloadRequiresURL verifies source=download fails hard
// without a configured URL.
func TestEnsureSourceDownloadRequiresURL(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	_, err := Ensure(Opts{Version: "6.18.70", Source: "download"})
	if err == nil {
		t.Fatal("expected error for source=download without URL, got nil")
	}
}

func TestCachePathRejectsTraversalVersion(t *testing.T) {
	for _, v := range []string{"../evil", "6.18/../../x", "a/b", `a\b`, "..", ""} {
		if _, err := cachePath(v, "0123456789abcdef"); err == nil {
			t.Fatalf("cachePath(%q): expected error", v)
		}
	}
	if _, err := cachePath("6.18.70", "0123456789abcdef"); err != nil {
		t.Fatalf("cachePath valid version: %v", err)
	}
}

// TestDownloadURLPlaceholder covers {version}/{hash} substitution in kernel.url.
func TestDownloadURLPlaceholder(t *testing.T) {
	got := downloadURL(Opts{URL: "https://example.com/k/{version}-{hash}/bzImage"}, "6.18.70", "abcdef123456")
	want := "https://example.com/k/6.18.70-abcdef123456/bzImage"
	if got != want {
		t.Fatalf("downloadURL = %q, want %q", got, want)
	}
}

func TestDownloadURLArtifactsGUI(t *testing.T) {
	got := downloadURL(Opts{ArtifactsBase: "https://example.com/dl/"}, "6.18.70", "abcdef1234567890")
	want := "https://example.com/dl/k-6.18.70-abcdef123456/bzImage"
	if got != want {
		t.Fatalf("headless downloadURL = %q, want %q", got, want)
	}
	got = downloadURL(Opts{ArtifactsBase: "https://example.com/dl", GUI: true}, "6.18.70", "abcdef1234567890")
	want = "https://example.com/dl/k-6.18.70-abcdef123456-gui/bzImage"
	if got != want {
		t.Fatalf("GUI downloadURL = %q, want %q", got, want)
	}
}
