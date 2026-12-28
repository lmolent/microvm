// Command microvm is a wrapper around QEMU microVMs:
// parametric rootfs images built via containers, custom monolithic kernels,
// RW shared directories, ballooning memory and SSH/serial access.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
	"gopkg.in/yaml.v3"

	"microvm/internal/config"
	"microvm/internal/image"
	"microvm/internal/kernel"
	"microvm/internal/layer"
	"microvm/internal/paths"
	"microvm/internal/qemu"
	"microvm/internal/sshcfg"
	"microvm/internal/vm"
	"microvm/templates"
)

const version = "0.1.0"

// Global options extracted from argv before the subcommand (C2):
// --config PATH, --project DIR, -q/--quiet, --verbose, --no-color.
// Precedence: flag > MICROVM_* env > project config > global config > built-ins.
var (
	globalQuiet   bool
	globalVerbose bool
	globalNoColor bool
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
	if len(os.Args) < 2 {
		usageTo(os.Stderr)
		os.Exit(2)
	}
	argv, err := extractGlobalFlags(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "microvm: %v\n", err)
		os.Exit(2)
	}
	if len(argv) == 0 {
		usageTo(os.Stderr)
		os.Exit(2)
	}
	cmd, args := argv[0], argv[1:]
	if cmd == "help" {
		err = cmdHelp(args)
	} else {
		err = dispatch(cmd, args)
	}
	if err != nil {
		switch {
		case errors.Is(err, errHelpRequested):
			os.Exit(0) // help already printed to stdout
		case errors.Is(err, errFlagParse):
			os.Exit(2) // flag package already printed the error and usage
		case errors.Is(err, errBadUsage):
			fmt.Fprintln(os.Stderr, "microvm:", err)
			os.Exit(2)
		default:
			fmt.Fprintln(os.Stderr, "microvm:", err)
			os.Exit(1)
		}
	}
}

// extractGlobalFlags pulls global flags out of argv (before or after the
// subcommand) and returns the remaining argv. Unknown flags are left for
// the subcommand's FlagSet to reject. --config/-c set $MICROVM_CONFIG,
// which makes Load() use that file as the sole config (no project merge).
func extractGlobalFlags(argv []string) (kept []string, err error) {
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			// Everything after -- is a guest command, never a host flag.
			kept = append(kept, argv[i:]...)
			return kept, nil
		}
		switch {
		case a == "-q" || a == "--quiet":
			globalQuiet = true
		case a == "--verbose":
			globalVerbose = true
		case a == "--no-color":
			globalNoColor = true
		case a == "--config" || a == "-c":
			if i+1 >= len(argv) {
				return nil, usageErr("%s requires a PATH argument", a)
			}
			i++
			os.Setenv("MICROVM_CONFIG", argv[i])
		case strings.HasPrefix(a, "--config="):
			os.Setenv("MICROVM_CONFIG", strings.TrimPrefix(a, "--config="))
		case strings.HasPrefix(a, "-c="):
			os.Setenv("MICROVM_CONFIG", strings.TrimPrefix(a, "-c="))
		case a == "--project" && i+1 < len(argv):
			i++
			globalProject = argv[i]
		case strings.HasPrefix(a, "--project="):
			globalProject = strings.TrimPrefix(a, "--project=")
		default:
			kept = append(kept, a)
		}
	}
	return kept, nil
}

// cmdHelp implements `microvm help [command]`: no argument prints the root
// help to stdout; with a command it prints that command's --help.
func cmdHelp(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	if len(args) > 1 {
		return usageErr("usage: microvm help [command]")
	}
	switch args[0] {
	case "version", "--version", "-v":
		fmt.Println("microvm", version)
		return nil
	}
	return dispatch(args[0], []string{"--help"})
}

func dispatch(cmd string, args []string) error {
	var err error
	switch cmd {
	case "config":
		err = cmdConfig(args)
	case "template":
		err = cmdTemplate(args)
	case "check":
		err = cmdCheck(args)
	case "kernel":
		err = cmdKernel(args)
	case "image":
		err = cmdImage(args)
	case "start":
		err = cmdStart(args)
	case "stop":
		err = cmdStop(args)
	case "reset":
		err = cmdReset(args)
	case "rm":
		err = cmdRm(args)
	case "snapshot":
		err = cmdSnapshot(args)
	case "layer":
		// Hidden alias of `template`: layers and templates are the same
		// recipe set (presets.yaml + templates:), so there is one
		// implementation and one Merkle identity per recipe.
		err = cmdTemplate(args)
	case "list":
		err = cmdList(args)
	case "status":
		err = cmdStatus(args)
	case "logs":
		err = cmdLogs(args)
	case "shell":
		err = cmdShell(args)
	case "balloon":
		err = cmdBalloon(args)
	case "mem":
		err = cmdMem(args)
	case "ssh":
		err = cmdSSH(args)
	case "gui":
		err = cmdGUI(args)
	case "run":
		err = cmdRun(args)
	case "ls":
		err = cmdList(args)
	case "exec":
		err = cmdExec(args)
	case "inspect":
		err = cmdStatus(args)
	case "attach":
		err = cmdAttach(args)
	case "create":
		err = cmdRun(append([]string{"-d"}, args...))
	case "prune":
		err = cmdPrune(args)
	case "cp":
		err = cmdCP(args)
	case "secret":
		err = cmdSecret(args)
	case "df":
		err = cmdDF(args)
	case "version", "--version", "-v":
		fmt.Println("microvm", version)
	case "help", "-h", "--help":
		usage()
	case "console":
		err = cmdShell(args) // DEC-2 alias; `shell` remains canonical for now
	case "doctor":
		err = cmdDoctor(args)
	case "completion":
		err = cmdCompletion(args)
	default:
		fmt.Fprintf(os.Stderr, "microvm: unknown command %q\n", cmd)
		if suggestion := suggestCommand(cmd, topCommands); suggestion != "" {
			fmt.Fprintf(os.Stderr, "\nDid you mean %q?\n", suggestion)
		}
		usageTo(os.Stderr)
		return errBadUsage
	}
	return err
}

// Usage-error sentinels: main maps them to exit codes (see errors.md in the
// cli-design skill: 0 = success/help, 2 = misuse/invalid arguments).
var (
	errHelpRequested = errors.New("help requested")   // help already on stdout
	errFlagParse     = errors.New("flag parse error") // flag pkg already reported it
	errBadUsage      = errors.New("bad usage")
)

// usageError is a misuse error whose message is printed by main with exit 2.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }
func (e *usageError) Unwrap() error { return errBadUsage }

// usageErr builds a usageError, e.g. usageErr("usage: microvm stop <vm>...").
func usageErr(format string, args ...any) error {
	return &usageError{msg: fmt.Sprintf(format, args...)}
}

// isHelpFlag reports whether a is a conventional help flag.
func isHelpFlag(a string) bool { return a == "-h" || a == "-help" || a == "--help" }

// helpRequested reports whether args contain a help flag before "--"
// (anything after "--" is a guest command, never a host flag).
func helpRequested(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if isHelpFlag(a) {
			return true
		}
	}
	return false
}

// helpOrNil prints usageLine (plus optional description/example lines) to
// stdout and returns errHelpRequested when args request help; otherwise it
// returns nil. For commands without a FlagSet.
func helpOrNil(args []string, usageLine string, extra ...string) error {
	if helpRequested(args) {
		fmt.Fprintln(os.Stdout, usageLine)
		for _, e := range extra {
			fmt.Fprintln(os.Stdout)
			fmt.Fprintln(os.Stdout, e)
		}
		return errHelpRequested
	}
	return nil
}

// setUsage gives a FlagSet a consistent usage: one usage line, optional
// description/example text, then the flag list.
func setUsage(fs *flag.FlagSet, usageLine string, extra ...string) {
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), usageLine)
		for _, e := range extra {
			fmt.Fprintln(fs.Output())
			fmt.Fprintln(fs.Output(), e)
		}
		fmt.Fprintln(fs.Output())
		fs.PrintDefaults()
	}
}

// printFlagHelp runs fs.Usage with output redirected to stdout.
func printFlagHelp(fs *flag.FlagSet) {
	old := fs.Output()
	fs.SetOutput(os.Stdout)
	fs.Usage()
	fs.SetOutput(old)
}

// parseFlags parses args with fs, turning help into errHelpRequested (exit 0,
// help on stdout) and any parse failure into errFlagParse (exit 2, already
// reported by the flag package on stderr).
func parseFlags(fs *flag.FlagSet, args []string) error {
	if helpRequested(args) {
		printFlagHelp(fs)
		return errHelpRequested
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return errHelpRequested
		}
		return errFlagParse
	}
	return nil
}

func usage() { usageTo(os.Stdout) }

func usageTo(w io.Writer) {
	fmt.Fprint(w, `microvm — QEMU microVM wrapper

usage: microvm <command> [arguments]

ESSENTIAL
  run [flags] [dir] [-- cmd...]
                        create/reconnect a named sandbox (workspace mounted at
                        the same path in the guest), then attach a shell.
                        See: microvm run --help
  ls, list              list sandboxes
  attach <vm>           reconnect to a sandbox (start if stopped)
  ssh <vm> [-- cmd..]   ssh into a running sandbox (or run a command)
  logs <vm> [-n N]      tail the guest serial console (Ctrl-C to stop)
  rm <vm>... | --all    remove sandboxes and all their host state
                        [--dry-run] previews instead of removing

ADVANCED / lifecycle
  config example        short neutral quickstart + advanced reference
  config init [DIR] [--global] [--path P] [--force]
                        write ./microvm.yaml (or the global config)
  config                print a short quickstart config
  template [list]       list templates (config, built-in presets, base images)
  template show NAME    print a template / built-in preset as YAML
  template build NAME [--kernel <version>]
                        build a template's layer chain
  template export NAME <out.qcow2>
                        flatten a template chain into one qcow2
  check                 load configs, show merged VMs (exit 1 if any fails)
  kernel status         show the cached guest kernel(s) and latest available
  kernel list           list cached guest kernels (no network lookup)
  kernel prune [--dry-run]  keep only the newest cached kernel
  image ls              list cached guest rootfs images
  image prune [--dry-run]  delete base images no VM or cache references anymore
  start <vm> [--time]   boot a configured VM
  stop <vm>...          graceful shutdown (QMP -> SIGTERM -> SIGKILL)
  reset <vm> [--dry-run] [--force]
                        discard the VM's disk overlay (fresh state on next start)
  snapshot <vm> [list | create <tag> | restore <tag> | delete <tag>]
                        manage qcow2 snapshots of the VM disk (VM must be stopped)
  shell [vm]            attach the serial console (Ctrl-] to detach); starts
                        the VM if needed. Without a name: project mode
  balloon <vm> <bytes>  set virtio-balloon size (QMP) | stats
  mem <vm> <size>       resize a virtio-mem VM's requested memory (QMP)
  gui <vm> -- <app..>   run a GUI app in a (gui: true) VM on the host desktop
  exec [-i] [-t] [-w dir] [-e K=V] <vm> [-- cmd..]
                        run a command in a VM; propagates exit code (125 = no VM)
  cp <src> <dst>        copy files between host and VM (one side <vm>:/path)
  prune [--dry-run]     remove all stopped ad-hoc sandboxes
  df [-o text|json|yaml]  show microvm disk usage
  secret set|list|rm <NAME>  host-side secret store (values from stdin)
  doctor                check host prerequisites (KVM, qemu, ssh, cache)
  completion bash|zsh|fish  print shell completion
  version, --version, -v  print version

Hidden aliases: create (= run -d), layer (= template), inspect (= status),
image show (= image ls), snapshot save/rm (= create/delete).

Common flows:
  microvm run .                    # sandbox for the current project
  microvm run opencode .           # built-in preset, no -t needed
  microvm run -t opencode,agy .    # compose presets explicitly
  microvm run -d --name ci .       # named, detached

Global flags (before or after the command):
  --config PATH, -c PATH
                  use only this config file (no project merge); else
                  $MICROVM_CONFIG, else the nearest microvm.yaml upward
                  from --project/cwd merged over the global config
                  ($XDG_CONFIG_HOME/microvm/config.yaml, default
                  ~/.config/microvm/config.yaml)
  --project DIR    project directory (default: cwd; searched upward)
  -q, --quiet      suppress progress output
  --verbose        accepted for compatibility (config warnings are
                  always shown unless --quiet)
  --no-color       accepted for compatibility (microvm never emits color)
  Precedence: --config/$MICROVM_CONFIG (sole file) > project config >
              global config > built-ins. Flag values override config.
  Env: MICROVM_CPUS/MEM/BASE override config (flags still win);
  MICROVM_TEMPLATE is create-only.

Exit codes: 0 success/help, 1 error, 2 usage/flag error, 125 exec infra failure.

The guest kernel and rootfs images are prebuilt artifacts: microvm finds them in
its cache or downloads them, and never builds them itself. To produce your own,
use the Makefile from a source checkout: "make kernel" / "make image" (see the
README). The kernel tracks an LTS (longterm) release pinned in kernel.version.
`)
}

// topCommands lists the root commands in switch order, primaries before
// aliases, for did-you-mean suggestions.
var topCommands = []string{
	"config", "template", "check", "kernel", "image", "start", "stop",
	"reset", "rm", "snapshot", "list", "status", "logs", "shell", "console",
	"balloon", "mem", "ssh", "gui", "run", "exec", "attach", "prune",
	"cp", "secret", "df", "version", "help", "ls", "doctor", "completion",
	"layer", "create", "inspect",
}

// suggestCommand returns the closest candidate for a typo, or "".
// Inputs shorter than 3 runes never get a suggestion: too many candidates
// sit within edit distance 2 of a 2-rune string.
func suggestCommand(input string, candidates []string) string {
	if len([]rune(input)) < 3 {
		return ""
	}
	for _, c := range candidates {
		if len(input) >= 3 && (strings.HasPrefix(c, input) || strings.HasPrefix(input, c)) {
			return c
		}
	}
	best, bestDist := "", 3 // accept edit distance < 3
	for _, c := range candidates {
		if d := levenshtein(input, c); d < bestDist {
			best, bestDist = c, d
		}
	}
	return best
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 0
			if ra[i-1] != rb[j-1] {
				cost = 1
			}
			cur[j] = min(prev[j]+1, min(cur[j-1]+1, prev[j-1]+cost))
		}
		prev = cur
	}
	return prev[len(rb)]
}

