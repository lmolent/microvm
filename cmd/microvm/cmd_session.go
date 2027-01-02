package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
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

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"microvm/internal/config"
	"microvm/internal/paths"
	"microvm/internal/qemu"
	"microvm/internal/secrets"
	"microvm/internal/sshcfg"
	"microvm/internal/vm"
)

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

func newSSHCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ssh <vm> [-- ssh-args]",
		Short: "SSH into a VM, or manage the generated ~/.ssh/config include",
		Long:  "SSH into a VM, or manage the generated ~/.ssh/config include.",
		Example: `  microvm ssh devbox
  microvm ssh devbox -- uptime`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSSH(args)
		},
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:    "config-install",
			Hidden: true,
			Short:  "Install the generated ssh_config include in ~/.ssh/config",
			Args:   cobra.NoArgs,
			RunE: func(cmd *cobra.Command, args []string) error {
				e, err := newEngine()
				if err != nil {
					return err
				}
				return sshcfg.Install(e.Loaded)
			},
		},
		&cobra.Command{
			Use:    "config-uninstall",
			Hidden: true,
			Short:  "Remove the generated ssh_config include from ~/.ssh/config",
			Args:   cobra.NoArgs,
			RunE:   func(cmd *cobra.Command, args []string) error { return sshcfg.Uninstall() },
		},
		&cobra.Command{
			Use:    "refresh",
			Hidden: true,
			Short:  "Regenerate the generated ssh_config",
			Args:   cobra.NoArgs,
			RunE: func(cmd *cobra.Command, args []string) error {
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
			},
		},
		newSSHKeyCmd(),
	)
	return cmd
}

func newSSHKeyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "key",
		Hidden: true,
		Short:  "Manage staged ssh keys for a VM",
		Args:   cobra.NoArgs,
	}
	add := &cobra.Command{
		Use:   "add <vm> <pubkey-file>",
		Short: "Stage a pubkey for injection on the next start",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSSHKeyAdd(args[0], args[1])
		},
	}
	list := &cobra.Command{
		Use:   "list <vm>",
		Short: "List staged ssh keys for a VM",
		Args:  cobra.ExactArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return runSSHKeyList(args[0]) },
	}
	rm := &cobra.Command{
		Use:   "rm <vm> <staged-key-name>",
		Short: "Remove a staged ssh key",
		Args:  cobra.ExactArgs(2),
		RunE:  func(cmd *cobra.Command, args []string) error { return runSSHKeyRm(args[0], args[1]) },
	}
	cmd.AddCommand(add, list, rm)
	return cmd
}

func runSSHKeyAdd(name, kf string) error {
	{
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
		fmt.Printf("key stored in %s — it will be injected on the next `microvm run -d --name %s`%s\n",
			boot, name, liveHint(name))
		fmt.Printf("note: host-side `microvm ssh` offers only IdentityFile keys (IdentitiesOnly) — for login, the private half must live in ~/.ssh (injected by default) or in ssh.keys/--ssh-key\n")
		return nil
	}
}

func runSSHKeyList(name string) error {
	{
		if err := validateName(name); err != nil {
			return usageErr("%v", err)
		}
		keys, _ := filepath.Glob(filepath.Join(paths.BootstrapDir(name), "*.pub"))
		sort.Strings(keys)
		if len(keys) == 0 {
			fmt.Printf("no staged ssh keys for VM %q (bootstrap dir empty)\n", name)
			return nil
		}
		for _, k := range keys {
			fmt.Println(k)
		}
		return nil
	}
}

func runSSHKeyRm(name, staged string) error {
	{
		if err := validateName(name); err != nil {
			return usageErr("%v", err)
		}
		// Only remove a file directly inside the bootstrap dir
		// (basename, no traversal).
		dst := filepath.Join(paths.BootstrapDir(name), filepath.Base(staged))
		if err := os.Remove(dst); err != nil {
			return err
		}
		fmt.Printf("removed staged ssh key %s for VM %q\n", dst, name)
		return nil
	}
}

