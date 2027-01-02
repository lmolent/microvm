package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"microvm/internal/config"
	"microvm/internal/image"
	"microvm/internal/kernel"
	"microvm/internal/paths"
	"microvm/internal/recipe"
	"microvm/templates"
)

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Print a quickstart config or write a config file",
		Long:  "Print a short quickstart (no argument), the full reference (`example`), or write a config file (`init`).",
		Example: `  microvm config example
  microvm config init --global`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Print(config.QuickstartTemplate())
			return nil
		},
	}
	example := &cobra.Command{
		Use:   "example",
		Short: "Print the full configuration reference",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Print(config.Template())
		},
	}
	var globalFlag, force bool
	var pathFlag string
	initCmd := &cobra.Command{
		Use:   "init [DIR]",
		Short: "Write a config file (./microvm.yaml, or --global / --path P)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigInit(args, globalFlag, pathFlag, force)
		},
	}
	initCmd.Flags().BoolVar(&globalFlag, "global", false, "write personal defaults to $XDG_CONFIG_HOME/microvm/config.yaml (default ~/.config/microvm/config.yaml)")
	initCmd.Flags().StringVar(&pathFlag, "path", "", "write to this path instead of <DIR>/microvm.yaml")
	initCmd.Flags().BoolVar(&force, "force", false, "overwrite an existing target file (kept as <target>.bak)")
	cmd.AddCommand(example, initCmd, newCheckCmd())
	return cmd
}

func runConfigInit(pos []string, globalFlag bool, pathFlag string, force bool) error {
	if globalFlag && pathFlag != "" {
		return usageErr("--global and --path are mutually exclusive")
	}
	body := config.ProjectTemplate()
	target := "microvm.yaml"
	switch {
	case globalFlag:
		body = config.GlobalTemplate()
		target = paths.GlobalConfig()
	case pathFlag != "":
		target = pathFlag
	case len(pos) == 1:
		target = filepath.Join(pos[0], "microvm.yaml")
	}
	if _, err := os.Stat(target); err == nil {
		if !force {
			return fmt.Errorf("%s already exists (use --force to overwrite)", target)
		}
		// Never clobber a previous backup: .bak, then .bak.1, .bak.2, ...
		bak := target + ".bak"
		for i := 1; ; i++ {
			if _, err := os.Stat(bak); os.IsNotExist(err) {
				break
			}
			bak = fmt.Sprintf("%s.bak.%d", target, i)
		}
		if err := os.Rename(target, bak); err != nil {
			return fmt.Errorf("back up %s: %w", target, err)
		}
	}
	if dir := filepath.Dir(target); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	// Configs can hold credentials (ts_authkey:, inline mounts):
	// keep them owner-only.
	if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
		return err
	}
	fmt.Printf("wrote %s\n", target)
	return nil
}

// displayHostPath renders an absolute host path under the user's home
// as ~/… for display only.