// cmdDoctor reports host prerequisites for running microvm.
func cmdDoctor(args []string) error {
	if err := helpOrNil(args, "usage: microvm doctor", "Check host prerequisites (KVM, qemu, ssh, cache) and print install hints for what is missing.\n\nExample:\n  microvm doctor"); err != nil {
		return err
	}
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	setUsage(fs, "usage: microvm doctor")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("usage: microvm doctor")
	}
	okAll := true
	check := func(name, hint string, ok bool) {
		if !ok {
			fmt.Printf("  %-16s MISSING %s\n", name, hint)
			okAll = false
			return
		}
		fmt.Printf("  %-16s ok\n", name)
	}
	_, kvmErr := os.Stat("/dev/kvm")
	check("KVM (/dev/kvm)", "", kvmErr == nil)
	for _, b := range []string{"qemu-system-x86_64", "qemu-img", "ssh", "scp"} {
		_, err := exec.LookPath(b)
		check(b, "install QEMU/OpenSSH", err == nil)
	}
	if p, err := exec.LookPath("virtiofsd"); err == nil {
		fmt.Printf("  %-16s ok %s\n", "virtiofsd", p)
	} else {
		fmt.Printf("  %-16s optional (9p fallback) %s\n", "virtiofsd", "install virtiofsd")
	}
	if _, err := exec.LookPath("waypipe"); err == nil {
		fmt.Println("  waypipe          ok")
	} else {
		fmt.Println("  waypipe          optional (GUI only) install waypipe")
	}
	home, _ := os.UserHomeDir()
	pub, _ := filepath.Glob(filepath.Join(home, ".ssh", "*.pub"))
	fmt.Printf("  %-16s %d key(s) in ~/.ssh/*.pub\n", "ssh pubkeys", len(pub))
	if _, err := os.Stat(paths.CacheDir()); err != nil {
		fmt.Printf("  %-16s %s (will be created)\n", "cache", paths.CacheDir())
	} else {
		fmt.Printf("  %-16s %s\n", "cache", paths.CacheDir())
	}
	if !okAll {
		return fmt.Errorf("doctor: some prerequisites are missing")
	}
	return nil
}

// cmdCompletion prints shell completion for bash/zsh/fish, generated from
// the same topCommands list the dispatcher suggests from.
func cmdCompletion(args []string) error {
	if err := helpOrNil(args, "usage: microvm completion bash|zsh|fish", "Print shell completion for the given shell.\n\nExample:\n  microvm completion bash > ~/.local/share/bash-completion/completions/microvm"); err != nil {
		return err
	}
	if len(args) != 1 {
		return usageErr("usage: microvm completion bash|zsh|fish")
	}
	cmds := strings.Join(topCommands, " ")
	switch args[0] {
	case "bash":
		fmt.Printf(`_microvm() { local cur; cur="${COMP_WORDS[COMP_CWORD]}"; COMPREPLY=( $(compgen -W "%s" -- "$cur") ); }
complete -F _microvm microvm
`, cmds)
	case "zsh":
		fmt.Printf("#compdef microvm\n_microvm() { local -a cmds; cmds=(%s); _describe 'command' cmds; }\n_microvm \"$@\"\n",
			strings.Join(strings.Fields(cmds), " "))
	case "fish":
		for _, c := range strings.Fields(cmds) {
			fmt.Printf("complete -c microvm -f -n 'test (count $argv) -eq 1' -a %s\n", c)
		}
	default:
		return usageErr("usage: microvm completion bash|zsh|fish")
	}
	return nil
}

// cmdConfig prints/writes an example microvm config.
//
//	microvm config                short neutral quickstart (stdout)
//	microvm config example        full reference (stdout)
//	microvm config init [DIR]     write DIR/microvm.yaml (default: ./microvm.yaml)
//	microvm config init --global  write $XDG_CONFIG_HOME/microvm/config.yaml
//	microvm config init --path P  write to P (instead of DIR/microvm.yaml)
//
// Overwriting requires --force; the previous file is kept as <target>.bak.
func cmdConfig(args []string) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	setUsage(fs, "usage: microvm config [example] | config init [DIR] [--global] [--path P] [--force]", "Print a short quickstart (no argument), the full reference (`example`), or write a config file (`init`).\n\nExamples:\n  microvm config example\n  microvm config init --global")
	globalFlag := fs.Bool("global", false, "write personal defaults to $XDG_CONFIG_HOME/microvm/config.yaml (default ~/.config/microvm/config.yaml)")
	pathFlag := fs.String("path", "", "write to this path instead of <DIR>/microvm.yaml")
	force := fs.Bool("force", false, "overwrite an existing target file (kept as <target>.bak)")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		fmt.Print(config.QuickstartTemplate())
		return nil
	}
	switch pos[0] {
	case "example":
		if len(pos) != 1 {
			return usageErr("usage: microvm config example")
		}
		fmt.Print(config.Template())
		return nil
	case "init":
		if len(pos) > 2 {
			return usageErr("usage: microvm config init [DIR] [--global] [--path P] [--force]")
		}
		if *globalFlag && *pathFlag != "" {
			return usageErr("--global and --path are mutually exclusive")
		}
		body := config.ProjectTemplate()
		target := "microvm.yaml"
		switch {
		case *globalFlag:
			body = config.GlobalTemplate()
			target = paths.GlobalConfig()
		case *pathFlag != "":
			target = *pathFlag
		case len(pos) == 2:
			target = filepath.Join(pos[1], "microvm.yaml")
		}
		if _, err := os.Stat(target); err == nil {
			if !*force {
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
	default:
		return usageErr("usage: microvm config [example] | config init [DIR] [--global] [--path P] [--force]")
	}
}

// templateView renders a Spec as a map with only set fields, for
// `template show` (a clean YAML view instead of every zero value).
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
		put("mounts", t.Mounts)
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
		put("vpn", *t.VPN)
	}
	if t.VpnConf != nil {
		put("vpn_conf", *t.VpnConf)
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
	return v
}

// templateSummary is a one-line description of a template spec for `template list`.
func templateSummary(t config.Spec) string {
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

// cmdTemplate lists/shows guest image templates.
func cmdTemplate(args []string) error {
	// Only a bare `template --help` shows the top-level help; subcommands
	// (build/export) keep their own FlagSet help.
	if len(args) == 1 && isHelpFlag(args[0]) {
		if err := helpOrNil(args, "usage: microvm template [list] | template show NAME | template build NAME [--kernel <version>] | template export NAME <out.qcow2>", "List, inspect, build or export templates (config templates and built-in presets).\n\nExamples:\n  microvm template list\n  microvm template show opencode"); err != nil {
			return err
		}
	}
	if len(args) == 0 || args[0] == "list" {
		fs := flag.NewFlagSet("template list", flag.ContinueOnError)
		setUsage(fs, "usage: microvm template [list] [-o text|json|yaml] [--json]")
		jsonFlag := fs.Bool("json", false, "output as JSON (shorthand for -o json)")
		outFmt := fs.String("output", "text", "output format: text|json|yaml")
		fs.StringVar(outFmt, "o", "text", "shorthand for --output")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if len(fs.Args()) > 0 {
			return usageErr("usage: microvm template [list] [-o text|json|yaml] [--json]")
		}
		format, ferr := outputFormat(*outFmt, *jsonFlag)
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
		add(e.Loaded.Global, "global")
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
	if args[0] == "show" {
		if len(args) != 2 {
			return usageErr("usage: microvm template show NAME")
		}
		e, err := newEngine()
		if err != nil {
			// Surface the config load error instead of misdiagnosing
			// the name as unknown.
			return err
		}
		// FindTemplate covers project, global AND built-in presets,
		// so `template show opencode` works like `template list`.
		if t, ok := e.Loaded.FindTemplate(args[1]); ok {
			b, merr := yaml.Marshal(templateView(t))
			if merr != nil {
				return merr
			}
			fmt.Printf("# config template %q\n%s", args[1], b)
			return nil
		}
		content, src, err := templates.Resolve(args[1])
		if err != nil {
			return err
		}
		fmt.Printf("# template %q (%s)\n%s", args[1], src, content)
		return nil
	}
	if args[0] == "build" || args[0] == "export" {
		export := args[0] == "export"
		fs := flag.NewFlagSet("template "+args[0], flag.ContinueOnError)
		usageLine := "usage: microvm template build NAME [--kernel <version>]"
		if export {
			usageLine = "usage: microvm template export NAME <out.qcow2> [--kernel <version>]"
		}
		if export {
			setUsage(fs, usageLine, "Flatten a template's whole layer chain into one self-contained qcow2 image.\n\nExample:\n  microvm template export opencode out.qcow2")
		} else {
			setUsage(fs, usageLine, "Build a template's layer chain bottom-up with ephemeral KVM builder VMs.\n\nExample:\n  microvm template build opencode")
		}
		kver := fs.String("kernel", "", "builder kernel version (default: newest LTS)")
		pos, err := parseInterleaved(fs, args[1:])
		if err != nil {
			return err
		}
		if export {
			if len(pos) != 2 {
				return usageErr("usage: microvm template export NAME <out.qcow2> [--kernel <version>]")
			}
		} else if len(pos) != 1 {
			return usageErr("usage: microvm template build NAME [--kernel <version>]")
		}
		name := pos[0]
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
		kernelPath, kerr := kernel.Ensure(kernel.Opts{Version: *kver, Logf: logf2})
		if kerr != nil {
			return kerr
		}
		b, err := image.Ensure(image.Spec{Template: base, SSHUser: "guest", HostUID: os.Getuid(), ArtifactsBase: e.Loaded.ArtifactsURL(), Logf: logf2})
		if err != nil {
			return err
		}
		top, topHash := b.DiskImg, b.BaseID
		for _, step := range steps {
			top, topHash, err = layer.StackRecipe(step.Kind, step.Name, step.Spec, top, topHash, kernelPath, logf2)
			if err != nil {
				return err
			}
		}
		if export {
			cmd := exec.Command("qemu-img", "convert", "-c", "-O", "qcow2", top, pos[1]) //nolint:gosec
			if o, cerr := cmd.CombinedOutput(); cerr != nil {
				return fmt.Errorf("qemu-img convert: %w (%s)", cerr, strings.TrimSpace(string(o)))
			}
			fmt.Printf("exported template %q → %s\n", name, pos[1])
			return nil
		}
		fmt.Printf("template %q ready: %s\n", name, top)
		return nil
	}
	return usageErr("usage: microvm template [list] | template show NAME | template build NAME [--kernel <version>] | template export NAME <out.qcow2>")
}

func containsStr(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func cmdCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	setUsage(fs, "usage: microvm check [-o text|json|yaml] [--json]", "Load configs and show merged VMs; exits 1 if any VM fails validation.\n\nExamples:\n  microvm check\n  microvm check --diff")
	jsonFlag := fs.Bool("json", false, "output as JSON (shorthand for -o json)")
	outFmt := fs.String("output", "text", "output format: text|json|yaml")
	fs.StringVar(outFmt, "o", "text", "shorthand for --output")
	diffFlag := fs.Bool("diff", false, "show differences between config and persisted ad-hoc specs (spec.yaml)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) > 0 {
		return usageErr("usage: microvm check [-o text|json|yaml] [--json] [--diff]")
	}
	format, ferr := outputFormat(*outFmt, *jsonFlag)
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
			rows = append(rows, checkRow{n, vm.Template, vm.CPUs, vm.Mem, vm.MaxMem, vm.VPN, vm.Init, vm.Shared, fwList})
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
			n, vm.Template, vm.CPUs, humanBytes(vm.Mem), humanBytes(vm.MaxMem), vm.VPN, vm.Init, shared, fwds)
	}
	if format != "text" {
		if rows == nil {
			rows = []checkRow{}
		}
		if err := printStructured(format, rows); err != nil {
			return err
		}
	}
	if *diffFlag && format == "text" {
		printCheckDiff(loaded)
	}
	if failed > 0 {
		return fmt.Errorf("check: %d of %d VM(s) failed to load", failed, len(names))
	}
	return nil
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

// cmdKernel shows kernel cache status. Building the kernel is done outside the
// binary (`make kernel`), so there is no `kernel build` subcommand.
func cmdKernel(args []string) error {
	if err := helpOrNil(args, "usage: microvm kernel [status | list] | kernel prune [--dry-run]", "Show cached guest kernels. Building a kernel is done outside the binary (`make kernel`).\n\nExamples:\n  microvm kernel status\n  microvm kernel list -o json"); err != nil {
		return err
	}
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "list", "status":
		fs := flag.NewFlagSet("kernel "+sub, flag.ContinueOnError)
		setUsage(fs, "usage: microvm kernel "+sub+" [-o text|json|yaml] [--json]")
		jsonFlag := fs.Bool("json", false, "output as JSON (shorthand for -o json)")
		outFmt := fs.String("output", "text", "output format: text|json|yaml")
		fs.StringVar(outFmt, "o", "text", "shorthand for --output")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if len(fs.Args()) > 0 {
			return usageErr("usage: microvm kernel %s [-o text|json|yaml] [--json]", sub)
		}
		format, ferr := outputFormat(*outFmt, *jsonFlag)
		if ferr != nil {
			return ferr
		}
		cached, err := kernel.CachedKernels()
		if err != nil {
			return err
		}
		type kernelRow struct {
			Version string `json:"version" yaml:"version"`
			Built   string `json:"built" yaml:"built"`
			Path    string `json:"path" yaml:"path"`
		}
		rows := make([]kernelRow, 0, len(cached))
		for _, c := range cached {
			rows = append(rows, kernelRow{c.Meta.Version, c.Meta.Built.Format(time.RFC3339), c.Meta.BzImage})
		}
		if sub == "status" {
			latest, lerr := kernel.LatestStable(nil)
			if format != "text" {
				latestStr := ""
				if lerr == nil {
					latestStr = latest
				}
				return printStructured(format, map[string]any{"latest_stable": latestStr, "cached": rows})
			}
			if lerr != nil {
				fmt.Println("latest stable: unknown (offline?)")
			} else {
				fmt.Println("latest stable: ", latest)
			}
		} else if format != "text" {
			return printStructured(format, rows)
		}
		if len(rows) == 0 {
			fmt.Println("cached kernels: (none) — build with `make kernel`")
			return nil
		}
		if sub == "status" {
			fmt.Println("cached kernels:")
		}
		for _, r := range rows {
			fmt.Printf("  %s built %s\n    %s\n", r.Version, r.Built, r.Path)
		}
		return nil
	case "prune":
		fs := flag.NewFlagSet("kernel prune", flag.ContinueOnError)
		setUsage(fs, "usage: microvm kernel prune [--dry-run]", "Keep only the newest cached kernel and delete the rest.\n\nExample:\n  microvm kernel prune --dry-run")
		dryRun := fs.Bool("dry-run", false, "show what would be deleted, without deleting it")
		fs.BoolVar(dryRun, "n", false, "shorthand for --dry-run")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if len(fs.Args()) > 0 {
			return usageErr("usage: microvm kernel prune [--dry-run]")
		}
		cached, err := kernel.CachedKernels()
		if err != nil {
			return err
		}
		if len(cached) <= 1 {
			fmt.Println("nothing to prune — at most one cached kernel")
			return nil
		}
		// CachedKernels is newest-first: keep the newest, drop the rest.
		keep := cached[0]
		removed := 0
		for _, c := range cached[1:] {
			if *dryRun {
				fmt.Printf("would remove %s (%s)\n", c.Meta.Version, c.Dir)
			} else {
				if err := os.RemoveAll(c.Dir); err != nil {
					return fmt.Errorf("kernel prune %s: %w", c.Dir, err)
				}
			}
			removed++
		}
		if *dryRun {
			fmt.Printf("dry run: would prune %d kernel(s), keeping %s (%s)\n", removed, keep.Meta.Version, keep.Dir)
		} else {
			fmt.Printf("pruned %d kernel(s), kept %s (%s)\n", removed, keep.Meta.Version, keep.Dir)
		}
		return nil
	default:
		return usageErr("usage: microvm kernel [status | list] | kernel prune [--dry-run]")
	}
}

