package egress

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

// SecretBinding is one egress_secrets entry plus the per-Start
// placeholder and host-side value handed to the broker over a pipe FD.
// The value never touches disk or argv.
type SecretBinding struct {
	Name        string   `json:"name"`
	Hosts       []string `json:"hosts"`
	Prefix      string   `json:"prefix,omitempty"`
	Substitute  []string `json:"substitute,omitempty"`  // default [headers]
	OnMismatch  string   `json:"on_mismatch,omitempty"` // block (default) | passthrough
	Placeholder string   `json:"placeholder"`
	Value       string   `json:"value"`
}

func (s SecretBinding) substituteHeaders() bool {
	for _, loc := range s.Substitute {
		if loc == "headers" {
			return true
		}
	}
	return len(s.Substitute) == 0 // default [headers]
}

// GeneratePlaceholder returns `<prefix>microvm_ph_<128-bit hex>`.
func GeneratePlaceholder(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + "microvm_ph_" + hex.EncodeToString(b[:]), nil
}

// WriteSecretPipe writes bindings as one JSON object to w (the write
// end of an anonymous pipe passed to the broker as an extra FD).
func WriteSecretPipe(w io.Writer, bindings []SecretBinding) error {
	data, err := json.Marshal(bindings)
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

// ReadSecretPipe reads bindings written by WriteSecretPipe.
func ReadSecretPipe(r io.Reader) ([]SecretBinding, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	data = bytesTrimSpace(data)
	if len(data) == 0 {
		return nil, nil
	}
	var bindings []SecretBinding
	if err := json.Unmarshal(data, &bindings); err != nil {
		return nil, fmt.Errorf("egress secrets pipe: %w", err)
	}
	return bindings, nil
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

// BindingsForHost returns the bindings whose hosts include host.
func (b *Broker) BindingsForHost(host string) []SecretBinding {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []SecretBinding
	for _, s := range b.secrets {
		for _, h := range s.Hosts {
			// Host entries may carry a port ("secret.test:18443");
			// binding is by host name, the port comes from the
			// guest connection.
			if name, _, err := net.SplitHostPort(h); err == nil {
				h = name
			}
			if strings.EqualFold(h, host) {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

func hostBound(s SecretBinding, host string) bool {
	for _, h := range s.Hosts {
		if name, _, err := net.SplitHostPort(h); err == nil {
			h = name
		}
		if strings.EqualFold(h, host) {
			return true
		}
	}
	return false
}

// SubstituteHeaders replaces placeholders in HTTP headers with real
// secret values for the bound host. Returns false when a placeholder
// for a different host was seen (leak attempt).
func SubstituteHeaders(req *http.Request, host string, bindings []SecretBinding) bool {
	leaked := false
	for _, s := range bindings {
		if !s.substituteHeaders() || !hostBound(s, host) {
			continue
		}
		for k, vals := range req.Header {
			for i, v := range vals {
				if strings.Contains(v, s.Placeholder) {
					vals[i] = strings.ReplaceAll(v, s.Placeholder, s.Value)
					req.Header[k] = vals
				}
			}
		}
	}
	// Leak check: any known placeholder (of any binding) still present
	// in a request to a host it is not bound to is a leak attempt.
	for _, s := range bindings {
		if hostBound(s, host) {
			continue
		}
		for _, vals := range req.Header {
			for _, v := range vals {
				if strings.Contains(v, s.Placeholder) {
					leaked = true
				}
			}
		}
	}
	return !leaked
}