func templateView(t config.Spec) map[string]any {
	v := map[string]any{}
	put := func(k string, val any) { v[k] = val }
	if t.Template != "" {
		put("template", t.Template)
	}
	if t.From != "" {
		put("from", t.From)
	}
	if t.Base != "" {
		put("base", t.Base)
	}
	if t.ImageURL != "" {
		put("image_url", t.ImageURL)
	}
	if t.Use.Set {
		put("use", t.Use.Items)
	}
	if len(t.Packages) > 0 {
		put("packages", t.Packages)
	}
	if len(t.Mise.Tools) > 0 {
		names := make([]string, 0, len(t.Mise.Tools))
		for n := range t.Mise.Tools {
			names = append(names, n)
		}
		sort.Strings(names)
		tools := make([]string, 0, len(names))
		for _, n := range names {
			if t.Mise.Tools[n] == "latest" {
				tools = append(tools, n)
			} else {
				tools = append(tools, n+"@"+t.Mise.Tools[n])
			}
		}
		put("mise", tools)
	}
	if strings.TrimSpace(t.Run) != "" {
		put("run", t.Run)
	}
	if len(t.Env) > 0 {
		put("env", t.Env)
	}
	if t.CPUs != nil {
		put("cpus", *t.CPUs)
	}
	if t.Mem != nil {
		put("mem", int64(*t.Mem))
	}
	if t.MaxMem != nil {
		put("max_mem", int64(*t.MaxMem))
	}
	if t.Shared != nil {
		put("shared", *t.Shared)
	}
	if t.SharedMode != nil {
		put("shared_mode", *t.SharedMode)
	}
	if t.ShareDriver != nil {
		put("share_driver", *t.ShareDriver)
	}
	if t.SharedAtHost != nil {
		put("shared_at_host", *t.SharedAtHost)
	}
	if len(t.Mounts) > 0 {
		// Display host paths in ~ form: load-time resolution expands
		// them to absolute paths, and `template show` output gets
		// pasted into issues/chats — do not leak the host home dir.
		mounts := make([]config.Mount, len(t.Mounts))
		for i, m := range t.Mounts {
			mounts[i] = m
			mounts[i].Host = displayHostPath(m.Host)
		}
		put("mounts", mounts)
	}
	if t.Autostart != nil {
		put("autostart", *t.Autostart)
	}
	if t.ImageSource != nil {
		put("image_source", *t.ImageSource)
	}
	if t.Source != nil {
		put("source", *t.Source)
	}
	if len(t.Forwards) > 0 {
		fw := make([]string, 0, len(t.Forwards))
		for _, f := range t.Forwards {
			if f.Proto == "udp" {
				fw = append(fw, fmt.Sprintf("%d:%d/udp", f.Host, f.Guest))
			} else {
				fw = append(fw, fmt.Sprintf("%d:%d", f.Host, f.Guest))
			}
		}
		put("forwards", fw)
	}
	if t.SSH != nil {
		put("ssh", t.SSH)
	}
	if t.VPN != nil {
		put("vpn", t.VPN.String())
	}
	if t.TsAuthkey != nil {
		put("ts_authkey", *t.TsAuthkey)
	}
	if len(t.Apps) > 0 {
		put("apps", t.Apps)
	}
	if t.Kernel != nil {
		put("kernel", t.Kernel)
	}
	if t.Command != nil {
		put("command", *t.Command)
	}
	if t.Init != nil {
		put("init", *t.Init)
	}
	if t.Machine != nil {
		put("machine", *t.Machine)
	}
	if t.MemMode != nil {
		put("memory_mode", *t.MemMode)
	}
	if t.Disk != nil {
		put("disk", int64(*t.Disk))
	}
	if len(t.EnvFiles) > 0 {
		put("env_file", t.EnvFiles)
	}
	if t.Group != nil {
		put("group", *t.Group)
	}
	if t.AllowSensitive != nil {
		put("allow_sensitive", *t.AllowSensitive)
	}
	if t.Ephemeral != nil {
		put("ephemeral", *t.Ephemeral)
	}
	if t.GUI != nil {
		put("gui", *t.GUI)
	}
	if t.WindowColor != nil {
		put("window_color", *t.WindowColor)
	}
	if t.GroupApps != nil {
		put("group_apps", *t.GroupApps)
	}
	if t.AudioCapture != nil {
		put("audio_capture", *t.AudioCapture)
	}
	if t.Compose != nil {
		put("compose", *t.Compose)
	}
	if t.K3s != nil {
		put("k3s", *t.K3s)
	}
	if t.K3sManifests != nil {
		put("k3s_manifests", *t.K3sManifests)
	}
	return v
}

// templateSummary is a one-line description of a template spec for `template list`.

func templateSummary(t config.Spec) string {
	if strings.TrimSpace(t.Description) != "" {
		return t.Description
	}
	var parts []string
	if len(t.Use.Items) > 0 {
		parts = append(parts, "use: ["+strings.Join(t.Use.Items, ", ")+"]")
	}
	if len(t.Packages) > 0 {
		parts = append(parts, "packages: ["+strings.Join(t.Packages, ", ")+"]")
	}
	if len(t.Mise.Tools) > 0 {
		names := make([]string, 0, len(t.Mise.Tools))
		for n := range t.Mise.Tools {
			names = append(names, n)
		}
		sort.Strings(names)
		parts = append(parts, "mise: ["+strings.Join(names, ", ")+"]")
	}
	if strings.TrimSpace(t.Run) != "" {
		parts = append(parts, "run")
	}
	if len(t.Mounts) > 0 {
		parts = append(parts, fmt.Sprintf("mounts: %d", len(t.Mounts)))
	}
	if t.Command != nil && *t.Command != "" {
		parts = append(parts, "command: "+*t.Command)
	}
	if len(parts) == 0 {
		return "(empty)"
	}
	return strings.Join(parts, ", ")
}

