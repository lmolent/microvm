package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"microvm/internal/image"
	"microvm/internal/kernel"
	"microvm/internal/paths"
	"microvm/internal/vm"
)

func newKernelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "kernel",
		Short: "Show cached guest kernels",
		Long:  "Show cached guest kernels. Building a kernel is done outside the binary (`make kernel`).",
		Example: `  microvm kernel status
  microvm kernel list -o json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runKernelList("status", false, "text")
		},
	}
	for _, sub := range []string{"status", "list"} {
		sub := sub
		var jsonFlag bool
		var outFmt string
		c := &cobra.Command{
			Use:   sub,
			Short: "List cached kernels",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, args []string) error {
				return runKernelList(sub, jsonFlag, outFmt)
			},
		}
		addOutputFlags(c, &jsonFlag, &outFmt)
		cmd.AddCommand(c)
	}
	var dryRun bool
	prune := &cobra.Command{
		Use:     "prune",
		Short:   "Keep only the newest cached kernel",
		Long:    "Keep only the newest cached kernel and delete the rest.",
		Example: `  microvm kernel prune --dry-run`,
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, args []string) error { return runKernelPrune(dryRun) },
	}
	prune.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "show what would be deleted, without deleting it")
	cmd.AddCommand(prune)
	return cmd
}

func runKernelList(sub string, jsonFlag bool, outFmt string) error {
	{
		format, ferr := outputFormat(outFmt, jsonFlag)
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
	}
}

func runKernelPrune(dryRun bool) error {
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
		if dryRun {
			fmt.Printf("would remove %s (%s)\n", c.Meta.Version, c.Dir)
		} else {
			if err := os.RemoveAll(c.Dir); err != nil {
				return fmt.Errorf("kernel prune %s: %w", c.Dir, err)
			}
		}
		removed++
	}
	if dryRun {
		fmt.Printf("dry run: would prune %d kernel(s), keeping %s (%s)\n", removed, keep.Meta.Version, keep.Dir)
	} else {
		fmt.Printf("pruned %d kernel(s), kept %s (%s)\n", removed, keep.Meta.Version, keep.Dir)
	}
	return nil
}

// cmdImage manages cached guest images: `show` lists them, `prune` deletes base
// images nothing references anymore. Building is done outside the binary
// (`make image`), so there is no `image build` subcommand.

func newImageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "image",
		Short: "List cached guest rootfs images",
		Long:  "List cached guest rootfs images, or prune unreferenced base images. Building images is done outside the binary (`make image`).",
		Example: `  microvm image ls
  microvm image prune --dry-run`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runImageList(false, "text")
		},
	}
	var jsonFlag bool
	var outFmt string
	ls := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"show"},
		Short:   "List cached guest rootfs images",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runImageList(jsonFlag, outFmt)
		},
	}
	addOutputFlags(ls, &jsonFlag, &outFmt)
	var dryRun bool
	prune := &cobra.Command{
		Use:     "prune",
		Short:   "Delete base images no VM or cache entry references",
		Long:    "Delete base images no VM or cache entry references anymore.",
		Example: `  microvm image prune --dry-run`,
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, args []string) error { return runImagePrune(dryRun) },
	}
	prune.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "show what would be deleted, without deleting it")
	cmd.AddCommand(ls, prune)
	return cmd
}

func runImageList(jsonFlag bool, outFmt string) error {
	{
		format, ferr := outputFormat(outFmt, jsonFlag)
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
	}
}

func runImagePrune(dryRun bool) error {
	{
		count, bytes, err := image.Prune(logf2, dryRun)
		if err != nil {
			return err
		}
		if count == 0 {
			fmt.Println("nothing to prune — all cached base images are referenced")
		} else if dryRun {
			fmt.Printf("dry run: would prune %d base image(s), would free %s\n", count, humanBytes(bytes))
		} else {
			fmt.Printf("pruned %d base image(s), freed %s\n", count, humanBytes(bytes))
		}
		return nil
	}
}

func newPruneCmd() *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:     "prune",
		Short:   "Remove all stopped ad-hoc sandboxes",
		Long:    "Remove all stopped ad-hoc sandboxes (config-defined VMs are kept).",
		Example: `  microvm prune --dry-run`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPrune(dryRun)
		},
	}
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "show what would be removed, without removing it")
	return cmd
}

func runPrune(dryRun bool) error {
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
		if dryRun {
			fmt.Printf("would remove %s\n", name)
			continue
		}
		if rerr := e.Rm(name, false); rerr != nil {
			fmt.Fprintf(os.Stderr, "prune %s: %v\n", name, rerr)
			failed++
			continue
		}
		disableAutostart(name)
		removed = append(removed, name)
	}
	if dryRun {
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

func newDFCmd() *cobra.Command {
	var jsonFlag bool
	var outFmt string
	cmd := &cobra.Command{
		Use:     "df",
		Short:   "Show microvm disk usage",
		Long:    "Show microvm disk usage: base images, kernels, templates and per-VM overlays.",
		Example: `  microvm df -o json`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDF(jsonFlag, outFmt)
		},
	}
	addOutputFlags(cmd, &jsonFlag, &outFmt)
	return cmd
}

func runDF(jsonFlag bool, outFmt string) error {
	format, ferr := outputFormat(outFmt, jsonFlag)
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
	templates, err := du(filepath.Join(cache, "templates"))
	if err != nil {
		return err
	}
	detail["base_images"] = images
	detail["templates"] = templates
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
	fmt.Printf("  templates     %s\n", templates)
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
