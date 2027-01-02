package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/term"

	"microvm/internal/config"
	"microvm/internal/vm"
)

// classifyRunPositional splits `run` positionals into workspace,
// extra mounts, guest command tokens, a template name and a mode
// ("shell" or "console"; "" = default shell). `shell`/`console` are
// reserved words, checked before template detection.
func classifyRunPositional(posArgs []string, findTemplate func(string) (config.Spec, bool)) (workspace string, extraMounts []config.Mount, cmdTokens []string, posTemplate string, mode string, err error) {
	for _, a := range posArgs {
		switch {
		case a == "shell" || a == "console":
			if mode != "" {
				return "", nil, nil, "", "", fmt.Errorf("only one of shell|console may be given")
			}
			mode = a
		case strings.Contains(a, ":"):
			m, merr := config.ParseMountString(a)
			if merr != nil {
				return "", nil, nil, "", "", fmt.Errorf("invalid mount %q: %w", a, merr)
			}
			extraMounts = append(extraMounts, m)
		case looksLikePath(a):
			if workspace == "" {
				workspace = a
			} else {
				m, merr := config.ParseMountString(a)
				if merr != nil {
					return "", nil, nil, "", "", fmt.Errorf("invalid mount %q: %w", a, merr)
				}
				extraMounts = append(extraMounts, m)
			}
		default:
			if posTemplate == "" && len(cmdTokens) == 0 {
				if _, ok := findTemplate(a); ok {
					posTemplate = a
					continue
				}
			}
			cmdTokens = append(cmdTokens, a)
		}
	}
	return workspace, extraMounts, cmdTokens, posTemplate, mode, nil
}

