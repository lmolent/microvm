package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"microvm/internal/recipe"
)

type namedTemplate struct {
	name string
	spec Spec
}

func (l *Loaded) BuildStepsForTemplate(name string) ([]BuildStep, string, error) {
	t, ok := l.findTemplate(name)
	if !ok {
		return nil, "", fmt.Errorf("unknown template %q", name)
	}
	var chain []namedTemplate
	seen := map[string]bool{}
	cur, curName := t, name
	for {
		if seen[curName] {
			return nil, "", fmt.Errorf("template cycle in from: chain at %q", curName)
		}
		seen[curName] = true
		chain = append([]namedTemplate{{name: curName, spec: cur}}, chain...)
		if cur.From == "" {
			if cur.Base != "" {
				steps, err := chainSteps(l, chain)
				return steps, cur.Base, err
			}
			break
		}
		next, ok := l.findTemplate(cur.From)
		if !ok {
			// Not a template: it is the root base image name.
			rootBase := cur.From
			if cur.Base != "" {
				rootBase = cur.Base
			}
			steps, err := chainSteps(l, chain)
			return steps, rootBase, err
		}
		cur, curName = next, cur.From
	}
	steps, err := chainSteps(l, chain)
	return steps, "debian", err
}

func chainSteps(l *Loaded, chain []namedTemplate) ([]BuildStep, error) {
	done := map[string]bool{}
	stack := map[string]bool{}
	var steps []BuildStep
	for _, nt := range chain {
		var own recipe.Spec
		if len(nt.spec.Use.Items) > 0 {
			if err := l.expandUse(&Spec{}, &steps, nt.spec.Use.Items, done, stack); err != nil {
				return nil, err
			}
		}
		buildFields(&own, nt.spec)
		if !buildStepEmpty(own) {
			steps = append(steps, BuildStep{Kind: "template", Name: nt.name, Spec: own})
		}
	}
	return steps, nil
}

// BuildStep is one cached recipe to stack on top of the resolved base
// image, in order. Kind is "template" (one per used template, shared by
// name) | "global" | "group" | "project" (the caller's own build fields).

type BuildStep struct {
	Kind string
	Name string
	Spec recipe.Spec
}

// mergeTemplateFields merges a template's runtime fields (not build
// fields, not From) into dst. It reuses mergeSpec so every runtime field
// a template may set — VPN, forwards, SSH, disk, kernel, machine, GUI,
// shared, sources, … — propagates through use:/from: expansion instead of
// only the handful previously copied by hand. Composition fields
// (Template/From/Use) are stripped first: the chain resolution already
// handled From, and Use is expanded by the caller before this runs.

func mergeTemplateFields(dst *Spec, t Spec) {
	t.Template, t.From, t.Use = "", "", StringList{}
	mergeSpec(dst, t)
}

// buildFields accumulates a spec's build recipe into a recipe.Spec.

func buildFields(acc *recipe.Spec, s Spec) {
	if len(s.Packages) > 0 {
		acc.Packages = append(acc.Packages, s.Packages...)
	}
	if len(s.Mise.Tools) > 0 {
		if acc.Mise == nil {
			acc.Mise = map[string]string{}
		}
		for k, v := range s.Mise.Tools {
			acc.Mise[k] = v
		}
	}
	if strings.TrimSpace(s.Run) != "" {
		if strings.TrimSpace(acc.Run) != "" {
			acc.Run += "\n"
		}
		acc.Run += strings.TrimSpace(s.Run)
	}
	if len(s.Env) > 0 {
		if acc.Env == nil {
			acc.Env = map[string]string{}
		}
		for k, v := range s.Env {
			acc.Env[k] = v
		}
	}
}

func buildStepEmpty(spec recipe.Spec) bool {
	return len(spec.Packages) == 0 && len(spec.Mise) == 0 && strings.TrimSpace(spec.Run) == ""
}

// expandUse recursively expands a `use:` list into runtime-field merges
// and one BuildStep per template. Each template becomes its own
// Kind:"template" step (nested uses first), so it is built and cached
// once under its own name and shared by every VM that uses it —
// instead of being folded into a per-VM bucket (e.g. project-<vm>)
// that rebuilds the same content under a different filename.
// done tracks already-expanded templates (shared across the whole
// Merge, so a template used twice builds once); stack detects cycles.