// newTemplateCmd lists/shows guest image templates.

func newTemplateCmd() *cobra.Command {
	var jsonFlag bool
	var outFmt string
	cmd := &cobra.Command{
		Use:   "template",
		Short: "List, inspect, build or export templates",
		Long:  "List, inspect, build or export templates (config templates and built-in presets).",
		Example: `  microvm template
  microvm template show opencode`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTemplateList(jsonFlag, outFmt)
		},
	}
	addOutputFlags(cmd, &jsonFlag, &outFmt)
	show := &cobra.Command{
		Use:   "show NAME",
		Short: "Print a template / built-in preset as YAML",
		Args:  cobra.ExactArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return runTemplateShow(args[0]) },
	}
	var buildKernel, exportKernel string
	build := &cobra.Command{
		Use:     "build NAME",
		Short:   "Build a template chain",
		Long:    "Build a template chain bottom-up with ephemeral KVM builder VMs.",
		Example: `  microvm template build opencode`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTemplateBuild(args[0], buildKernel, false, "")
		},
	}
	build.Flags().StringVar(&buildKernel, "kernel", "", "builder kernel version (default: newest LTS)")
	export := &cobra.Command{
		Use:     "export NAME <out.qcow2>",
		Short:   "Flatten a template chain into one qcow2",
		Long:    "Flatten a template chain into one self-contained qcow2 image.",
		Example: `  microvm template export opencode out.qcow2`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTemplateBuild(args[0], exportKernel, true, args[1])
		},
	}
	export.Flags().StringVar(&exportKernel, "kernel", "", "builder kernel version (default: newest LTS)")
	var pruneDryRun, pruneAll bool
	prune := &cobra.Command{
		Use:   "prune",
		Short: "Delete cached recipe templates no VM overlay references",
		Long: "Delete cached recipe qcow2 files (in ~/.cache/microvm/templates) that no VM's disk overlay references anymore. " +
			"By default only files older than 24h are considered; --all ignores age. " +
			"Deleted recipes are rebuilt on demand from config. A prune also runs automatically after every VM start.",
		Example: `  microvm template prune --dry-run
  microvm template prune`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTemplatePrune(pruneDryRun, pruneAll)
		},
	}
	prune.Flags().BoolVarP(&pruneDryRun, "dry-run", "n", false, "show what would be deleted, without deleting it")
	prune.Flags().BoolVar(&pruneAll, "all", false, "ignore the 24h age guard (still keeps referenced and locked recipes)")
	cmd.AddCommand(show, build, export, prune)
	return cmd
}

func runTemplatePrune(dryRun, all bool) error {
	opts := recipe.PruneOpts{DryRun: dryRun, MinAge: recipe.DefaultPruneMinAge}
	if all {
		opts.MinAge = 0
	}
	count, bytes, err := recipe.Prune(logf2, opts)
	if err != nil {
		return err
	}
	if count == 0 {
		fmt.Println("nothing to prune — all cached recipes are referenced, young, or locked")
		return nil
	}
	if dryRun {
		fmt.Printf("dry run: would prune %d recipe(s), would free %s\n", count, humanBytes(bytes))
	} else {
		fmt.Printf("pruned %d recipe(s), freed %s\n", count, humanBytes(bytes))
	}
	return nil
}

