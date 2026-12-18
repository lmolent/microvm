// Command microvm is a wrapper around QEMU microVMs:
// parametric rootfs images built via containers, custom monolithic kernels,
// RW shared directories, ballooning memory and SSH/serial access.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"microvm/internal/config"
	"microvm/internal/image"
	"microvm/internal/kernel"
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
	case "template":
		err = cmdTemplate(args)
	case "check":
		err = cmdCheck(args)
	case "kernel":
		err = cmdKernel(args)
	case "image":
		err = cmdImage(args)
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
  template [init] [--output PATH] [--minimal] [--force]
                        print/write an example config (init writes ./microvm.yaml)
  check [--project DIR] load configs (global + project), show merged VMs
  kernel build [--version V] [--fragment PATH]
                        build & cache the guest kernel (auto when missing)
  kernel status         show kernel cache + build dependency status
  image build [--from IMAGE] [--base IMAGE] [--vpn none|wg|tailscale]
              [--user NAME] [--key PUBFILE]... [--pull]
                        build & cache the guest rootfs image
  image show            list cached images
  version               print version

not implemented yet (in progress):
  kernel build|status   build & cache the custom monolithic guest kernel
  image build|show      build the guest rootfs image from --base via containers
  start|stop|list|status|logs
  balloon <value>       adjust guest memory while running (QMP)
  shell                 attach to the guest serial console
  ssh <vm> ...          ssh helpers (config-install/config-uninstall/refresh)
  run                   ad-hoc VM from flags (no config needed)
`)
}

func cmdTemplate(args []string) error {
	fs := flag.NewFlagSet("template", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: microvm template [init] [--output PATH] [--minimal] [--force]")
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
		fmt.Printf("  %-16s base=%s image=%s cpus=%d mem=%d/%d vpn=%s init=%s shared=%s forwards=%s\n",
			n, vm.Base, or(vm.Image, "-"), vm.CPUs, vm.Mem, vm.MaxMem, vm.VPN, vm.Init, shared, fwds)
	}
	return nil
}

func cmdKernel(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: microvm kernel build|status")
	}
	logf := func(format string, a ...any) { fmt.Printf(format+"\n", a...) }
	switch args[0] {
	case "build":
		fs := flag.NewFlagSet("kernel build", flag.ContinueOnError)
		version := fs.String("version", "latest", "kernel version (latest|6.18.9|...)")
		fragment := fs.String("fragment", "", "extra config fragment file")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		path, err := kernel.Build(*version, "", *fragment, logf)
		if err != nil {
			return err
		}
		fmt.Println("bzImage:", path)
		return nil
	case "status":
		deps, err := kernel.CheckDeps()
		if err != nil {
			return err
		}
		if len(deps.Missing) == 0 {
			fmt.Println("build deps: OK")
		} else {
			fmt.Println(kernel.MissingHint(deps.Missing))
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
			fmt.Println("cached kernels: (none) — build with `microvm kernel build`")
			return nil
		}
		fmt.Println("cached kernels:")
		for _, c := range cached {
			fmt.Printf("  %s built %s\n    %s\n", c.Meta.Version, c.Meta.Built.Format(time.RFC3339), c.Meta.BzImage)
		}
		return nil
	default:
		return fmt.Errorf("usage: microvm kernel build|status")
	}
}

func cmdImage(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: microvm image build|show")
	}
	logf := func(format string, a ...any) { fmt.Printf(format+"\n", a...) }
	switch args[0] {
	case "build":
		fs := flag.NewFlagSet("image build", flag.ContinueOnError)
		from := fs.String("from", "", "OCI base image tag (same as --base)")
		base := fs.String("base", "", "OCI base image tag")
		vpn := fs.String("vpn", "none", "none|wg|tailscale")
		user := fs.String("user", "guest", "guest user name")
		pull := fs.Bool("pull", false, "re-pull the base image")
		var keyFiles keyList
		fs.Var(&keyFiles, "key", "public key file to inject (repeatable)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		b := *from
		if b == "" {
			b = *base
		}
		if b == "" {
			b = config.DefaultBase
			logf("no --from/--base given, using default %s", b)
		}
		var keys []string
		for _, kf := range keyFiles {
			data, err := os.ReadFile(kf)
			if err != nil {
				return fmt.Errorf("reading key %s: %w", kf, err)
			}
			keys = append(keys, strings.TrimSpace(string(data)))
		}
		built, err := image.Ensure(image.Spec{
			Base: b, VPN: *vpn, SSHUser: *user, SSHKeys: keys, Pull: *pull, Logf: logf,
		})
		if err != nil {
			return err
		}
		fmt.Printf("image ready:\n  rootfs tar: %s\n  disk:       %s\n  init mode:  %s\n",
			built.RootfsTar, built.DiskImg, built.InitMode)
		return nil
	case "show":
		root := filepath.Join(config.CacheDir(), "images")
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) == 0 {
			fmt.Println("cached images: (none) — build with `microvm image build`")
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
			fmt.Printf("  %s init=%s\n    tar:  %s\n    disk: %s\n", e.Name(), built.InitMode, built.RootfsTar, built.DiskImg)
		}
		return nil
	default:
		return fmt.Errorf("usage: microvm image build|show")
	}
}

type keyList []string

func (k *keyList) String() string     { return strings.Join(*k, ",") }
func (k *keyList) Set(v string) error { *k = append(*k, v); return nil }

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
