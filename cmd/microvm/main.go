// Command microvm is a wrapper around QEMU microVMs:
// parametric rootfs images built via containers, custom monolithic kernels,
// RW shared directories, ballooning memory and SSH/serial access.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"microvm/internal/config"
	"microvm/internal/image"
	"microvm/internal/kernel"
	"microvm/internal/paths"
	"microvm/internal/qemu"
	"microvm/internal/sshcfg"
	"microvm/internal/vm"
	"microvm/templates"
)

const version = "0.1.0"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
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
	case "ssh":
		err = cmdSSH(args)
	case "gui":
		err = cmdGUI(args)
	case "run":
		err = cmdRun(args)
	case "version", "--version":
		fmt.Println("microvm", version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "microvm: unknown command %q\n\n", cmd)
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "microvm:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `microvm — QEMU microVM wrapper

usage: microvm <command> [arguments]

commands:
  config [init] [--output PATH] [--minimal] [--force]
                        print/write an example config (init writes ./microvm.yaml)
  template [list]       list guest image templates
  template show NAME    print a template's Containerfile
  check [--project DIR] load configs (global + project), show merged VMs
  kernel status         show the cached guest kernel(s) and latest available
  image show            list cached guest rootfs images
  start <vm> [--time]   boot a configured VM (downloads kernel/image if missing)
  stop <vm>             graceful shutdown (QMP → SIGTERM → SIGKILL)
  list                  list configured VMs and their state
  status <vm>           VM state, QMP info, ssh/console access info
  logs <vm> [-n N]      tail the guest serial console (Ctrl-C to stop)
  shell [vm]            attach the serial console (Ctrl-] to detach); starts
                        the VM if needed. Without a name: project mode — the
                        project's VM (or an ad-hoc VM named after this
                        directory), with this directory mounted at
                        guest:/workspace
  balloon <vm> <bytes>  set virtio-balloon size (QMP; bigger = guest gives memory)
  balloon <vm> stats    show balloon statistics
  ssh config-install    add Include ~/.config/microvm/ssh_config to ~/.ssh/config
  ssh config-uninstall  remove it again
  ssh <vm> [-- cmd..]   ssh into a running VM (or pass a command after --)
  gui <vm> -- <app..>   run a GUI app in a running (gui: true) VM and show its
                        window on the host Wayland desktop (via waypipe + vsock)
  run [flags]           ad-hoc VM without config (see: microvm run --help)
  version               print version

