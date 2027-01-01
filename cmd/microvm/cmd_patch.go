package main

import (
	"fmt"
	"os"
	"os/exec"

	"github.com/spf13/cobra"

	"microvm/internal/config"
	"microvm/internal/vm"
)

// newPatchCmd generates a diff of a clone-mode guest workspace against
// the host tree (/mnt/host in the guest) and optionally applies it.
func newPatchCmd() *cobra.Command {
	var apply bool
	cmd := &cobra.Command{
		Use:    "patch <vm> [--apply]",
		Hidden: true,
		Short:  "Diff a clone-mode guest workspace against the host repo (optionally apply)",
		Long: "Runs `git diff` in the guest clone (shared_mode: clone) against\n" +
			"the host tree mounted at /mnt/host, prints the patch, and with\n" +
			"--apply applies it to the host workspace with `git apply`.",
		Example: `  microvm patch devbox
  microvm patch devbox --apply`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPatch(args[0], apply)
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "apply the generated patch to the host workspace")
	return cmd
}

func runPatch(name string, apply bool) error {
	e, err := newEngine()
	if err != nil {
		return err
	}
	v, err := e.Loaded.Merge(name)
	if err != nil {
		return err
	}
	if v.SharedMode != "clone" {
		return fmt.Errorf("patch needs shared_mode: clone (VM %q has %q)", name, v.SharedMode)
	}
	st := vm.LoadState(name)
	if st == nil || !st.Running() {
		return fmt.Errorf("VM %q is not running — start it first", name)
	}
	cfg, err := sshConfigFile(e)
	if err != nil {
		return err
	}
	// git diff in the guest clone vs the host tree at /mnt/host.
	patch, err := exec.Command("ssh", "-F", cfg,
		"-o", "StrictHostKeyChecking=accept-new", "-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR", "-o", "BatchMode=yes",
		sshTarget(name),
		"git -C /workspace add -N . >/dev/null 2>&1; git -C /workspace diff --no-color --no-ext-diff",
	).Output()
	if err != nil {
		return fmt.Errorf("guest git diff: %w", err)
	}
	if len(patch) == 0 {
		fmt.Println("no changes")
		return nil
	}
	if !apply {
		fmt.Print(string(patch))
		return nil
	}
	tmp, err := os.CreateTemp("", "microvm-patch-*.diff")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(patch); err != nil {
		return err
	}
	tmp.Close()
	ws, err := configExpandPatch(v.Shared)
	if err != nil {
		return err
	}
	cmd := exec.Command("git", "-C", ws, "apply", tmp.Name())
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("apply patch to %s: %w", ws, err)
	}
	fmt.Printf("applied patch to %s\n", ws)
	return nil
}

func configExpandPatch(p string) (string, error) {
	return config.ExpandPath(p)
}
