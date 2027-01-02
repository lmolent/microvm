package config

import (
	"fmt"
	"path/filepath"
	"strings"
)

func sanitizeProjectFile(f *File) {
	projectDir := filepath.Dir(f.Path)
	warn := func(name, field string) {
		f.Warnings = append(f.Warnings, fmt.Sprintf("project: ignored %s for %q (host-facing field; set it in the global config)", field, name))
	}
	drop := func(name string, spec *Spec) {
		if spec.AllowSensitive != nil {
			spec.AllowSensitive = nil
			warn(name, "allow_sensitive")
		}
		if spec.ImageURL != "" {
			spec.ImageURL = ""
			warn(name, "image_url")
		}
		if spec.Kernel != nil && spec.Kernel.URL != "" {
			spec.Kernel.URL = ""
			warn(name, "kernel.url")
		}
		if spec.VPN != nil {
			if spec.VPN.WG != nil {
				spec.VPN.WG = nil
				warn(name, "vpn.wg")
			}
			if spec.VPN.OpenConnect != nil {
				spec.VPN.OpenConnect = nil
				warn(name, "vpn.openconnect")
			}
		}
		if spec.TsAuthkey != nil {
			spec.TsAuthkey = nil
			warn(name, "ts_authkey")
		}
		if len(spec.OAuth) > 0 {
			spec.OAuth = nil
			warn(name, "oauth")
		}
		if len(spec.CaCerts) > 0 {
			spec.CaCerts = nil
			warn(name, "ca_certs")
		}
		if len(spec.SSHAgentKeys) > 0 {
			spec.SSHAgentKeys = nil
			warn(name, "ssh_agent_keys")
		}
		if len(spec.EgressSecrets) > 0 {
			spec.EgressSecrets = nil
			warn(name, "egress_secrets")
		}
		if len(spec.HostServices) > 0 {
			spec.HostServices = nil
			warn(name, "host_services")
		}
		if len(spec.EgressDLPSecrets) > 0 {
			spec.EgressDLPSecrets = nil
			warn(name, "egress_dlp_secrets")
		}
		if len(spec.EgressHTTPDeny) > 0 {
			// Deny-only is safe in project configs? No: keep fail-closed
			// and require global/template config for L7 policy too,
			// matching host-facing egress policy handling.
			spec.EgressHTTPDeny = nil
			warn(name, "egress_http_deny")
		}
		if spec.Group != nil {
			spec.Group = nil
			warn(name, "group")
		}
		if spec.Shared != nil && *spec.Shared != "" && !projectPathWithin(projectDir, *spec.Shared) {
			v := *spec.Shared
			spec.Shared = nil
			warn(name, "shared "+v)
		}
		if spec.Autostart != nil {
			spec.Autostart = nil
			warn(name, "autostart")
		}
		if len(spec.Apps) > 0 {
			spec.Apps = nil
			warn(name, "apps")
		}
		if len(spec.EnvFiles) > 0 {
			kept := spec.EnvFiles[:0]
			for _, p := range spec.EnvFiles {
				if projectPathWithin(projectDir, p) {
					kept = append(kept, p)
				} else {
					warn(name, "env_file "+p)
				}
			}
			spec.EnvFiles = kept
		}
		if len(spec.Mounts) > 0 {
			kept := spec.Mounts[:0]
			for _, m := range spec.Mounts {
				switch {
				case m.Secret != "":
					warn(name, "secret mount "+m.Secret)
				case m.Patch != "":
					// Project patches could rewrite staged guest
					// config; only global config may patch.
					warn(name, "patch mount "+m.Patch)
				case m.Keyring != "":
					warn(name, "keyring mount "+m.Keyring)
				case m.Host != "" && !projectPathWithin(projectDir, m.Host):
					warn(name, "mount "+m.Host)
				default:
					kept = append(kept, m)
				}
			}
			spec.Mounts = kept
		}
		if spec.SSH != nil && len(spec.SSH.Keys) > 0 {
			kept := spec.SSH.Keys[:0]
			for _, k := range spec.SSH.Keys {
				if isInlineSSHKey(k) || projectPathWithin(projectDir, k) {
					kept = append(kept, k)
				} else {
					warn(name, "ssh key "+k)
				}
			}
			spec.SSH.Keys = kept
		}
	}
	if len(f.Profiles) > 0 {
		f.Profiles = nil
		f.Warnings = append(f.Warnings, "project: ignored profiles (global-only field)")
	}
	if len(f.Groups) > 0 {
		f.Groups = nil
		f.Warnings = append(f.Warnings, "project: ignored groups (global-only field)")
	}
	drop("defaults", &f.Defaults)
	for name := range f.Templates {
		t := f.Templates[name]
		drop(name, &t)
		f.Templates[name] = t
	}
	for name := range f.VMs {
		v := f.VMs[name]
		drop(name, &v)
		f.VMs[name] = v
	}
	if f.ArtifactsURL != "" {
		f.ArtifactsURL = ""
		f.Warnings = append(f.Warnings, "project: ignored artifacts_url (host-facing field; set it in the global config)")
	}
}

// isInlineSSHKey reports whether k is a literal public key rather than
// a host path (same prefixes sshKeyContents accepts in the engine).

func isInlineSSHKey(k string) bool {
	return strings.Contains(k, " ") &&
		(strings.HasPrefix(k, "ssh-") || strings.HasPrefix(k, "ecdsa-") || strings.HasPrefix(k, "sk-"))
}

// projectPathWithin reports whether host path p, as written in a
// project config (~, relative to the config dir, or absolute), resolves
// inside projectDir. Existing paths are symlink-resolved so a link
// inside the project pointing at ~/.ssh does not slip through.

func projectPathWithin(projectDir, p string) bool {
	if p == "" {
		return false
	}
	abs := p
	switch {
	case strings.HasPrefix(p, "~"):
		expanded, err := ExpandPath(p)
		if err != nil {
			return false
		}
		abs = expanded
	case !filepath.IsAbs(p):
		abs = filepath.Join(projectDir, p)
	}
	abs = filepath.Clean(abs)
	if !lexicallyWithin(filepath.Clean(projectDir), abs) {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		base := filepath.Clean(projectDir)
		if r, err := filepath.EvalSymlinks(projectDir); err == nil {
			base = r
		}
		if !lexicallyWithin(base, resolved) {
			return false
		}
	}
	return true
}

func lexicallyWithin(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}

// loadAdhoc scans the VM state root for per-VM spec.yaml files (written by
// `microvm run --name`) and returns them as one synthetic, lowest-priority
// config recipe. Returns nil when there are none.