The guest kernel and rootfs images are prebuilt artifacts: microvm finds them in
its cache or downloads them, and never builds them itself. To produce your own,
use the Makefile from a source checkout: "make kernel" / "make image" (see the
README). The kernel tracks an LTS (longterm) release pinned in kernel.version.
`)
}

// cmdConfig prints/writes an example microvm config.
func cmdConfig(args []string) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: microvm config [init] [--output PATH] [--minimal] [--force]")
	}
	initFlag := fs.Bool("init", false, "write the config to ./microvm.yaml instead of stdout")
	minimal := fs.Bool("minimal", false, "emit the minimal config")
	output := fs.String("output", "", "write to this path instead of stdout (implies --init semantics)")
	force := fs.Bool("force", false, "overwrite an existing target file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	positional := fs.Args()
	init := *initFlag || (len(positional) > 0 && positional[0] == "init")
	body := config.Template()
	if *minimal {
		body = config.MinimalTemplate()
	}
	target := ""
	switch {
	case init:
		target = "microvm.yaml"
	case *output != "":
		target = *output
	}
	if target == "" {
		fmt.Print(body)
		return nil
	}
	if _, err := os.Stat(target); err == nil && !*force {
		return fmt.Errorf("%s already exists (use --force to overwrite)", target)
	}
	if err := os.WriteFile(target, []byte(body), 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s\n", target)
	return nil
}

// cmdTemplate lists/shows guest image templates.
func cmdTemplate(args []string) error {
	if len(args) == 0 || args[0] == "list" {
		names := templates.Names()
		if len(names) == 0 {
			fmt.Println("no templates found")
			return nil
		}
		fmt.Println("guest image templates:")
		for _, n := range names {
			_, src, err := templates.Resolve(n)
			if err != nil {
				fmt.Printf("  %-12s (unreadable: %v)\n", n, err)
				continue
			}
			fmt.Printf("  %-12s %s\n", n, src)
		}
		return nil
	}
	if args[0] == "show" {
		if len(args) < 2 {
			return fmt.Errorf("usage: microvm template show NAME")
		}
		content, src, err := templates.Resolve(args[1])
		if err != nil {
			return err
		}
		fmt.Printf("# template %q (%s)\n%s", args[1], src, content)
		return nil
	}
	return fmt.Errorf("usage: microvm template [list] | template show NAME")
}

func cmdCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	dir := fs.String("project", "", "project directory (default: cwd)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	loaded, err := config.Load(*dir)
	if err != nil {
		return err
	}
	if loaded.Project != nil {
		fmt.Println("project config:", loaded.Project.Path)
	}
	if loaded.Global != nil {
		fmt.Println("global config: ", loaded.Global.Path)
	}
	for _, f := range []*config.File{loaded.Global, loaded.Project} {
		if f == nil {
			continue
		}
		for _, w := range f.Warnings {
			fmt.Printf("warning [%s]: %s\n", f.Path, w)
		}
	}
	names := loaded.VMNames()
	if len(names) == 0 {
		fmt.Println("no VMs defined")
		return nil
	}
	fmt.Println("VMs:")
	for _, n := range names {
		vm, err := loaded.Merge(n)
		if err != nil {
			fmt.Printf("  %-16s ERROR: %v\n", n, err)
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
	return nil
}

// cmdKernel shows kernel cache status. Building the kernel is done outside the
// binary (`make kernel`), so there is no `kernel build` subcommand.
func cmdKernel(args []string) error {
	if len(args) == 0 || args[0] != "status" {
		return fmt.Errorf("usage: microvm kernel status")
	}
	latest, lerr := kernel.LatestStable(nil)
	if lerr != nil {
		fmt.Println("latest stable: unknown (offline?)")
	} else {
		fmt.Println("latest stable: ", latest)
	}
	cached, err := kernel.CachedKernels()
	if err != nil {
		return err
	}
	if len(cached) == 0 {
		fmt.Println("cached kernels: (none) — build with `make kernel`")
		return nil
	}
	fmt.Println("cached kernels:")
	for _, c := range cached {
		fmt.Printf("  %s built %s\n    %s\n", c.Meta.Version, c.Meta.Built.Format(time.RFC3339), c.Meta.BzImage)
	}
	return nil
}

// cmdImage lists cached guest images. Building the image is done outside the
// binary (`make image`), so there is no `image build` subcommand.
func cmdImage(args []string) error {
	if len(args) == 0 || args[0] != "show" {
		return fmt.Errorf("usage: microvm image show")
	}
	root := filepath.Join(paths.CacheDir(), "images")
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) == 0 {
		fmt.Println("cached images: (none) — build with `make image`")
		return nil
	}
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
		fmt.Printf("  %s init=%s\n    disk: %s\n", e.Name(), built.InitMode, built.DiskImg)
	}
	return nil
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

func logf2(format string, a ...any) { fmt.Printf(format+"\n", a...) }

func newEngine(showWarnings bool) (*vm.Engine, error) {
	loaded, err := config.Load("")
	if err != nil {
		return nil, err
	}
	if showWarnings {
		for _, f := range []*config.File{loaded.Global, loaded.Project} {
			if f == nil {
				continue
			}
			for _, w := range f.Warnings {
				fmt.Fprintf(os.Stderr, "warning [%s]: %s\n", f.Path, w)
			}
		}
	}
	return &vm.Engine{Loaded: loaded, Logf: logf2}, nil
}

func requireVM(args []string) (string, error) {
	if len(args) < 1 {
		return "", fmt.Errorf("VM name required")
	}
	return args[0], nil
}

func cmdStart(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	timeFlag := fs.Bool("time", false, "print boot timing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	name, err := requireVM(fs.Args())
	if err != nil {
		return err
	}
	e, err := newEngine(true)
	if err != nil {
		return err
	}
	st, err := e.Start(name, vm.StartOptions{Time: *timeFlag})
	if err != nil {
		return err
	}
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
	name, err := requireVM(args)
	if err != nil {
		return err
	}
	e, err := newEngine(false)
	if err != nil {
		return err
	}
	if err := e.Stop(name); err != nil {
		return err
	}
	fmt.Printf("VM %q stopped\n", name)
	return nil
}

func cmdList(args []string) error {
	e, err := newEngine(false)
	if err != nil {
		return err
	}
	names := e.Loaded.VMNames()
	if len(names) == 0 {
		fmt.Println("no VMs defined — create ./microvm.yaml with `microvm config init`")
		return nil
	}
	for _, n := range names {
		st := vm.LoadState(n)
		run := "stopped"
		if st.Running() {
			run = fmt.Sprintf("running (pid %d)", st.PID)
		}
		src := "?"
		if e.Loaded.Project != nil {
			for nm := range e.Loaded.Project.VMs {
				if nm == n {
					src = "project"
				}
			}
		}
		if e.Loaded.Global != nil {
			for nm := range e.Loaded.Global.VMs {
				if nm == n && src == "?" {
					src = "global"
				}
			}
		}
		f, _ := e.Loaded.Merge(n)
		sshInfo := "-"
		if st != nil && st.Running() {
			sshInfo = fmt.Sprintf("vm-%s (port %d)", n, st.SSHPort)
		}
		fmt.Printf("%-16s %-8s %-18s ssh=%s shared=%s\n", n, run, src, sshInfo, or(f.Shared, "-"))
	}
	return nil
}

func cmdStatus(args []string) error {
	name, err := requireVM(args)
	if err != nil {
		return err
	}
	e, err := newEngine(false)
	if err != nil {
		return err
	}
	st, qmp, err := e.Status(name)
	if err != nil {
		return err
	}
	v, _ := e.Loaded.Merge(name)
	state := "stopped"
	if st.Running() {
		state = fmt.Sprintf("running (pid %d, up %v)", st.PID, time.Since(st.StartedAt).Round(time.Second))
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
	for k, val := range qmp {
		b, _ := json.Marshal(val)
		fmt.Printf("  qmp.%s: %s\n", k, string(b))
	}
	return nil
}

func cmdLogs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	n := fs.Int("n", 100, "lines to show from the end")
	if err := fs.Parse(args); err != nil {
		return err
	}
	name, err := requireVM(fs.Args())
	if err != nil {
		return err
	}
	st := vm.LoadState(name)
	if st == nil || st.SerialLog == "" {
		return fmt.Errorf("VM %q: no serial log (never started?)", name)
	}
	return followFile(st.SerialLog, *n)
}

// followFile tails a file and keeps following it.
func followFile(path string, tailLines int) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	start := 0
	if len(lines) > tailLines {
		start = len(lines) - tailLines
	}
	for _, l := range lines[start:] {
		fmt.Println(l)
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
	timeFlag := fs.Bool("time", false, "print boot timing when starting")
	if err := fs.Parse(args); err != nil {
		return err
	}
	e, err := newEngine(true)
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
	for _, f := range []*config.File{e.Loaded.Project, e.Loaded.Global} {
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
	if len(args) < 2 {
		return fmt.Errorf("usage: microvm balloon <vm> <bytes|size> | stats")
	}
	name, rest := args[0], args[1:]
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
	if err := qemu.Balloon(st.QMPPath, n); err != nil {
		return err
	}
	fmt.Printf("balloon set to %d bytes (value > 0 means the guest gives up that much memory; the host pool keeps it reserved)\n", n)
	return nil
}

func cmdSSH(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: microvm ssh config-install|config-uninstall|<vm> [-- ssh-args]")
	}
	switch args[0] {
	case "config-install":
		e, err := newEngine(false)
		if err != nil {
			return err
		}
		return sshcfg.Install(e.Loaded)
	case "config-uninstall":
		return sshcfg.Uninstall()
	case "refresh":
		e, err := newEngine(false)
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
		if len(args) < 3 || args[1] != "add" {
			return fmt.Errorf("usage: microvm ssh key add <vm> <pubkey-file>")
		}
		name, kf := args[2], ""
		if len(args) >= 4 {
			kf = args[3]
		}
		if kf == "" {
			return fmt.Errorf("key file required")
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
	}
	// default: ssh into VM
	e, err := newEngine(false)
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
		full = append(full, target, strings.Join(restArgs, " "))
	} else {
		full = append(full, target)
	}
	cmd := exec.Command("ssh", full...)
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
	// --no-gpu blocks waypipe's DMABUF (GPU-memory) transfers, falling back to
	// shared memory. Needed for apps rendering through virtio-gpu Venus: their
	// dmabuf format modifiers are rejected by waypipe's Vulkan import
	// (ERROR_INVALID_DRM_FORMAT_MODIFIER_PLANE_LAYOUT_EXT), which kills the
	// Wayland connection. The guest still renders on the GPU (Venus); only the
	// host transfer path changes from zero-copy dmabuf to a shm copy.
	noGPU := false
	if len(args) > 0 && args[0] == "--no-gpu" {
		noGPU = true
		args = args[1:]
	}
	if len(args) < 1 {
		return fmt.Errorf("usage: microvm gui [--no-gpu] <vm> -- <app> [args...]")
	}
	name := args[0]
	rest := args[1:]
	sep := indexOf(rest, "--")
	if sep < 0 || sep == len(rest)-1 {
		return fmt.Errorf("usage: microvm gui <vm> -- <app> [args...]")
	}
	app := rest[sep+1:]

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
	if noGPU {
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
	e, err := newEngine(false)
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
	}
	for _, id := range conn.Identity {
		sshArgs = append(sshArgs, "-i", id)
	}
	quoted := make([]string, len(app))
	for i, a := range app {
		quoted[i] = shellQuote(a)
	}
	gpuArg := ""
	if noGPU {
		gpuArg = "--no-gpu "
	}
	remote := fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d waypipe --vsock -s 2:%d %sserver %s",
		os.Getuid(), port, gpuArg, strings.Join(quoted, " "))
	sshArgs = append(sshArgs, conn.User+"@"+conn.Host, remote)

	guest := exec.Command("ssh", sshArgs...)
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

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	name := fs.String("name", "adhoc", "VM name")
	tmpl := fs.String("template", config.DefaultTemplate, "guest image template (debian|ubuntu|alpine)")
	vpn := fs.String("vpn", "none", "none|wg|tailscale")
	initMode := fs.String("init", "auto", "auto|busybox|systemd|/path")
	cpus := fs.Int("cpus", 2, "vCPUs")
	memS := fs.String("mem", "512M", "start memory")
	maxMemS := fs.String("max-mem", "4G", "max memory")
	shared := fs.String("shared", "", "host dir to mount RW at guest:/workspace")
	sshKey := fs.String("ssh-key", "", "pubkey file for ssh access")
	sshUser := fs.String("ssh-user", "guest", "guest user")
	var fwdFlags forwardList
	fs.Var(&fwdFlags, "forward", "host:guest[/proto] port forward (repeatable)")
	console := fs.Bool("console", false, "attach the serial console after boot (foreground)")
	timeFlag := fs.Bool("time", false, "print boot timing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	mem, err := config.ParseSize(*memS)
	if err != nil {
		return err
	}
	maxMem, err := config.ParseSize(*maxMemS)
	if err != nil {
		return err
	}
	m := int(mem)
	mm := int(maxMem)
	var forwards []config.Forward
	for _, f := range fwdFlags {
		parsed, err := parseForward(f)
		if err != nil {
			return err
		}
		forwards = append(forwards, parsed)
	}
	spec := config.Spec{
		Template: *tmpl, CPUs: cpus,
		Mem: m2s(m), MaxMem: m2s(mm),
		Shared: &(*shared), Forwards: forwards,
		SSH: &config.SSHSpec{User: *sshUser},
		VPN: vpn, Init: initMode,
	}
	if *sshKey != "" {
		spec.SSH.Keys = []string{*sshKey}
	}
	e, err := newEngine(false)
	if err != nil {
		return err
	}
	// inject the ad-hoc definition (project layer, not persisted)
	if e.Loaded.Project == nil {
		e.Loaded.Project = &config.File{Path: "(ad-hoc run)", VMs: map[string]config.Spec{}}
	}
	e.Loaded.Project.VMs[*name] = spec
	st, err := e.Start(*name, vm.StartOptions{Time: *timeFlag})
	if err != nil {
		return err
	}
	if len(spec.SSH.Keys) > 0 {
		data, rerr := os.ReadFile(spec.SSH.Keys[0])
		if rerr == nil {
			e.Logf("ssh pubkey injected into image (and bootstrap for restarts)")
			_ = data
		}
	}
	fmt.Printf(`adhoc VM %q running (pid %d)
  ssh:      ssh -p %d guest@127.0.0.1
  stop:     microvm stop %s
`, *name, st.PID, st.SSHPort, *name)
	if *console {
		sock := filepath.Join(paths.VMStateDir(*name), "serial.sock")
		return attachConsole(sock)
	}
	return nil
}

func m2s(v int) *config.Size {
	s := config.Size(v)
	return &s
}