// cmdImage manages cached guest images: `show` lists them, `prune` deletes base
// images nothing references anymore. Building is done outside the binary
// (`make image`), so there is no `image build` subcommand.
func cmdImage(args []string) error {
	// Only a leading help flag shows the dispatcher usage; `image prune --help`
	// goes through the prune FlagSet instead.
	if len(args) > 0 && isHelpFlag(args[0]) {
		fmt.Fprintln(os.Stdout, "usage: microvm image [ls | prune]")
		fmt.Fprintln(os.Stdout)
		fmt.Fprintln(os.Stdout, "List cached guest rootfs images, or prune unreferenced base images. Building images is done outside the binary (`make image`).\n\nExamples:\n  microvm image ls\n  microvm image prune --dry-run")
		return errHelpRequested
	}
	sub := "show"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "show", "ls":
		fs := flag.NewFlagSet("image ls", flag.ContinueOnError)
		setUsage(fs, "usage: microvm image ls [-o text|json|yaml] [--json]")
		jsonFlag := fs.Bool("json", false, "output as JSON (shorthand for -o json)")
		outFmt := fs.String("output", "text", "output format: text|json|yaml")
		fs.StringVar(outFmt, "o", "text", "shorthand for --output")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if len(fs.Args()) > 0 {
			return usageErr("usage: microvm image ls [-o text|json|yaml] [--json]")
		}
		format, ferr := outputFormat(*outFmt, *jsonFlag)
		if ferr != nil {
			return ferr
		}
		type imageRow struct {
			Name string `json:"name" yaml:"name"`
			Init string `json:"init" yaml:"init"`
			Disk string `json:"disk" yaml:"disk"`
		}
		root := filepath.Join(paths.CacheDir(), "images")
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) == 0 {
			if format != "text" {
				return printStructured(format, []imageRow{})
			}
			fmt.Println("cached images: (none) — build with `make image`")
			return nil
		}
		var rows []imageRow
		for _, e := range entries {
			metaPath := filepath.Join(root, e.Name(), "meta.json")
			b, err := os.ReadFile(metaPath)
			if err != nil {
				continue
			}
			var built image.Built
			if json.Unmarshal(b, &built) != nil {
				continue
			}
			rows = append(rows, imageRow{e.Name(), built.InitMode, built.DiskImg})
		}
		if format != "text" {
			if rows == nil {
				rows = []imageRow{}
			}
			return printStructured(format, rows)
		}
		for _, r := range rows {
			fmt.Printf("  %s init=%s\n    disk: %s\n", r.Name, r.Init, r.Disk)
		}
		return nil
	case "prune":
		fs := flag.NewFlagSet("image prune", flag.ContinueOnError)
		setUsage(fs, "usage: microvm image prune [--dry-run]", "Delete base images no VM or cache entry references anymore.\n\nExample:\n  microvm image prune --dry-run")
		dryRun := fs.Bool("dry-run", false, "show what would be deleted, without deleting it")
		fs.BoolVar(dryRun, "n", false, "shorthand for --dry-run")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if len(fs.Args()) > 0 {
			return usageErr("usage: microvm image prune [--dry-run]")
		}
		count, bytes, err := image.Prune(logf2, *dryRun)
		if err != nil {
			return err
		}
		if count == 0 {
			fmt.Println("nothing to prune — all cached base images are referenced")
		} else if *dryRun {
			fmt.Printf("dry run: would prune %d base image(s), would free %s\n", count, humanBytes(bytes))
		} else {
			fmt.Printf("pruned %d base image(s), freed %s\n", count, humanBytes(bytes))
		}
		return nil
	default:
		return usageErr("usage: microvm image [ls | prune]")
	}
}

type forwardList []string

func (f *forwardList) String() string     { return strings.Join(*f, ",") }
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

func logf2(format string, a ...any) {
	if globalQuiet {
		return
	}
	fmt.Fprintf(os.Stderr, format+"\n", a...)
}

// reportConfigWarnings prints load warnings (unknown keys, deprecated
// aliases, ...) for the global/project layers to w.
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
	return &vm.Engine{Loaded: loaded, Logf: logf2}, nil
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

// injectTsAuthkey fills a tailscale auth key from the secret store
// (TS_AUTHKEY, VM > group > global) into the loaded specs for name, so
// Engine.Start delivers it without the key ever appearing on a command
// line. No-op when the VM is not tailscale or no secret is stored.
func injectTsAuthkey(e *vm.Engine, name string) {
	if e == nil || e.Loaded == nil {
		return
	}
	v, err := e.Loaded.Merge(name)
	if err != nil || v.VPN != "tailscale" || v.TsAuthkey != "" {
		return
	}
	scopes := []secretScope{{Kind: "vm", Name: name}}
	if v.Group != "" {
		scopes = append(scopes, secretScope{Kind: "group", Name: v.Group})
	}
	scopes = append(scopes, secretScope{})
	val, _, ok := secretLookup("TS_AUTHKEY", scopes)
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

func cmdStart(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	setUsage(fs, "usage: microvm start [--time] <vm>", "Boot a configured VM (from global/project config).\n\nExample:\n  microvm start devbox")
	timeFlag := fs.Bool("time", false, "print boot timing")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	name, err := requireVM(pos)
	if err != nil {
		return err
	}
	e, err := newEngine()
	if err != nil {
		return err
	}
	injectTsAuthkey(e, name)
	st, err := e.Start(name, vm.StartOptions{Time: *timeFlag})
	if err != nil {
		return err
	}
	_, _ = sshcfg.Generate(e.Loaded) // refresh ssh_config with the assigned port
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

func cmdStop(args []string) error {
	if err := helpOrNil(args, "usage: microvm stop <vm>...", "Gracefully shut down VMs (QMP, then SIGTERM, then SIGKILL). Ad-hoc sandboxes are removed entirely.\n\nExample:\n  microvm stop devbox other"); err != nil {
		return err
	}
	if len(args) == 0 {
		return usageErr("usage: microvm stop <vm>...")
	}
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			return usageErr("usage: microvm stop <vm>...")
		}
	}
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
		fmt.Printf("VM %q stopped\n", name)
	}
	_, _ = sshcfg.Generate(e.Loaded) // drop the now-stale port from ssh_config
	if failed > 0 {
		return fmt.Errorf("stop: %d of %d VM(s) failed", failed, len(args))
	}
	return nil
}

// isAdhocVM reports whether name is defined only by an ad-hoc spec.yaml
// (mirror of vm.Engine.isAdhoc, for cmd-layer decisions like autostart).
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
func cmdReset(args []string) error {
	fs := flag.NewFlagSet("reset", flag.ContinueOnError)
	setUsage(fs, "usage: microvm reset [--dry-run] [--force] <vm>", "Discard a VM's disk overlay so the next start boots a fresh filesystem; the base image is untouched.\n\nExample:\n  microvm reset devbox")
	dryRun := fs.Bool("dry-run", false, "show what would be discarded, without discarding it")
	fs.BoolVar(dryRun, "n", false, "shorthand for --dry-run")
	force := fs.Bool("force", false, "discard even if the VM cannot be stopped")
	fs.BoolVar(force, "f", false, "shorthand for --force")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	name, err := requireVM(pos)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usageErr("usage: microvm reset [--dry-run] [--force] <vm>")
	}
	if *dryRun {
		fmt.Printf("would discard disk overlay of VM %q\n", name)
		return nil
	}
	e, err := newEngine()
	if err != nil {
		return err
	}
	if err := e.Reset(name, *force); err != nil {
		return err
	}
	fmt.Printf("VM %q reset\n", name)
	return nil
}

// cmdRm removes one or more VMs and all their host state (overlay, keys,
// launchers, autostart service). `--all` removes every defined VM; running VMs
// are stopped first.
func cmdRm(args []string) error {
	fs := flag.NewFlagSet("rm", flag.ContinueOnError)
	setUsage(fs, "usage: microvm rm <vm>... | --all [--force] [--dry-run]", "Remove VMs and all their host state (overlay, keys, launchers). Running VMs are stopped first.\n\nExamples:\n  microvm rm devbox\n  microvm rm --all --dry-run")
	all := fs.Bool("all", false, "remove every defined VM")
	force := fs.Bool("force", false, "remove even if a VM cannot be stopped")
	fs.BoolVar(force, "f", false, "shorthand for --force")
	dryRun := fs.Bool("dry-run", false, "show what would be removed, without removing it")
	fs.BoolVar(dryRun, "n", false, "shorthand for --dry-run")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	names := pos
	e, err := newEngine()
	if err != nil {
		return err
	}
	if *all {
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
	if *dryRun {
		for _, name := range names {
			fmt.Printf("would remove VM %q\n", name)
		}
		return nil
	}
	failed := 0
	for _, name := range names {
		if err := e.Rm(name, *force); err != nil {
			fmt.Fprintf(os.Stderr, "rm %s: %v\n", name, err)
			failed++
			continue
		}
		disableAutostart(name)
		fmt.Printf("VM %q removed\n", name)
	}
	if failed > 0 {
		return fmt.Errorf("rm: %d of %d VM(s) failed", failed, len(names))
	}
	return nil
}

// cmdSnapshot manages qcow2 snapshots of a VM's disk overlay:
// list | create <tag> | restore <tag> | delete <tag> (aliases: save, rm).
// Mutating actions require the VM to be stopped (qemu-img refuses an in-use image).
func cmdSnapshot(args []string) error {
	if err := helpOrNil(args, "usage: microvm snapshot <vm> [list | create <tag> | restore <tag> | delete <tag>]", "Manage qcow2 snapshots of a VM's disk overlay. The VM must be stopped to create, restore or delete.\n\nExample:\n  microvm snapshot devbox create before-upgrade"); err != nil {
		return err
	}
	// Empty FlagSet: any flag is rejected instead of being read as a
	// positional (e.g. `snapshot --bogus`).
	fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	setUsage(fs, "usage: microvm snapshot <vm> [list | create <tag> | restore <tag> | delete <tag>]")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 3 {
		return usageErr("usage: microvm snapshot <vm> [list | create <tag> | restore <tag> | delete <tag>]")
	}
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

func cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	setUsage(fs, "usage: microvm list [-o text|json|yaml] [--json]", "List sandboxes, running first. Alias: `ls`.\n\nExamples:\n  microvm ls\n  microvm ls -o json")
	jsonFlag := fs.Bool("json", false, "output as JSON (shorthand for -o json)")
	outFmt := fs.String("output", "text", "output format: text|json|yaml")
	fs.StringVar(outFmt, "o", "text", "shorthand for --output")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) > 0 {
		return usageErr("usage: microvm list [-o text|json|yaml] [--json]")
	}
	format, ferr := outputFormat(*outFmt, *jsonFlag)
	if ferr != nil {
		return ferr
	}
	e, err := newEngine()
	if err != nil {
		return err
	}
	names := e.Loaded.VMNames()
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

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	setUsage(fs, "usage: microvm status [-o text|json|yaml] [--json] <vm>", "Show one VM's state (running, ssh port, QMP info). Alias: `inspect`.\n\nExample:\n  microvm status devbox")
	jsonFlag := fs.Bool("json", false, "output as JSON (shorthand for -o json)")
	outFmt := fs.String("output", "text", "output format: text|json|yaml")
	fs.StringVar(outFmt, "o", "text", "shorthand for --output")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	format, ferr := outputFormat(*outFmt, *jsonFlag)
	if ferr != nil {
		return ferr
	}
	name, err := requireVM(pos)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usageErr("usage: microvm status [-o text|json|yaml] [--json] <vm>")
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

func cmdLogs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	setUsage(fs, "usage: microvm logs [-n N] [-f|--follow] <vm>", "Tail the guest serial console. Without -f, a stopped VM prints its last lines and exits.\n\nExample:\n  microvm logs -n 100 devbox")
	n := fs.Int("n", 100, "lines to show from the end")
	follow := fs.Bool("follow", false, "follow the log even when the VM is stopped")
	fs.BoolVar(follow, "f", false, "shorthand for --follow")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if *n < 1 {
		return usageErr("logs: -n must be at least 1")
	}
	name, err := requireVM(pos)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usageErr("usage: microvm logs [-n N] [-f|--follow] <vm>")
	}
	st := vm.LoadState(name)
	if st == nil || st.SerialLog == "" {
		return fmt.Errorf("VM %q: no serial log (never started?)", name)
	}
	// A stopped VM will never append again: print the tail and exit
	// instead of hanging in follow mode (unless -f was given explicitly).
	if !st.Running() && !*follow {
		if err := followFile(st.SerialLog, *n, false); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "VM %q not running — last %d lines\n", name, *n)
		return nil
	}
	return followFile(st.SerialLog, *n, true)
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
func cmdShell(args []string) error {
	fs := flag.NewFlagSet("shell", flag.ContinueOnError)
	setUsage(fs, "usage: microvm shell [--time] [vm]", "Attach the serial console (Ctrl-] to detach); starts the VM if needed. Without a name: project mode.\n\nExamples:\n  microvm shell devbox\n  microvm shell")
	timeFlag := fs.Bool("time", false, "print boot timing when starting")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) > 1 {
		return usageErr("usage: microvm shell [--time] [vm]")
	}
	e, err := newEngine()
	if err != nil {
		return err
	}
	name, err := resolveShellVM(e, fs.Args())
	if err != nil {
		return err
	}
	sock := filepath.Join(paths.VMStateDir(name), "serial.sock")
	if st := vm.LoadState(name); st != nil && st.Running() {
		return attachConsole(sock)
	}
	injectTsAuthkey(e, name)
	st, err := e.Start(name, vm.StartOptions{Time: *timeFlag})
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "VM %q started (ssh: microvm ssh %s, port %d)\n", name, name, st.SSHPort)
	return attachConsole(sock)
}

