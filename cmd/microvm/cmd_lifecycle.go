package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"microvm/internal/config"
	"microvm/internal/paths"
	"microvm/internal/qemu"
	"microvm/internal/secrets"
	"microvm/internal/vm"
)

func injectTsAuthkey(e *vm.Engine, name string) {
	if e == nil || e.Loaded == nil {
		return
	}
	v, err := e.Loaded.Merge(name)
	if err != nil || !slices.Contains(v.VPN, "tailscale") || v.TsAuthkey != "" {
		return
	}
	scopes := []secrets.Scope{{Kind: "vm", Name: name}}
	if v.Group != "" {
		scopes = append(scopes, secrets.Scope{Kind: "group", Name: v.Group})
	}
	scopes = append(scopes, secrets.Scope{})
	val, _, ok := secrets.Lookup("TS_AUTHKEY", scopes)
	if !ok || val == "" {
		return
	}
	// Prefer the VM's own entry; a VM defined only via `defaults:`
	// (no `vms:` entry) gets the key on the highest-priority defaults
	// that Merge applies (project over global), so the merged spec
	// picks it up on the next Start.
	injected := false
	for _, f := range []*config.File{e.Loaded.Adhoc, e.Loaded.Global, e.Loaded.Project} {
		if f != nil {
			if sp, ok := f.VMs[name]; ok {
				sp.TsAuthkey = strPtr(val)
				f.VMs[name] = sp
				injected = true
			}
		}
	}
	if injected {
		return
	}
	if e.Loaded.Project != nil {
		e.Loaded.Project.Defaults.TsAuthkey = strPtr(val)
	} else if e.Loaded.Global != nil {
		e.Loaded.Global.Defaults.TsAuthkey = strPtr(val)
	}
}

func newStartCmd() *cobra.Command {
	var timeFlag bool
	cmd := &cobra.Command{
		Use:     "start <vm>",
		Short:   "Boot a configured VM",
		Long:    "Boot a configured VM (from global/project config).",
		Example: `  microvm start devbox`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStart(args[0], timeFlag)
		},
	}
	cmd.Flags().BoolVar(&timeFlag, "time", false, "print boot timing")
	return cmd
}

func runStart(name string, timeFlag bool) error {
	if verr := validateName(name); verr != nil {
		return usageErr("%v", verr)
	}
	e, err := newEngine()
	if err != nil {
		return err
	}
	injectTsAuthkey(e, name)
	st, err := e.Start(name, vm.StartOptions{Time: timeFlag})
	if err != nil {
		return err
	}
	refreshSSHConfig(e) // refresh ssh_config with the assigned port
	fmt.Printf(`started VM %q  (pid %d, init=%s, kernel mem mode=%s)
  ssh:      microvm ssh %s            (or: ssh -p %d guest@127.0.0.1)
  console:  microvm shell %s            (detach: Ctrl-])
  logs:     microvm logs %s
`, name, st.PID, st.InitMode, st.MemMode, name, st.SSHPort, name, name)
	if v, err := e.Loaded.Merge(name); err == nil && v.Shared != "" {
		fmt.Printf("  shared:   %s  <->  guest:/workspace\n", v.Shared)
	}
	return nil
}

func newStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "stop <vm>...",
		Short:   "Gracefully shut down VMs",
		Long:    "Gracefully shut down VMs (QMP, then SIGTERM, then SIGKILL). Ad-hoc sandboxes are removed entirely.",
		Example: `  microvm stop devbox other`,
		Args:    cobra.MinimumNArgs(1),
		RunE:    func(cmd *cobra.Command, args []string) error { return runStop(args) },
	}
}