func (l *Loaded) expandUse(dst *Spec, steps *[]BuildStep, uses []string, done map[string]bool, stack map[string]bool) error {
	for _, name := range uses {
		if done[name] {
			continue
		}
		if stack[name] {
			return fmt.Errorf("template cycle in use: %q", name)
		}
		t, ok := l.findTemplate(name)
		if !ok {
			return fmt.Errorf("unknown template %q in use: (not defined in templates:)", name)
		}
		stack[name] = true
		if len(t.Use.Items) > 0 {
			if err := l.expandUse(dst, steps, t.Use.Items, done, stack); err != nil {
				return err
			}
		}
		delete(stack, name)
		done[name] = true
		mergeTemplateFields(dst, t)
		var own recipe.Spec
		buildFields(&own, t)
		if !buildStepEmpty(own) {
			*steps = append(*steps, BuildStep{Kind: "template", Name: name, Spec: own})
		}
	}
	return nil
}

// resolveFromChain walks a `from:` reference down to its root base image,
// returning the templates root-first plus the root base name.

func (l *Loaded) resolveFromChain(from string) ([]namedTemplate, string, error) {
	var chain []namedTemplate
	seen := map[string]bool{}
	cur := from
	for cur != "" {
		t, ok := l.findTemplate(cur)
		if !ok {
			// Not a template: it is the root base image name.
			return chain, cur, nil
		}
		if seen[cur] {
			return nil, "", fmt.Errorf("template cycle in from: chain at %q", cur)
		}
		seen[cur] = true
		chain = append([]namedTemplate{{name: cur, spec: t}}, chain...)
		cur = t.From
		if cur == "" {
			cur = t.Base
		}
	}
	return chain, "debian", nil
}

// applyRecipe expands a template's `template:` preset and `use:` mixins
// into dst, appending one Kind:"template" BuildStep per template to
// steps. Only src's own build fields accumulate into step (the caller's
// bucket, e.g. global/project), so templates stay shared and a VM's own
// packages never pollute a template layer.

func (l *Loaded) applyRecipe(dst *Spec, src Spec, steps *[]BuildStep, step *recipe.Spec, done, stack map[string]bool) error {
	if src.Template != "" {
		t, ok := l.findTemplate(src.Template)
		if !ok {
			if isOSBase(src.Template) {
				// Legacy alias: `template: debian` means `from: debian`.
				if dst.From == "" {
					dst.From = src.Template
				}
				dst.Base = src.Template
			} else {
				return fmt.Errorf("template %q is not a defined preset — use base: for a rootfs template (debian|ubuntu|alpine)", src.Template)
			}
		} else {
			if len(t.Use.Items) > 0 {
				if err := l.expandUse(dst, steps, t.Use.Items, done, stack); err != nil {
					return err
				}
			}
			mergeTemplateFields(dst, t)
			var own recipe.Spec
			buildFields(&own, t)
			if !buildStepEmpty(own) {
				*steps = append(*steps, BuildStep{Kind: "template", Name: src.Template, Spec: own})
			}
			dst.presetName = src.Template
		}
	}
	if len(src.Use.Items) > 0 {
		if err := l.expandUse(dst, steps, src.Use.Items, done, stack); err != nil {
			return err
		}
	}
	mergeSpec(dst, src)
	buildFields(step, src)
	return nil
}

// Merge resolves one VM to its effective definition.

func vpnKindsOrEmpty(v *VPNConfig) []string {
	if v == nil {
		return nil
	}
	return v.Kinds()
}

