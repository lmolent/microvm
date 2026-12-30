// Package fetch downloads files with optional SHA-256 verification, used for
// prebuilt artifacts (kernels, base images) served next to a .sha256 sidecar.
package fetch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// client bounds download time so a hung mirror cannot block a VM start.
// Redirects may not downgrade https to plain http.
var client = &http.Client{Timeout: 10 * time.Minute, CheckRedirect: checkRedirect}

// maxDownloadBytes caps a single artifact download so a malicious or
// compromised server cannot fill the host disk with a temp file.
var maxDownloadBytes int64 = 4 << 30 // 4 GiB

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if len(via) > 0 && via[0].URL.Scheme == "https" && req.URL.Scheme == "http" {
		return fmt.Errorf("refusing https -> http redirect to %s", req.URL.Host)
	}
	return nil
}

// requireHTTPS rejects plaintext artifact downloads except for loopback
// (local test servers and local mirrors).
func requireHTTPS(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid artifact URL %q: %w", rawURL, err)
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("refusing non-https artifact URL %s (use https)", rawURL)
}

// ErrChecksum marks a download that failed SHA-256 verification. Callers treat
// it as fatal (a corrupted or tampered artifact must not silently fall back).
var ErrChecksum = errors.New("checksum mismatch")

// Get downloads url into path atomically (temp file + rename). When a sidecar
// checksum <url>.sha256 exists, the downloaded bytes are verified against it
// (sha256sum format "<hash>  <filename>" or a bare hash); a missing sidecar
// (HTTP 404) only warns — the artifact simply ships without a checksum.
// Use GetRequired for trusted artifact bases that always publish sidecars.
func Get(url, path string, logf func(string, ...any)) error {
	return get(url, path, logf, false)
}

// GetRequired is Get with a mandatory checksum sidecar: a missing sidecar
// (HTTP 404) is a fatal error instead of a warning.
func GetRequired(url, path string, logf func(string, ...any)) error {
	return get(url, path, logf, true)
}

func get(url, path string, logf func(string, ...any), requireChecksum bool) error {
	if err := requireHTTPS(url); err != nil {
		return err
	}
	if logf != nil {
		logf("downloading %s", url)
	}
	resp, err := client.Get(url) //nolint:gosec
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
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	h := sha256.New()
	// Read one byte past the cap so an over-cap body is detected
	// instead of silently truncated.
	if _, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, maxDownloadBytes+1)); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if fi, serr := tmp.Stat(); serr == nil && fi.Size() > maxDownloadBytes {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("%s: download exceeds %d byte cap", url, maxDownloadBytes)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := verify(url, tmpName, h.Sum(nil), requireChecksum, logf); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

// verify checks the downloaded file against the optional <url>.sha256 sidecar.
// Only HTTP 404 means "no sidecar shipped": with requireChecksum it is fatal,
// otherwise it warns via logf. Any other failure — transport error, 5xx,
// unreadable body — must fail closed: accepting an unverified artifact
// whenever the sidecar fetch is flaky defeats the checksum entirely.
func verify(url, path string, sum []byte, requireChecksum bool, logf func(string, ...any)) error {
	sresp, err := client.Get(url + ".sha256") //nolint:gosec
	if err != nil {
		return fmt.Errorf("fetching checksum for %s: %w", url, err)
	}
	defer sresp.Body.Close()
	if sresp.StatusCode == http.StatusNotFound {
		if requireChecksum {
			return fmt.Errorf("%s.sha256: no checksum sidecar (required)", url)
		}
		if logf != nil {
			logf("warning: no .sha256 sidecar for %s — accepting unverified download", url)
		}
		return nil
	}
	if sresp.StatusCode != 200 {
		return fmt.Errorf("%s.sha256: HTTP %d", url, sresp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(sresp.Body, 4096))
	if err != nil {
		return fmt.Errorf("reading checksum for %s: %w", url, err)
	}
	want := strings.ToLower(strings.TrimSpace(string(data)))
	if i := strings.IndexAny(want, " \t"); i > 0 {
		want = want[:i] // sha256sum format: "<hash>  <filename>"
	}
	got := hex.EncodeToString(sum)
	if want != got {
		return fmt.Errorf("%w: %s (want %s, got %s)", ErrChecksum, url, want, got)
	}
	return nil
}