// selectProjectVM returns the single VM defined in the nearest
// project config, for bare `run` / `run .`. It only applies with no
// explicit dir (or dir `.`/`./`); any other dir is an adhoc VM.
func selectProjectVM(e *vm.Engine, explicitDir string) (string, error) {
	if explicitDir != "" && explicitDir != "." && explicitDir != "./" {
		return "", nil
	}
	if e == nil || e.Loaded == nil || e.Loaded.Project == nil || len(e.Loaded.Project.VMs) == 0 {
		return "", nil
	}
	names := make([]string, 0, len(e.Loaded.Project.VMs))
	for n := range e.Loaded.Project.VMs {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 1 {
		return names[0], nil
	}
	return "", fmt.Errorf("project defines %d VMs (%s) — pass --name <name> or a directory", len(names), strings.Join(names, ", "))
}

// cmdRun is the workflow entry point: `microvm run [--name X] [workspace]`
// creates (or reconnects to) a named sandbox with the workspace mounted at
// the same absolute path inside the guest, then attaches an interactive shell.
//
//	microvm run --name my-sandbox .        # create/reconnect, mount cwd, attach shell
//	microvm run --name my-sandbox ~/proj   # mount another dir
//	microvm run -d --name srv .            # start in the background, return
//	microvm run --rm --name tmp .          # throwaway: removed when the session ends
//	microvm run --name x -- make build     # command after -- runs in the guest
//
// The VM persists across terminals (spec.yaml in its state dir). By default the
// VM is stopped when the attached session ends (you started it); a VM that was
// already running is left running (you joined it). -d never stops it.

type runFlags struct {
	name, group, tmpl, base, from, vpn, wgConf, initMode, memS, maxMemS, sshKey, sshUser, shared, workdir string
	egress                                                                                                string
	cpus                                                                                                  int
	detach, wait, create, clone, autostart, rm, allowSensitive, timeFlag, keep, dryRun                    bool
	fwdFlags                                                                                              forwardList
	envFlags, envFiles                                                                                    envList
	mountFlags                                                                                            mountList
	allowFlags, denyFlags                                                                                 []string
}

func newRunCmd() *cobra.Command {
	var rf runFlags
	cmd := &cobra.Command{
		Use:   "run [template] [dir] [shell|console] [-- command...]",
		Short: "Create/reconnect a sandbox and attach a shell or the serial console",
		Long: `Create (or reconnect to) a named sandbox with the workspace mounted at
the same absolute path inside the guest, then attach an interactive shell.
Bare ` + "`run`" + ` / ` + "`run .`" + ` selects the single VM of the nearest
project config; otherwise an adhoc VM by directory basename.

The VM persists across terminals (spec.yaml in its state dir). By default
the VM is stopped when the attached session ends (you started it); a VM
that was already running is left running (you joined it). -d never stops it.
Ad-hoc sandboxes (not defined in microvm.yaml) are also deleted, disk
overlay included, when the foreground session ends — use --keep, -d, or a
config-defined VM to persist.`,
		Example: `  microvm run opencode .
  microvm run . console
  microvm run -d --name srv .
  microvm run --rm --name tmp .
  microvm run --name x -- make build
  microvm run --dry-run opencode .
  microvm run --dry-run --name devbox`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			flagSet := map[string]bool{}
			cmd.Flags().Visit(func(f *pflag.Flag) { flagSet[f.Name] = true })
			before, after := splitRunArgs(args, cmd.ArgsLenAtDash())
			return runRun(before, after, &rf, flagSet)
		},
	}
	// every flag has a long and a short form; both write the same variable.
	cmd.Flags().StringVarP(&rf.name, "name", "n", "", "sandbox name (default: workspace dir basename)")
	cmd.Flags().StringVar(&rf.group, "group", "", "VM group (group-scoped secrets apply to all VMs in the group)")
	cmd.Flags().StringVarP(&rf.tmpl, "template", "t", "", "declarative YAML template (templates: in config), comma-separated list allowed")
	cmd.Flags().StringVar(&rf.tmpl, "use", "", "alias for --template (deprecated, hidden)")
	_ = cmd.Flags().MarkHidden("use")
	cmd.Flags().StringVar(&rf.base, "base", config.DefaultBase, "OS base image (debian|ubuntu|alpine), not a template")
	cmd.Flags().StringVarP(&rf.from, "from", "f", "", "template to build on")
	cmd.Flags().StringVarP(&rf.vpn, "vpn", "v", "none", "none|wg|tailscale|openconnect|ocserv (built-in VPN recipe)")
	cmd.Flags().StringVar(&rf.wgConf, "wg-conf", "", "wg: host path to a WireGuard .conf delivered read-only into the guest")
	// NOTE: tailscale auth keys deliberately have no CLI flag (argv leaks
	// into history/ps). Store one with `microvm secret set TS_AUTHKEY`
	// (stdin → keyring); Engine.Start resolves it at boot.
	cmd.Flags().StringVar(&rf.initMode, "init", "auto", "auto|busybox|systemd|/path")
	cmd.Flags().IntVarP(&rf.cpus, "cpus", "c", 2, "vCPUs")
	cmd.Flags().StringVarP(&rf.memS, "mem", "m", "2G", "start memory")
	cmd.Flags().StringVarP(&rf.maxMemS, "max-mem", "M", "4G", "max memory")
	cmd.Flags().BoolVarP(&rf.detach, "detach", "d", false, "start in the background and return without attaching (VM keeps running)")
	cmd.Flags().BoolVar(&rf.wait, "wait", false, "with -d: wait for the guest ready marker before returning (exit 1 on timeout)")
	cmd.Flags().BoolVar(&rf.create, "create", false, "create the workspace directory if it does not exist")
	cmd.Flags().BoolVarP(&rf.clone, "clone", "l", false, "clone the workspace git repo into the guest (host tree stays read-only)")
	cmd.Flags().BoolVarP(&rf.autostart, "autostart", "a", false, "start this VM automatically at boot (systemd user service)")
	cmd.Flags().StringVarP(&rf.sshKey, "ssh-key", "i", "", "pubkey file for ssh access (default: microvm-managed global key)")
	cmd.Flags().StringVarP(&rf.sshUser, "ssh-user", "u", "guest", "guest user")
	cmd.Flags().VarP(&rf.fwdFlags, "forward", "p", "host:guest[/proto] port forward (repeatable)")
	cmd.Flags().BoolVarP(&rf.rm, "rm", "r", false, "throwaway: ephemeral snapshot + remove all state when the session ends")
	cmd.Flags().BoolVar(&rf.keep, "keep", false, "leave the VM running after the session ends (warm sandbox; see idle_timeout)")
	cmd.Flags().BoolVar(&rf.allowSensitive, "allow-sensitive", false, "allow a workspace overlapping host state/config/credential dirs (~/.ssh, ~/.config/microvm, state)")
	cmd.Flags().BoolVar(&rf.timeFlag, "time", false, "print boot timing")
	cmd.Flags().StringVar(&rf.shared, "shared", "", "workspace dir (default: current dir; a positional path also works)")
	cmd.Flags().StringVarP(&rf.workdir, "workdir", "w", "", "directory to start the session in (relative to the workspace)")
	cmd.Flags().VarP(&rf.envFlags, "env", "e", "environment variable KEY=VALUE (or bare KEY: value from host env) for the session (repeatable)")
	cmd.Flags().Var(&rf.envFiles, "env-file", "env file with KEY=VALUE lines for the session (repeatable)")
	cmd.Flags().Var(&rf.mountFlags, "mount", "extra workspace HOST[:TARGET][:ro] (repeatable)")
	cmd.Flags().StringVar(&rf.egress, "egress", "", "host egress policy: open|balanced|deny|learn (default open)")
	cmd.Flags().StringArrayVar(&rf.allowFlags, "allow", nil, "egress allow rule host[:port] or CIDR[:port] (repeatable)")
	cmd.Flags().StringArrayVar(&rf.denyFlags, "deny", nil, "egress deny rule host[:port] or CIDR[:port] (repeatable, wins over --allow)")
	cmd.Flags().BoolVar(&rf.dryRun, "dry-run", false, "show how a VM would be assembled (groups, templates, VPN, egress) without starting or writing anything")
	return cmd
}