func (l *Loaded) Merge(name string) (*VM, error) {
	// base defaults
	spec := Spec{
		Base:      DefaultBase,
		CPUs:      intPtr(DefaultCPUs),
		Mem:       sizePtr(DefaultMem),
		MaxMem:    sizePtr(DefaultMaxMem),
		SSH:       &SSHSpec{User: DefaultUser},
		VPN:       VPNConfigForKind(DefaultVPN),
		Init:      strPtr(DefaultInit),
		GroupApps: boolPtr(true),
		Egress:    strPtr("open"),
		EgressUDP: boolPtr(false),
		GuestSudo: boolPtr(true),
	}
	// Determine the effective `from:` before expanding: highest-priority source wins.
	var effectiveFrom string
	for _, f := range []*File{l.Adhoc, l.Global, l.Project} {
		if f == nil {
			continue
		}
		if f.Defaults.From != "" {
			effectiveFrom = f.Defaults.From
		} else if f.Defaults.Template != "" && isOSBase(f.Defaults.Template) {
			if _, ok := l.findTemplate(f.Defaults.Template); !ok {
				effectiveFrom = f.Defaults.Template
			}
		}
		if vm, ok := f.VMs[name]; ok && vm.From != "" {
			effectiveFrom = vm.From
		} else if vm, ok := f.VMs[name]; ok && vm.Template != "" && isOSBase(vm.Template) {
			if _, ok := l.findTemplate(vm.Template); !ok {
				effectiveFrom = vm.Template
			}
		}
	}
	done := map[string]bool{}
	stack := map[string]bool{}
	// 1. from: chain (root-first): runtime fields first, one BuildStep
	//    per template.
	var steps []BuildStep
	if effectiveFrom != "" {
		chain, rootBase, err := l.resolveFromChain(effectiveFrom)
		if err != nil {
			return nil, err
		}
		spec.Base = rootBase
		for _, nt := range chain {
			var own recipe.Spec
			if len(nt.spec.Use.Items) > 0 {
				if err := l.expandUse(&spec, &steps, nt.spec.Use.Items, done, stack); err != nil {
					return nil, err
				}
			}
			mergeTemplateFields(&spec, nt.spec)
			buildFields(&own, nt.spec)
			if !buildStepEmpty(own) {
				steps = append(steps, BuildStep{Kind: "template", Name: nt.name, Spec: own})
			}
		}
	}
	// 2. Global defaults (one "global" BuildStep).
	useReset := false
	for _, f := range []*File{l.Project} {
		if f != nil && f.Defaults.Use.Set && len(f.Defaults.Use.Items) == 0 {
			useReset = true
		}
	}
	for _, f := range []*File{l.Global, l.Project} {
		if f == nil {
			continue
		}
		if vm, ok := f.VMs[name]; ok && vm.Use.Set && len(vm.Use.Items) == 0 {
			useReset = true
		}
	}
	if l.Adhoc != nil {
		if vm, ok := l.Adhoc.VMs[name]; ok && vm.Use.Set && len(vm.Use.Items) == 0 {
			useReset = true
		}
	}
	// templates.default fallback: lowest precedence, only when no source
	// names a template. An explicit non-empty `use:` counts as naming
	// something too — otherwise a global `use: [opencode, agy]` would
	// still get the `default` preset stacked on top, installing the same
	// tools twice and letting `default`'s command win over the ones the
	// user actually composed.
	namesTemplate := func(s Spec) bool {
		return s.Template != "" || (s.Use.Set && len(s.Use.Items) > 0)
	}
	hasTemplate := false
	for _, f := range []*File{l.Adhoc, l.Global, l.Project} {
		if f == nil {
			continue
		}
		if namesTemplate(f.Defaults) {
			hasTemplate = true
		}
		if vm, ok := f.VMs[name]; ok && namesTemplate(vm) {
			hasTemplate = true
		}
	}
	if !hasTemplate && !useReset {
		if t, ok := l.findTemplate("default"); ok {
			var defStep recipe.Spec
			if len(t.Use.Items) > 0 {
				if err := l.expandUse(&spec, &steps, t.Use.Items, done, stack); err != nil {
					return nil, err
				}
			}
			mergeTemplateFields(&spec, t)
			buildFields(&defStep, t)
			spec.presetName = "default"
			if !buildStepEmpty(defStep) {
				steps = append(steps, BuildStep{Kind: "template", Name: "default", Spec: defStep})
			}
		}
	}
	var globalStep recipe.Spec
	if l.Global != nil {
		gd := l.Global.Defaults
		if useReset {
			gd.Use = StringList{}
		}
		if err := l.applyRecipe(&spec, gd, &steps, &globalStep, done, stack); err != nil {
			return nil, err
		}
	}
	if !buildStepEmpty(globalStep) {
		steps = append(steps, BuildStep{Kind: "global", Name: "global", Spec: globalStep})
	}
	// Directory profile (global only): above global defaults, below
	// the project microvm.yaml, so repo config still composes.
	if prof := l.matchingProfile(); prof != nil && len(prof.Use) > 0 {
		// Profiles are only a `use:` carrier: their templates become
		// shared Kind:"template" steps, not a profile-named bucket.
		if err := l.expandUse(&spec, &steps, prof.Use, done, stack); err != nil {
			return nil, err
		}
	}
	// 3. Project defaults + VM specs (one "project" BuildStep).
	var projectStep recipe.Spec
	if l.Project != nil {
		pd := l.Project.Defaults
		// A VM-level `use: []` resets inherited uses from ALL lower
		// sources, not just global defaults.
		if useReset {
			pd.Use = StringList{}
		}
		if err := l.applyRecipe(&spec, pd, &steps, &projectStep, done, stack); err != nil {
			return nil, err
		}
	}
	// Group profile (global only): when the merged-so-far VM has a
	// group (from defaults, flat config, or a VM spec), merge the
	// group's Spec underneath the VM specs below. Effective group
	// priority: VM specs (Adhoc, Global, Project; last wins) over
	// project defaults over global defaults.
	if groupName := l.EffectiveGroup(name); groupName != "" {
		var g Spec
		var ok bool
		if l.Global != nil {
			g, ok = l.Global.Groups[groupName]
		}
		if !ok {
			return nil, fmt.Errorf("VM %q: unknown group %q (not defined in the global config)", name, groupName)
		}
		var groupStep recipe.Spec
		if err := l.applyRecipe(&spec, g, &steps, &groupStep, done, stack); err != nil {
			return nil, err
		}
		if !buildStepEmpty(groupStep) {
			steps = append(steps, BuildStep{Kind: "group", Name: groupName, Spec: groupStep})
		}
	}
	for _, f := range []*File{l.Adhoc, l.Global, l.Project} {
		if f == nil {
			continue
		}
		if vm, ok := f.VMs[name]; ok {
			if err := l.applyRecipe(&spec, vm, &steps, &projectStep, done, stack); err != nil {
				return nil, err
			}
		}
	}
	if !buildStepEmpty(projectStep) {
		steps = append(steps, BuildStep{Kind: "project", Name: name, Spec: projectStep})
	}
	// Env precedence: MICROVM_CPUS / MICROVM_MEM / MICROVM_BASE sit above
	// global/project config, below flags. Flags are already encoded in
	// an adhoc spec (persisted by `run`), so adhoc VMs skip env —
	// otherwise MICROVM_CPUS would override an explicit --cpus.
	// MICROVM_TEMPLATE stays create-only: template expansion above is
	// already done by this point. Invalid values are ignored, matching
	// the `run` create path.
	var isAdhoc bool
	if l.Adhoc != nil {
		_, isAdhoc = l.Adhoc.VMs[name]
	}
	if !isAdhoc {
		if v := os.Getenv("MICROVM_CPUS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 1 {
				spec.CPUs = intPtr(n)
			}
		}
		if v := os.Getenv("MICROVM_MEM"); v != "" {
			if b, err := ParseSize(v); err == nil {
				spec.Mem = sizePtr(b)
			}
		}
		if v := os.Getenv("MICROVM_BASE"); v != "" {
			spec.Base = v
		}
	}
	if err := validate(name, &spec); err != nil {
		return nil, err
	}
	vm := &VM{
		Name:       name,
		Template:   spec.presetName,
		Base:       spec.Base,
		From:       "",
		ImageURL:   spec.ImageURL,
		CPUs:       *spec.CPUs,
		Mem:        int64(*spec.Mem),
		MaxMem:     int64(*spec.MaxMem),
		Forwards:   spec.Forwards,
		SSH:        *spec.SSH,
		VPN:        vpnKindsOrEmpty(spec.VPN),
		Init:       *spec.Init,
		Kernel:     KernelSpec{},
		Machine:    DefaultMachine,
		MemMode:    DefaultMemMode,
		Source:     "defaults + vms",
		BuildSteps: steps,
		SessionEnv: spec.Env,
	}
	if spec.Shared != nil {
		p, err := ExpandPath(*spec.Shared)
		if err != nil {
			return nil, err
		}
		vm.Shared = p
	}
	vm.SharedMode = "rw"
	if spec.SharedMode != nil {
		vm.SharedMode = *spec.SharedMode
	}
	vm.ShareDriver = "auto"
	if spec.ShareDriver != nil {
		vm.ShareDriver = *spec.ShareDriver
	}
	vm.ImageSource = "auto"
	if spec.ImageSource != nil {
		vm.ImageSource = *spec.ImageSource
	}
	if spec.SharedAtHost != nil {
		vm.SharedAtHost = *spec.SharedAtHost
	}
	if len(spec.Mounts) > 0 {
		vm.Mounts = dedupMounts(spec.Mounts, vm.SharedAtHost, vm.SSH.User)
	}
	if spec.Command != nil {
		vm.Command = *spec.Command
	}
	if spec.Autostart != nil {
		vm.Autostart = *spec.Autostart
	}
	if spec.VPN != nil && spec.VPN.WG != nil && spec.VPN.WG.VpnConf != nil {
		vm.VpnConf = *spec.VPN.WG.VpnConf
	}
	if spec.TsAuthkey != nil {
		vm.TsAuthkey = *spec.TsAuthkey
	}
	if spec.Kernel != nil {
		vm.Kernel = *spec.Kernel
	}
	// Common `source:` policy overrides the legacy per-artifact fields.
	if spec.Source != nil {
		vm.ImageSource = *spec.Source
		vm.Kernel.Source = *spec.Source
	}
	if spec.Machine != nil {
		vm.Machine = *spec.Machine
	}
	if spec.MemMode != nil {
		vm.MemMode = *spec.MemMode
	} else if vm.Machine == "microvm" {
		// virtio-mem does not work on the microvm machine (QEMU: no
		// hotplug support there); fall back to the only mode it supports.
		vm.MemMode = "balloon"
	}
	if spec.Disk != nil {
		vm.Disk = int64(*spec.Disk)
	}
	if spec.Ephemeral != nil {
		vm.Ephemeral = *spec.Ephemeral
	}
	vm.EnvFiles = spec.EnvFiles
	if spec.Group != nil {
		vm.Group = *spec.Group
	}
	if spec.AllowSensitive != nil {
		vm.AllowSensitive = *spec.AllowSensitive
	}
	vm.InheritGlobalSecrets = spec.InheritGlobalSecrets
	if spec.GUI != nil {
		vm.GUI = *spec.GUI
	}
	if spec.WindowColor != nil {
		vm.WindowColor, _ = ResolveWindowColor(*spec.WindowColor)
	}
	if spec.GroupApps != nil {
		vm.GroupApps = *spec.GroupApps
	}
	if spec.AudioCapture != nil {
		vm.AudioCapture = *spec.AudioCapture
	}
	vm.SSHAgentKeys = spec.SSHAgentKeys
	vm.Egress = egressModeOf(&spec)
	vm.EgressAllow = spec.EgressAllow
	vm.EgressDeny = spec.EgressDeny
	vm.EgressHTTPDeny = spec.EgressHTTPDeny
	vm.EgressDLPSecrets = spec.EgressDLPSecrets
	vm.EgressUDPAllow = spec.EgressUDPAllow
	vm.HostServices = spec.HostServices
	vm.EgressSecrets = spec.EgressSecrets
	if spec.EgressUDP != nil {
		vm.EgressUDP = *spec.EgressUDP
	}
	if spec.GuestSudo != nil {
		vm.GuestSudo = *spec.GuestSudo
	} else {
		vm.GuestSudo = true
	}
	if spec.IdleTimeout != nil {
		vm.IdleTimeout = *spec.IdleTimeout
	}
	if spec.Compose != nil {
		vm.Compose = *spec.Compose
	}
	if spec.K3s != nil {
		vm.K3s = *spec.K3s
	}
	if spec.K3sManifests != nil {
		vm.K3sManifests = *spec.K3sManifests
	}
	if spec.VPN != nil {
		vm.Gateway = spec.VPN.OpenConnect
		vm.Tailscale = spec.VPN.Tailscale
	}
	if spec.SlirpSubnet != nil {
		vm.SlirpSubnet = *spec.SlirpSubnet
	}
	vm.CaCerts = spec.CaCerts
	vm.OAuth = spec.OAuth
	vm.EgressRoutes = spec.EgressRoutes
	if spec.Via != nil {
		vm.Via = *spec.Via
	}
	vm.Apps = spec.Apps
	for i := range vm.SSH.Keys {
		p, err := ExpandPath(vm.SSH.Keys[i])
		if err != nil {
			return nil, err
		}
		vm.SSH.Keys[i] = p
	}
	return vm, nil
}

