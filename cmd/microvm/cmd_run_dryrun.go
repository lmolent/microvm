package main

import (
	"os"
	"path/filepath"

	"microvm/internal/config"
	"microvm/internal/secrets"
	"microvm/internal/vm"
)

// tsAuthkeySource reports where a real start would resolve the
// guest-login Tailscale auth key, mirroring resolveTsAuthkey
// (secret store group → VM → global, then host env, then the
// deprecated config field) plus the guest-side workspace-file
// fallback. It returns a label only — never the value.
func tsAuthkeySource(v *config.VM) string {
	if v == nil {
		return "not found — interactive login"
	}
	var scopes []secrets.Scope
	if v.Group != "" {
		scopes = append(scopes, secrets.Scope{Kind: "group", Name: v.Group})
	}
	if v.Name != "" {
		scopes = append(scopes, secrets.Scope{Kind: "vm", Name: v.Name})
	}
	scopes = append(scopes, secrets.Scope{})
	if val, sc, ok := secrets.Lookup("TS_AUTHKEY", scopes); ok && val != "" {
		return "found in " + sc.Label() + " (value hidden)"
	}
	if val, ok := os.LookupEnv("TS_AUTHKEY"); ok && val != "" {
		return "found in host env TS_AUTHKEY (value hidden)"
	}
	if v.TsAuthkey != "" {
		return "found in config ts_authkey (deprecated, value hidden)"
	}
	if v.Shared != "" {
		if _, err := os.Stat(filepath.Join(v.Shared, "tailscale-authkey")); err == nil {
			return "found in workspace file tailscale-authkey (guest fallback, value hidden)"
		}
	}
	return "not found — interactive login"
}

// secretPresence reports whether name resolves for v (secret store
// VM → group → global, then host env), returning a label only —
// never the value. Used for egress_secrets, oauth, and via keys.
func secretPresence(name string, v *config.VM) (string, bool) {
	var scopes []secrets.Scope
	if v != nil && v.Name != "" {
		scopes = append(scopes, secrets.Scope{Kind: "vm", Name: v.Name})
	}
	if v != nil && v.Group != "" {
		scopes = append(scopes, secrets.Scope{Kind: "group", Name: v.Group})
	}
	scopes = append(scopes, secrets.Scope{})
	if val, sc, ok := secrets.Lookup(name, scopes); ok && val != "" {
		return "found in " + sc.Label() + " (value hidden)", true
	}
	if val, ok := os.LookupEnv(name); ok && val != "" {
		return "found in host env (value hidden)", true
	}
	return "missing", false
}

// dryRunCommand resolves the session command exactly as runRun does
// after Start: an explicit command wins, then the positional
// template's command, then the merged VM's command, else an
// interactive shell.
func dryRunCommand(e *vm.Engine, posTemplate, command string, merged *config.VM) string {
	if command != "" {
		return command
	}
	if posTemplate != "" && e != nil && e.Loaded != nil {
		if t, ok := e.Loaded.FindTemplate(posTemplate); ok && t.Command != nil && *t.Command != "" {
			return *t.Command
		}
	}
	if merged != nil && merged.Command != "" {
		return merged.Command
	}
	return "interactive shell"
}

// groupSource labels where a merged VM's group came from:
// --group flag, project defaults, or global defaults. "" when
// none of those set it (e.g. a template set it).
func groupSource(e *vm.Engine, flagSet map[string]bool) string {
	if flagSet["group"] {
		return "from --group flag"
	}
	if e != nil && e.Loaded != nil {
		if e.Loaded.Project != nil && e.Loaded.Project.Defaults.Group != nil && *e.Loaded.Project.Defaults.Group != "" {
			return "from project defaults"
		}
		if e.Loaded.Global != nil && e.Loaded.Global.Defaults.Group != nil && *e.Loaded.Global.Defaults.Group != "" {
			return "from global defaults"
		}
	}
	return ""
}
