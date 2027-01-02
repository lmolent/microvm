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
	DLP         bool     `json:"dlp,omitempty"` // protected value: never allowed in MITM'd requests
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

// BindingsForHost returns bindings for host:port. A host entry without
// an explicit port binds port 443 only; an entry with a port binds
// only that port, so e.g. github.com:22 stays raw TCP.
func (b *Broker) BindingsForHost(host string, port int) []SecretBinding {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []SecretBinding
	for _, s := range b.secrets {
		if hostBound(s, host, port) {
			out = append(out, s)
		}
	}
	return out
}

func (b *Broker) allSecrets() []SecretBinding {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]SecretBinding(nil), b.secrets...)
}

func hostBound(s SecretBinding, host string, port int) bool {
	for _, h := range s.Hosts {
		name, p, err := net.SplitHostPort(h)
		if err == nil {
			if port != atoiOr(p, 0) {
				continue
			}
			if strings.EqualFold(name, host) {
				return true
			}
			continue
		}
		if port != 443 {
			continue
		}
		if strings.EqualFold(h, host) {
			return true
		}
	}
	return false
}

func atoiOr(s string, def int) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return def
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// SubstituteHeaders replaces placeholders in HTTP headers with real
// secret values for the bound host:port. Bindings must be ALL broker
// bindings (not pre-filtered by host), so the leak check can see
// placeholders bound to other hosts. Returns false when a placeholder
// for a different host was seen and that binding's on_mismatch is not
// "passthrough"; passthrough bindings leave the placeholder untouched.
func SubstituteHeaders(req *http.Request, host string, port int, bindings []SecretBinding) bool {
	for _, s := range bindings {
		if !s.substituteHeaders() || !hostBound(s, host, port) {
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
	for _, s := range bindings {
		if hostBound(s, host, port) || s.OnMismatch == "passthrough" {
			continue
		}
		for _, vals := range req.Header {
			for _, v := range vals {
				if strings.Contains(v, s.Placeholder) {
					return false
				}
			}
		}
	}
	return true
}

func (s SecretBinding) substituteQuery() bool {
	for _, loc := range s.Substitute {
		if loc == "query" {
			return true
		}
	}
	return false
}
func (s SecretBinding) substituteBody() bool {
	for _, loc := range s.Substitute {
		if loc == "body" {
			return true
		}
	}
	return false
}
