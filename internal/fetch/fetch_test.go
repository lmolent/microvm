package fetch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
)

func TestVerifySidecar(t *testing.T) {
	sum := sha256.Sum256([]byte("payload"))
	got := hex.EncodeToString(sum[:])

	t.Run("404 means no sidecar", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer srv.Close()
		if err := verify(srv.URL+"/bzImage", "", sum[:], false, nil); err != nil {
			t.Fatalf("404 sidecar: %v", err)
		}
	})

	t.Run("404 with required checksum fails closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer srv.Close()
		if err := verify(srv.URL+"/bzImage", "", sum[:], true, nil); err == nil {
			t.Fatal("404 sidecar with required checksum: expected error, got nil")
		}
	})

	t.Run("404 optional checksum warns", func(t *testing.T) {
		var warned string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer srv.Close()
		if err := verify(srv.URL+"/bzImage", "", sum[:], false, func(f string, a ...any) { warned = f }); err != nil {
			t.Fatalf("404 sidecar: %v", err)
		}
		if warned == "" {
			t.Fatal("404 sidecar: expected a warning via logf")
		}
	})

	t.Run("500 fails closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		if err := verify(srv.URL+"/bzImage", "", sum[:], false, nil); err == nil {
			t.Fatal("500 sidecar: expected error, got nil (fail-open)")
		}
	})

	t.Run("matching checksum passes", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(got + "  bzImage\n"))
		}))
		defer srv.Close()
		if err := verify(srv.URL+"/bzImage", "", sum[:], false, nil); err != nil {
			t.Fatalf("matching checksum: %v", err)
		}
	})

	t.Run("mismatch is ErrChecksum", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000\n"))
		}))
		defer srv.Close()
		if err := verify(srv.URL+"/bzImage", "", sum[:], false, nil); !errors.Is(err, ErrChecksum) {
			t.Fatalf("mismatch: err = %v, want ErrChecksum", err)
		}
	})
}

func TestRequireHTTPS(t *testing.T) {
	for _, u := range []string{"https://example.com/a", "http://127.0.0.1:8080/a", "http://localhost:8080/a", "http://[::1]:8080/a"} {
		if err := requireHTTPS(u); err != nil {
			t.Errorf("requireHTTPS(%s) = %v, want nil", u, err)
		}
	}
	for _, u := range []string{"http://example.com/a", "http://192.168.1.5/a", "ftp://example.com/a", "http://169.254.169.254/latest"} {
		if err := requireHTTPS(u); err == nil {
			t.Errorf("requireHTTPS(%s) = nil, want error", u)
		}
	}
}

func TestGetEnforcesSizeCap(t *testing.T) {
	old := maxDownloadBytes
	maxDownloadBytes = 1024
	defer func() { maxDownloadBytes = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 4096))
	}))
	defer srv.Close()
	if err := Get(srv.URL+"/bzImage", filepath.Join(t.TempDir(), "out"), nil); err == nil {
		t.Fatal("Get with body over cap: expected error, got nil")
	}
}

func TestCheckRedirectRejectsDowngrade(t *testing.T) {
	from := &http.Request{URL: mustURL(t, "https://example.com/a")}
	to := &http.Request{URL: mustURL(t, "http://example.com/a")}
	if err := checkRedirect(to, []*http.Request{from}); err == nil {
		t.Fatal("https -> http redirect: expected error, got nil")
	}
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
