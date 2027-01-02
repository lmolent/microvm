package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"microvm/internal/config"
	"microvm/internal/paths"
	"microvm/internal/secrets"
	"microvm/internal/vm"
)

// tsAuthkeySource reports where a real start would resolve the
// guest-login Tailscale auth key, mirroring resolveTsAuthkey
// (secret store VM → group → global, then host env, then the
// deprecated config field) plus the guest-side workspace-file
// fallback. It returns a label only — never the value.
func tsAuthkeySource(v *config.VM) string {
	if v == nil {
		return "not found — interactive login"
	}
	var scopes []secrets.Scope
	if v.Name != "" {
		scopes = append(scopes, secrets.Scope{Kind: "vm", Name: v.Name})
	}
	if v.Group != "" {
		scopes = append(scopes, secrets.Scope{Kind: "group", Name: v.Group})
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

// printDryRunPlan prints, on stdout, how a new adhoc VM would be
// assembled from its merged definition. It is called only after
// the spec was built and Merge-validated, and before anything is
// written or started. It returns an error only when a secret a
// real start would require (egress_secrets, oauth) is missing.
func printDryRunPlan(e *vm.Engine, vmName string, spec config.Spec, merged *config.VM, rf *runFlags, flagSet map[string]bool, posTemplate, command, mode string, wouldCreate bool) error {
	return printDryRunPlanLabel(e, vmName, spec, merged, rf, flagSet, posTemplate, command, mode, wouldCreate, "new adhoc", true)
}

func printDryRunPlanLabel(e *vm.Engine, vmName string, spec config.Spec, merged *config.VM, rf *runFlags, flagSet map[string]bool, posTemplate, command, mode string, wouldCreate bool, label string, writeSpec bool) error {
	fmt.Printf("dry-run: VM %q (%s) — nothing started, nothing written\n", vmName, label)
	globalPath, projectPath := "none", "none"
	if e.Loaded.Global != nil {
		globalPath = e.Loaded.Global.Path
	}
	if e.Loaded.Project != nil {
		projectPath = e.Loaded.Project.Path
	}
	fmt.Printf("sources: global %s, project %s\n", globalPath, projectPath)
	if writeSpec {
		fmt.Printf("would write: %s\n", filepath.Join(paths.VMStateDir(vmName), "spec.yaml"))
	} else if len(flagSet) > 0 {
		fmt.Printf("note: creation flags ignored for existing VM: %s\n", strings.Join(sortedKeys(flagSet), ", "))
	}
	if wouldCreate {
		fmt.Printf("would create workspace: %s\n", merged.Shared)
	}

	if merged.Group == "" {
		fmt.Println("group: -")
	} else {
		line := "group: " + merged.Group
		if src := groupSource(e, flagSet); src != "" {
			line += " (" + src + ")"
		}
		// Only claim a profile was applied when Merge actually
		// applied one: EffectiveGroup mirrors Merge's resolution
		// and ignores groups set only by template expansion.
		if e.Loaded.EffectiveGroup(vmName) == merged.Group && e.Loaded.Global != nil {
			if _, ok := e.Loaded.Global.Groups[merged.Group]; ok {
				line += "; profile: global groups." + merged.Group
			}
		}
		fmt.Println(line)
	}

	fmt.Println("build: " + dryRunBuildSteps(merged, e.Loaded.EffectiveGroup(vmName) == merged.Group && merged.Group != ""))
	if merged.Template != "" {
		fmt.Println("template: " + merged.Template)
	}

	fmt.Printf("resolved: base=%s cpus=%d mem=%s/%s init=%s\n",
		merged.Base, merged.CPUs, humanBytes(merged.Mem), humanBytes(merged.MaxMem), merged.Init)
	if spec.From != "" {
		fmt.Println("  from: " + spec.From)
	}
	if merged.ImageURL != "" {
		fmt.Println("  image_url: " + merged.ImageURL)
	}
	if merged.Machine != "" {
		fmt.Println("  machine: " + merged.Machine)
	}
	if merged.MemMode != "" {
		fmt.Println("  mem_mode: " + merged.MemMode)
	}
	if merged.Kernel.Version != "" {
		fmt.Println("  kernel: " + merged.Kernel.Version)
	}
	if merged.Shared != "" {
		line := "  shared: " + merged.Shared
		if guest := guestWorkspace(merged); guest != "" {
			line += " (guest: " + guest + ")"
		}
		fmt.Printf("%s shared_mode=%s share_driver=%s shared_at_host=%v\n",
			line, merged.SharedMode, merged.ShareDriver, merged.SharedAtHost)
	}
	if len(merged.Mounts) > 0 {
		parts := make([]string, 0, len(merged.Mounts))
		for _, m := range merged.Mounts {
			to := m.To
			if to == "" {
				to = m.EffectiveTo(merged.SharedAtHost)
			}
			p := m.Host + "→" + to
			if m.Mode != "" {
				p += ":" + m.Mode
			}
			parts = append(parts, p)
		}
		fmt.Println("  mounts: " + strings.Join(parts, ", "))
	}
	if len(merged.Forwards) > 0 {
		parts := make([]string, 0, len(merged.Forwards))
		for _, f := range merged.Forwards {
			parts = append(parts, fmt.Sprintf("%d:%d/%s", f.Host, f.Guest, f.Proto))
		}
		fmt.Println("  forwards: " + strings.Join(parts, ", "))
	}
	if len(merged.SSH.Keys) == 0 {
		fmt.Println("  ssh: user=" + merged.SSH.User + " keys=default (microvm global key + ~/.ssh/*.pub, resolved at start)")
	} else {
		fmt.Println("  ssh: user=" + merged.SSH.User + " keys=" + strings.Join(merged.SSH.Keys, ", "))
	}
	if merged.Ephemeral {
		fmt.Println("  ephemeral: true")
	}
	if merged.Autostart {
		fmt.Println("  autostart: true")
	}
	fmt.Printf("  guest_sudo: %v\n", merged.GuestSudo)
	if merged.IdleTimeout != "" {
		fmt.Println("  idle_timeout: " + merged.IdleTimeout)
	}
	if merged.Compose != "" {
		fmt.Println("  compose: " + merged.Compose)
	}
	if merged.K3s {
		fmt.Println("  k3s: true")
	}
	if merged.K3sManifests != "" {
		fmt.Println("  k3s_manifests: " + merged.K3sManifests)
	}
	if merged.GUI {
		fmt.Println("  gui: true")
	}

	printDryRunVPN(merged)

	fmt.Printf("egress: %s\n", merged.Egress)
	fmt.Println("  allow: " + joinOrDash(merged.EgressEffectiveAllow(), ", "))
	fmt.Println("  deny: " + joinOrDash(merged.EgressDeny, ", "))
	fmt.Printf("  udp: %v\n", merged.EgressUDP)
	if len(merged.HostServices) > 0 {
		fmt.Println("  host_services: " + strings.Join(merged.HostServices, ", "))
	}
	var missing []string
	if merged.Via != "" {
		label, ok := secretPresence("TS_AUTHKEY", merged)
		fmt.Printf("  via: %s (authkey: %s)\n", merged.Via, label)
		if !ok {
			missing = append(missing, "TS_AUTHKEY (via)")
		}
	}
	needsVia := merged.Via != ""
	for _, r := range merged.EgressRoutes {
		fmt.Printf("  route: %s via %s\n", r.Match, r.Via)
		if strings.HasPrefix(r.Via, "headscale:") {
			needsVia = true
		}
	}
	if needsVia && merged.Via == "" {
		// A headscale egress route needs the same auth key even
		// without a VM-level via: (mirrors needsVia in Start).
		if _, ok := secretPresence("TS_AUTHKEY", merged); !ok {
			missing = append(missing, "TS_AUTHKEY (via)")
		}
	}
	secretNames := make([]string, 0, len(merged.EgressSecrets))
	for name := range merged.EgressSecrets {
		secretNames = append(secretNames, name)
	}
	sort.Strings(secretNames)
	for _, name := range secretNames {
		label, ok := secretPresence(name, merged)
		fmt.Printf("  secret %s -> %s: %s\n", name, strings.Join(merged.EgressSecrets[name].Hosts, ", "), label)
		if !ok {
			missing = append(missing, name)
		}
	}
	oauthNames := make([]string, 0, len(merged.OAuth))
	for name := range merged.OAuth {
		oauthNames = append(oauthNames, name)
	}
	sort.Strings(oauthNames)
	for _, name := range oauthNames {
		o := merged.OAuth[name]
		label, ok := secretPresence(o.RefreshSecret, merged)
		fmt.Printf("  oauth %s -> %s: %s\n", name, strings.Join(o.APIHosts, ", "), label)
		if !ok {
			missing = append(missing, o.RefreshSecret)
		}
	}

	fmt.Printf("session: command=%s mode=%s detach=%v\n", dryRunCommand(e, posTemplate, command, merged), mode, rf.detach)
	if notice := injectedSecretNotice(merged, rf.envFlags); notice != "" {
		fmt.Println("  " + notice)
	}
	if rf.keep {
		fmt.Println("  --keep: leave running after the session")
	}
	if rf.rm {
		fmt.Println("  --rm: throwaway, removed after the session")
	}
	var envKeys []string
	for _, entry := range rf.envFlags {
		if k, _, ok := strings.Cut(entry, "="); ok {
			envKeys = append(envKeys, k)
		} else {
			envKeys = append(envKeys, entry)
		}
	}
	seenFiles := map[string]bool{}
	var envFiles []string
	for _, f := range append(append([]string{}, merged.EnvFiles...), rf.envFiles...) {
		if !seenFiles[f] {
			seenFiles[f] = true
			envFiles = append(envFiles, f)
		}
	}
	tplKeys := make([]string, 0, len(merged.SessionEnv))
	for k := range merged.SessionEnv {
		tplKeys = append(tplKeys, k)
	}
	sort.Strings(tplKeys)
	fmt.Printf("  env: --env keys: %s; env files: %s; template env keys: %s\n",
		joinOrDash(envKeys, ", "), joinOrDash(envFiles, ", "), joinOrDash(tplKeys, ", "))

	if len(missing) > 0 {
		return fmt.Errorf("dry-run: missing secret value(s) for: %s (a real run would refuse to start)", strings.Join(missing, ", "))
	}
	return nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// dryRunBuildSteps renders merged.BuildSteps in order. Merge only
// adds a Kind:"group" bucket when the group profile carries build
// fields; when profileApplied and no such bucket exists, a display
// entry is inserted where Merge applied the profile (before the
// project bucket) so an applied runtime-only profile is never
// invisible in the plan. profileApplied must come from
// EffectiveGroup, never from merged.Group alone.
func dryRunBuildSteps(merged *config.VM, profileApplied bool) string {
	steps := make([]config.BuildStep, len(merged.BuildSteps))
	copy(steps, merged.BuildSteps)
	hasGroup := false
	for _, s := range steps {
		if s.Kind == "group" {
			hasGroup = true
		}
	}
	if profileApplied && !hasGroup {
		at := len(steps)
		for i, s := range steps {
			if s.Kind == "project" {
				at = i
				break
			}
		}
		steps = append(steps, config.BuildStep{})
		copy(steps[at+1:], steps[at:])
		steps[at] = config.BuildStep{Kind: "group", Name: merged.Group}
	}
	if len(steps) == 0 {
		return "(none)"
	}
	parts := make([]string, 0, len(steps))
	for _, s := range steps {
		parts = append(parts, s.Kind+":"+s.Name)
	}
	return strings.Join(parts, ", ")
}

func printDryRunVPN(merged *config.VM) {
	if len(merged.VPN) == 0 {
		fmt.Println("vpn: -")
		return
	}
	fmt.Println("vpn: " + strings.Join(merged.VPN, ", "))
	for _, kind := range merged.VPN {
		switch kind {
		case "tailscale":
			if t := merged.Tailscale; t != nil {
				fmt.Printf("  tailscale: login_server=%s accept_routes=%s exit_node=%s advertise_routes=%s advertise_exit_node=%s\n",
					or(t.LoginServer, "-"), dryBool(t.AcceptRoutes), or(t.ExitNode, "-"),
					joinOrDash(t.AdvertiseRoutes, ","), dryBool(t.AdvertiseExitNode))
			} else {
				fmt.Println("  tailscale: (no config)")
			}
			fmt.Println("  TS_AUTHKEY: " + tsAuthkeySource(merged))
		case "wg":
			fmt.Println("  wg: vpn_conf=" + or(merged.VpnConf, "-"))
		case "openconnect":
			if g := merged.Gateway; g != nil {
				fmt.Printf("  openconnect: server=%s user=%s protocol=%s iface=%s auth=%s authgroup=%s os=%s routes=%s\n",
					or(g.Server, "-"), or(g.User, "-"), or(g.Protocol, "-"), or(g.Iface, "-"),
					or(g.Auth, "-"), or(g.AuthGroup, "-"), or(g.OS, "-"), joinOrDash(g.Routes, ","))
			} else {
				fmt.Println("  openconnect: (no config)")
			}
		case "ocserv":
			fmt.Println("  ocserv: (presence only, no client config)")
		default:
			fmt.Println("  " + kind + ": (unknown kind)")
		}
	}
}

func dryBool(p *bool) string {
	if p == nil {
		return "-"
	}
	if *p {
		return "true"
	}
	return "false"
}

func joinOrDash(items []string, sep string) string {
	if len(items) == 0 {
		return "-"
	}
	return strings.Join(items, sep)
}

// groupSource labels where a merged VM's group came from:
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
