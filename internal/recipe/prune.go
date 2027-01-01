package recipe

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"microvm/internal/paths"
)

// DefaultPruneMinAge is how long a recipe must be unreferenced before
// Prune (and the automatic prune after a VM start) may delete it. A
// just-built recipe may belong to a VM that has not created its overlay
// yet; the age guard keeps such races to a wasted rebuild at worst.
const DefaultPruneMinAge = 24 * time.Hour

// PruneOpts controls Prune. MinAge 0 disables the age guard.
type PruneOpts struct {
	DryRun bool
	MinAge time.Duration
}

// Prune removes cached recipe qcow2 files nothing references anymore —
// a mark-and-sweep over the set of "live" recipes. Reachable = every
// backing file in the chain of any VM's disk.qcow2 (running, stopped,
// or ephemeral-overlay holders, via --force-share). Unreferenced files
// younger than MinAge, or whose build lock is currently held, are kept.
// Deleted recipes are pure cache: the next run rebuilds them from
// config. The .lock files are never deleted (see withRecipeLock).
//
// Fail-closed: if reachability cannot be determined (unreadable state
// dir, failing `qemu-img info --backing-chain`), Prune aborts before
// deleting anything. With DryRun it only reports what would be deleted.
func Prune(logf func(string, ...any), opts PruneOpts) (int, int64, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	dir := filepath.Join(paths.CacheDir(), "templates")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil // no cache yet: nothing to prune
		}
		return 0, 0, fmt.Errorf("recipe prune: read templates cache %s: %w", dir, err)
	}

	reachable := map[string]bool{}
	sentries, err := os.ReadDir(paths.StateDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, 0, fmt.Errorf("recipe prune: read state dir %s: %w", paths.StateDir(), err)
	}
	for _, e := range sentries {
		overlay := filepath.Join(paths.StateDir(), e.Name(), "disk.qcow2")
		if !fileExists(overlay) {
			continue
		}
		chain, err := backingChain(overlay)
		if err != nil {
			return 0, 0, fmt.Errorf("recipe prune: cannot inspect backing chain of %s: %w — aborting to avoid deleting a referenced recipe", overlay, err)
		}
		for _, bf := range chain {
			reachable[absPath(bf)] = true
		}
	}

	// Collect candidates first, so a stat error aborts before any deletion.
	type candidate struct {
		full string
		size int64
	}
	var candidates []candidate
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".qcow2") {
			continue
		}
		full := filepath.Join(dir, e.Name())
		if reachable[absPath(full)] {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return 0, 0, fmt.Errorf("recipe prune: stat %s: %w", full, err)
		}
		if opts.MinAge > 0 && time.Since(fi.ModTime()) < opts.MinAge {
			continue
		}
		if lockHeld(full) {
			continue
		}
		candidates = append(candidates, candidate{full: full, size: fi.Size()})
	}

	count := 0
	var bytes int64
	var errs []error
	for _, c := range candidates {
		if opts.DryRun {
			count++
			bytes += c.size
			logf("would prune %s", c.full)
			continue
		}
		if err := os.Remove(c.full); err != nil {
			errs = append(errs, fmt.Errorf("recipe prune: remove %s: %w", c.full, err))
			continue
		}
		count++
		bytes += c.size
		logf("pruned %s", c.full)
	}
	if len(errs) > 0 {
		return count, bytes, errors.Join(errs...)
	}
	return count, bytes, nil
}

// lockHeld reports whether another process holds the exclusive build
// lock for path (see withRecipeLock). A missing lock file means no
// builder is running for it.
func lockHeld(path string) bool {
	f, err := os.OpenFile(path+".lock", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true // held (or otherwise unusable): keep the recipe
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// backingChain returns the backing-file paths of a qcow2 image
// (following the whole chain), parsed from `qemu-img info
// --backing-chain`. --force-share lets it inspect overlays of running
// VMs. Any failure is reported: callers must not treat it as an empty
// chain.
func backingChain(p string) ([]string, error) {
	out, err := exec.Command("qemu-img", "info", "--backing-chain", "--force-share", p).Output() //nolint:gosec
	if err != nil {
		return nil, fmt.Errorf("qemu-img info --backing-chain %s: %w", p, err)
	}
	var chain []string
	for _, line := range strings.Split(string(out), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "backing file:"); ok {
			if p := strings.TrimSpace(rest); p != "" {
				chain = append(chain, p)
			}
		}
	}
	return chain, nil
}

func absPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}
