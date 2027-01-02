// Command microvm is a wrapper around QEMU microVMs:
// parametric rootfs images built via containers, custom monolithic kernels,
// RW shared directories, ballooning memory and SSH/serial access.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"microvm/internal/config"
	"microvm/internal/paths"
	"microvm/internal/sshcfg"
	"microvm/internal/vm"
)

var version = "dev" // overridden by -ldflags -X main.version at release builds

// Global options extracted from argv before the subcommand (C2):
// --config PATH, --project DIR, -q/--quiet, --verbose.
// Precedence: flag > MICROVM_* env > project config > global config > built-ins.

var (
	globalQuiet   bool
	globalVerbose bool
	globalProject string
	signalCtx     context.Context
	signalStop    context.CancelFunc
)

func main() {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "microvm: internal error: %v\n", r)
			os.Exit(1)
		}
	}()
	// SIGINT/SIGTERM cancels signalCtx; ssh children run under it and
	// cmdRun's deferred cleanup stops a VM we started, so a signal never
	// leaves an orphaned VM or a terminal in raw mode.
	signalCtx, signalStop = signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer signalStop()
	// -v/--version as the first argument prints the version (Cobra's
	// built-in --version flag prints a different format, so handle it
	// here and keep an explicit `version` subcommand).
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-v") {
		fmt.Println("microvm", version)
		return
	}
	if err := newRootCmd().Execute(); err != nil {
		switch {
		case errors.Is(err, errBadUsage):
			fmt.Fprintln(os.Stderr, "microvm:", err)
			os.Exit(2)
		case errors.Is(err, errFlagParse):
			fmt.Fprintln(os.Stderr, "microvm:", err)
			os.Exit(2)
		case strings.Contains(err.Error(), "unknown command"):
			fmt.Fprintln(os.Stderr, "microvm:", err)
			os.Exit(2)
		default:
			fmt.Fprintln(os.Stderr, "microvm:", err)
			os.Exit(1)
		}
	}
}

// newRootCmd builds the Cobra root command: persistent global flags plus
// every subcommand. --config/-c sets $MICROVM_CONFIG, which makes
// config.Load use that file as the sole config (no project merge).

