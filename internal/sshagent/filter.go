// Package sshagent proxies the host SSH_AUTH_SOCK into a VM, exposing
// only the public keys listed in ssh_agent_keys. Private keys never
// leave the host and the guest cannot reach other customers' keys.
package sshagent

import (
	"fmt"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// Filter allows exactly the public keys it was built from (matched by
// marshaled key blob).
type Filter struct {
	allowed map[string]bool
}

// NewFilter parses authorized_keys lines (e.g. "~/.ssh/id_x.pub"
// contents) and builds a filter.
func NewFilter(pubKeys []string) (*Filter, error) {
	f := &Filter{allowed: map[string]bool{}}
	for _, line := range pubKeys {
		if line == "" {
			continue
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			return nil, fmt.Errorf("parse public key: %w", err)
		}
		f.allowed[string(key.Marshal())] = true
	}
	if len(f.allowed) == 0 {
		return nil, fmt.Errorf("no usable public keys")
	}
	return f, nil
}

// Allows reports whether blob is an allowed key.
func (f *Filter) Allowed(blob []byte) bool {
	return f.allowed[string(blob)]
}

// FilterKeys keeps only allowed identities, preserving order.
func (f *Filter) FilterKeys(keys []*agent.Key) []*agent.Key {
	var out []*agent.Key
	for _, k := range keys {
		if f.Allowed(k.Marshal()) {
			out = append(out, k)
		}
	}
	return out
}