// resolveShellVM decides which VM `shell` attaches to. In project mode (no
// name) it picks the project's single VM or falls back to an ad-hoc VM named
// after the current directory, and ensures the current directory is mounted
// as the shared dir when the VM would be started.
func resolveShellVM(e *vm.Engine, args []string) (string, error) {
	if len(args) > 0 {
		name := args[0]
		if !vmDefined(e, name) && !vm.LoadState(name).Running() {
			return "", fmt.Errorf("VM %q is not defined in any config — see `microvm list`", name)
		}
		return name, nil
	}
	if e.Loaded.Project != nil && len(e.Loaded.Project.VMs) > 1 {
		names := make([]string, 0, len(e.Loaded.Project.VMs))
		for n := range e.Loaded.Project.VMs {
			names = append(names, n)
		}
		sort.Strings(names)
		return "", fmt.Errorf("project config defines %d VMs — pick one: microvm shell %s", len(names), strings.Join(names, "|"))
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	name := ""
	if e.Loaded.Project != nil && len(e.Loaded.Project.VMs) == 1 {
		for n := range e.Loaded.Project.VMs {
			name = n
		}
	} else {
		name = filepath.Base(cwd)
		if name == "" || name == "." || name == string(filepath.Separator) {
			return "", fmt.Errorf("cannot derive a VM name from directory %q", cwd)
		}
	}
	// dev workflow: mount the project dir into the guest unless a shared
	// dir is already configured
	v, err := e.Loaded.Merge(name)
	if err != nil {
		return "", err
	}
	if v.Shared == "" {
		setShared(e, name, cwd)
	}
	return name, nil
}

// vmDefined reports whether name is defined in either config file.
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
func attachConsole(sock string) error {
	conn, err := qemu.DialSerial(sock, 3*time.Second)
	if err != nil {
		return fmt.Errorf("serial attach failed: %w", err)
	}
	defer conn.Close()
	// SIGTERM in raw mode would otherwise leave the terminal broken:
	// closing the connection lets the defers below run (term.Restore).
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		<-sigCh
		conn.Close()
	}()
	fmt.Fprintln(os.Stderr, "--- attached to serial console (detach: Ctrl-]) ---")
	fd := int(os.Stdin.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return fmt.Errorf("terminal raw mode: %w", err)
	}
	defer term.Restore(fd, oldState)

	done := make(chan struct{}, 2)
	go func() { // guest -> host
		io.Copy(os.Stdout, conn) //nolint:errcheck
		done <- struct{}{}
	}()
	go func() { // host -> guest (watch for Ctrl-] = 0x1d)
		b := make([]byte, 1)
		for {
			n, err := os.Stdin.Read(b)
			if n > 0 {
				if b[0] == 0x1d {
					conn.Close()
					done <- struct{}{}
					return
				}
				conn.Write(b[:n]) //nolint:errcheck
			}
			if err != nil {
				done <- struct{}{}
				return
			}
		}
	}()
	<-done
	fmt.Fprintln(os.Stderr, "--- console detached ---")
	return nil
}

func cmdBalloon(args []string) error {
	if err := helpOrNil(args, "usage: microvm balloon <vm> <bytes|size> | stats", "Set the virtio-balloon size (guest gives up that much memory) or show balloon stats.\n\nExample:\n  microvm balloon devbox 512M"); err != nil {
		return err
	}
	fs := flag.NewFlagSet("balloon", flag.ContinueOnError)
	setUsage(fs, "usage: microvm balloon <vm> <bytes|size> | stats")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usageErr("usage: microvm balloon <vm> <bytes|size> | stats")
	}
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
func cmdMem(args []string) error {
	if err := helpOrNil(args, "usage: microvm mem <vm> <size>", "Resize a virtio-mem VM's requested memory (host-side QMP qom-set).\n\nExample:\n  microvm mem devbox 6G"); err != nil {
		return err
	}
	if len(args) != 2 {
		return usageErr("usage: microvm mem <vm> <size>")
	}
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

func cmdSSH(args []string) error {
	if err := helpOrNil(args, "usage: microvm ssh config-install|config-uninstall|refresh|<vm> [-- ssh-args]", "SSH into a VM, or manage the generated ~/.ssh/config include.\n\nExamples:\n  microvm ssh devbox\n  microvm ssh devbox -- uptime"); err != nil {
		return err
	}
	if len(args) == 0 {
		return usageErr("usage: microvm ssh config-install|config-uninstall|<vm> [-- ssh-args]")
	}
	switch args[0] {
	case "config-install":
		e, err := newEngine()
		if err != nil {
			return err
		}
		return sshcfg.Install(e.Loaded)
	case "config-uninstall":
		return sshcfg.Uninstall()
	case "refresh":
		e, err := newEngine()
		if err != nil {
			return err
		}
		out, err := sshcfg.Generate(e.Loaded)
		if err != nil {
			return err
		}
		fmt.Printf("regenerated %s\n", out)
		return nil
	case "key":
		if len(args) < 2 {
			return usageErr("usage: microvm ssh key add|list|rm <vm> [pubkey-file]")
		}
		switch args[1] {
		case "add":
			if len(args) != 4 {
				return usageErr("usage: microvm ssh key add <vm> <pubkey-file>")
			}
			name, kf := args[2], args[3]
			if err := validateName(name); err != nil {
				return usageErr("%v", err)
			}
			data, err := os.ReadFile(kf)
			if err != nil {
				return err
			}
			boot := paths.BootstrapDir(name)
			if err := os.MkdirAll(boot, 0o755); err != nil {
				return err
			}
			dst := filepath.Join(boot, "cli-"+strconv.FormatInt(time.Now().Unix(), 10)+".pub")
			if err := os.WriteFile(dst, data, 0o644); err != nil {
				return err
			}
			fmt.Printf("key stored in %s — it will be injected on the next `microvm start %s`%s\n",
				boot, name, liveHint(name))
			return nil
		case "list":
			if len(args) != 3 {
				return usageErr("usage: microvm ssh key list <vm>")
			}
			if err := validateName(args[2]); err != nil {
				return usageErr("%v", err)
			}
			keys, _ := filepath.Glob(filepath.Join(paths.BootstrapDir(args[2]), "*.pub"))
			sort.Strings(keys)
			if len(keys) == 0 {
				fmt.Printf("no staged ssh keys for VM %q (bootstrap dir empty)\n", args[2])
				return nil
			}
			for _, k := range keys {
				fmt.Println(k)
			}
			return nil
		case "rm":
			if len(args) != 4 {
				return usageErr("usage: microvm ssh key rm <vm> <staged-key-name>")
			}
			if err := validateName(args[2]); err != nil {
				return usageErr("%v", err)
			}
			// Only remove a file directly inside the bootstrap dir
			// (basename, no traversal).
			dst := filepath.Join(paths.BootstrapDir(args[2]), filepath.Base(args[3]))
			if err := os.Remove(dst); err != nil {
				return err
			}
			fmt.Printf("removed staged ssh key %s for VM %q\n", dst, args[2])
			return nil
		}
		return usageErr("usage: microvm ssh key add|list|rm <vm> [pubkey-file]")
	}
	// default: ssh into VM
	e, err := newEngine()
	if err != nil {
		return err
	}
	name := args[0]
	rest := args[1:]
	conn, err := sshcfg.ResolveConn(e.Loaded, name)
	if err != nil {
		return err
	}
	sshArgs := []string{
		"-p", strconv.Itoa(conn.Port),
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=/dev/null",
		// Fail fast instead of hanging when the guest is wedged (e.g. an
		// agent OOM-thrashing the kernel before sshd can even banner).
		"-o", "ConnectTimeout=5",
		"-o", "ServerAliveInterval=5",
		"-o", "ServerAliveCountMax=3",
		// connection multiplexing: the first ssh becomes a persistent master,
		// later ones ride the same connection (~4ms instead of a full handshake)
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + filepath.Join(paths.VMStateDir(name), "ssh.ctl"),
		"-o", "ControlPersist=60s",
		"-o", "LogLevel=ERROR",
	}
	for _, id := range conn.Identity {
		sshArgs = append(sshArgs, "-i", id)
	}
	target := conn.User + "@" + conn.Host
	restArgs := rest
	if i := indexOf(rest, "--"); i >= 0 {
		restArgs = rest[i+1:]
	}
	full := append([]string{}, sshArgs...)
	if len(restArgs) > 0 {
		remote := quoteArgs(restArgs)
		// run the command in the VM's workspace, as `exec` does, when it has one
		if ws := guestWorkspace(conn.VM); ws != "" {
			remote = "cd " + shQuote(ws) + " 2>/dev/null; " + remote
		}
		full = append(full, target, remote)
	} else {
		full = append(full, target)
	}
	cmd := exec.CommandContext(signalCtx, "ssh", full...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() != 0 {
			os.Exit(ee.ExitCode())
		}
		return err
	}
	return nil
}

func liveHint(name string) string {
	if st := vm.LoadState(name); st != nil && st.Running() {
		return " (VM is running: the key applies after restart, or add it manually via `microvm ssh " + name + "`)"
	}
	return ""
}

// vsockPortOffset maps a VM's vsock CID to the waypipe vsock port the host
// client listens on. vsock ports below 1024 are privileged (the kernel requires
// CAP_NET_BIND_SERVICE), so the offset keeps every GUI VM's port unprivileged.
// CIDs are unique among running VMs, so the derived ports are too.
const vsockPortOffset = 1024

// cmdGUI runs a GUI application inside a running VM and displays its window on
// the host Wayland desktop. Transport is waypipe over vsock (no SSH data path):
//
//	host:  waypipe --vsock -s <cid+1024> client   (listens, renders windows)
//	guest: waypipe --vsock -s 2:<cid+1024> server <app>  (runs the app)
//
// SSH is used only to launch the guest-side server (one command, then the app
// runs independently of SSH). The guest needs XDG_RUNTIME_DIR for waypipe's
// runtime socket; init creates /run/user/<uid> and the guest uid matches the
// host uid (see provision.sh).
func cmdGUI(args []string) error {
	if err := helpOrNil(args, "usage: microvm gui [--no-gpu] <vm> -- <app> [args...]", "Run a GUI app from a gui: true VM on the host desktop (via waypipe/vsock).\n\nExample:\n  microvm gui dev -- foot"); err != nil {
		return err
	}
	// --no-gpu blocks waypipe's DMABUF (GPU-memory) transfers, falling back to
	// shared memory. Needed for apps rendering through virtio-gpu Venus: their
	// dmabuf format modifiers are rejected by waypipe's Vulkan import
	// (ERROR_INVALID_DRM_FORMAT_MODIFIER_PLANE_LAYOUT_EXT), which kills the
	// Wayland connection. The guest still renders on the GPU (Venus); only the
	// host transfer path changes from zero-copy dmabuf to a shm copy.
	fs := flag.NewFlagSet("gui", flag.ContinueOnError)
	setUsage(fs, "usage: microvm gui [--no-gpu] <vm> -- <app> [args...]", "Run a GUI app from a gui: true VM on the host desktop (via waypipe/vsock).\n\nExample:\n  microvm gui dev -- foot")
	noGPU := fs.Bool("no-gpu", false, "block DMABUF transfers (shared-memory fallback for Venus apps)")
	before, app := splitDashDash(args)
	pos, err := parseInterleaved(fs, before)
	if err != nil {
		return err
	}
	if len(pos) != 1 || len(app) == 0 {
		return usageErr("usage: microvm gui [--no-gpu] <vm> -- <app> [args...]")
	}
	name := pos[0]

	st := vm.LoadState(name)
	if st == nil || !st.Running() {
		return fmt.Errorf("VM %q is not running — start it first: microvm start %s", name, name)
	}
	if st.VsockCID == 0 {
		return fmt.Errorf("VM %q has no vsock device — it must use the gui profile (gui: true); restart it", name)
	}
	port := st.VsockCID + vsockPortOffset

	// host side: waypipe client. Capture its output so a bind/display failure
	// is reported instead of hanging until the guest side times out.
	if _, err := exec.LookPath("waypipe"); err != nil {
		return fmt.Errorf("waypipe not found on the host — install it (e.g. sudo apt install waypipe)")
	}
	clientLog, err := os.CreateTemp("", "microvm-gui-client-*.log")
	if err != nil {
		return err
	}
	defer os.Remove(clientLog.Name()) //nolint:errcheck
	clientArgs := []string{"--vsock", "-s", strconv.Itoa(port)}
	if *noGPU {
		clientArgs = append(clientArgs, "--no-gpu")
	}
	client := exec.Command("waypipe", append(clientArgs, "client")...)
	client.Stdout, client.Stderr = clientLog, clientLog
	if err := client.Start(); err != nil {
		clientLog.Close() //nolint:errcheck
		return fmt.Errorf("start waypipe client: %w", err)
	}
	clientDone := make(chan error, 1)
	go func() { clientDone <- client.Wait() }()

	// guest side: launch the waypipe server (runs the app) over ssh. The ssh
	// handshake takes far longer than the client needs to bind its vsock port,
	// so no explicit wait is needed before the guest connects.
	e, err := newEngine()
	if err != nil {
		client.Process.Kill() //nolint:errcheck
		<-clientDone
		return err
	}
	conn, err := sshcfg.ResolveConn(e.Loaded, name)
	if err != nil {
		client.Process.Kill() //nolint:errcheck
		<-clientDone
		return err
	}
	sshArgs := []string{
		"-p", strconv.Itoa(conn.Port),
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=/dev/null",
		// suppress the host-key notice; the waypipe stream is a dedicated
		// long-lived connection, so it is deliberately NOT multiplexed
		"-o", "LogLevel=ERROR",
	}
	for _, id := range conn.Identity {
		sshArgs = append(sshArgs, "-i", id)
	}
	quoted := make([]string, len(app))
	for i, a := range app {
		quoted[i] = shellQuote(a)
	}
	gpuArg := ""
	if *noGPU {
		gpuArg = "--no-gpu "
	}
	remote := fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d waypipe --vsock -s 2:%d %sserver %s",
		os.Getuid(), port, gpuArg, strings.Join(quoted, " "))
	sshArgs = append(sshArgs, conn.User+"@"+conn.Host, remote)

	guest := exec.CommandContext(signalCtx, "ssh", sshArgs...)
	guest.Stdin, guest.Stdout, guest.Stderr = os.Stdin, os.Stdout, os.Stderr
	guestErr := guest.Run()

	// The app is gone. If the host client is still running, stop it. If it had
	// already exited on its own, surface its output — it failed to bind the
	// vsock port or reach the display (e.g. no Wayland session).
	select {
	case clientErr := <-clientDone:
		clientLog.Close() //nolint:errcheck
		b, _ := os.ReadFile(clientLog.Name())
		return fmt.Errorf("waypipe client failed (vsock port %d): %v\n%s", port, clientErr, strings.TrimSpace(string(b)))
	default:
		client.Process.Kill() //nolint:errcheck
		<-clientDone
		clientLog.Close() //nolint:errcheck
	}

	if guestErr != nil {
		var ee *exec.ExitError
		if errors.As(guestErr, &ee) && ee.ExitCode() != 0 {
			return fmt.Errorf("guest app exited with code %d (is waypipe installed in the guest?)", ee.ExitCode())
		}
		return guestErr
	}
	return nil
}