func runStop(args []string) error {
	e, err := newEngine()
	if err != nil {
		return err
	}
	failed := 0
	for _, name := range args {
		if verr := validateName(name); verr != nil {
			fmt.Fprintf(os.Stderr, "stop %s: %v\n", name, verr)
			failed++
			continue
		}
		adhoc := isAdhocVM(e, name)
		if err := e.Stop(name); err != nil {
			fmt.Fprintf(os.Stderr, "stop %s: %v\n", name, err)
			failed++
			continue
		}
		if adhoc {
			disableAutostart(name) // Stop removed the adhoc VM entirely
		}
		statusf("VM %q stopped", name)
	}
	refreshSSHConfig(e) // drop the now-stale port from ssh_config
	if failed > 0 {
		return fmt.Errorf("stop: %d of %d VM(s) failed", failed, len(args))
	}
	return nil
}

// isAdhocVM reports whether name is defined only by an ad-hoc spec.yaml
// (mirror of vm.Engine.isAdhoc, for CLI decisions like autostart).

func isAdhocVM(e *vm.Engine, name string) bool {
	if e == nil || e.Loaded == nil || e.Loaded.Adhoc == nil {
		return false
	}
	if _, ok := e.Loaded.Adhoc.VMs[name]; !ok {
		return false
	}
	if e.Loaded.Global != nil {
		if _, ok := e.Loaded.Global.VMs[name]; ok {
			return false
		}
	}
	if e.Loaded.Project != nil {
		if _, ok := e.Loaded.Project.VMs[name]; ok {
			return false
		}
	}
	return true
}

// cmdReset discards a VM's disk overlay (factory reset of guest state).

func newResetCmd() *cobra.Command {
	var dryRun, force bool
	cmd := &cobra.Command{
		Use:     "reset <vm>",
		Short:   "Discard a VM's disk overlay (fresh state on next start)",
		Long:    "Discard a VM's disk overlay so the next start boots a fresh filesystem; the base image is untouched.",
		Example: `  microvm reset devbox`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runReset(args[0], dryRun, force)
		},
	}
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "show what would be discarded, without discarding it")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "discard even if the VM cannot be stopped")
	return cmd
}

func runReset(name string, dryRun, force bool) error {
	if verr := validateName(name); verr != nil {
		return usageErr("%v", verr)
	}
	if dryRun {
		fmt.Printf("would discard disk overlay of VM %q\n", name)
		return nil
	}
	e, err := newEngine()
	if err != nil {
		return err
	}
	if err := e.Reset(name, force); err != nil {
		return err
	}
	statusf("VM %q reset", name)
	return nil
}

// cmdRm removes one or more VMs and all their host state (overlay, keys,
// launchers, autostart service). `--all` removes every defined VM; running VMs
// are stopped first.

func newRmCmd() *cobra.Command {
	var all, force, dryRun bool
	cmd := &cobra.Command{
		Use:   "rm <vm>... | --all",
		Short: "Remove VMs and all their host state",
		Long:  "Remove VMs and all their host state (overlay, keys, launchers). Running VMs are stopped first.",
		Example: `  microvm rm devbox
  microvm rm --all --dry-run`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRm(args, all, force, dryRun)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "remove every defined VM")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "remove even if a VM cannot be stopped")
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "show what would be removed, without removing it")
	return cmd
}

func runRm(pos []string, all, force, dryRun bool) error {
	names := pos
	e, err := newEngine()
	if err != nil {
		return err
	}
	if all {
		names = e.Loaded.VMNames()
	}
	if len(names) == 0 {
		return usageErr("usage: microvm rm <vm>... | --all [--force] [--dry-run]")
	}
	// Validate before touching anything: paths.safeSegment would silently
	// collapse every invalid name onto the same "_invalid" state dir.
	for _, name := range names {
		if err := validateName(name); err != nil {
			return err
		}
	}
	if dryRun {
		for _, name := range names {
			fmt.Printf("would remove VM %q\n", name)
		}
		return nil
	}
	failed := 0
	for _, name := range names {
		if err := e.Rm(name, force); err != nil {
			fmt.Fprintf(os.Stderr, "rm %s: %v\n", name, err)
			failed++
			continue
		}
		disableAutostart(name)
		statusf("VM %q removed", name)
	}
	refreshSSHConfig(e)
	if failed > 0 {
		return fmt.Errorf("rm: %d of %d VM(s) failed", failed, len(names))
	}
	return nil
}