func runTemplateList(jsonFlag bool, outFmt string) error {
	{
		format, ferr := outputFormat(outFmt, jsonFlag)
		if ferr != nil {
			return ferr
		}
		type row struct {
			name, src string
			spec      config.Spec
		}
		var rows []row
		seen := map[string]bool{}
		add := func(f *config.File, src string) {
			if f == nil {
				return
			}
			for n, t := range f.Templates {
				if !seen[n] {
					seen[n] = true
					rows = append(rows, row{n, src, t})
				}
			}
		}
		e, err := newEngine()
		if err != nil {
			// A broken user config must not silently degrade to
			// built-ins only — report the real cause.
			return err
		}
		add(e.Loaded.Project, "project")
		for n, t := range e.Loaded.ProjectDropins {
			if !seen[n] {
				seen[n] = true
				rows = append(rows, row{n, "project-dropin", t})
			}
		}
		add(e.Loaded.Global, "global")
		for n, t := range e.Loaded.GlobalDropins {
			if !seen[n] {
				seen[n] = true
				rows = append(rows, row{n, "global-dropin", t})
			}
		}
		for n, t := range config.BuiltinTemplates() {
			if !seen[n] {
				rows = append(rows, row{n, "builtin", t})
			}
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].name < rows[j].name })
		if format != "text" {
			type templateRow struct {
				Name    string `json:"name" yaml:"name"`
				Source  string `json:"source" yaml:"source"`
				Summary string `json:"summary" yaml:"summary"`
			}
			type baseRow struct {
				Name   string `json:"name" yaml:"name"`
				Source string `json:"source" yaml:"source"`
			}
			tOut := make([]templateRow, 0, len(rows))
			for _, r := range rows {
				tOut = append(tOut, templateRow{r.name, r.src, templateSummary(r.spec)})
			}
			var bOut []baseRow
			for _, n := range templates.Names() {
				if _, src, err := templates.Resolve(n); err == nil {
					bOut = append(bOut, baseRow{n, src})
				}
			}
			return printStructured(format, map[string]any{"templates": tOut, "base_images": bOut})
		}
		if len(rows) > 0 {
			fmt.Println("templates:")
			for _, r := range rows {
				fmt.Printf("  %-16s (%s) %s\n", r.name, r.src, templateSummary(r.spec))
			}
		}
		fmt.Println("base images:")
		for _, n := range templates.Names() {
			_, src, err := templates.Resolve(n)
			if err != nil {
				fmt.Printf("  %-16s (unreadable: %v)\n", n, err)
				continue
			}
			fmt.Printf("  %-16s %s\n", n, src)
		}
		return nil
	}
}

func runTemplateShow(name string) error {
	{
		e, err := newEngine()
		if err != nil {
			// Surface the config load error instead of misdiagnosing
			// the name as unknown.
			return err
		}
		// FindTemplate covers project, global AND built-in presets,
		// so `template show opencode` works like `template list`.
		if t, ok := e.Loaded.FindTemplate(name); ok {
			b, merr := yaml.Marshal(templateView(t))
			if merr != nil {
				return merr
			}
			fmt.Printf("# config template %q\n%s", name, b)
			return nil
		}
		content, src, err := templates.Resolve(name)
		if err != nil {
			return err
		}
		fmt.Printf("# template %q (%s)\n%s", name, src, content)
		return nil
	}
}

func runTemplateBuild(name, kver string, export bool, out string) error {
	{
		pos := []string{name}
		if export {
			pos = append(pos, out)
		}
		e, err := newEngine()
		if err != nil {
			return err
		}
		steps, base, berr := e.Loaded.BuildStepsForTemplate(name)
		if berr != nil {
			return berr
		}
		if len(steps) == 0 {
			fmt.Printf("template %q has no build recipe (no mise/packages/run) — nothing to build\n", name)
			return nil
		}
		kernelPath, kerr := kernel.Ensure(kernel.Opts{Version: kver, Logf: logf2})
		if kerr != nil {
			return kerr
		}
		b, err := image.Ensure(image.Spec{Template: base, SSHUser: "guest", HostUID: os.Getuid(), ArtifactsBase: e.Loaded.ArtifactsURL(), Logf: logf2})
		if err != nil {
			return err
		}
		top, topHash := b.DiskImg, b.BaseID
		for _, step := range steps {
			top, topHash, err = recipe.Stack(step.Kind, step.Name, step.Spec, top, topHash, kernelPath, logf2)
			if err != nil {
				return err
			}
		}
		if export {
			cmd := exec.Command("qemu-img", "convert", "-c", "-O", "qcow2", top, out) //nolint:gosec
			if o, cerr := cmd.CombinedOutput(); cerr != nil {
				return fmt.Errorf("qemu-img convert: %w (%s)", cerr, strings.TrimSpace(string(o)))
			}
			fmt.Printf("exported template %q → %s\n", name, out)
			return nil
		}
		fmt.Printf("template %q ready: %s\n", name, top)
		return nil
	}
}