// sshAgentForwardArgs enables SSH agent forwarding from the filtered
// host proxy socket when the VM lists ssh_agent_keys. Unix sockets
// cannot cross 9p/virtiofs, so forwarding over the SSH session is
// the transport (OpenSSH forwards IdentityAgent over the session).
func sshAgentForwardArgs(name string, v *config.VM) []string {
	if v == nil || len(v.SSHAgentKeys) == 0 {
		return nil
	}
	sock := filepath.Join(paths.VMStateDir(name), "ssh-agent", "agent.sock")
	if _, err := os.Stat(sock); err != nil {
		return nil // proxy dead: degrade to a normal session
	}
	return []string{"-o", "ForwardAgent=yes", "-o", "IdentityAgent=" + sock}
}

func runSSH(args []string) error {
	{
		// ssh into VM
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
		cfg, cfgErr := sshConfigFile(e)
		if cfgErr != nil {
			return cfgErr
		}
		sshArgs := []string{
			// The generated ssh_config carries Host/User/Port/IdentityFile and
			// IdentitiesOnly; the user's ~/.ssh/config is never consulted.
			"-F", cfg,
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
		sshArgs = append(sshArgs, sshAgentForwardArgs(name, conn.VM)...)
		target := sshTarget(name)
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

func newGUICmd() *cobra.Command {
	var noGPU bool
	cmd := &cobra.Command{
		Use:     "gui <vm> -- <app> [args...]",
		Short:   "Run a GUI app in a (gui: true) VM on the host desktop",
		Long:    "Run a GUI app from a gui: true VM on the host desktop (via waypipe/vsock).",
		Example: `  microvm gui dev -- foot`,
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Cobra consumes `--`; the VM name is the first positional,
			// everything after it is the guest app + its arguments.
			return runGUI(args[0], args[1:], noGPU)
		},
	}
	// --no-gpu blocks waypipe's DMABUF (GPU-memory) transfers, falling back to
	// shared memory. Needed for apps rendering through virtio-gpu Venus: their
	// dmabuf format modifiers are rejected by waypipe's Vulkan import
	// (ERROR_INVALID_DRM_FORMAT_MODIFIER_PLANE_LAYOUT_EXT), which kills the
	// Wayland connection. The guest still renders on the GPU (Venus); only the
	// host transfer path changes from zero-copy dmabuf to a shm copy.
	cmd.Flags().BoolVar(&noGPU, "no-gpu", false, "block DMABUF transfers (shared-memory fallback for Venus apps)")
	return cmd
}

func runGUI(name string, app []string, noGPU bool) error {

	st := vm.LoadState(name)
	if st == nil || !st.Running() {
		return fmt.Errorf("VM %q is not running — start it first: microvm run -d --name %s", name, name)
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
	e, err := newEngine()
	if err != nil {
		client.Process.Kill() //nolint:errcheck
		<-clientDone
		return err
	}
	// ResolveConn guards that the VM is really running and resolvable.
	if _, rerr := sshcfg.ResolveConn(e.Loaded, name); rerr != nil {
		client.Process.Kill() //nolint:errcheck
		<-clientDone
		return rerr
	}
	cfg, err := sshConfigFile(e)
	if err != nil {
		client.Process.Kill() //nolint:errcheck
		<-clientDone
		return err
	}
	sshArgs := []string{
		"-F", cfg,
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=/dev/null",
		// suppress the host-key notice; the waypipe stream is a dedicated
		// long-lived connection, so it is deliberately NOT multiplexed
		"-o", "LogLevel=ERROR",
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
	sshArgs = append(sshArgs, sshTarget(name), remote)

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

// sandboxColor deterministically maps a group name to a window-color
// palette name (stable per group across VMs).
func sandboxColor(group string) string {
	palette := []string{"red", "green", "blue", "magenta", "cyan", "brown", "black", "yellow"}
	sum := sha256.Sum256([]byte(group))
	return palette[int(sum[0])%len(palette)]
}

func runSession(e *vm.Engine, name string, o sessionOpts) (int, error) {
	if o.console {
		sock := filepath.Join(paths.VMStateDir(name), "serial.sock")
		return 0, attachConsole(sock)
	}
	conn, err := sshcfg.ResolveConn(e.Loaded, name)
	if err != nil {
		return 0, err
	}
	cfg, cfgErr := sshConfigFile(e)
	if cfgErr != nil {
		return 0, cfgErr
	}
	sshArgs := []string{
		// Generated ssh_config carries Host/User/Port/IdentityFile + IdentitiesOnly.
		"-F", cfg,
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
	sshArgs = append(sshArgs, sshAgentForwardArgs(name, conn.VM)...)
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
	if conn.VM != nil && conn.VM.Group != "" {
		remote += "export SANDBOX_GROUP=" + shQuote(conn.VM.Group) +
			" SANDBOX_COLOR=" + shQuote(sandboxColor(conn.VM.Group)) + "; "
	}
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
	sshArgs = append(sshArgs, sshTarget(name), remote)
	if o.tty {
		title := name
		if conn.VM != nil && conn.VM.Group != "" {
			title = "[" + conn.VM.Group + "] " + name
		}
		fmt.Fprintf(os.Stdout, "\x1b]0;%s\x07", title)
		defer fmt.Fprintf(os.Stdout, "\x1b]0;\x07")
	}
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

// mergeSessionEnv merges env files and explicit -e entries. configFiles
// come from the merged config (env_file:) and may only carry KEY=VALUE
// lines: a bare KEY there must not read the host environment (an
// untrusted project config could otherwise exfiltrate host secrets
// into the guest). cliFiles (--env-file) and explicit -e entries are
// explicit host-side invocations, where bare KEY host lookup stays.

func mergeSessionEnv(configFiles, cliFiles []string, explicit envList) ([]string, error) {
	seen := map[string]int{}
	var out []string
	add := func(kv string, allowBare bool) error {
		i := strings.Index(kv, "=")
		if i < 0 {
			if !allowBare {
				return fmt.Errorf("env %q is a bare key in a config env_file (host env lookup is not allowed there; use %s=VALUE)", kv, kv)
			}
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
	for _, f := range configFiles {
		ents, err := loadEnvFile(f)
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if err := add(e, false); err != nil {
				return nil, err
			}
		}
	}
	for _, f := range cliFiles {
		ents, err := loadEnvFile(f)
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if err := add(e, true); err != nil {
				return nil, err
			}
		}
	}
	for _, e := range explicit {
		if err := add(e, true); err != nil {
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

// resolveSessionSecrets turns bare `-e VAR` entries into KEY=VALUE using
// the secret store (VM scope, then group, then global) before falling back
// to the host environment in mergeSessionEnv, and auto-injects every
// stored secret applicable to the VM (same precedence) when the caller
// did not mention the key at all. Explicit `-e KEY=VALUE` always wins;
// egress_secrets keys are broker-injected (placeholders), never plain env.
func resolveSessionSecrets(v *config.VM, flags envList) envList {
	if v == nil {
		return flags
	}
	var scopes []secrets.Scope
	if v.Name != "" {
		scopes = append(scopes, secrets.Scope{Kind: "vm", Name: v.Name})
	}
	if v.Group != "" {
		scopes = append(scopes, secrets.Scope{Kind: "group", Name: v.Group})
	}
	scopes = append(scopes, secrets.Scope{})
	present := map[string]bool{}
	out := make(envList, 0, len(flags))
	for _, f := range flags {
		if strings.Contains(f, "=") || f == "" {
			if k, _, _ := strings.Cut(f, "="); k != "" {
				present[k] = true
			}
			out = append(out, f)
			continue
		}
		present[f] = true
		if val, _, ok := secrets.Lookup(f, scopes); ok {
			out = append(out, f+"="+val)
		} else {
			out = append(out, f)
		}
	}
	// Auto-inject: resolve each stored name applicable to this VM.
	// With inherit_global_secrets: false, global-scope secrets are
	// not auto-injected (vm/group still are; bare -e still resolves).
	injectScopes := scopes
	if v.InheritGlobalSecrets != nil && !*v.InheritGlobalSecrets {
		injectScopes = scopes[:len(scopes)-1]
	}
	for _, name := range autoInjectNames() {
		if present[name] {
			continue
		}
		if _, isEgress := v.EgressSecrets[name]; isEgress {
			continue
		}
		if val, _, ok := secrets.Lookup(name, injectScopes); ok {
			out = append(out, name+"="+val)
		}
	}
	return out
}

// injectedSecretNotice lists auto-injected secret names and scopes
// (never values), or "" when none. Egress placeholders are noted
// separately by the caller via placeholders.json.
func injectedSecretNotice(v *config.VM, flags envList) string {
	if v == nil {
		return ""
	}
	present := map[string]bool{}
	for _, f := range flags {
		if k, _, ok := strings.Cut(f, "="); ok {
			present[k] = true
		} else if f != "" {
			present[f] = true
		}
	}
	var scopes []secrets.Scope
	if v.Name != "" {
		scopes = append(scopes, secrets.Scope{Kind: "vm", Name: v.Name})
	}
	if v.Group != "" {
		scopes = append(scopes, secrets.Scope{Kind: "group", Name: v.Group})
	}
	if v.InheritGlobalSecrets == nil || *v.InheritGlobalSecrets {
		scopes = append(scopes, secrets.Scope{})
	}
	var parts []string
	for _, name := range autoInjectNames() {
		if present[name] {
			continue
		}
		if _, isEgress := v.EgressSecrets[name]; isEgress {
			continue
		}
		if _, sc, ok := secrets.Lookup(name, scopes); ok {
			parts = append(parts, name+" ["+sc.Label()+"]")
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("secrets: injected %d env var(s) (%s)", len(parts), strings.Join(parts, ", "))
}

// autoInjectNames returns stored secret names (any scope), deduped and
// sorted, for auto-injection consideration.
func autoInjectNames() []string {
	names, _ := secrets.List()
	seen := map[string]bool{}
	var out []string
	for _, entry := range names {
		_, name, _ := strings.Cut(entry, " ")
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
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

// checkEgressSecretLiterals rejects any egress_secrets key present in
// the final session env: with no broker yet (P0), a real secret value
// must never reach the guest via -e, --env-file, or template env.
// P2 replaces this with placeholder injection.

// injectPlaceholders appends the per-Start egress placeholders
// (stateDir/egress/placeholders.json) to the session env, so guest
// code uses the placeholder and the broker substitutes the real
// secret. Runs after checkEgressSecretLiterals: placeholders are not
// literals. Missing file (egress: open) is a no-op.
func injectPlaceholders(name string, sessionEnv []string) []string {
	data, err := os.ReadFile(filepath.Join(paths.VMStateDir(name), "egress", "placeholders.json"))
	if err != nil {
		return sessionEnv
	}
	var placeholders map[string]string
	if err := json.Unmarshal(data, &placeholders); err != nil {
		return sessionEnv
	}
	present := map[string]bool{}
	for _, kv := range sessionEnv {
		if k, _, _ := strings.Cut(kv, "="); k != "" {
			present[k] = true
		}
	}
	keys := make([]string, 0, len(placeholders))
	for k := range placeholders {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !present[k] {
			sessionEnv = append(sessionEnv, k+"="+placeholders[k])
		}
	}
	return sessionEnv
}

func checkEgressSecretLiterals(v *config.VM, sessionEnv []string) error {
	if v == nil || len(v.EgressSecrets) == 0 {
		return nil
	}
	for _, kv := range sessionEnv {
		if k, _, _ := strings.Cut(kv, "="); k != "" {
			if _, ok := v.EgressSecrets[k]; ok {
				return fmt.Errorf("egress_secrets %s must not be supplied as a literal env value (-e/--env-file/template env); broker injection lands in P2", k)
			}
		}
	}
	return nil
}

// envList collects repeatable -e/--env KEY=VALUE flags.

type envList []string

type mountList []string

// resolveSSHKeys returns the explicitly configured pubkey for ssh access.
// No key means "use microvm's own global key" — resolved at VM start by
// sshkey.Ensure; user keys in ~/.ssh are never auto-detected.
func resolveSSHKeys(explicit string) ([]string, error) {
	if explicit != "" {
		return []string{explicit}, nil
	}
	return nil, nil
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

// cmdExec runs a command inside a VM: starts the VM
// if stopped, runs the command in its workspace, and propagates the exit code.
// Flags: -t (tty), -w (workdir), -e (env). Exits 125 when the VM could not be reached, else the
// command's own status (127 = command not found, from the guest shell).

func newExecCmd() *cobra.Command {
	var tty, keep bool
	var workdir string
	var envFlags, envFiles envList
	cmd := &cobra.Command{
		Use:     "exec [-t] [--keep] [-w dir] [-e K=V] [--env-file f] <vm> [-- command...]",
		Short:   "Run a command in a VM and propagate its exit code",
		Long:    "Run a command in a VM's workspace and propagate its exit code (125 = infra failure, e.g. VM not running). A VM started by exec stops afterwards unless --keep is given; a VM that was already running stays running.",
		Example: `  microvm exec devbox -- make test`,
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			before, cmdArgs := splitDashDash(args)
			if len(before) == 0 {
				return usageErr("usage: microvm exec [-t] [--keep] [-w dir] [-e K=V] [--env-file f] <vm> [-- command...]")
			}
			name := before[0]
			// Positional tokens after the VM name (without --) are treated
			// as the guest command; -- <cmd> takes precedence.
			if len(cmdArgs) == 0 {
				cmdArgs = before[1:]
			}
			return runExec(name, cmdArgs, tty, keep, workdir, envFlags, envFiles)
		},
	}
	cmd.Flags().BoolVarP(&tty, "tty", "t", false, "allocate a pseudo-TTY")
	cmd.Flags().BoolVar(&keep, "keep", false, "leave a VM started by exec running after the command")
	cmd.Flags().StringVarP(&workdir, "workdir", "w", "", "working directory inside the sandbox")
	cmd.Flags().VarP(&envFlags, "env", "e", "environment variable KEY=VALUE (repeatable)")
	cmd.Flags().Var(&envFiles, "env-file", "env file with KEY=VALUE lines (repeatable)")
	return cmd
}

func runExec(name string, cmdArgs []string, tty, keep bool, workdir string, envFlags, envFiles envList) error {
	{
		_ = tty
		e, err := newEngine()
		if err != nil {
			return err
		}
		if !vmDefined(e, name) {
			fmt.Fprintf(os.Stderr, "microvm: VM %q is not defined — see `microvm ls`\n", name)
			os.Exit(125)
		}
		st := vm.LoadState(name)
		startedByUs := st == nil || !st.Running()
		if startedByUs {
			if _, serr := e.Start(name, vm.StartOptions{}); serr != nil {
				fmt.Fprintf(os.Stderr, "microvm: start %s: %v\n", name, serr)
				os.Exit(125)
			}
			refreshSSHConfig(e)
			if !waitGuestReady(name, 25*time.Second) {
				// Don't orphan a VM we just started.
				_ = e.Stop(name)
				fmt.Fprintf(os.Stderr, "microvm: %v\n", guestNotReadyErr(name))
				os.Exit(125)
			}
		}
		v, merr := e.Loaded.Merge(name)
		if merr != nil {
			if startedByUs && !keep {
				_ = e.Stop(name)
			}
			return merr
		}
		// env_file: from config (defaults + VM) first; CLI
		// --env-file then -e override it. Template env entries sit below both.
		if notice := injectedSecretNotice(v, envFlags); notice != "" {
			statusf("%s", notice)
		}
		sessionEnv, envErr := mergeSessionEnv(v.EnvFiles, envFiles, resolveSessionSecrets(v, envFlags))
		sessionEnv = withTemplateEnv(v, sessionEnv)
		if envErr != nil {
			if startedByUs && !keep {
				_ = e.Stop(name)
			}
			return envErr
		}
		if serr := checkEgressSecretLiterals(v, sessionEnv); serr != nil {
			if startedByUs && !keep {
				_ = e.Stop(name)
			}
			return serr
		}
		sessionEnv = injectPlaceholders(name, sessionEnv)
		code, serr := runSession(e, name, sessionOpts{
			workspace: guestWorkspace(v), workdir: workdir,
			command: quoteArgs(cmdArgs), tty: tty, env: sessionEnv,
		})
		if startedByUs && !keep {
			_ = e.Stop(name)
		}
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
}

// validateName checks a sandbox/VM name (relaxed for file paths):
// 1-63 chars of [a-zA-Z0-9._-], starting with a letter or digit.

func newCPCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "cp <src> <dst>",
		Short: "Copy a file between the host and a VM",
		Long:  "Copy a file between the host and a running VM (sftp batch, scp fallback). One side must be <vm>:/abs/path.",
		Example: `  microvm cp ./f devbox:/home/guest/f
  microvm cp devbox:/tmp/x ./x`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error { return runCP(args) },
	}
}

func runCP(args []string) error {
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
		return fmt.Errorf("VM %q is not running — start it first: microvm run -d --name %s", vmName, vmName)
	}
	if toVM {
		if _, err := os.Stat(hostPath); err != nil {
			return fmt.Errorf("host source %s: %w", hostPath, err)
		}
	}
	if !waitGuestReady(vmName, 25*time.Second) {
		return guestNotReadyErr(vmName)
	}
	if _, cerr := sshcfg.ResolveConn(e.Loaded, vmName); cerr != nil {
		return cerr
	}
	cfg, cerr := sshConfigFile(e)
	if cerr != nil {
		return cerr
	}
	// Prefer the sftp protocol (batch mode); fall back to scp only when
	// sftp is unavailable. Both propagate their exit code.
	if _, err := exec.LookPath("sftp"); err == nil {
		return cpViaSftp(cfg, sshTarget(vmName), hostPath, vmPath, toVM)
	}
	if _, err := exec.LookPath("scp"); err != nil {
		return fmt.Errorf("neither sftp nor scp found on PATH")
	}
	scpArgs := []string{
		"-F", cfg,
		"-r",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR",
	}
	target := sshTarget(vmName) + ":" + vmPath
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

// cpViaSftp copies one path via an sftp batch file (-r for directories),
// connecting through the generated ssh_config (cfg) under the VM's Host
// alias (target).

func cpViaSftp(cfg, target, hostPath, vmPath string, toVM bool) error {
	batch, err := os.CreateTemp("", "microvm-cp-*.batch")
	if err != nil {
		return err
	}
	defer os.Remove(batch.Name()) //nolint:errcheck
	verb, src, dst := "put", hostPath, vmPath
	if !toVM {
		verb, src, dst = "get", vmPath, hostPath
	}
	qs, qerr := sftpQuote(src)
	if qerr != nil {
		batch.Close() //nolint:errcheck
		return qerr
	}
	qd, qerr := sftpQuote(dst)
	if qerr != nil {
		batch.Close() //nolint:errcheck
		return qerr
	}
	if _, werr := fmt.Fprintf(batch, "%s -r %s %s\n", verb, qs, qd); werr != nil {
		batch.Close()
		return werr
	}
	if cerr := batch.Close(); cerr != nil {
		return cerr
	}
	args := []string{
		"-F", cfg,
		"-b", batch.Name(),
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR",
		target,
	}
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

// sftpQuote quotes a path for one line of an sftp batch file. Control
// characters (CR/LF/NUL) would start a new batch command — in
// particular `!cmd` runs a local shell command — so they are rejected
// outright; backslash is escaped before the double quote.

func sftpQuote(p string) (string, error) {
	if strings.ContainsAny(p, "\r\n\x00") {
		return "", fmt.Errorf("sftp path %q contains a control character", p)
	}
	p = strings.ReplaceAll(p, `\`, `\\`)
	p = strings.ReplaceAll(p, `"`, `\"`)
	return `"` + p + `"`, nil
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

// cmdDF shows microvm's disk usage: base images, templates, kernels, and per-VM
// overlays.