// cmdSnapshot manages qcow2 snapshots of a VM's disk overlay:
// list | create <tag> | restore <tag> | delete <tag> (aliases: save, rm).
// Mutating actions require the VM to be stopped (qemu-img refuses an in-use image).

func newSnapshotCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "snapshot <vm> [list | create <tag> | restore <tag> | delete <tag>]",
		Short:   "Manage qcow2 snapshots of a VM's disk overlay",
		Long:    "Manage qcow2 snapshots of a VM's disk overlay. The VM must be stopped to create, restore or delete.",
		Example: `  microvm snapshot devbox create before-upgrade`,
		Args:    cobra.RangeArgs(1, 3),
		RunE:    func(cmd *cobra.Command, args []string) error { return runSnapshot(args) },
	}
}

func runSnapshot(pos []string) error {
	name := pos[0]
	sub := "list"
	tag := ""
	if len(pos) > 1 {
		sub = pos[1]
	}
	if len(pos) > 2 {
		tag = pos[2]
	}
	overlay := filepath.Join(paths.VMStateDir(name), "disk.qcow2")
	if _, err := os.Stat(overlay); err != nil {
		return fmt.Errorf("VM %q has no disk overlay yet — start it once first", name)
	}
	// qemu-img needs the image lock even to list, and mutating a live disk would
	// corrupt it — so every snapshot action requires the VM to be stopped.
	if st := vm.LoadState(name); st.Running() {
		return fmt.Errorf("VM %q is running — stop it before snapshot %s", name, sub)
	}
	if sub != "list" && tag == "" {
		return usageErr("usage: microvm snapshot %s %s <tag>", name, sub)
	}
	var cmdArgs []string
	verb := ""
	switch sub {
	case "list":
		cmdArgs = []string{"snapshot", "-l", overlay}
	case "save", "create":
		cmdArgs = []string{"snapshot", "-c", tag, overlay}
		verb = "created"
	case "restore":
		cmdArgs = []string{"snapshot", "-a", tag, overlay}
		verb = "restored"
	case "rm", "delete":
		cmdArgs = []string{"snapshot", "-d", tag, overlay}
		verb = "removed"
	default:
		return usageErr("unknown snapshot action %q (list|create|restore|delete)", sub)
	}
	out, err := exec.Command("qemu-img", cmdArgs...).CombinedOutput() //nolint:gosec
	if err != nil {
		return fmt.Errorf("qemu-img snapshot %s: %w (%s)", sub, err, strings.TrimSpace(string(out)))
	}
	if sub == "list" {
		fmt.Print(string(out))
	} else {
		fmt.Printf("snapshot %s %q on VM %q\n", verb, tag, name)
	}
	return nil
}

// printStructured emits data as text (handled by caller), json, or yaml
// per -o/--output. --json is shorthand for -o json.