func newCheckCmd() *cobra.Command {
	var jsonFlag, diffFlag bool
	var outFmt string
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Load configs, show merged VMs (exit 1 if any fails)",
		Long:  "Load configs and show merged VMs; exits 1 if any VM fails validation.",
		Example: `  microvm config check
  microvm config check --diff`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCheck(jsonFlag, outFmt, diffFlag)
		},
	}
	addOutputFlags(cmd, &jsonFlag, &outFmt)
	cmd.Flags().BoolVar(&diffFlag, "diff", false, "show differences between config and persisted ad-hoc specs (spec.yaml)")
	return cmd
}

func runCheck(jsonFlag bool, outFmt string, diffFlag bool) error {
	format, ferr := outputFormat(outFmt, jsonFlag)
	if ferr != nil {
		return ferr
	}
	loaded, err := config.Load(globalProject)
	if err != nil {
		return err
	}
	// Human-readable headers only in text mode: -o json/yaml must emit
	// a single structured payload on stdout.
	if format == "text" {
		if loaded.Project != nil {
			fmt.Println("project config:", loaded.Project.Path)
		}
		if loaded.Global != nil {
			if loaded.Explicit {
				fmt.Println("config:        ", loaded.Global.Path)
			} else {
				fmt.Println("global config: ", loaded.Global.Path)
			}
		}
	}
	for _, f := range []*config.File{loaded.Global, loaded.Project} {
		if f == nil {
			continue
		}
		for _, w := range f.Warnings {
			fmt.Fprintf(os.Stderr, "warning [%s]: %s\n", f.Path, w)
		}
	}
	names := loaded.VMNames()
	if len(names) == 0 {
		if format != "text" {
			return printStructured(format, []any{})
		}
		fmt.Println("no VMs defined")
		return nil
	}
	type checkRow struct {
		Name     string   `json:"name" yaml:"name"`
		Template string   `json:"template" yaml:"template"`
		CPUs     int      `json:"cpus" yaml:"cpus"`
		Mem      int64    `json:"mem" yaml:"mem"`
		MaxMem   int64    `json:"max_mem" yaml:"max_mem"`
		VPN      string   `json:"vpn" yaml:"vpn"`
		Init     string   `json:"init" yaml:"init"`
		Shared   string   `json:"shared" yaml:"shared"`
		Forwards []string `json:"forwards" yaml:"forwards"`
	}
	var rows []checkRow
	if format == "text" {
		fmt.Println("VMs:")
	}
	failed := 0
	for _, n := range names {
		vm, err := loaded.Merge(n)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  %-16s ERROR: %v\n", n, err)
			failed++
			continue
		}
		var fwList []string
		for _, f := range vm.Forwards {
			fwList = append(fwList, fmt.Sprintf("%d:%d/%s", f.Host, f.Guest, f.Proto))
		}
		if format != "text" {
			rows = append(rows, checkRow{n, vm.Template, vm.CPUs, vm.Mem, vm.MaxMem, strings.Join(vm.VPN, ","), vm.Init, vm.Shared, fwList})
			continue
		}
		shared := vm.Shared
		if shared == "" {
			shared = "(none)"
		}
		fwds := ""
		for _, f := range vm.Forwards {
			if fwds != "" {
				fwds += ","
			}
			fwds += fmt.Sprintf("%d:%d/%s", f.Host, f.Guest, f.Proto)
		}
		if fwds == "" {
			fwds = "(none)"
		}
		fmt.Printf("  %-16s template=%s cpus=%d mem=%s/%s vpn=%s init=%s shared=%s forwards=%s\n",
			n, vm.Template, vm.CPUs, humanBytes(vm.Mem), humanBytes(vm.MaxMem), strings.Join(vm.VPN, ","), vm.Init, shared, fwds)
	}
	if format != "text" {
		if rows == nil {
			rows = []checkRow{}
		}
		if err := printStructured(format, rows); err != nil {
			return err
		}
	}
	if diffFlag && format == "text" {
		printCheckDiff(loaded)
	}
	if failed > 0 {
		return fmt.Errorf("check: %d of %d VM(s) failed to load", failed, len(names))
	}
	return nil
}

func newEgressCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "egress",
		Short: "Manage host-side egress policies, broker status, and audit logs",
	}
	cmd.AddCommand(newEgressCheckCmd(), newEgressLogCmd(), newEgressStatusCmd(), newEgressSuggestCmd())
	return cmd
}