// defaultVMName derives the VM name from the workspace basename,
// namespaced by group when set. Without a group, a basename that is
// already taken by a VM rooted at a different workspace gets a short
// hash suffix so two customers' `api` checkouts never collide.
func defaultVMName(ws, group string, e *vm.Engine) string {
	base := filepath.Base(ws)
	if group != "" {
		return group + "-" + base
	}
	if e != nil && e.Loaded != nil {
		for _, f := range []*config.File{e.Loaded.Adhoc, e.Loaded.Global, e.Loaded.Project} {
			if f == nil {
				continue
			}
			if spec, ok := f.VMs[base]; ok && spec.Shared != nil {
				if expanded, err := config.ExpandPath(*spec.Shared); err == nil && expanded != ws {
					sum := sha256.Sum256([]byte(ws))
					return base + "-" + hex.EncodeToString(sum[:])[:4]
				}
			}
		}
	}
	return base
}

// splitRunArgs separates positionals before/after `--` (dashAt < 0 means
// no `--` was given). Everything after `--` is a guest command and must
// never go through classifyRunPositional (it would treat URLs/paths as
// mounts or templates).
func splitRunArgs(args []string, dashAt int) (before, after []string) {
	if dashAt < 0 {
		return args, nil
	}
	if dashAt > len(args) {
		dashAt = len(args)
	}
	return args[:dashAt], args[dashAt:]
}

// checkGroupFlag validates a --group value against the global
// config's groups: (the only place groups may be defined).
func checkGroupFlag(e *vm.Engine, group string) error {
	if group == "" || e == nil || e.Loaded == nil || e.Loaded.Global == nil {
		return nil
	}
	if _, ok := e.Loaded.Global.Groups[group]; ok {
		return nil
	}
	names := make([]string, 0, len(e.Loaded.Global.Groups))
	for n := range e.Loaded.Global.Groups {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return usageErr("unknown group %q: no groups defined in the global config", group)
	}
	return usageErr("unknown group %q (available: %s)", group, strings.Join(names, ", "))
}