func newRootCmd() *cobra.Command {
	var configFlag, projectFlag string
	root := &cobra.Command{
		Use:   "microvm",
		Short: "QEMU microVM wrapper",
		Long: `microvm — QEMU microVM wrapper

Run QEMU microVMs from parametric templates with a custom LTS guest
kernel, RW shared host directories, virtio-mem memory and SSH/serial
access. The binary only ever runs VMs: it finds the guest kernel and
rootfs image in a local cache or downloads prebuilt ones.

Quick start (zero-config, no config files needed):

  cd ~/my-project
  microvm run .                    # sandbox for the current project
  microvm run opencode .           # built-in preset, no -t needed
  microvm run -d --name srv .      # keep it running in the background
  microvm ls                       # list sandboxes
  microvm run --name srv .         # reconnect from anywhere
  microvm rm srv                   # remove it

Personal defaults (applied everywhere, once):

  microvm config init --global     # $XDG_CONFIG_HOME/microvm/config.yaml
  microvm config init              # ./microvm.yaml (project-only needs)
  microvm config example           # full configuration reference

Exit codes: 0 success/help, 1 error, 2 usage/flag error, 125 exec infra failure.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		// Bare `microvm` prints help to stderr and exits 2 (as before).
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.HelpFunc()(cmd, args)
			return usageErr("usage: microvm <command> [arguments]")
		},
		SuggestionsMinimumDistance: 2,
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			if cmd.Flags().Changed("config") && configFlag != "" {
				os.Setenv("MICROVM_CONFIG", configFlag)
			}
			if cmd.Flags().Changed("project") {
				globalProject = projectFlag
			}
		},
	}
	// No shorthand: -c is `run`'s cpus flag. The old argv pre-scan made
	// -c always mean config, silently breaking `run -c 2 .`.
	root.PersistentFlags().StringVar(&configFlag, "config", "", "use only this config file (else $MICROVM_CONFIG, else nearest microvm.yaml upward merged over the global config)")
	root.PersistentFlags().StringVar(&projectFlag, "project", "", "project directory (default: cwd; searched upward)")
	root.PersistentFlags().BoolVarP(&globalQuiet, "quiet", "q", false, "suppress progress output")
	root.PersistentFlags().BoolVar(&globalVerbose, "verbose", false, "show progress detail (cache hits, downloads, boot timing)")
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return errFlagParse
	})
	root.AddGroup(
		&cobra.Group{ID: "core", Title: "Core Workflow:"},
		&cobra.Group{ID: "inspect", Title: "Inspection & Diagnostics:"},
		&cobra.Group{ID: "config", Title: "Configuration & Templates:"},
		&cobra.Group{ID: "network", Title: "Networking & Gateways:"},
		&cobra.Group{ID: "maintenance", Title: "Storage & Maintenance:"},
	)
	assign := func(group string, c *cobra.Command) *cobra.Command { c.GroupID = group; return c }
	root.AddCommand(assign("core", newRunCmd()))
	root.AddCommand(assign("core", newListCmd()))
	root.AddCommand(assign("core", newExecCmd()))
	root.AddCommand(assign("core", newSSHCmd()))
	root.AddCommand(assign("core", newCPCmd()))
	root.AddCommand(assign("core", newStopCmd()))
	root.AddCommand(assign("core", newRmCmd()))
	root.AddCommand(assign("core", newGUICmd()))
	root.AddCommand(assign("inspect", newStatusCmd()))
	root.AddCommand(assign("inspect", newLogsCmd()))
	root.AddCommand(assign("inspect", newDFCmd()))
	root.AddCommand(assign("inspect", newDoctorCmd()))
	root.AddCommand(assign("config", newConfigCmd()))
	root.AddCommand(assign("config", newTemplateCmd()))
	root.AddCommand(assign("config", newGroupCmd()))
	root.AddCommand(assign("config", newSecretCmd()))
	root.AddCommand(assign("network", newEgressCmd()))
	root.AddCommand(assign("network", newGWCmd()))
	root.AddCommand(assign("maintenance", newResetCmd()))
	root.AddCommand(assign("maintenance", newSnapshotCmd()))
	root.AddCommand(assign("maintenance", newPruneCmd()))
	root.AddCommand(assign("maintenance", newMemCmd()))
	root.AddCommand(assign("maintenance", newImageCmd()))
	root.AddCommand(assign("maintenance", newKernelCmd()))
	root.AddCommand(newVersionCmd())
	root.AddCommand(newPatchCmd())
	root.AddCommand(newEgressBrokerCmd())
	root.AddCommand(newSSHAgentProxyCmd())
	root.AddCommand(newGatewayProxyCmd())
	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Println("microvm", version)
		},
	}
}

// Usage-error sentinels: main maps them to exit codes (0 = success/help,
// 1 = error, 2 = misuse/invalid arguments).

var (
	errFlagParse = errors.New("flag parse error")
	errBadUsage  = errors.New("bad usage")
)

// usageError is a misuse error whose message is printed by main with exit 2.

type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func (e *usageError) Unwrap() error { return errBadUsage }

// usageErr builds a usageError, e.g. usageErr("usage: microvm stop <vm>...").

func usageErr(format string, args ...any) error {
	return &usageError{msg: fmt.Sprintf(format, args...)}
}

// newDoctorCmd reports host prerequisites for running microvm.

func displayHostPath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if p == home {
			return "~"
		}
		if strings.HasPrefix(p, home+"/") {
			return "~" + p[len(home):]
		}
	}
	return p
}

// templateView renders a Spec as a map with only set fields, for
// `template show` (a clean YAML view instead of every zero value).

func containsStr(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

type forwardList []string

func (f *forwardList) String() string { return strings.Join(*f, ",") }

func (f *forwardList) Type() string { return "string" }

func (f *forwardList) Set(v string) error { *f = append(*f, v); return nil }

// parseForward parses "8080:80" or "8080:80/udp".

func parseForward(s string) (config.Forward, error) {
	core, proto := s, "tcp"
	if i := strings.IndexByte(s, '/'); i >= 0 {
		core, proto = s[:i], s[i+1:]
	}
	parts := strings.SplitN(core, ":", 2)
	if len(parts) != 2 {
		return config.Forward{}, fmt.Errorf("forward %q: want host:guest[/proto]", s)
	}
	h, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	g, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil {
		return config.Forward{}, fmt.Errorf("forward %q: ports must be numbers", s)
	}
	if proto != "tcp" && proto != "udp" {
		return config.Forward{}, fmt.Errorf("forward %q: proto must be tcp or udp", s)
	}
	if h < 1 || h > 65535 || g < 1 || g > 65535 {
		return config.Forward{}, fmt.Errorf("forward %q: ports must be in range 1-65535", s)
	}
	return config.Forward{Host: h, Guest: g, Proto: proto}, nil
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// humanBytes formats a byte count readably (1G, 512M, 1024K...).

func humanBytes(n int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib && n%gib == 0:
		return fmt.Sprintf("%dG", n/gib)
	case n >= mib && n%mib == 0:
		return fmt.Sprintf("%dM", n/mib)
	case n >= kib && n%kib == 0:
		return fmt.Sprintf("%dK", n/kib)
	default:
		return fmt.Sprintf("%dB", n)
	}
}

// logf2 prints progress detail (cache hits, downloads, boot timing).
// It is verbose-only: a normal boot stays quiet, pass --verbose to
// see it. Warnings and errors bypass logf2 and always print.

func logf2(format string, a ...any) {
	if globalQuiet || !globalVerbose {
		return
	}
	fmt.Fprintf(os.Stderr, format+"\n", a...)
}

// reportConfigWarnings prints load warnings (unknown keys, deprecated
// aliases, ...) for the global/project config to w.

func reportConfigWarnings(w io.Writer, loaded *config.Loaded) {
	for _, f := range []*config.File{loaded.Global, loaded.Project} {
		if f == nil {
			continue
		}
		for _, warn := range f.Warnings {
			fmt.Fprintf(w, "warning [%s]: %s\n", f.Path, warn)
		}
	}
}

// statusf prints a lifecycle status message to stderr (never stdout,
// so `OUT=$(microvm run . -- cmd)` captures only guest output).
// Suppressed by --quiet.
func statusf(format string, args ...any) {
	if globalQuiet {
		return
	}
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

// refreshSSHConfig regenerates the generated ssh_config after a VM state
// change (start/stop/rm) so assigned ports appear and stale ones drop
// without a manual `microvm ssh install`. Best-effort: a generation
// failure never fails the lifecycle operation that triggered it.
func refreshSSHConfig(e *vm.Engine) {
	_, _ = sshcfg.Generate(e.Loaded)
}

// sshTarget is the Host alias of a VM in the generated ssh_config.
func sshTarget(name string) string { return "vm-" + name }

// sshConfigFile regenerates the generated ssh_config (so assigned ports and
// identities are current) and returns its path. Internal ssh/scp/sftp calls
// use `-F <path>` instead of reading the user's ~/.ssh/config. A failed
// regeneration is an error: proceeding against a stale file could point at
// a port reassigned to another VM.
func sshConfigFile(e *vm.Engine) (string, error) {
	if _, err := sshcfg.Generate(e.Loaded); err != nil {
		return "", err
	}
	return paths.SSHConfigPath()
}

func newEngine() (*vm.Engine, error) {
	loaded, err := config.Load(globalProject)
	if err != nil {
		return nil, err
	}
	// Warnings are always shown (except --quiet): a typo'd key must not
	// fail silently just because the command did not opt in.
	if !globalQuiet {
		reportConfigWarnings(os.Stderr, loaded)
	}
	// Engine.Logf feeds kernel/image download milestones: visible by
	// default (statusf, suppressed by -q), not verbose-only.
	return &vm.Engine{Loaded: loaded, Logf: statusf}, nil
}

func requireVM(args []string) (string, error) {
	if len(args) < 1 {
		return "", usageErr("VM name required — specify a sandbox name (see `microvm ls`)")
	}
	if err := validateName(args[0]); err != nil {
		return "", usageErr("%v", err)
	}
	return args[0], nil
}

func printStructured(format string, data any) error {
	switch format {
	case "text", "":
		return nil // caller prints the text form
	case "json":
		b, err := json.MarshalIndent(data, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil
	case "yaml":
		b, err := yaml.Marshal(data)
		if err != nil {
			return err
		}
		fmt.Print(string(b))
		return nil
	default:
		return usageErr("unknown output format %q (text|json|yaml)", format)
	}
}

// addOutputFlags registers the shared -o/--output + --json flags.

func addOutputFlags(cmd *cobra.Command, jsonFlag *bool, outFmt *string) {
	cmd.Flags().BoolVar(jsonFlag, "json", false, "output as JSON (shorthand for -o json)")
	cmd.Flags().StringVarP(outFmt, "output", "o", "text", "output format: text|json|yaml")
}

func outputFormat(out string, jsonFlag bool) (string, error) {
	if jsonFlag {
		return "json", nil
	}
	switch out {
	case "", "text":
		return "text", nil
	case "json", "yaml":
		return out, nil
	default:
		return "", usageErr("unknown output format %q (text|json|yaml)", out)
	}
}

func vmDefined(e *vm.Engine, name string) bool {
	for _, f := range []*config.File{e.Loaded.Adhoc, e.Loaded.Project, e.Loaded.Global} {
		if f == nil {
			continue
		}
		if _, ok := f.VMs[name]; ok {
			return true
		}
	}
	return false
}

// setShared records a project-level shared-dir override for name, preserving
// any other fields already set in the project config.

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func indexOf(sl []string, s string) int {
	for i, v := range sl {
		if v == s {
			return i
		}
	}
	return -1
}

// splitDashDash splits args at the first "--": everything after it is a
// command for the guest, never flags or positionals.

func splitDashDash(args []string) (before, after []string) {
	if i := indexOf(args, "--"); i >= 0 {
		return args[:i], args[i+1:]
	}
	return args, nil
}

// classifyRunPositional splits `run` positional arguments into a primary
// workspace, extra mounts, guest command tokens, and at most one
// positional template name (a known template before any command token).

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// quoteArgs shell-quotes each argument and joins them, preserving argument
// boundaries through the guest shell (docker-exec-like: `sh -c 'a b'` stays one
// argument instead of being split by a bare space join).

func quoteArgs(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = shQuote(a)
	}
	return strings.Join(q, " ")
}

// loadEnvFile reads a KEY=VALUE env file (blank lines and # comments are
// skipped, surrounding quotes are stripped, a leading `export ` is accepted).
// A bare KEY (no `=`) is passed through and resolved from the host
// environment by mergeSessionEnv. Entries are returned in file order; later
// entries win when merged.

func (e *envList) String() string { return strings.Join(*e, ",") }

func (e *envList) Type() string { return "string" }

func (e *envList) Set(v string) error { *e = append(*e, v); return nil }

// mountList collects repeatable --mount HOST[:TARGET][:ro] flags.

func (m *mountList) String() string { return strings.Join(*m, ",") }

func (m *mountList) Type() string { return "string" }

func (m *mountList) Set(v string) error { *m = append(*m, v); return nil }

func boolPtr(b bool) *bool { return &b }

func strPtr(s string) *string { return &s }

func m2s(v int) *config.Size {
	s := config.Size(v)
	return &s
}

// cmdAttach reconnects to a VM (starting it if stopped) and attaches a shell —
// canonical reconnect entry for locally defined VMs.

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