// shellQuote single-quotes s for safe inclusion in a POSIX shell command.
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

// parseInterleaved parses flags interleaved with positional arguments, unlike
// flag.FlagSet.Parse which stops at the first non-flag (so `run opencode -e
// K=V .` used to swallow -e as a command token). Positionals are returned in
// order. The caller must split off anything after "--" first.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	if helpRequested(args) {
		printFlagHelp(fs)
		return nil, errHelpRequested
	}
	var pos []string
	rest := args
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, errHelpRequested
			}
			return nil, errFlagParse
		}
		if len(fs.Args()) == 0 {
			break
		}
		pos = append(pos, fs.Args()[0])
		rest = fs.Args()[1:]
	}
	return pos, nil
}

type flagGroup struct {
	title string
	names []string
}

// printGroupedFlags prints FlagSet defaults grouped by heading (long
// names only, short aliases in parentheses) instead of the alphabetical
// PrintDefaults wall.
func printGroupedFlags(fs *flag.FlagSet, groups []flagGroup) {
	seen := map[string]bool{}
	for _, g := range groups {
		var lines []string
		for _, name := range g.names {
			f := fs.Lookup(name)
			if f == nil || seen[name] {
				continue
			}
			seen[name] = true
			line := "  -" + name
			if f.DefValue != zeroDefValue(f) {
				line += fmt.Sprintf(" (default %s)", f.DefValue)
			}
			if f.Usage != "" {
				line += "  " + f.Usage
			}
			lines = append(lines, line)
		}
		if len(lines) > 0 {
			fmt.Fprintln(fs.Output(), g.title+":")
			for _, l := range lines {
				fmt.Fprintln(fs.Output(), l)
			}
			fmt.Fprintln(fs.Output())
		}
	}
	// Any flag not listed in a group goes last, ungrouped.
	fs.VisitAll(func(f *flag.Flag) {
		if seen[f.Name] {
			return
		}
		seen[f.Name] = true
		fmt.Fprintf(fs.Output(), "  -%s  %s\n", f.Name, f.Usage)
	})
}

func zeroDefValue(f *flag.Flag) string {
	// Compare by value only: the concrete flag.Value types are unexported,
	// and these literals cover every flag type used in this CLI.
	switch f.DefValue {
	case "false", "0", "0s", `""`, "":
		return f.DefValue
	default:
		return ""
	}
}