// groupFlagError rejects --group on a VM defined in the global or
// project config: its network/egress come from that definition, not
// from a group profile. Adhoc and fresh names are fine (an existing
// adhoc VM warns and ignores the flag at reconnect).
func groupFlagError(e *vm.Engine, name string, useGroup bool) error {
	if !useGroup || e == nil || e.Loaded == nil {
		return nil
	}
	for _, f := range []*config.File{e.Loaded.Global, e.Loaded.Project} {
		if f != nil {
			if _, ok := f.VMs[name]; ok {
				return usageErr("--group is only for adhoc VMs: %q is defined in the config", name)
			}
		}
	}
	return nil
}

// adhocGroupForRun returns the group to persist in a new adhoc spec:
// an explicit --group wins; otherwise the group inherited from
// defaults (project over global, e.g. a flat `group:` in the
// project microvm.yaml). Persisting it keeps `ls`/reconnect from
// outside the project directory showing the same group — the
// project config is only found by searching upward from the cwd.
// nil when no group applies.
func adhocGroupForRun(e *vm.Engine, rf *runFlags, flagSet map[string]bool) *string {
	if flagSet["group"] {
		return strPtr(rf.group)
	}
	if e != nil && e.Loaded != nil {
		if g := config.DefaultGroup(e.Loaded); g != "" {
			return strPtr(g)
		}
	}
	return nil
}

// applyRunNetworkFlags stores the --vpn/--egress pair on a new adhoc
// spec. The stored pair is explicit: an explicit --egress stores an
// empty VPNConfig (Merge clears the group/defaults VPN), and an
// explicit --vpn stores egress: open. Other VPN kinds still merge
// per-kind from lower layers (see mergeVPNConfig).
func applyRunNetworkFlags(spec *config.Spec, flagSet map[string]bool, vpnKind, egress string) error {
	vpnSet := flagSet["vpn"] || flagSet["v"]
	egressSet := flagSet["egress"]
	if vpnSet {
		cfg := config.VPNConfigForKind(vpnKind)
		if cfg == nil {
			return fmt.Errorf("--vpn %q: unknown kind (openconnect|wg|tailscale|ocserv|none)", vpnKind)
		}
		spec.VPN = cfg
		if !egressSet {
			spec.Egress = strPtr("open")
		}
	} else if egressSet {
		spec.VPN = &config.VPNConfig{}
	}
	if egressSet {
		spec.Egress = strPtr(egress)
	}
	return nil
}