// dedupMounts drops earlier mounts whose guest target duplicates a later
// one (last wins), keeping order otherwise.

func dedupMounts(mounts []Mount, sharedAtHost bool, guestUser string) []Mount {
	targetOf := func(m Mount) string {
		if to := m.EffectiveTo(sharedAtHost); to != "" {
			return expandGuestTarget(to, guestUser)
		}
		if m.Host != "" {
			return "/workspace/" + baseOf(m.Host)
		}
		return ""
	}
	seen := map[string]bool{}
	out := make([]Mount, 0, len(mounts))
	for i := len(mounts) - 1; i >= 0; i-- {
		if t := targetOf(mounts[i]); t != "" && !seen[t] {
			seen[t] = true
			out = append([]Mount{mounts[i]}, out...)
		}
	}
	return out
}

func expandGuestTarget(p, guestUser string) string {
	if p == "~" {
		return "/home/" + guestUser
	}
	if strings.HasPrefix(p, "~/") {
		return "/home/" + guestUser + p[1:]
	}
	return p
}

func baseOf(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// mergeVPNConfig merges src into dst kind by kind, field-wise
// within a kind, so a layer setting only `tailscale` does not
// wipe a `wg` set by an earlier layer (and vice versa).
func mergeVPNConfig(dst **VPNConfig, src *VPNConfig) {
	if *dst == nil {
		*dst = &VPNConfig{}
	}
	if src.OpenConnect != nil {
		if (*dst).OpenConnect == nil {
			cp := *src.OpenConnect
			(*dst).OpenConnect = &cp
		} else {
			mergeGatewaySpec((*dst).OpenConnect, src.OpenConnect)
		}
	}
	if src.WG != nil {
		if (*dst).WG == nil {
			cp := *src.WG
			(*dst).WG = &cp
		} else if src.WG.VpnConf != nil {
			(*dst).WG.VpnConf = src.WG.VpnConf
		}
	}
	if src.Tailscale != nil {
		if (*dst).Tailscale == nil {
			cp := *src.Tailscale
			(*dst).Tailscale = &cp
		} else {
			mergeTailscaleSpec((*dst).Tailscale, src.Tailscale)
		}
	}
	if src.OCServ != nil && (*dst).OCServ == nil {
		(*dst).OCServ = src.OCServ
	}
}

func mergeTailscaleSpec(dst, src *TailscaleSpec) {
	if src.LoginServer != "" {
		dst.LoginServer = src.LoginServer
	}
	if src.AcceptRoutes != nil {
		dst.AcceptRoutes = src.AcceptRoutes
	}
	if src.ExitNode != "" {
		dst.ExitNode = src.ExitNode
	}
	if len(src.AdvertiseRoutes) > 0 {
		dst.AdvertiseRoutes = src.AdvertiseRoutes
	}
	if src.AdvertiseExitNode != nil {
		dst.AdvertiseExitNode = src.AdvertiseExitNode
	}
}

func mergeGatewaySpec(dst, src *GatewaySpec) {
	if src.Protocol != "" {
		dst.Protocol = src.Protocol
	}
	if src.Iface != "" {
		dst.Iface = src.Iface
	}
	if src.Server != "" {
		dst.Server = src.Server
	}
	if src.User != "" {
		dst.User = src.User
	}
	if src.AuthGroup != "" {
		dst.AuthGroup = src.AuthGroup
	}
	if src.OS != "" {
		dst.OS = src.OS
	}
	if src.TokenMode != "" {
		dst.TokenMode = src.TokenMode
	}
	if src.Stokenrc != "" {
		dst.Stokenrc = src.Stokenrc
	}
	if src.CSDWrapper != "" {
		dst.CSDWrapper = src.CSDWrapper
	}
	if src.Auth != "" {
		dst.Auth = src.Auth
	}
	if len(src.ServerCerts) > 0 {
		dst.ServerCerts = src.ServerCerts
	}
	if len(src.ServerCertPins) > 0 {
		dst.ServerCertPins = src.ServerCertPins
	}
	if len(src.Routes) > 0 {
		dst.Routes = src.Routes
	}
	if src.ReconnectTimeout != 0 {
		dst.ReconnectTimeout = src.ReconnectTimeout
	}
	if src.ForceDPD != nil {
		dst.ForceDPD = src.ForceDPD
	}
	if src.PasswordStdin {
		dst.PasswordStdin = true
	}
}

// DefaultGroup returns the group inherited from defaults alone:
// project defaults over global defaults, "" when neither sets one.
// `run` persists this into a new adhoc spec so the group survives
// commands run from outside the project directory.
func DefaultGroup(l *Loaded) string {
	if l == nil {
		return ""
	}
	group := ""
	if l.Global != nil && l.Global.Defaults.Group != nil && *l.Global.Defaults.Group != "" {
		group = *l.Global.Defaults.Group
	}
	if l.Project != nil && l.Project.Defaults.Group != nil && *l.Project.Defaults.Group != "" {
		group = *l.Project.Defaults.Group
	}
	return group
}

// EffectiveGroup resolves the group a VM would carry after
// defaults and VM specs merge: VM specs win (Adhoc, then
// Global, then Project; last non-empty wins), over project
// defaults, over global defaults. Groups set only by template
// expansion are ignored, matching Merge's group-profile
// application.
func (l *Loaded) EffectiveGroup(name string) string {
	group := ""
	if l.Global != nil && l.Global.Defaults.Group != nil {
		group = *l.Global.Defaults.Group
	}
	if l.Project != nil && l.Project.Defaults.Group != nil {
		group = *l.Project.Defaults.Group
	}
	for _, f := range []*File{l.Adhoc, l.Global, l.Project} {
		if f == nil {
			continue
		}
		if vm, ok := f.VMs[name]; ok && vm.Group != nil && *vm.Group != "" {
			group = *vm.Group
		}
	}
	return group
}

func mergeSpec(dst *Spec, src Spec) {
	if src.Template != "" {
		dst.Template = src.Template
	}
	if src.Base != "" {
		dst.Base = src.Base
	}
	if src.Use.Set {
		dst.Use = src.Use
	}
	if len(src.Env) > 0 {
		if dst.Env == nil {
			dst.Env = map[string]string{}
		}
		for k, v := range src.Env {
			dst.Env[k] = v
		}
	}
	if src.Command != nil {
		dst.Command = src.Command
	}
	if src.From != "" {
		dst.From = src.From
	}
	if src.ImageURL != "" {
		dst.ImageURL = src.ImageURL
	}
	if src.CPUs != nil {
		dst.CPUs = src.CPUs
	}
	if src.Mem != nil {
		dst.Mem = src.Mem
	}
	if src.MaxMem != nil {
		dst.MaxMem = src.MaxMem
	}
	if src.Shared != nil {
		dst.Shared = src.Shared
	}
	if src.SharedMode != nil {
		dst.SharedMode = src.SharedMode
	}
	if src.ShareDriver != nil {
		dst.ShareDriver = src.ShareDriver
	}
	if src.SharedAtHost != nil {
		dst.SharedAtHost = src.SharedAtHost
	}
	if len(src.Mounts) > 0 {
		dst.Mounts = append(dst.Mounts, src.Mounts...)
	}
	if src.Autostart != nil {
		dst.Autostart = src.Autostart
	}
	if src.ImageSource != nil {
		dst.ImageSource = src.ImageSource
	}
	if src.Source != nil {
		dst.Source = src.Source
	}
	if len(src.Forwards) > 0 {
		dst.Forwards = append(dst.Forwards, src.Forwards...)
	}
	if src.SSH != nil {
		if dst.SSH == nil {
			dst.SSH = &SSHSpec{}
		}
		if src.SSH.User != "" {
			dst.SSH.User = src.SSH.User
		}
		if src.SSH.Port != 0 {
			dst.SSH.Port = src.SSH.Port
		}
		dst.SSH.Keys = append(dst.SSH.Keys, src.SSH.Keys...)
	}
	if src.VPN != nil {
		if src.VPN.Empty() {
			// An explicit `vpn: none` clears every kind set by
			// lower layers; per-kind merging alone would no-op.
			dst.VPN = &VPNConfig{}
		} else {
			mergeVPNConfig(&dst.VPN, src.VPN)
		}
	}
	if src.SlirpSubnet != nil {
		dst.SlirpSubnet = src.SlirpSubnet
	}
	if src.TsAuthkey != nil {
		dst.TsAuthkey = src.TsAuthkey
	}
	if src.Init != nil {
		dst.Init = src.Init
	}
	if src.Kernel != nil {
		dst.Kernel = src.Kernel
	}
	if src.Machine != nil {
		dst.Machine = src.Machine
	}
	if src.MemMode != nil {
		dst.MemMode = src.MemMode
	}
	if src.Disk != nil {
		dst.Disk = src.Disk
	}
	if len(src.EnvFiles) > 0 {
		dst.EnvFiles = append(dst.EnvFiles, src.EnvFiles...)
	}
	if src.Group != nil {
		dst.Group = src.Group
	}
	if src.AllowSensitive != nil {
		dst.AllowSensitive = src.AllowSensitive
	}
	if src.InheritGlobalSecrets != nil {
		dst.InheritGlobalSecrets = src.InheritGlobalSecrets
	}
	if src.Ephemeral != nil {
		dst.Ephemeral = src.Ephemeral
	}
	if src.Apps != nil {
		dst.Apps = src.Apps
	}
	if src.GUI != nil {
		dst.GUI = src.GUI
	}
	if src.WindowColor != nil {
		dst.WindowColor = src.WindowColor
	}
	if src.GroupApps != nil {
		dst.GroupApps = src.GroupApps
	}
	if src.AudioCapture != nil {
		dst.AudioCapture = src.AudioCapture
	}
	if src.Egress != nil {
		dst.Egress = src.Egress
	}
	if len(src.EgressAllow) > 0 {
		dst.EgressAllow = append(dst.EgressAllow, src.EgressAllow...)
	}
	if len(src.EgressDeny) > 0 {
		dst.EgressDeny = append(dst.EgressDeny, src.EgressDeny...)
	}
	if len(src.EgressHTTPDeny) > 0 {
		dst.EgressHTTPDeny = append(dst.EgressHTTPDeny, src.EgressHTTPDeny...)
	}
	if len(src.EgressDLPSecrets) > 0 {
		dst.EgressDLPSecrets = append(dst.EgressDLPSecrets, src.EgressDLPSecrets...)
	}
	if src.EgressUDP != nil {
		dst.EgressUDP = src.EgressUDP
	}
	if len(src.EgressUDPAllow) > 0 {
		dst.EgressUDPAllow = append(dst.EgressUDPAllow, src.EgressUDPAllow...)
	}
	if len(src.HostServices) > 0 {
		dst.HostServices = append(dst.HostServices, src.HostServices...)
	}
	if len(src.EgressSecrets) > 0 {
		if dst.EgressSecrets == nil {
			dst.EgressSecrets = map[string]EgressSecret{}
		}
		for k, v := range src.EgressSecrets {
			dst.EgressSecrets[k] = v
		}
	}
	if src.GuestSudo != nil {
		dst.GuestSudo = src.GuestSudo
	}
	if src.IdleTimeout != nil {
		dst.IdleTimeout = src.IdleTimeout
	}
	if src.Compose != nil {
		dst.Compose = src.Compose
	}
	if src.K3s != nil {
		dst.K3s = src.K3s
	}
	if src.K3sManifests != nil {
		dst.K3sManifests = src.K3sManifests
	}
	if len(src.CaCerts) > 0 {
		dst.CaCerts = append(dst.CaCerts, src.CaCerts...)
	}
	if len(src.OAuth) > 0 {
		if dst.OAuth == nil {
			dst.OAuth = map[string]OAuthSpec{}
		}
		for k, v := range src.OAuth {
			dst.OAuth[k] = v
		}
	}
	if src.Via != nil {
		dst.Via = src.Via
	}
	if len(src.EgressRoutes) > 0 {
		dst.EgressRoutes = append(dst.EgressRoutes, src.EgressRoutes...)
	}
	if len(src.SSHAgentKeys) > 0 {
		dst.SSHAgentKeys = append(dst.SSHAgentKeys, src.SSHAgentKeys...)
	}
}