func newEgressCheckCmd() *cobra.Command {
	var jsonFlag bool
	var outFmt string
	cmd := &cobra.Command{
		Use:   "check <vm>",
		Short: "Statically validate a VM's egress policy, VPN conflict and secret bindings",
		Long: "Merge the VM and validate its egress configuration (mode, rules,\n" +
			"egress_secrets bindings against the effective policy). Merge\n" +
			"validation is the same gate Engine.Start uses. Prints the\n" +
			"effective policy (preset baseline folded in, deny wins) —\n" +
			"secret values are never printed.",
		Example: `  microvm egress check devbox`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			format, ferr := outputFormat(outFmt, jsonFlag)
			if ferr != nil {
				return ferr
			}
			e, err := newEngine()
			if err != nil {
				return err
			}
			v, err := e.Loaded.Merge(args[0])
			if err != nil {
				return err
			}
			if format != "text" {
				secretNames := make([]string, 0, len(v.EgressSecrets))
				for name := range v.EgressSecrets {
					secretNames = append(secretNames, name)
				}
				sort.Strings(secretNames)
				return printStructured(format, map[string]any{
					"vm": v.Name, "egress": v.Egress, "guest_sudo": v.GuestSudo, "egress_udp": v.EgressUDP,
					"allow": v.EgressEffectiveAllow(), "deny": v.EgressEffectiveDeny(), "udp_allow": v.EgressUDPAllow, "secrets": secretNames,
				})
			}
			fmt.Printf("VM %s: egress=%s guest_sudo=%v egress_udp=%v\n", v.Name, v.Egress, v.GuestSudo, v.EgressUDP)
			fmt.Println("  effective allow (preset + egress_allow):")
			for _, r := range v.EgressEffectiveAllow() {
				fmt.Printf("    allow %s\n", r)
			}
			for _, r := range v.EgressEffectiveDeny() {
				fmt.Printf("    deny  %s\n", r)
			}
			for _, r := range v.EgressUDPAllow {
				fmt.Printf("    udp   %s\n", r)
			}
			secretNames := make([]string, 0, len(v.EgressSecrets))
			for name := range v.EgressSecrets {
				secretNames = append(secretNames, name)
			}
			sort.Strings(secretNames)
			for _, name := range secretNames {
				fmt.Printf("    secret %s -> %s\n", name, strings.Join(v.EgressSecrets[name].Hosts, ", "))
			}
			return nil
		},
	}
	addOutputFlags(cmd, &jsonFlag, &outFmt)
	return cmd
}

// printCheckDiff reports drift between config-defined VMs and the
// persisted ad-hoc specs in each VM's state dir (spec.yaml): fields
// set in the adhoc spec but different from the config merge.

func printCheckDiff(loaded *config.Loaded) {
	fmt.Println("diff (config vs persisted spec.yaml):")
	any := false
	for _, n := range loaded.VMNames() {
		if loaded.Adhoc == nil {
			break
		}
		adhoc, ok := loaded.Adhoc.VMs[n]
		if !ok {
			continue
		}
		vm, err := loaded.Merge(n)
		if err != nil {
			fmt.Printf("  %s: merge error: %v\n", n, err)
			any = true
			continue
		}
		if adhoc.CPUs != nil && *adhoc.CPUs != vm.CPUs {
			fmt.Printf("  %s: cpus adhoc=%d merged=%d\n", n, *adhoc.CPUs, vm.CPUs)
			any = true
		}
		if adhoc.Mem != nil && int64(*adhoc.Mem) != vm.Mem {
			fmt.Printf("  %s: mem adhoc=%d merged=%d\n", n, int64(*adhoc.Mem), vm.Mem)
			any = true
		}
		if adhoc.Base != "" && adhoc.Base != vm.Base {
			fmt.Printf("  %s: base adhoc=%q merged=%q\n", n, adhoc.Base, vm.Base)
			any = true
		}
		if adhoc.From != "" && adhoc.From != vm.From {
			fmt.Printf("  %s: from adhoc=%q merged=%q\n", n, adhoc.From, vm.From)
			any = true
		}
		if len(adhoc.Use.Items) > 0 {
			fmt.Printf("  %s: adhoc use: %v (merged template=%q)\n", n, adhoc.Use.Items, vm.Template)
			any = true
		}
	}
	if !any {
		fmt.Println("  (no differences)")
	}
}

// newKernelCmd shows kernel cache status. Building the kernel is done outside the
// binary (`make kernel`), so there is no `kernel build` subcommand.