func runRun(posArgs, cmdArgs []string, rf *runFlags, flagSet map[string]bool) error {
	// Cobra has already parsed flags (interspersed); posArgs are the
	// positionals before `--`, cmdArgs everything after it.
	detach := rf.detach

	e, err := newEngine()
	if err != nil {
		return err
	}
	if err := checkGroupFlag(e, rf.group); err != nil {
		return err
	}
	workspace, extraMounts, cmdTokens, posTemplate, mode, err := classifyRunPositional(posArgs, e.Loaded.FindTemplate)
	if err != nil {
		return err
	}
	if mode == "console" {
		if detach {
			return usageErr("-d and console conflict: detach returns immediately, console attaches")
		}
		if len(cmdArgs) > 0 {
			return usageErr("console with a guest command after -- is not supported: use `run <vm> -- <cmd>` for commands")
		}
		if len(cmdTokens) > 0 {
			return usageErr("console is the only positional mode allowed: use `run <template> console [dir]`")
		}
	}
	explicitShell := mode == "shell"
	// An explicit dir is either a positional path or --shared: bare
	// `run` / `run .` selects the project VM, any other explicit dir
	// is adhoc.
	explicitDir := workspace
	if explicitDir == "" && rf.shared != "" {
		explicitDir = rf.shared
	}
	if workspace == "" {
		if rf.shared != "" {
			workspace = rf.shared
		} else {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			workspace = cwd
		}
	}
	ws, err := config.ExpandPath(workspace)
	if err != nil {
		return err
	}
	wouldCreate := false
	if fi, serr := os.Stat(ws); serr != nil {
		if !rf.create {
			return fmt.Errorf("workspace %s does not exist (pass --create to create it)", ws)
		}
		if rf.dryRun {
			// Report the creation; never actually make the dir.
			wouldCreate = true
		} else if err := os.MkdirAll(ws, 0o755); err != nil {
			return fmt.Errorf("create workspace %s: %w", ws, err)
		}
	} else if !fi.IsDir() {
		return fmt.Errorf("workspace %s is not a directory", ws)
	}
	if rf.keep && rf.rm {
		return usageErr("--keep and --rm conflict: a throwaway VM cannot be kept")
	}
	if detach {
		switch {
		case rf.keep:
			return usageErr("-d and --keep conflict: a detached VM is kept running anyway")
		case rf.rm:
			return usageErr("-d and --rm conflict: a detached VM is kept running, --rm removes it at session end")
		case len(cmdArgs) > 0:
			return usageErr("-d with a guest command after -- is not supported: use --wait, or attach later")
		case len(cmdTokens) > 0:
			return usageErr("-d with a positional guest command is not supported: use --wait, or attach later")
		}
	}
	// command: args after -- win; else positional non-path tokens; else the
	// agent binary (when an agent was given); else interactive shell. Each
	// argument is shell-quoted so boundaries survive the guest shell.
	var command string
	if len(cmdArgs) > 0 {
		command = quoteArgs(cmdArgs)
	} else if len(cmdTokens) > 0 {
		fmt.Fprintf(os.Stderr, "note: positional guest command %q (use `run ... -- %s` to be explicit)\n", strings.Join(cmdTokens, " "), strings.Join(cmdTokens, " "))
		command = quoteArgs(cmdTokens)
	}

	vmName := rf.name
	if vmName == "" {
		// Bare `run` / `run .` selects the single VM of the nearest
		// project config; any other dir is an adhoc VM by basename.
		if sel, serr := selectProjectVM(e, explicitDir); serr != nil {
			return serr
		} else if sel != "" {
			vmName = sel
		} else {
			vmName = defaultVMName(ws, rf.group, e)
		}
		if vmName == "" || vmName == "." || vmName == string(filepath.Separator) {
			return fmt.Errorf("cannot derive a name from %q — pass --name", ws)
		}
	}
	if verr := validateName(vmName); verr != nil {
		return verr
	}
	if err := groupFlagError(e, vmName, flagSet["group"]); err != nil {
		return err
	}
	// --name X with an explicit dir that differs from the VM's configured
	// workspace: the dir is ignored for the session (the VM keeps its
	// own), so say so instead of silently dropping it.
	if rf.name != "" && explicitDir != "" && explicitDir != "." && explicitDir != "./" {
		if v, merr := e.Loaded.Merge(vmName); merr == nil && v != nil && v.Shared != "" && ws != v.Shared {
			fmt.Fprintf(os.Stderr, "warning: VM %q uses workspace %s, not the given directory %s (use `microvm run <dir>` for an adhoc VM)\n", vmName, v.Shared, ws)
		}
	}

	st := vm.LoadState(vmName)
	wasRunning := st != nil && st.Running()
	exists := vmDefined(e, vmName) || st != nil
	if rf.dryRun && exists {
		merged, merr := e.Loaded.Merge(vmName)
		if merr != nil {
			return merr
		}
		label := "existing config VM"
		if wasRunning {
			label = "existing running VM"
		}
		return printDryRunPlanLabel(e, vmName, config.Spec{}, merged, rf, flagSet, posTemplate, command, mode, false, label, false)
	}

	if !exists {
		// create: build the spec, persist it, inject in-memory for this start.
		// Only fields set explicitly are stored in spec.yaml; everything else
		// is resolved later by Loaded.Merge (built-in -> global defaults ->
		// project defaults -> spec), so configured `defaults:` are not
		// shadowed by flag defaults baked in here.
		// default: same absolute path on host and guest.
		spec := config.Spec{Shared: &ws, SharedAtHost: boolPtr(true)}
		// Env precedence (flag > MICROVM_* env > project > global > built-ins).
		if !flagSet["cpus"] && !flagSet["c"] {
			if v, ok := os.LookupEnv("MICROVM_CPUS"); ok && v != "" {
				if n, cerr := strconv.Atoi(v); cerr == nil && n >= 1 {
					rf.cpus = n
					flagSet["cpus"] = true
				}
			}
		}
		if !flagSet["mem"] && !flagSet["m"] {
			if v, ok := os.LookupEnv("MICROVM_MEM"); ok && v != "" {
				rf.memS = v
				flagSet["mem"] = true
			}
		}
		if !flagSet["base"] {
			if v, ok := os.LookupEnv("MICROVM_BASE"); ok && v != "" {
				rf.base = v
				flagSet["base"] = true
			}
		}
		if !flagSet["template"] && !flagSet["t"] && !flagSet["use"] {
			if v, ok := os.LookupEnv("MICROVM_TEMPLATE"); ok && v != "" {
				rf.tmpl = v
				flagSet["template"] = true
			}
		}
		if flagSet["template"] || flagSet["t"] || flagSet["use"] {
			for _, part := range strings.Split(rf.tmpl, ",") {
				part = strings.TrimSpace(part)
				if part != "" {
					spec.Use.Items = append(spec.Use.Items, part)
				}
			}
			spec.Use.Set = true
		}
		if posTemplate != "" {
			if !containsStr(spec.Use.Items, posTemplate) {
				spec.Use.Items = append(spec.Use.Items, posTemplate)
			}
			spec.Use.Set = true
		}
		if flagSet["base"] {
			spec.Base = rf.base
		}
		if flagSet["cpus"] || flagSet["c"] {
			c := rf.cpus
			spec.CPUs = &c
		}
		if flagSet["mem"] || flagSet["m"] {
			mem, perr := config.ParseSize(rf.memS)
			if perr != nil {
				return perr
			}
			spec.Mem = m2s(int(mem))
		}
		if flagSet["max-mem"] || flagSet["M"] {
			maxMem, perr := config.ParseSize(rf.maxMemS)
			if perr != nil {
				return perr
			}
			spec.MaxMem = m2s(int(maxMem))
		}
		if err := applyRunNetworkFlags(&spec, flagSet, rf.vpn, rf.egress); err != nil {
			return err
		}
		if flagSet["init"] {
			spec.Init = strPtr(rf.initMode)
		}
		var forwards []config.Forward
		for _, f := range rf.fwdFlags {
			parsed, perr := parseForward(f)
			if perr != nil {
				return perr
			}
			forwards = append(forwards, parsed)
		}
		if len(forwards) > 0 {
			spec.Forwards = forwards
		}
		keys, kerr := resolveSSHKeys(rf.sshKey)
		if kerr != nil {
			return kerr
		}
		// Only explicit keys are stored; no keys means "microvm's own global
		// key" resolved at start. The user is stored only when explicit, so
		// defaults: ssh.user still applies.
		if len(keys) > 0 || flagSet["ssh-user"] || flagSet["u"] {
			spec.SSH = &config.SSHSpec{Keys: keys}
			if flagSet["ssh-user"] || flagSet["u"] {
				spec.SSH.User = rf.sshUser
			}
		}
		if rf.from != "" {
			spec.From = rf.from
		}
		if g := adhocGroupForRun(e, rf, flagSet); g != nil {
			spec.Group = g
		}
		var allMounts []config.Mount
		allMounts = append(allMounts, extraMounts...)
		for _, f := range rf.mountFlags {
			m, merr := config.ParseMountString(f)
			if merr != nil {
				return fmt.Errorf("invalid --mount %q: %w", f, merr)
			}
			allMounts = append(allMounts, m)
		}
		if len(allMounts) > 0 {
			spec.Mounts = allMounts
		}
		if rf.clone {
			spec.SharedMode = strPtr("clone")
		}
		if rf.wgConf != "" {
			if spec.VPN == nil || spec.VPN.WG == nil {
				return fmt.Errorf("--wg-conf requires --vpn wg")
			}
			spec.VPN.WG.VpnConf = strPtr(rf.wgConf)
		}
		if rf.rm {
			spec.Ephemeral = boolPtr(true)
		}
		if rf.autostart {
			spec.Autostart = boolPtr(true)
		}
		if rf.allowSensitive {
			spec.AllowSensitive = boolPtr(true)
		}
		if len(rf.allowFlags) > 0 {
			spec.EgressAllow = rf.allowFlags
		}
		if len(rf.denyFlags) > 0 {
			spec.EgressDeny = rf.denyFlags
		}
		// Validate the merged spec before persisting anything: an
		// invalid spec must not lock the name (a later `run` would see
		// `exists` and ignore the flags).
		if e.Loaded.Adhoc == nil {
			e.Loaded.Adhoc = &config.File{Path: "(ad-hoc run)", VMs: map[string]config.Spec{}}
		}
		e.Loaded.Adhoc.VMs[vmName] = spec
		merged, verr := e.Loaded.Merge(vmName)
		if verr != nil {
			delete(e.Loaded.Adhoc.VMs, vmName)
			return verr
		}
		if rf.dryRun {
			return printDryRunPlan(e, vmName, spec, merged, rf, flagSet, posTemplate, command, mode, wouldCreate)
		}
		if serr := config.SaveVMState(vmName, spec); serr != nil {
			delete(e.Loaded.Adhoc.VMs, vmName)
			return serr
		}
		if rf.autostart {
			if aerr := enableAutostart(vmName); aerr != nil {
				fmt.Fprintf(os.Stderr, "autostart: %v\n", aerr)
			}
		}
	}

	startedByUs := false
	if !wasRunning {
		statusf("starting VM %q...", vmName)
		st, err = e.Start(vmName, vm.StartOptions{Time: rf.timeFlag})
		if err != nil {
			return err
		}
		startedByUs = true
		refreshSSHConfig(e)
		if !exists {
			e.Logf("created sandbox %q (workspace %s)", vmName, ws)
		}
		if !exists && !detach && !rf.keep {
			statusf("note: ad-hoc sandbox — guest disk will be removed when this session ends (use --keep, -d, or microvm.yaml to persist)")
		}
	}
	// Any error after a successful Start (not ready, env, session) must
	// not leave the VM running: clean up on return unless detached.
	// cleanedUp guards against double cleanup: the explicit block after
	// runSession also cleans up (os.Exit below skips defers), and the
	// defer must then stay out of the way instead of re-stopping/removing.
	cleanedUp := false
	if startedByUs && !detach && !rf.keep {
		defer func() {
			if cleanedUp {
				return
			}
			cleanedUp = true
			if rf.rm {
				if rerr := e.Rm(vmName, false); rerr != nil {
					fmt.Fprintf(os.Stderr, "rm: %v\n", rerr)
				}
				if rf.autostart {
					disableAutostart(vmName)
				}
			} else if serr := e.Stop(vmName); serr != nil {
				fmt.Fprintf(os.Stderr, "stop: %v\n", serr)
			} else if isAdhocVM(e, vmName) {
				disableAutostart(vmName)
				statusf("VM %q stopped and removed", vmName)
			} else {
				statusf("VM %q stopped", vmName)
			}
			refreshSSHConfig(e)
		}()
	}
	if exists && len(flagSet) > 0 {
		// An existing sandbox keeps its stored spec; creation flags
		// would silently do nothing — whether it was already running
		// or we just started it.
		names := make([]string, 0, len(flagSet))
		for n := range flagSet {
			names = append(names, n)
		}
		sort.Strings(names)
		fmt.Fprintf(os.Stderr, "warning: sandbox %q already exists — ignoring flags: %s (microvm rm %s to recreate)\n", vmName, strings.Join(names, ", "), vmName)
	}

	if detach {
		// -d returns as soon as QEMU is up; --wait additionally blocks
		// until the guest reports MICROVM_READY (exit 1 on timeout).
		if rf.wait && !waitGuestReady(vmName, 25*time.Second) {
			return guestNotReadyErr(vmName)
		}
		statusf("VM %q running (ssh: microvm ssh %s, port %d)", vmName, vmName, st.SSHPort)
		return nil
	}

	// wait for the guest to finish booting (sshd up) before attaching.
	// The serial console does not need sshd, so console mode skips it.
	if !detach && mode != "console" && !waitGuestReady(vmName, 25*time.Second) {
		return guestNotReadyErr(vmName)
	}
	if !detach {
		statusf("VM %q running (ssh: microvm ssh %s, port %d)", vmName, vmName, st.SSHPort)
	}

	// attach an interactive session in the VM's workspace, then clean up.
	// (use the VM's resolved workspace, not the cwd — a reconnect from another
	// directory still lands in the sandbox's own workspace.)
	v, merr := e.Loaded.Merge(vmName)
	if merr != nil {
		return merr
	}
	// Default to the template's command when none was given.
	if !explicitShell && command == "" && v.Command != "" {
		command = v.Command
	}
	// Positional template (`run opencode .`) runs the template's own
	// command, not the VM's merged default.
	if posTemplate != "" && len(cmdArgs) == 0 && len(cmdTokens) == 0 {
		if t, ok := e.Loaded.FindTemplate(posTemplate); ok && t.Command != nil && *t.Command != "" {
			command = *t.Command
		}
	}
	// env_file: from config (defaults + VM) first; CLI
	// --env-file then -e override it. Template env entries sit below both.
	if notice := injectedSecretNotice(v, rf.envFlags); notice != "" {
		statusf("%s", notice)
	}
	sessionEnv, envErr := mergeSessionEnv(v.EnvFiles, rf.envFiles, resolveSessionSecrets(v, rf.envFlags))
	sessionEnv = withTemplateEnv(v, sessionEnv)
	if envErr != nil {
		return envErr
	}
	if serr := checkEgressSecretLiterals(v, sessionEnv); serr != nil {
		return serr
	}
	sessionEnv = injectPlaceholders(vmName, sessionEnv)
	exitCode, aerr := runSession(e, vmName, sessionOpts{
		workspace: guestWorkspace(v), workdir: rf.workdir, command: command,
		// Only force a PTY when stdin is a terminal: `ssh -t` in a script or
		// pipe (e.g. `run opencode . -- opencode run ...`) fails or breaks
		// output capture. runSession still allocates one for a bare shell.
		tty: term.IsTerminal(int(os.Stdin.Fd())), env: sessionEnv, console: mode == "console",
	})

	// Explicit cleanup here (not only in the defer) because os.Exit below
	// skips defers; the defer above covers error returns before this point.
	cleanedUp = true
	if rf.keep {
		// --keep: leave the VM running for the next session.
		statusf("VM %q left running (--keep)", vmName)
	} else if rf.rm {
		if rerr := e.Rm(vmName, false); rerr != nil {
			fmt.Fprintf(os.Stderr, "rm: %v\n", rerr)
		}
		if rf.autostart {
			disableAutostart(vmName)
		}
		statusf("VM %q removed (throwaway session)", vmName)
	} else if !wasRunning {
		// we started it → stop it when the session ends (transient default).
		// Ad-hoc VMs are removed entirely by Stop; config VMs keep state.
		if serr := e.Stop(vmName); serr != nil {
			fmt.Fprintf(os.Stderr, "stop: %v\n", serr)
		} else if isAdhocVM(e, vmName) {
			disableAutostart(vmName)
			statusf("VM %q stopped and removed", vmName)
		} else {
			statusf("VM %q stopped", vmName)
		}
	}
	refreshSSHConfig(e)
	if aerr != nil {
		return aerr
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
	return nil
}

// guestWorkspace returns the path the workspace is mounted at INSIDE the guest:
// the host's absolute path for shared_at_host VMs, /workspace otherwise, "" when
// the VM has no shared dir.

func guestWorkspace(v *config.VM) string {
	if v == nil || v.Shared == "" {
		return ""
	}
	if v.SharedAtHost {
		return v.Shared
	}
	return "/workspace"
}

// sessionOpts controls an interactive/command session into a running VM.