// classifyRunPositional splits `run` positional arguments into a primary
// workspace, extra mounts, guest command tokens, and at most one
// positional template name (a known template before any command token).
func classifyRunPositional(posArgs []string, findTemplate func(string) (config.Spec, bool)) (workspace string, extraMounts []config.Mount, cmdTokens []string, posTemplate string, err error) {
	for _, a := range posArgs {
		switch {
		case strings.Contains(a, ":"):
			m, merr := config.ParseMountString(a)
			if merr != nil {
				return "", nil, nil, "", fmt.Errorf("invalid mount %q: %w", a, merr)
			}
			extraMounts = append(extraMounts, m)
		case looksLikePath(a):
			if workspace == "" {
				workspace = a
			} else {
				m, merr := config.ParseMountString(a)
				if merr != nil {
					return "", nil, nil, "", fmt.Errorf("invalid mount %q: %w", a, merr)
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
	return workspace, extraMounts, cmdTokens, posTemplate, nil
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
func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: microvm run [flags] [dir] [-- command...]")
		fmt.Fprintln(fs.Output())
		printGroupedFlags(fs, []flagGroup{
			{"Sandbox", []string{"name", "template", "base", "from", "detach", "wait", "rm", "clone", "autostart", "create", "shared", "workdir", "group"}},
			{"Resources", []string{"cpus", "mem", "max-mem", "init"}},
			{"Network", []string{"vpn", "wg-conf", "forward"}},
			{"Sharing", []string{"mount", "ssh-key", "ssh-user", "allow-sensitive"}},
			{"Session", []string{"console", "env", "env-file", "time"}},
		})
		fmt.Fprintln(fs.Output(), `
examples:
  microvm run --name my-sandbox .
  microvm run -d --name srv .
  microvm run --rm --name tmp .
  microvm run --name x -- make build`)
	}
	// every flag has a long and a short form; both write the same variable.
	name := fs.String("name", "", "sandbox name (default: workspace dir basename)")
	fs.StringVar(name, "n", "", "shorthand for --name")
	group := fs.String("group", "", "VM group (group-scoped secrets apply to all VMs in the group)")
	tmpl := fs.String("template", "", "config template preset (templates: in microvm.yaml), comma-separated list allowed")
	fs.StringVar(tmpl, "t", "", "shorthand for --template")
	fs.StringVar(tmpl, "use", "", "alias for --template (compose presets via use:)")
	base := fs.String("base", config.DefaultBase, "rootfs template (debian|ubuntu|alpine)")
	from := fs.String("from", "", "layer or template to build on (a layers: entry)")
	fs.StringVar(from, "f", "", "shorthand for --from")
	vpn := fs.String("vpn", "none", "none|wg|tailscale|openconnect (built-in VPN layer)")
	fs.StringVar(vpn, "v", "none", "shorthand for --vpn")
	wgConf := fs.String("wg-conf", "", "wg: host path to a WireGuard .conf delivered read-only into the guest")
	// NOTE: tailscale auth keys deliberately have no CLI flag (argv leaks
	// into history/ps). Store one with `microvm secret set TS_AUTHKEY`
	// (stdin → keyring); injectTsAuthkey picks it up at start.
	initMode := fs.String("init", "auto", "auto|busybox|systemd|/path")
	cpus := fs.Int("cpus", 2, "vCPUs")
	fs.IntVar(cpus, "c", 2, "shorthand for --cpus")
	memS := fs.String("mem", "2G", "start memory")
	fs.StringVar(memS, "m", "2G", "shorthand for --mem")
	maxMemS := fs.String("max-mem", "4G", "max memory")
	fs.StringVar(maxMemS, "M", "4G", "shorthand for --max-mem")
	detachFlag := fs.Bool("detach", false, "start in the background and return without attaching (VM keeps running)")
	fs.BoolVar(detachFlag, "d", false, "shorthand for --detach")
	waitFlag := fs.Bool("wait", false, "with -d: wait for the guest ready marker before returning (exit 1 on timeout)")
	createFlag := fs.Bool("create", false, "create the workspace directory if it does not exist")
	clone := fs.Bool("clone", false, "clone the workspace git repo into the guest (host tree stays read-only)")
	fs.BoolVar(clone, "l", false, "shorthand for --clone")
	autostart := fs.Bool("autostart", false, "start this VM automatically at boot (systemd user service)")
	fs.BoolVar(autostart, "a", false, "shorthand for --autostart")
	sshKey := fs.String("ssh-key", "", "pubkey file for ssh access (default: auto-detect ~/.ssh/*.pub)")
	fs.StringVar(sshKey, "i", "", "shorthand for --ssh-key")
	sshUser := fs.String("ssh-user", "guest", "guest user")
	fs.StringVar(sshUser, "u", "guest", "shorthand for --ssh-user")
	var fwdFlags forwardList
	fs.Var(&fwdFlags, "forward", "host:guest[/proto] port forward (repeatable)")
	fs.Var(&fwdFlags, "p", "shorthand for --forward (repeatable)")
	rmFlag := fs.Bool("rm", false, "throwaway: ephemeral snapshot + remove all state when the session ends")
	fs.BoolVar(rmFlag, "r", false, "shorthand for --rm")
	allowSensitive := fs.Bool("allow-sensitive", false, "allow a workspace overlapping host state/config/credential dirs (~/.ssh, ~/.config/microvm, state)")
	console := fs.Bool("console", false, "attach the serial console instead of ssh")
	fs.BoolVar(console, "s", false, "shorthand for --console")
	timeFlag := fs.Bool("time", false, "print boot timing")
	shared := fs.String("shared", "", "workspace dir (default: current dir; a positional path also works)")
	workdir := fs.String("workdir", "", "directory to start the session in (relative to the workspace)")
	fs.StringVar(workdir, "w", "", "shorthand for --workdir")
	var envFlags envList
	fs.Var(&envFlags, "env", "environment variable KEY=VALUE (or bare KEY: value from host env) for the session (repeatable)")
	fs.Var(&envFlags, "e", "shorthand for --env (repeatable)")
	var envFiles envList
	fs.Var(&envFiles, "env-file", "env file with KEY=VALUE lines for the session (repeatable)")
	var mountFlags mountList
	fs.Var(&mountFlags, "mount", "extra workspace HOST[:TARGET][:ro] (repeatable)")
	// flags may be interleaved with positionals (`run opencode -e K=V .`);
	// anything after "--" is the guest command, never flags.
	before, cmdArgs := splitDashDash(args)
	posArgs, err := parseInterleaved(fs, before)
	if err != nil {
		return err
	}
	detach := *detachFlag
	flagSet := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { flagSet[f.Name] = true })
	e, err := newEngine()
	if err != nil {
		return err
	}
	workspace, extraMounts, cmdTokens, posTemplate, err := classifyRunPositional(posArgs, e.Loaded.FindTemplate)
	if err != nil {
		return err
	}
	explicitShell := false
	if workspace == "" {
		if *shared != "" {
			workspace = *shared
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
	if fi, serr := os.Stat(ws); serr != nil {
		if !*createFlag {
			return fmt.Errorf("workspace %s does not exist (pass --create to create it)", ws)
		}
		if err := os.MkdirAll(ws, 0o755); err != nil {
			return fmt.Errorf("create workspace %s: %w", ws, err)
		}
	} else if !fi.IsDir() {
		return fmt.Errorf("workspace %s is not a directory", ws)
	}
	if detach {
		switch {
		case *rmFlag:
			return usageErr("-d and --rm conflict: a detached VM is kept running, --rm removes it at session end")
		case *console:
			return usageErr("-d and --console conflict: detach returns immediately, console attaches")
		case len(cmdArgs) > 0:
			return usageErr("-d with a guest command after -- is not supported: use --wait, or attach later")
		case len(cmdTokens) > 0 && !(len(cmdTokens) == 1 && cmdTokens[0] == "shell"):
			// A positional template (`run -d opencode .`) and the
			// explicit-shell marker (`run -d shell .`) are allowed —
			// they only select a preset / interactive shell; guest
			// command tokens are not.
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
		if len(cmdTokens) == 1 && cmdTokens[0] == "shell" {
			explicitShell = true // the "shell" token means: interactive shell
			command = ""
		} else if posTemplate != "" {
			command = quoteArgs(cmdTokens)
		} else {
			command = quoteArgs(cmdTokens)
		}
	}

	vmName := *name
	if vmName == "" {
		vmName = filepath.Base(ws)
		if vmName == "" || vmName == "." || vmName == string(filepath.Separator) {
			return fmt.Errorf("cannot derive a name from %q — pass --name", ws)
		}
	}
	if verr := validateName(vmName); verr != nil {
		return verr
	}

	st := vm.LoadState(vmName)
	wasRunning := st != nil && st.Running()
	exists := vmDefined(e, vmName) || st != nil

	if !exists {
		// create: build the spec, persist it, inject in-memory for this start.
		// Only fields set explicitly are stored in spec.yaml; everything else
		// is resolved later by Loaded.Merge (built-in -> global defaults ->
		// project defaults -> spec), so configured `defaults:` are not
		// shadowed by flag defaults baked in here.
		// default: same absolute path on host and guest.
		spec := config.Spec{Shared: &ws, SharedAtHost: boolPtr(true)}
		// Env layer (flag > MICROVM_* env > project > global > built-ins).
		if !flagSet["cpus"] && !flagSet["c"] {
			if v, ok := os.LookupEnv("MICROVM_CPUS"); ok && v != "" {
				if n, cerr := strconv.Atoi(v); cerr == nil && n >= 1 {
					*cpus = n
					flagSet["cpus"] = true
				}
			}
		}
		if !flagSet["mem"] && !flagSet["m"] {
			if v, ok := os.LookupEnv("MICROVM_MEM"); ok && v != "" {
				*memS = v
				flagSet["mem"] = true
			}
		}
		if !flagSet["base"] {
			if v, ok := os.LookupEnv("MICROVM_BASE"); ok && v != "" {
				*base = v
				flagSet["base"] = true
			}
		}
		if !flagSet["template"] && !flagSet["t"] && !flagSet["use"] {
			if v, ok := os.LookupEnv("MICROVM_TEMPLATE"); ok && v != "" {
				*tmpl = v
				flagSet["template"] = true
			}
		}
		if flagSet["template"] || flagSet["t"] || flagSet["use"] {
			for _, part := range strings.Split(*tmpl, ",") {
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
			spec.Base = *base
		}
		if flagSet["cpus"] || flagSet["c"] {
			spec.CPUs = cpus
		}
		if flagSet["mem"] || flagSet["m"] {
			mem, perr := config.ParseSize(*memS)
			if perr != nil {
				return perr
			}
			spec.Mem = m2s(int(mem))
		}
		if flagSet["max-mem"] || flagSet["M"] {
			maxMem, perr := config.ParseSize(*maxMemS)
			if perr != nil {
				return perr
			}
			spec.MaxMem = m2s(int(maxMem))
		}
		if flagSet["vpn"] || flagSet["v"] {
			spec.VPN = strPtr(*vpn)
		}
		if flagSet["init"] {
			spec.Init = strPtr(*initMode)
		}
		var forwards []config.Forward
		for _, f := range fwdFlags {
			parsed, perr := parseForward(f)
			if perr != nil {
				return perr
			}
			forwards = append(forwards, parsed)
		}
		if len(forwards) > 0 {
			spec.Forwards = forwards
		}
		keys, kerr := resolveSSHKeys(*sshKey)
		if kerr != nil {
			return kerr
		}
		if len(keys) == 0 {
			e.Logf("warning: no ssh public key found — pass --ssh-key <pub> for ssh access")
		}
		// SSH keys are runtime discovery (auto-detected ~/.ssh/*.pub), not a
		// default — always stored. The user is only stored when explicit, so
		// defaults: ssh.user still applies.
		spec.SSH = &config.SSHSpec{Keys: keys}
		if flagSet["ssh-user"] || flagSet["u"] {
			spec.SSH.User = *sshUser
		}
		if *from != "" {
			spec.From = *from
		}
		if flagSet["group"] {
			spec.Group = strPtr(*group)
		}
		var allMounts []config.Mount
		allMounts = append(allMounts, extraMounts...)
		for _, f := range mountFlags {
			m, merr := config.ParseMountString(f)
			if merr != nil {
				return fmt.Errorf("invalid --mount %q: %w", f, merr)
			}
			allMounts = append(allMounts, m)
		}
		if len(allMounts) > 0 {
			spec.Mounts = allMounts
		}
		if *clone {
			spec.SharedMode = strPtr("clone")
		}
		if *wgConf != "" {
			spec.VpnConf = strPtr(*wgConf)
		}
		if *rmFlag {
			spec.Ephemeral = boolPtr(true)
		}
		if *autostart {
			spec.Autostart = boolPtr(true)
		}
		if *allowSensitive {
			spec.AllowSensitive = boolPtr(true)
		}
		// Validate the merged spec before persisting anything: an
		// invalid spec must not lock the name (a later `run` would see
		// `exists` and ignore the flags).
		if e.Loaded.Adhoc == nil {
			e.Loaded.Adhoc = &config.File{Path: "(ad-hoc run)", VMs: map[string]config.Spec{}}
		}
		e.Loaded.Adhoc.VMs[vmName] = spec
		if _, verr := e.Loaded.Merge(vmName); verr != nil {
			delete(e.Loaded.Adhoc.VMs, vmName)
			return verr
		}
		if serr := config.SaveVMState(vmName, spec); serr != nil {
			delete(e.Loaded.Adhoc.VMs, vmName)
			return serr
		}
		if *autostart {
			if aerr := enableAutostart(vmName); aerr != nil {
				e.Logf("autostart: %v", aerr)
			}
		}
	}

	startedByUs := false
	if !wasRunning {
		injectTsAuthkey(e, vmName)
		st, err = e.Start(vmName, vm.StartOptions{Time: *timeFlag})
		if err != nil {
			return err
		}
		startedByUs = true
		if !exists {
			e.Logf("created sandbox %q (workspace %s)", vmName, ws)
		}
	}
	// Any error after a successful Start (not ready, env, session) must
	// not leave the VM running: clean up on return unless detached.
	// cleanedUp guards against double cleanup: the explicit block after
	// runSession also cleans up (os.Exit below skips defers), and the
	// defer must then stay out of the way instead of re-stopping/removing.
	cleanedUp := false
	if startedByUs && !detach {
		defer func() {
			if cleanedUp {
				return
			}
			cleanedUp = true
			if *rmFlag {
				if rerr := e.Rm(vmName, false); rerr != nil {
					fmt.Fprintf(os.Stderr, "rm: %v\n", rerr)
				}
				if *autostart {
					disableAutostart(vmName)
				}
			} else if serr := e.Stop(vmName); serr != nil {
				fmt.Fprintf(os.Stderr, "stop: %v\n", serr)
			} else if isAdhocVM(e, vmName) {
				disableAutostart(vmName)
				fmt.Printf("VM %q stopped and removed\n", vmName)
			} else {
				fmt.Printf("VM %q stopped\n", vmName)
			}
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
		if *waitFlag && !waitGuestReady(vmName, 25*time.Second) {
			return guestNotReadyErr(vmName)
		}
		fmt.Printf("VM %q running (ssh: microvm ssh %s, port %d)\n", vmName, vmName, st.SSHPort)
		return nil
	}

	// wait for the guest to finish booting (sshd up) before attaching.
	if !detach && !waitGuestReady(vmName, 25*time.Second) {
		return guestNotReadyErr(vmName)
	}
	if !detach {
		fmt.Printf("VM %q running (ssh: microvm ssh %s, port %d)\n", vmName, vmName, st.SSHPort)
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
	sessionEnv, envErr := mergeSessionEnv(append(append([]string{}, v.EnvFiles...), envFiles...), resolveBareSecrets(v, envFlags))
	sessionEnv = withTemplateEnv(v, sessionEnv)
	if envErr != nil {
		return envErr
	}
	exitCode, aerr := runSession(e, vmName, sessionOpts{
		workspace: guestWorkspace(v), workdir: *workdir, command: command,
		// Only force a PTY when stdin is a terminal: `ssh -t` in a script or
		// pipe (e.g. `run opencode . -- opencode run ...`) fails or breaks
		// output capture. runSession still allocates one for a bare shell.
		tty: term.IsTerminal(int(os.Stdin.Fd())), env: sessionEnv, console: *console,
	})

	// Explicit cleanup here (not only in the defer) because os.Exit below
	// skips defers; the defer above covers error returns before this point.
	cleanedUp = true
	if *rmFlag {
		if rerr := e.Rm(vmName, false); rerr != nil {
			fmt.Fprintf(os.Stderr, "rm: %v\n", rerr)
		}
		if *autostart {
			disableAutostart(vmName)
		}
		fmt.Printf("VM %q removed (throwaway session)\n", vmName)
	} else if !wasRunning {
		// we started it → stop it when the session ends (transient default).
		// Ad-hoc VMs are removed entirely by Stop; config VMs keep state.
		if serr := e.Stop(vmName); serr != nil {
			fmt.Fprintf(os.Stderr, "stop: %v\n", serr)
		} else if isAdhocVM(e, vmName) {
			disableAutostart(vmName)
			fmt.Printf("VM %q stopped and removed\n", vmName)
		} else {
			fmt.Printf("VM %q stopped\n", vmName)
		}
	}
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
type sessionOpts struct {
	workspace string   // guest mount point of the primary workspace ("" = no cd)
	workdir   string   // subdirectory of workspace to start in (-w)
	command   string   // command to run ("" = interactive shell)
	tty       bool     // allocate a pseudo-TTY (-t)
	env       []string // KEY=VALUE exported into the session (-e)
	console   bool     // serial console instead of ssh
}

// runSession connects to a running VM and runs a session: an interactive shell
// or a command, cd'd into workspace/workdir with env exported, over ssh (or the
// serial console). Returns the session's exit code (ssh reserves 255 for its
// own errors; a remote command's status is passed through, 127 = not found).
func runSession(e *vm.Engine, name string, o sessionOpts) (int, error) {
	if o.console {
		sock := filepath.Join(paths.VMStateDir(name), "serial.sock")
		return 0, attachConsole(sock)
	}
	conn, err := sshcfg.ResolveConn(e.Loaded, name)
	if err != nil {
		return 0, err
	}
	sshArgs := []string{
		"-p", strconv.Itoa(conn.Port),
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=/dev/null",
		// Fail fast instead of hanging when the guest is wedged (e.g. an
		// agent OOM-thrashing the kernel before sshd can even banner).
		"-o", "ConnectTimeout=5",
		"-o", "ServerAliveInterval=5",
		"-o", "ServerAliveCountMax=3",
		// connection multiplexing: the first ssh becomes a persistent master,
		// later ones ride the same connection (~4ms instead of a full handshake)
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + filepath.Join(paths.VMStateDir(name), "ssh.ctl"),
		"-o", "ControlPersist=60s",
		"-o", "LogLevel=ERROR",
	}
	for _, id := range conn.Identity {
		sshArgs = append(sshArgs, "-i", id)
	}
	// allocate a tty for an interactive shell or an explicit -t
	if o.tty || o.command == "" {
		sshArgs = append(sshArgs, "-t")
	}
	// cd target: workspace + optional workdir subdir
	cdTarget := o.workspace
	if o.workdir != "" {
		wd := strings.Trim(o.workdir, "/")
		if cdTarget == "" {
			cdTarget = wd
		} else {
			cdTarget = strings.TrimRight(cdTarget, "/") + "/" + wd
		}
	}
	// mise shims (toolchains installed via mise) live in /opt/mise/shims and
	// the installs in /opt/mise, which /etc/profile.d puts on PATH / sets
	// MISE_DATA_DIR only for login shells. ssh command sessions are non-login,
	// so set both here (harmless when absent). `export` is required: bare
	// assignments preceding a command only export already-exported variables.
	remote := "export MISE_DATA_DIR=/opt/mise MISE_CONFIG_DIR=/etc/mise; PATH=/opt/mise/shims:$PATH; "
	// sandbox identity markers (Docker Sandboxes: IS_SANDBOX=1, SANDBOX_NAME)
	remote += "export IS_SANDBOX=1 SANDBOX_NAME=" + shQuote(name) + "; "
	if cdTarget != "" {
		remote += "cd " + shQuote(cdTarget) + " 2>/dev/null; "
	}
	for _, kv := range o.env {
		if i := strings.Index(kv, "="); i > 0 {
			remote += "export " + kv[:i] + "=" + shQuote(kv[i+1:]) + "; "
		}
	}
	if o.command != "" {
		remote += o.command
	} else {
		remote += "exec ${SHELL:-/bin/sh}"
	}
	sshArgs = append(sshArgs, conn.User+"@"+conn.Host, remote)
	cmd := exec.CommandContext(signalCtx, "ssh", sshArgs...) //nolint:gosec
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// shQuote single-quotes a shell value, escaping embedded single quotes.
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
func loadEnvFile(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		i := strings.Index(line, "=")
		if i < 0 {
			if line == "" {
				continue
			}
			out = append(out, line) // bare KEY: host env lookup at merge time
			continue
		}
		if i == 0 {
			return nil, fmt.Errorf("env file %s: bad line %q (want KEY=VALUE)", path, line)
		}
		key := strings.TrimSpace(line[:i])
		v := strings.TrimSpace(line[i+1:])
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		out = append(out, key+"="+v)
	}
	return out, nil
}

// mergeSessionEnv loads env files (later files win) and then applies explicit
// -e entries on top, so -e always overrides file values. A bare KEY (no `=`)
// takes its value from the host environment — an unset one is an error
// rather than a silent drop.
// validEnvKey reports whether k is a plain shell identifier
// (^[A-Za-z_][A-Za-z0-9_]*$) — required for keys emitted unquoted
// into `export KEY=...` guest-shell code.
func validEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i, r := range k {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

func mergeSessionEnv(files []string, explicit envList) ([]string, error) {
	seen := map[string]int{}
	var out []string
	add := func(kv string) error {
		i := strings.Index(kv, "=")
		if i < 0 {
			v, ok := os.LookupEnv(kv)
			if !ok {
				return fmt.Errorf("env %q is not set on the host (pass -e %s=VALUE or set it)", kv, kv)
			}
			kv = kv + "=" + v
			i = len(kv) - len(v) - 1
		}
		if i <= 0 {
			return fmt.Errorf("bad env entry %q (want KEY=VALUE or KEY)", kv)
		}
		// Keys are emitted unquoted into the guest shell
		// (`export KEY='value'` in runSession), so a key like `X;Y`
		// would be shell injection. Values are quoted there; keys
		// must be plain shell identifiers.
		if !validEnvKey(kv[:i]) {
			return fmt.Errorf("bad env key %q in %q (want [A-Za-z_][A-Za-z0-9_]*)", kv[:i], kv)
		}
		if j, ok := seen[kv[:i]]; ok {
			out[j] = kv
			return nil
		}
		seen[kv[:i]] = len(out)
		out = append(out, kv)
		return nil
	}
	for _, f := range files {
		ents, err := loadEnvFile(f)
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if err := add(e); err != nil {
				return nil, err
			}
		}
	}
	for _, e := range explicit {
		if err := add(e); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// --- host-side secret store ------------------------------------------------
// Values are read from stdin so they never appear in shell history or the
// process list. Storage is the OS keyring (Secret Service) when a session
// bus is available, falling back to 0600 files in
// ~/.config/microvm/secrets/ on headless systems. Reads try the keyring
// first, then the file store, so pre-keyring file secrets keep working.
//
// Scopes, most specific first:
//   global: secrets/<NAME> (keyring username "global:<NAME>")
//   vm:     secrets/vm/<vm-name>/<NAME> ("vm:<vm-name>:<NAME>")
//   group:  secrets/group/<group-name>/<NAME> ("group:<name>:<NAME>")
// Lookup tries vm, then group, then global. --vm and --group are mutually
// exclusive on set/rm/list.

type secretScope struct {
	Kind string // "", "vm", or "group"
	Name string // vm/group name ("" for global)
}

func (s secretScope) label() string {
	if s.Kind == "" {
		return "global"
	}
	return s.Kind + ":" + s.Name
}

func validSecretSegment(kind, v string) error {
	if v == "" || strings.ContainsAny(v, "/\\") || v == "." || v == ".." {
		return fmt.Errorf("invalid %s %q", kind, v)
	}
	return nil
}

// parseSecretScope validates the --vm/--group flags into a secretScope.
func parseSecretScope(vm, group string) (secretScope, error) {
	switch {
	case vm != "" && group != "":
		return secretScope{}, fmt.Errorf("--vm and --group are mutually exclusive")
	case vm != "":
		if err := validSecretSegment("vm name", vm); err != nil {
			return secretScope{}, err
		}
		return secretScope{Kind: "vm", Name: vm}, nil
	case group != "":
		if err := validSecretSegment("group name", group); err != nil {
			return secretScope{}, err
		}
		return secretScope{Kind: "group", Name: group}, nil
	default:
		return secretScope{}, nil
	}
}

func secretPathScoped(sc secretScope, name string) (string, error) {
	if err := validSecretSegment("secret name", name); err != nil {
		return "", err
	}
	if sc.Kind != "" {
		if err := validSecretSegment(sc.Kind+" name", sc.Name); err != nil {
			return "", err
		}
		return filepath.Join(paths.SecretsDir(), sc.Kind, sc.Name, name), nil
	}
	return filepath.Join(paths.SecretsDir(), name), nil
}

func secretPath(name string) (string, error) { return secretPathScoped(secretScope{}, name) }

func secretSetScoped(sc secretScope, name, value string) error {
	p, err := secretPathScoped(sc, name)
	if err != nil {
		return err
	}
	value = strings.TrimRight(value, "\n")
	if stored, _ := keyringSet(sc, name, value); stored {
		// Drop any stale file copy from an earlier fallback, so it
		// cannot resurface if the keyring later becomes unavailable.
		_ = os.Remove(p)
		return nil
	}
	// No keyring (headless) or keyring write failed: fall back to the
	// file store. Remove a stale keyring entry first — reads prefer
	// the keyring, so an old keyring value would shadow the new file
	// value written below.
	_, _ = keyringDelete(sc, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(value), 0o600)
}

func secretSet(name, value string) error { return secretSetScoped(secretScope{}, name, value) }

func secretGetScoped(sc secretScope, name string) (string, bool) {
	if v, ok := keyringGet(sc, name); ok {
		return v, true
	}
	p, err := secretPathScoped(sc, name)
	if err != nil {
		return "", false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	return strings.TrimRight(string(b), "\n"), true
}

// secretDelete removes a secret from the keyring and/or the file store.
func secretDelete(sc secretScope, name string) error {
	removed, _ := keyringDelete(sc, name)
	p, err := secretPathScoped(sc, name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	} else if err != nil && os.IsNotExist(err) && !removed {
		return fmt.Errorf("secret %q not found (%s)", name, sc.label())
	}
	return nil
}

func secretGet(name string) (string, bool) { return secretGetScoped(secretScope{}, name) }

// secretLookup returns the first hit across scopes, in order.
func secretLookup(name string, scopes []secretScope) (string, secretScope, bool) {
	for _, sc := range scopes {
		if v, ok := secretGetScoped(sc, name); ok {
			return v, sc, true
		}
	}
	return "", secretScope{}, false
}

// secretList returns "scope NAME" entries for every stored secret, sorted.
func secretList() ([]string, error) {
	var out []string
	addDir := func(dir string, sc secretScope) error {
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !e.IsDir() {
				out = append(out, sc.label()+" "+e.Name())
			}
		}
		return nil
	}
	if err := addDir(paths.SecretsDir(), secretScope{}); err != nil {
		return nil, err
	}
	for _, kind := range []string{"vm", "group"} {
		parents, err := os.ReadDir(filepath.Join(paths.SecretsDir(), kind))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, p := range parents {
			if p.IsDir() {
				if err := addDir(filepath.Join(paths.SecretsDir(), kind, p.Name()), secretScope{Kind: kind, Name: p.Name()}); err != nil {
					return nil, err
				}
			}
		}
	}
	if entries, ok := keyringList(); ok {
		seen := map[string]bool{}
		for _, e := range out {
			seen[e] = true
		}
		for _, e := range entries {
			if !seen[e] {
				out = append(out, e)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// secretScopeFlags parses --vm/--group for secret subcommands.
func secretScopeFlags(fs *flag.FlagSet, args []string) (secretScope, []string, error) {
	var vm, group string
	fs.StringVar(&vm, "vm", "", "store/lookup the secret for this VM only")
	fs.StringVar(&group, "group", "", "store/lookup the secret for this VM group only")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return secretScope{}, nil, err
	}
	sc, err := parseSecretScope(vm, group)
	if err != nil {
		return secretScope{}, nil, usageErr("%v", err)
	}
	return sc, pos, nil
}

func cmdSecret(args []string) error {
	// Only a leading help flag shows the dispatcher usage; `secret set --help`
	// goes through the set FlagSet (via secretScopeFlags) instead.
	if len(args) > 0 && isHelpFlag(args[0]) {
		fmt.Fprintln(os.Stdout, "usage: microvm secret set <NAME> [--vm <name>|--group <name>] | list | rm <NAME> [--vm|--group]  (value read from stdin)")
		fmt.Fprintln(os.Stdout)
		secretHelp := "Host-side secret store (OS keyring, falling back to 0600 files). Values are read from stdin only.\n\n" +
			"Examples:\n  printf '%s' \"$TOKEN\" | microvm secret set TOKEN\n  microvm secret list"
		fmt.Fprintln(os.Stdout, secretHelp)
		return errHelpRequested
	}
	if len(args) == 0 {
		return usageErr("usage: microvm secret set <NAME> [--vm <name>|--group <name>] | list | rm <NAME> [--vm|--group]  (value read from stdin)")
	}
	switch args[0] {
	case "set":
		fs := flag.NewFlagSet("secret set", flag.ContinueOnError)
		setUsage(fs, "usage: microvm secret set [--vm <name>|--group <name>] <NAME>  (value read from stdin)", "Store a secret (OS keyring, falling back to a 0600 file). The value is read from stdin, never from argv.\n\nExample:\n  printf '%s' \"$TOKEN\" | microvm secret set TOKEN --group dev")
		sc, rest, err := secretScopeFlags(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 1 {
			return usageErr("usage: microvm secret set [--vm <name>|--group <name>] <NAME>  (value read from stdin)")
		}
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		if len(strings.TrimSpace(string(b))) == 0 {
			fmt.Fprintf(os.Stderr, "warning: storing an empty value for secret %q\n", rest[0])
		}
		if err := secretSetScoped(sc, rest[0], string(b)); err != nil {
			return err
		}
		fmt.Printf("secret %q stored (%s)\n", rest[0], sc.label())
		return nil
	case "list", "ls":
		fs := flag.NewFlagSet("secret list", flag.ContinueOnError)
		setUsage(fs, "usage: microvm secret list [-o text|json|yaml] [--vm <name>|--group <name>]", "List stored secret names (values are never printed).\n\nExample:\n  microvm secret list -o json")
		jsonFlag := fs.Bool("json", false, "output as JSON (shorthand for -o json)")
		outFmt := fs.String("output", "text", "output format: text|json|yaml")
		fs.StringVar(outFmt, "o", "text", "shorthand for --output")
		sc, rest, err := secretScopeFlags(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 0 {
			return usageErr("usage: microvm secret list [-o text|json|yaml] [--vm <name>|--group <name>]")
		}
		format, ferr := outputFormat(*outFmt, *jsonFlag)
		if ferr != nil {
			return ferr
		}
		names, err := secretList()
		if err != nil {
			return err
		}
		type secretRow struct {
			Scope string `json:"scope" yaml:"scope"`
			Name  string `json:"name" yaml:"name"`
		}
		var rows []secretRow
		for _, n := range names {
			if sc.Kind != "" && !strings.HasPrefix(n, sc.label()+" ") {
				continue
			}
			if i := strings.Index(n, " "); i > 0 {
				rows = append(rows, secretRow{Scope: n[:i], Name: n[i+1:]})
			}
		}
		if format != "text" {
			if rows == nil {
				rows = []secretRow{}
			}
			return printStructured(format, rows)
		}
		if len(rows) == 0 {
			fmt.Println("no secrets stored")
			return nil
		}
		for _, r := range rows {
			fmt.Println(r.Scope + " " + r.Name)
		}
		return nil
	case "rm":
		fs := flag.NewFlagSet("secret rm", flag.ContinueOnError)
		setUsage(fs, "usage: microvm secret rm [--vm <name>|--group <name>] <NAME>", "Delete a secret from the keyring and/or the file store.\n\nExample:\n  microvm secret rm TOKEN")
		sc, rest, err := secretScopeFlags(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 1 {
			return usageErr("usage: microvm secret rm [--vm <name>|--group <name>] <NAME>")
		}
		if err := secretDelete(sc, rest[0]); err != nil {
			return err
		}
		fmt.Printf("secret %q removed (%s)\n", rest[0], sc.label())
		return nil
	default:
		msg := fmt.Sprintf("unknown secret subcommand %q (set|list|rm)", args[0])
		if suggestion := suggestCommand(args[0], []string{"set", "list", "rm"}); suggestion != "" {
			msg += fmt.Sprintf("\nDid you mean %q?", suggestion)
		}
		return usageErr("%s", msg)
	}
}

// resolveBareSecrets turns bare `-e VAR` entries into KEY=VALUE using the
// secret store (VM scope, then group, then global) before falling back to
// the host environment in mergeSessionEnv.
func resolveBareSecrets(v *config.VM, flags envList) envList {
	if v == nil {
		return flags
	}
	var scopes []secretScope
	if v.Name != "" {
		scopes = append(scopes, secretScope{Kind: "vm", Name: v.Name})
	}
	if v.Group != "" {
		scopes = append(scopes, secretScope{Kind: "group", Name: v.Group})
	}
	scopes = append(scopes, secretScope{})
	out := make(envList, 0, len(flags))
	for _, f := range flags {
		if strings.Contains(f, "=") || f == "" {
			out = append(out, f)
			continue
		}
		if val, _, ok := secretLookup(f, scopes); ok {
			out = append(out, f+"="+val)
		} else {
			out = append(out, f)
		}
	}
	return out
}

// withTemplateEnv appends a template's env entries (lowest priority)
// to a session env list, skipping keys already present.
func withTemplateEnv(v *config.VM, sessionEnv []string) []string {
	if v == nil || len(v.SessionEnv) == 0 {
		return sessionEnv
	}
	seen := map[string]bool{}
	for _, kv := range sessionEnv {
		if i := strings.Index(kv, "="); i > 0 {
			seen[kv[:i]] = true
		}
	}
	for k, val := range v.SessionEnv {
		// Same sink as mergeSessionEnv (unquoted `export KEY=...` in
		// runSession): drop template keys that are not shell identifiers.
		if !seen[k] && validEnvKey(k) {
			sessionEnv = append(sessionEnv, k+"="+val)
		}
	}
	return sessionEnv
}

// envList collects repeatable -e/--env KEY=VALUE flags.
type envList []string

func (e *envList) String() string     { return strings.Join(*e, ",") }
func (e *envList) Set(v string) error { *e = append(*e, v); return nil }

// mountList collects repeatable --mount HOST[:TARGET][:ro] flags.
type mountList []string

func (m *mountList) String() string     { return strings.Join(*m, ",") }
func (m *mountList) Set(v string) error { *m = append(*m, v); return nil }

// resolveSSHKeys returns the pubkey files for ssh access: the explicit one, or
// auto-detected ~/.ssh/*.pub so `run` works out of the box.
func resolveSSHKeys(explicit string) ([]string, error) {
	if explicit != "" {
		return []string{explicit}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil
	}
	sshDir := filepath.Join(home, ".ssh")
	entries, err := os.ReadDir(sshDir)
	if err != nil {
		return nil, nil
	}
	var keys []string
	for _, en := range entries {
		if strings.HasSuffix(en.Name(), ".pub") {
			keys = append(keys, filepath.Join(sshDir, en.Name()))
		}
	}
	return keys, nil
}

// looksLikePath reports whether a positional arg is meant as a workspace path
// (absolute, ~/, ./, ../, or an existing directory) rather than a guest command.
func looksLikePath(a string) bool {
	if a == "" {
		return false
	}
	if a[0] == '/' || a[0] == '~' || strings.HasPrefix(a, "./") || strings.HasPrefix(a, "../") {
		return true
	}
	if fi, err := os.Stat(a); err == nil && fi.IsDir() {
		return true
	}
	return false
}

// waitGuestReady polls the serial log for the guest's MICROVM_READY marker
// (echoed by busybox init after sshd is up)
// and reports whether it appeared within timeout. A guest that panics or
// wedges before init never prints it — callers should surface that instead
// of failing later with a cryptic ssh error.
func waitGuestReady(name string, timeout time.Duration) bool {
	log := filepath.Join(paths.VMStateDir(name), "serial.log")
	started := time.Now()
	deadline := started.Add(timeout)
	var offset int64
	nextBeat := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		// Stop early when QEMU is gone: waiting out the timeout only hides
		// a crash that already happened.
		if st := vm.LoadState(name); st != nil && st.PID > 0 && !st.Running() {
			return false
		}
		if f, err := os.Open(log); err == nil {
			if _, serr := f.Seek(offset, io.SeekStart); serr == nil {
				data, _ := io.ReadAll(f)
				if strings.Contains(string(data), "MICROVM_READY") {
					f.Close()
					return true
				}
				offset += int64(len(data))
			}
			f.Close()
		}
		if time.Now().After(nextBeat) {
			fmt.Fprintf(os.Stderr, "waiting for guest %q… (%ds)\n", name, int(time.Since(started).Seconds()))
			nextBeat = time.Now().Add(3 * time.Second)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

func guestNotReadyErr(name string) error {
	return fmt.Errorf("guest %q did not become ready (no MICROVM_READY) — see %s", name, filepath.Join(paths.VMStateDir(name), "serial.log"))
}

// enableAutostart creates + enables a systemd user service that starts the VM
// at login (boot-without-login additionally needs `loginctl enable-linger`).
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

func boolPtr(b bool) *bool    { return &b }
func strPtr(s string) *string { return &s }

func m2s(v int) *config.Size {
	s := config.Size(v)
	return &s
}

// cmdAttach reconnects to a VM (starting it if stopped) and attaches a shell —
// canonical reconnect entry for locally defined VMs.
func cmdAttach(args []string) error {
	fs := flag.NewFlagSet("attach", flag.ContinueOnError)
	setUsage(fs, "usage: microvm attach [--shell] [-w dir] [-e K=V] [--env-file f] <vm>  (starts the VM if stopped and leaves it running after the session)", "Reconnect to a sandbox from anywhere (start if stopped). Unlike `run`, the VM keeps running after the session ends.\n\nExample:\n  microvm attach devbox")
	var workdir string
	fs.StringVar(&workdir, "workdir", "", "directory to start the session in (relative to the workspace)")
	fs.StringVar(&workdir, "w", "", "shorthand for --workdir")
	var envFlags envList
	fs.Var(&envFlags, "env", "environment variable KEY=VALUE (or bare KEY: value from host env) for the session (repeatable)")
	fs.Var(&envFlags, "e", "shorthand for --env (repeatable)")
	var envFiles envList
	fs.Var(&envFiles, "env-file", "env file with KEY=VALUE lines for the session (repeatable)")
	shellFlag := fs.Bool("shell", false, "interactive shell instead of the VM's default command")
	rest, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return usageErr("usage: microvm attach [--shell] [-w dir] [-e K=V] [--env-file f] <vm>")
	}
	name := rest[0]
	e, err := newEngine()
	if err != nil {
		return err
	}
	if !vmDefined(e, name) {
		return fmt.Errorf("VM %q is not defined — see `microvm list`", name)
	}
	st := vm.LoadState(name)
	startedByUs := st == nil || !st.Running()
	if startedByUs {
		injectTsAuthkey(e, name)
		if _, serr := e.Start(name, vm.StartOptions{}); serr != nil {
			return serr
		}
		if !waitGuestReady(name, 25*time.Second) {
			// Don't orphan a VM we just started.
			_ = e.Stop(name)
			return guestNotReadyErr(name)
		}
	}
	v, merr := e.Loaded.Merge(name)
	if merr != nil {
		if startedByUs {
			_ = e.Stop(name)
		}
		return merr
	}
	command := ""
	if !*shellFlag && v.Command != "" {
		command = v.Command
	}
	// env_file: from config (defaults + VM) first; CLI
	// --env-file then -e override it. Template env entries sit below both.
	sessionEnv, envErr := mergeSessionEnv(append(append([]string{}, v.EnvFiles...), envFiles...), resolveBareSecrets(v, envFlags))
	sessionEnv = withTemplateEnv(v, sessionEnv)
	if envErr != nil {
		return envErr
	}
	_, aerr := runSession(e, name, sessionOpts{
		workspace: guestWorkspace(v), workdir: workdir, command: command,
		tty: term.IsTerminal(int(os.Stdin.Fd())), env: sessionEnv,
	})
	return aerr
}

// cmdExec runs a command inside a VM: starts the VM
// if stopped, runs the command in its workspace, and propagates the exit code.
// docker-style flags: -i (stdin, default with ssh), -t (tty), -it (both),
// -w (workdir), -e (env). Exits 125 when the VM could not be reached, else the
// command's own status (127 = command not found, from the guest shell).
func cmdExec(args []string) error {
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	setUsage(fs, "usage: microvm exec [-i] [-t] [-it] [-w dir] [-e K=V] [--env-file f] <vm> [-- command...]  (exit code propagates; 125 = infra failure, incl. guest exit 255, which ssh cannot distinguish from its own errors)", "Run a command in a VM's workspace and propagate its exit code (125 = infra failure, e.g. VM not running).\n\nExample:\n  microvm exec devbox -- make test")
	var tty, itBoth bool
	fs.BoolVar(&tty, "t", false, "allocate a pseudo-TTY")
	fs.BoolVar(&tty, "tty", false, "shorthand for -t")
	fs.BoolVar(&itBoth, "it", false, "equivalent to -i -t")
	var interactive bool // accepted for docker parity; ssh passes stdin by default
	fs.BoolVar(&interactive, "i", false, "accepted for docker parity (no-op: ssh keeps stdin open by default)")
	fs.BoolVar(&interactive, "interactive", false, "shorthand for -i")
	var workdir string
	fs.StringVar(&workdir, "workdir", "", "working directory inside the sandbox")
	fs.StringVar(&workdir, "w", "", "shorthand for --workdir")
	var envFlags envList
	fs.Var(&envFlags, "e", "environment variable KEY=VALUE (repeatable)")
	fs.Var(&envFlags, "env", "shorthand for -e")
	var envFiles envList
	fs.Var(&envFiles, "env-file", "env file with KEY=VALUE lines (repeatable)")
	before, cmdArgs := splitDashDash(args)
	rest, err := parseInterleaved(fs, before)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return usageErr("usage: microvm exec [-i] [-t] [-it] [-w dir] [-e K=V] [--env-file f] <vm> [-- command...]")
	}
	name := rest[0]
	// Positional tokens after the VM name (without --) are treated as
	// the guest command; -- <cmd> takes precedence.
	if len(cmdArgs) == 0 {
		cmdArgs = rest[1:]
	}
	tty = tty || itBoth
	_ = interactive // -i is accepted; ssh already keeps stdin open

	e, err := newEngine()
	if err != nil {
		return err
	}
	if !vmDefined(e, name) {
		fmt.Fprintf(os.Stderr, "microvm: VM %q is not defined — see `microvm list`\n", name)
		os.Exit(125)
	}
	st := vm.LoadState(name)
	startedByUs := st == nil || !st.Running()
	if startedByUs {
		injectTsAuthkey(e, name)
		if _, serr := e.Start(name, vm.StartOptions{}); serr != nil {
			fmt.Fprintf(os.Stderr, "microvm: start %s: %v\n", name, serr)
			os.Exit(125)
		}
		if !waitGuestReady(name, 25*time.Second) {
			// Don't orphan a VM we just started.
			_ = e.Stop(name)
			fmt.Fprintf(os.Stderr, "microvm: %v\n", guestNotReadyErr(name))
			os.Exit(125)
		}
	}
	v, merr := e.Loaded.Merge(name)
	if merr != nil {
		if startedByUs {
			_ = e.Stop(name)
		}
		return merr
	}
	// env_file: from config (defaults + VM) first; CLI
	// --env-file then -e override it. Template env entries sit below both.
	sessionEnv, envErr := mergeSessionEnv(append(append([]string{}, v.EnvFiles...), envFiles...), resolveBareSecrets(v, envFlags))
	sessionEnv = withTemplateEnv(v, sessionEnv)
	if envErr != nil {
		return envErr
	}
	code, serr := runSession(e, name, sessionOpts{
		workspace: guestWorkspace(v), workdir: workdir,
		command: quoteArgs(cmdArgs), tty: tty, env: sessionEnv,
	})
	if serr != nil {
		return serr
	}
	if code == 255 { // ssh's own error (connection/auth): count as an infra failure
		os.Exit(125)
	}
	if code != 0 {
		os.Exit(code)
	}
	return nil
}

// validateName checks a sandbox/VM name (relaxed for file paths):
// 1-63 chars of [a-zA-Z0-9._-], starting with a letter or digit.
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
// layer) are pruned — config-defined VMs are intentional and left alone. Running
// VMs are never removed.
func cmdPrune(args []string) error {
	fs := flag.NewFlagSet("prune", flag.ContinueOnError)
	setUsage(fs, "usage: microvm prune [--dry-run]", "Remove all stopped ad-hoc sandboxes (config-defined VMs are kept).\n\nExample:\n  microvm prune --dry-run")
	dryRun := fs.Bool("dry-run", false, "show what would be removed, without removing it")
	fs.BoolVar(dryRun, "n", false, "shorthand for --dry-run")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) > 0 {
		return usageErr("usage: microvm prune [--dry-run]")
	}
	e, err := newEngine()
	if err != nil {
		return err
	}
	var names []string
	if e.Loaded.Adhoc != nil {
		for n := range e.Loaded.Adhoc.VMs {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	var removed []string
	failed := 0
	for _, name := range names {
		if st := vm.LoadState(name); st != nil && st.Running() {
			continue // never remove a running sandbox
		}
		if *dryRun {
			fmt.Printf("would remove %s\n", name)
			continue
		}
		if rerr := e.Rm(name, false); rerr != nil {
			e.Logf("prune %s: %v", name, rerr)
			failed++
			continue
		}
		disableAutostart(name)
		removed = append(removed, name)
	}
	if *dryRun {
		return nil
	}
	if failed > 0 {
		return fmt.Errorf("prune: %d of %d sandbox(es) failed to remove", failed, len(names))
	}
	if len(removed) == 0 {
		fmt.Println("nothing to prune (no stopped sandboxes)")
		return nil
	}
	fmt.Printf("pruned %d stopped sandbox(es): %s\n", len(removed), strings.Join(removed, ", "))
	return nil
}

// cmdCP copies files between the host and a VM over scp (one side is
// <vm>:/abs/path).
func cmdCP(args []string) error {
	if err := helpOrNil(args, "usage: microvm cp <src> <dst>   (one side must be <vm>:/abs/path)", "Copy a file between the host and a running VM (sftp batch, scp fallback).\n\nExamples:\n  microvm cp ./f devbox:/home/guest/f\n  microvm cp devbox:/tmp/x ./x"); err != nil {
		return err
	}
	if len(args) != 2 {
		return usageErr("usage: microvm cp <src> <dst>   (one side must be <vm>:/abs/path)")
	}
	e, err := newEngine()
	if err != nil {
		return err
	}
	src, dst := args[0], args[1]
	srcVM, dstVM := parseVMRef(e, src), parseVMRef(e, dst)
	if srcVM.ok && dstVM.ok {
		return usageErr("exactly one side must be a host path (both sides are <vm>:/paths)")
	}
	var vmName, vmPath, hostPath string
	var toVM bool
	if srcVM.ok {
		// <vm>:/path -> host: copy out of the guest.
		vmName, vmPath, hostPath, toVM = srcVM.name, srcVM.path, dst, false
	} else if dstVM.ok {
		// host -> <vm>:/path: copy into the guest.
		vmName, vmPath, hostPath, toVM = dstVM.name, dstVM.path, src, true
	} else {
		return usageErr("one side must be <vm>:/abs/path")
	}
	// Fail fast with a clear message instead of waiting on a stale
	// MICROVM_READY marker from a previous boot.
	if st := vm.LoadState(vmName); st == nil || !st.Running() {
		return fmt.Errorf("VM %q is not running — start it first: microvm start %s", vmName, vmName)
	}
	if toVM {
		if _, err := os.Stat(hostPath); err != nil {
			return fmt.Errorf("host source %s: %w", hostPath, err)
		}
	}
	if !waitGuestReady(vmName, 25*time.Second) {
		return guestNotReadyErr(vmName)
	}
	conn, cerr := sshcfg.ResolveConn(e.Loaded, vmName)
	if cerr != nil {
		return cerr
	}
	// Prefer the sftp protocol (batch mode); fall back to scp only when
	// sftp is unavailable. Both propagate their exit code.
	if _, err := exec.LookPath("sftp"); err == nil {
		return cpViaSftp(conn, hostPath, vmPath, toVM)
	}
	if _, err := exec.LookPath("scp"); err != nil {
		return fmt.Errorf("neither sftp nor scp found on PATH")
	}
	scpArgs := []string{
		"-P", strconv.Itoa(conn.Port),
		"-r",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR",
	}
	for _, id := range conn.Identity {
		scpArgs = append(scpArgs, "-i", id)
	}
	target := conn.User + "@" + conn.Host + ":" + vmPath
	if toVM {
		scpArgs = append(scpArgs, hostPath, target)
	} else {
		scpArgs = append(scpArgs, target, hostPath)
	}
	cmd := exec.Command("scp", scpArgs...) //nolint:gosec
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() > 0 {
			os.Exit(ee.ExitCode()) // propagate scp's exit code
		}
		return err
	}
	return nil
}

// cpViaSftp copies one path via an sftp batch file (-r for directories).
func cpViaSftp(conn *sshcfg.Conn, hostPath, vmPath string, toVM bool) error {
	batch, err := os.CreateTemp("", "microvm-cp-*.batch")
	if err != nil {
		return err
	}
	defer os.Remove(batch.Name()) //nolint:errcheck
	verb, src, dst := "put", hostPath, vmPath
	if !toVM {
		verb, src, dst = "get", vmPath, hostPath
	}
	if _, werr := fmt.Fprintf(batch, "%s -r %s %s\n", verb, sftpQuote(src), sftpQuote(dst)); werr != nil {
		batch.Close()
		return werr
	}
	if cerr := batch.Close(); cerr != nil {
		return cerr
	}
	args := []string{
		"-P", strconv.Itoa(conn.Port),
		"-b", batch.Name(),
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR",
	}
	for _, id := range conn.Identity {
		args = append(args, "-i", id)
	}
	args = append(args, conn.User+"@"+conn.Host)
	cmd := exec.Command("sftp", args...) //nolint:gosec
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() > 0 {
			os.Exit(ee.ExitCode()) // propagate sftp's exit code
		}
		return err
	}
	return nil
}

func sftpQuote(p string) string {
	return `"` + strings.ReplaceAll(p, `"`, `\"`) + `"`
}

type vmRef struct {
	name, path string
	ok         bool
}

// parseVMRef reports whether s is "<vm>:/abs/path" for a known VM.
func parseVMRef(e *vm.Engine, s string) vmRef {
	i := strings.Index(s, ":")
	if i <= 0 {
		return vmRef{}
	}
	name, path := s[:i], s[i+1:]
	if !strings.HasPrefix(path, "/") || !vmDefined(e, name) {
		return vmRef{}
	}
	return vmRef{name: name, path: path, ok: true}
}

// cmdDF shows microvm's disk usage: base images, layers, kernels, and per-VM
// overlays.
func cmdDF(args []string) error {
	fs := flag.NewFlagSet("df", flag.ContinueOnError)
	setUsage(fs, "usage: microvm df [-o text|json|yaml] [--json]", "Show microvm disk usage: base images, kernels, layers and per-VM overlays.\n\nExample:\n  microvm df -o json")
	jsonFlag := fs.Bool("json", false, "output as JSON (shorthand for -o json)")
	outFmt := fs.String("output", "text", "output format: text|json|yaml")
	fs.StringVar(outFmt, "o", "text", "shorthand for --output")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) > 0 {
		return usageErr("usage: microvm df [-o text|json|yaml] [--json]")
	}
	format, ferr := outputFormat(*outFmt, *jsonFlag)
	if ferr != nil {
		return ferr
	}
	if _, err := exec.LookPath("du"); err != nil {
		return fmt.Errorf("du not found on PATH (needed for disk usage)")
	}
	cache := paths.CacheDir()
	du := func(dir string) (string, error) {
		if _, err := os.Stat(dir); err != nil {
			return "-", nil // absent dir is not an error, just no usage
		}
		// partial errors (root-owned -extract dirs) still yield a usable total
		out, err := exec.Command("du", "-sh", dir).Output() //nolint:gosec
		f := strings.Fields(string(out))
		if len(f) == 0 {
			if err != nil {
				return "", fmt.Errorf("du %s: %w", dir, err)
			}
			return "-", nil
		}
		return f[0], nil
	}
	detail := map[string]any{}
	images, err := du(filepath.Join(cache, "images"))
	if err != nil {
		return err
	}
	layers, err := du(filepath.Join(cache, "layers"))
	if err != nil {
		return err
	}
	detail["base_images"] = images
	detail["layers"] = layers
	var kernDirs []string
	if ents, err := os.ReadDir(cache); err == nil {
		for _, en := range ents {
			if strings.HasPrefix(en.Name(), "kernel-") {
				kernDirs = append(kernDirs, filepath.Join(cache, en.Name()))
			}
		}
	}
	kernStr := "-"
	if len(kernDirs) > 0 {
		out, err := exec.Command("du", append([]string{"-shc"}, kernDirs...)...).Output() //nolint:gosec
		if lines := strings.Split(strings.TrimSpace(string(out)), "\n"); len(lines) > 0 {
			if f := strings.Fields(lines[len(lines)-1]); len(f) > 0 {
				kernStr = f[0]
			} else if err != nil {
				return fmt.Errorf("du %s: %w", strings.Join(kernDirs, ", "), err)
			}
		} else if err != nil {
			return fmt.Errorf("du kernels: %w", err)
		}
	}
	detail["kernels"] = kernStr
	// per-VM overlays
	overlays := map[string]string{}
	any := false
	if ents, err := os.ReadDir(paths.StateDir()); err == nil {
		for _, en := range ents {
			if !en.IsDir() {
				continue
			}
			ov := filepath.Join(paths.StateDir(), en.Name(), "disk.qcow2")
			if _, err := os.Stat(ov); err != nil {
				continue
			}
			any = true
			s, err := du(filepath.Dir(ov))
			if err != nil {
				return err
			}
			overlays[en.Name()] = s
		}
	}
	detail["overlays"] = overlays
	if format != "text" {
		return printStructured(format, detail)
	}
	fmt.Println("microvm disk usage")
	fmt.Printf("  base images   %s\n", images)
	fmt.Printf("  layers        %s\n", layers)
	fmt.Printf("  kernels       %s\n", kernStr)
	fmt.Println("\n  VM overlays:")
	if !any {
		fmt.Println("    (none)")
	}
	for _, name := range sortedMapKeys(overlays) {
		fmt.Printf("    %-20s %s\n", name, overlays[name])
	}
	return nil
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
