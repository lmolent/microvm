package fetch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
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
		if err := verify(srv.URL+"/bzImage", "", sum[:]); err != nil {
			t.Fatalf("404 sidecar: %v", err)
		}
	})

	t.Run("500 fails closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		if err := verify(srv.URL+"/bzImage", "", sum[:]); err == nil {
			t.Fatal("500 sidecar: expected error, got nil (fail-open)")
		}
	})

	t.Run("matching checksum passes", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(got + "  bzImage\n"))
		}))
		defer srv.Close()
		if err := verify(srv.URL+"/bzImage", "", sum[:]); err != nil {
			t.Fatalf("matching checksum: %v", err)
		}
	})

	t.Run("mismatch is ErrChecksum", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000\n"))
		}))
		defer srv.Close()
		if err := verify(srv.URL+"/bzImage", "", sum[:]); !errors.Is(err, ErrChecksum) {
			t.Fatalf("mismatch: err = %v, want ErrChecksum", err)
		}
	})
}