func newListCmd() *cobra.Command {
	var jsonFlag bool
	var outFmt string
	var all bool
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List sandboxes (running first)",
		Long:    "List sandboxes, running first. Alias: `ls`. With -a/--all, also show VMs known only from their state directory (created from other projects), marked SOURCE=state.",
		Example: `  microvm ls
  microvm ls -a
  microvm ls -o json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runList(jsonFlag, outFmt, all)
		},
	}
	addOutputFlags(cmd, &jsonFlag, &outFmt)
	cmd.Flags().BoolVarP(&all, "all", "a", false, "include VMs known only from their state directory")
	return cmd
}

// stateOnlyNames returns state-dir VM names not already in loaded,
// sorted. A state dir counts as a VM when it holds a disk overlay
// (the df criterion) or a state.json.
func stateOnlyNames(loaded []string, stateDirs []string) []string {
	seen := make(map[string]bool, len(loaded))
	for _, n := range loaded {
		seen[n] = true
	}
	var out []string
	for _, n := range stateDirs {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func runList(jsonFlag bool, outFmt string, all bool) error {
	format, ferr := outputFormat(outFmt, jsonFlag)
	if ferr != nil {
		return ferr
	}
	e, err := newEngine()
	if err != nil {
		return err
	}
	names := e.Loaded.VMNames()
	stateOnly := map[string]bool{}
	if all {
		if ents, err := os.ReadDir(paths.StateDir()); err == nil {
			var dirs []string
			for _, en := range ents {
				if !en.IsDir() {
					continue
				}
				_, diskErr := os.Stat(filepath.Join(paths.StateDir(), en.Name(), "disk.qcow2"))
				_, stateErr := os.Stat(filepath.Join(paths.StateDir(), en.Name(), "state.json"))
				if diskErr == nil || stateErr == nil {
					dirs = append(dirs, en.Name())
				}
			}
			for _, n := range stateOnlyNames(names, dirs) {
				names = append(names, n)
				stateOnly[n] = true
			}
		}
	}
	if len(names) == 0 {
		if format != "text" {
			return printStructured(format, []any{})
		}
		fmt.Println("no VMs defined — `microvm config init`, or just `microvm run .` in a project dir")
		return nil
	}
	type row struct {
		name, status, port, workspace, src string
		running                            bool
	}
	var rows []row
	failed := 0
	for _, n := range names {
		st := vm.LoadState(n)
		running := st != nil && st.Running()
		status, port := "stopped", "-"
		if running {
			status, port = "running", strconv.Itoa(st.SSHPort)
		}
		src := "?"
		if e.Loaded.Adhoc != nil {
			if _, ok := e.Loaded.Adhoc.VMs[n]; ok {
				src = "adhoc"
			}
		}
		if e.Loaded.Global != nil {
			if _, ok := e.Loaded.Global.VMs[n]; ok {
				src = "global"
			}
		}
		if e.Loaded.Project != nil {
			if _, ok := e.Loaded.Project.VMs[n]; ok {
				src = "project"
			}
		}
		if stateOnly[n] {
			src = "state"
		}
		f, merr := e.Loaded.Merge(n)
		shared := "-"
		if merr != nil {
			fmt.Fprintf(os.Stderr, "  %-16s ERROR: %v\n", n, merr)
			failed++
		} else if f != nil {
			shared = or(f.Shared, "-")
		}
		rows = append(rows, row{n, status, port, shared, src, running})
	}
	// running sandboxes first (the ones you'll want to enter), then by name
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].running != rows[j].running {
			return rows[i].running
		}
		return rows[i].name < rows[j].name
	})
	if format != "text" {
		type jsonRow struct {
			Name      string `json:"name" yaml:"name"`
			Status    string `json:"status" yaml:"status"`
			Port      string `json:"port" yaml:"port"`
			Workspace string `json:"workspace" yaml:"workspace"`
			Source    string `json:"source" yaml:"source"`
		}
		out := make([]jsonRow, 0, len(rows))
		for _, r := range rows {
			out = append(out, jsonRow{r.name, r.status, r.port, r.workspace, r.src})
		}
		if err := printStructured(format, out); err != nil {
			return err
		}
		if failed > 0 {
			return fmt.Errorf("list: %d of %d VM(s) failed to load", failed, len(names))
		}
		return nil
	}
	fmt.Printf("%-18s %-9s %-6s %-30s %s\n", "NAME", "STATUS", "PORT", "WORKSPACE", "SOURCE")
	for _, r := range rows {
		fmt.Printf("%-18s %-9s %-6s %-30s %s\n", r.name, r.status, r.port, r.workspace, r.src)
	}
	if term.IsTerminal(int(os.Stdout.Fd())) {
		fmt.Printf("\nenter one from anywhere:  microvm attach <name>   (or: microvm ssh <name> -- <cmd>)\n")
	}
	if failed > 0 {
		return fmt.Errorf("list: %d of %d VM(s) failed to load", failed, len(names))
	}
	return nil
}

func newStatusCmd() *cobra.Command {
	var jsonFlag bool
	var outFmt string
	cmd := &cobra.Command{
		Use:     "status <vm>",
		Aliases: []string{"inspect"},
		Short:   "Show one VM's state (running, ssh port, QMP info)",
		Long:    "Show one VM's state (running, ssh port, QMP info). Alias: `inspect`.",
		Example: `  microvm status devbox`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStatus(args[0], jsonFlag, outFmt)
		},
	}
	addOutputFlags(cmd, &jsonFlag, &outFmt)
	return cmd
}

func runStatus(name string, jsonFlag bool, outFmt string) error {
	if verr := validateName(name); verr != nil {
		return usageErr("%v", verr)
	}
	format, ferr := outputFormat(outFmt, jsonFlag)
	if ferr != nil {
		return ferr
	}
	e, err := newEngine()
	if err != nil {
		return err
	}
	st, qmp, err := e.Status(name)
	if err != nil {
		return err
	}
	v, err := e.Loaded.Merge(name)
	if err != nil {
		return err
	}
	state := "stopped"
	if st.Running() {
		state = fmt.Sprintf("running (pid %d, up %v)", st.PID, time.Since(st.StartedAt).Round(time.Second))
	}
	if format != "text" {
		detail := map[string]any{
			"name": name, "state": state, "pid": st.PID, "ssh_port": st.SSHPort,
			"ssh_user": st.SSHUser, "serial_log": st.SerialLog, "qmp_path": st.QMPPath,
			"qmp": qmp,
		}
		if v != nil {
			detail["template"] = v.Template
			detail["cpus"] = v.CPUs
			detail["mem"] = v.Mem
			detail["max_mem"] = v.MaxMem
			detail["vpn"] = v.VPN
			detail["init"] = v.Init
			detail["shared"] = v.Shared
		}
		return printStructured(format, detail)
	}
	fmt.Printf("VM %q: %s\n", name, state)
	if v != nil {
		fmt.Printf("  config:   template=%s cpus=%d mem=%s/%s vpn=%s init=%s\n",
			v.Template, v.CPUs, humanBytes(v.Mem), humanBytes(v.MaxMem), v.VPN, v.Init)
		if v.Shared != "" {
			fmt.Printf("  shared:   %s -> guest:/workspace\n", v.Shared)
		}
	}
	if st.PID > 0 {
		fmt.Printf("  pid:      %d\n  ssh:      %s@127.0.0.1 -p %d\n  serial:   %s\n  qmp:      %s\n",
			st.PID, st.SSHUser, st.SSHPort, st.SerialLog, st.QMPPath)
	}
	// Sorted: Go map iteration order is random, output must be stable.
	keys := make([]string, 0, len(qmp))
	for k := range qmp {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b, _ := json.Marshal(qmp[k])
		fmt.Printf("  qmp.%s: %s\n", k, string(b))
	}
	return nil
}

func newLogsCmd() *cobra.Command {
	var n int
	var follow bool
	cmd := &cobra.Command{
		Use:     "logs <vm>",
		Short:   "Tail the guest serial console",
		Long:    "Tail the guest serial console. Without -f, a stopped VM prints its last lines and exits.",
		Example: `  microvm logs -n 100 devbox`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runLogs(args[0], n, follow)
		},
	}
	cmd.Flags().IntVarP(&n, "n", "n", 100, "lines to show from the end")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow the log even when the VM is stopped")
	return cmd
}

func runLogs(name string, n int, follow bool) error {
	if n < 1 {
		return usageErr("logs: -n must be at least 1")
	}
	if verr := validateName(name); verr != nil {
		return usageErr("%v", verr)
	}
	st := vm.LoadState(name)
	if st == nil || st.SerialLog == "" {
		return fmt.Errorf("VM %q: no serial log (never started?)", name)
	}
	// A stopped VM will never append again: print the tail and exit
	// instead of hanging in follow mode (unless -f was given explicitly).
	if !st.Running() && !follow {
		if err := followFile(st.SerialLog, n, false); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "VM %q not running — last %d lines\n", name, n)
		return nil
	}
	return followFile(st.SerialLog, n, true)
}

// followFile tails a file and, when follow is true, keeps following it.

func followFile(path string, tailLines int, follow bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	// Keep only the last tailLines lines (ring buffer): a long-lived
	// serial.log must not be loaded whole into memory.
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > tailLines {
			lines = append([]string(nil), lines[len(lines)-tailLines:]...)
		}
	}
	for _, l := range lines {
		fmt.Println(l)
	}
	if !follow {
		return nil
	}
	// follow
	pos, _ := f.Seek(0, io.SeekEnd)
	buf := bufio.NewReader(f)
	fmt.Fprintln(os.Stderr, "--- following (Ctrl-C to stop) ---")
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for range tick.C {
		st, err := f.Stat()
		if err == nil && st.Size() < pos {
			// truncated/rotated
			f.Seek(0, io.SeekStart) //nolint:errcheck
			pos = 0
		}
		for {
			l, err := buf.ReadString('\n')
			if len(l) > 0 {
				fmt.Print(l)
				pos += int64(len(l))
			}
			if err != nil {
				break
			}
		}
	}
	return nil
}

// cmdShell attaches to a VM's serial console.
//
// With a VM name: attach if it is running, otherwise start it from the config
// and attach. Without a name (project mode): use the project config — the
// single defined VM if there is exactly one, an error listing the names if
// there are several, or an ad-hoc VM named after the current directory if
// there is no project config. When starting from a project, the current
// directory is mounted as the shared dir (unless one is already configured),
// so "cd project && microvm shell" is a one-command dev workflow.

func setShared(e *vm.Engine, name, dir string) {
	if e.Loaded.Project == nil {
		e.Loaded.Project = &config.File{Path: "(shell)", VMs: map[string]config.Spec{}}
	}
	sp, ok := e.Loaded.Project.VMs[name]
	if !ok {
		sp = config.Spec{}
	}
	sp.Shared = &dir
	e.Loaded.Project.VMs[name] = sp
}

// attachConsole bridges stdin/stdout (raw) with the QEMU serial socket.
// Ctrl-] detaches.

func newBalloonCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "balloon <vm> <bytes|size> | stats",
		Short:   "Set virtio-balloon size or show balloon stats",
		Long:    "Set the virtio-balloon size (guest gives up that much memory) or show balloon stats.",
		Example: `  microvm balloon devbox 512M`,
		Args:    cobra.ExactArgs(2),
		RunE:    func(cmd *cobra.Command, args []string) error { return runBalloon(args) },
	}
}

func runBalloon(pos []string) error {
	name, rest := pos[0], pos[1:]
	st := vm.LoadState(name)
	if st == nil || !st.Running() {
		return fmt.Errorf("VM %q is not running", name)
	}
	if st.MemMode != "" && st.MemMode != "balloon" {
		return fmt.Errorf("VM %q uses memory_mode=%s — balloon sizing does not apply; adjust memory inside the guest (virtio-mem sysfs) or switch memory_mode", name, st.MemMode)
	}
	if rest[0] == "stats" {
		s, err := qemu.BalloonStats(st.QMPPath)
		if err != nil {
			return err
		}
		b, _ := json.MarshalIndent(s, "  ", "  ")
		fmt.Printf("balloon stats:\n  %s\n", b)
		return nil
	}
	n, err := config.ParseSize(rest[0])
	if err != nil {
		// maybe raw bytes
		if v, e2 := strconv.ParseInt(rest[0], 10, 64); e2 == nil {
			n = v
		} else {
			return fmt.Errorf("invalid size %q", rest[0])
		}
	}
	if n <= 0 {
		return usageErr("balloon size must be positive, got %q", rest[0])
	}
	if err := qemu.Balloon(st.QMPPath, n); err != nil {
		return err
	}
	fmt.Printf("balloon set to %d bytes (value > 0 means the guest gives up that much memory; the host pool keeps it reserved)\n", n)
	return nil
}

// cmdMem resizes a virtio-mem VM's requested-size via QMP qom-set
// (host-side property; the guest cannot grow on its own). Only valid
// for memory_mode: virtio-mem VMs.

func newMemCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "mem <vm> <size>",
		Short:   "Resize a virtio-mem VM's requested memory",
		Long:    "Resize a virtio-mem VM's requested memory (host-side QMP qom-set).",
		Example: `  microvm mem devbox 6G`,
		Args:    cobra.ExactArgs(2),
		RunE:    func(cmd *cobra.Command, args []string) error { return runMem(args) },
	}
}

func runMem(args []string) error {
	name, sizeArg := args[0], args[1]
	st := vm.LoadState(name)
	if st == nil || !st.Running() {
		return fmt.Errorf("VM %q is not running", name)
	}
	if st.MemMode != "virtio-mem" {
		return fmt.Errorf("VM %q uses memory_mode=%s — `mem` only applies to virtio-mem VMs (use `balloon` for balloon mode)", name, st.MemMode)
	}
	n, err := config.ParseSize(sizeArg)
	if err != nil {
		return fmt.Errorf("invalid size %q", sizeArg)
	}
	if n <= 0 {
		return usageErr("mem size must be positive, got %q", sizeArg)
	}
	if err := qemu.SetVirtioMem(st.QMPPath, n); err != nil {
		return err
	}
	fmt.Printf("virtio-mem requested-size set to %d bytes (%s)\n", n, humanBytes(n))
	return nil
}

func enableAutostart(name string) error {
	bin, err := os.Executable()
	if err != nil || bin == "" {
		bin = "microvm"
	}
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		home, _ := os.UserHomeDir()
		xdg = filepath.Join(home, ".config")
	}
	dir := filepath.Join(xdg, "systemd", "user")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	svc := filepath.Join(dir, "microvm-"+name+".service")
	unit := fmt.Sprintf("[Unit]\nDescription=microvm VM %s\n\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=%s start %s\n\n[Install]\nWantedBy=default.target\n", name, bin, name)
	if err := os.WriteFile(svc, []byte(unit), 0o644); err != nil {
		return err
	}
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()                                                          //nolint:gosec
	if out, err := exec.Command("systemctl", "--user", "enable", "microvm-"+name+".service").CombinedOutput(); err != nil { //nolint:gosec
		return fmt.Errorf("systemctl --user enable: %v (%s) — for boot without login: loginctl enable-linger $USER", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// disableAutostart removes a VM's systemd user service (best-effort).

func disableAutostart(name string) {
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		home, _ := os.UserHomeDir()
		xdg = filepath.Join(home, ".config")
	}
	svc := filepath.Join(xdg, "systemd", "user", "microvm-"+name+".service")
	if _, err := os.Stat(svc); err != nil {
		return
	}
	_ = exec.Command("systemctl", "--user", "disable", "microvm-"+name+".service").Run() //nolint:gosec
	os.Remove(svc)
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run() //nolint:gosec
}

func validateName(n string) error {
	if len(n) < 1 || len(n) > 63 {
		return fmt.Errorf("invalid name %q: must be 1-63 characters", n)
	}
	if !(n[0] >= 'a' && n[0] <= 'z' || n[0] >= 'A' && n[0] <= 'Z' || n[0] >= '0' && n[0] <= '9') {
		return fmt.Errorf("invalid name %q: must start with a letter or digit", n)
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '_' || r == '-') {
			return fmt.Errorf("invalid name %q: use letters, digits, dot, underscore, hyphen", n)
		}
	}
	return nil
}

// cmdPrune removes all stopped ad-hoc sandboxes.
// Only sandboxes created by `microvm run` (persisted as spec.yaml in the Adhoc
// recipe) are pruned — config-defined VMs are intentional and left alone. Running
// VMs are never removed.
