package recipe

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// setupPruneCache creates a templates dir with one reachable recipe (a
// backing file of a VM disk overlay) and one old unreferenced orphan, plus
// a young unreferenced file. Returns (keep, orphan, young).
func setupPruneCache(t *testing.T) (keep, orphan, young string) {
	t.Helper()
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img not available")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "microvm", "templates")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	keep = filepath.Join(dir, "template-dev-111111111111.qcow2")
	if out, err := exec.Command("qemu-img", "create", "-f", "qcow2", keep, "64M").CombinedOutput(); err != nil {
		t.Fatalf("qemu-img create keep: %v (%s)", err, out)
	}
	vmDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "microvm", "vm1")
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	overlay := filepath.Join(vmDir, "disk.qcow2")
	if out, err := exec.Command("qemu-img", "create", "-f", "qcow2", "-b", keep, "-F", "qcow2", overlay, "64M").CombinedOutput(); err != nil {
		t.Fatalf("qemu-img create overlay: %v (%s)", err, out)
	}
	orphan = filepath.Join(dir, "project-old-222222222222.qcow2")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o444); err != nil {
		t.Fatal(err)
	}
	young = filepath.Join(dir, "project-new-333333333333.qcow2")
	if err := os.WriteFile(young, []byte("young"), 0o444); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{keep, orphan} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	return keep, orphan, young
}

func TestPruneDeletesOldUnreferencedOnly(t *testing.T) {
	keep, orphan, young := setupPruneCache(t)
	count, bytes, err := Prune(nil, PruneOpts{MinAge: DefaultPruneMinAge})
	if err != nil || count != 1 || bytes != int64(len("orphan")) {
		t.Fatalf("Prune = %d, %d, %v; want 1, %d, nil", count, bytes, err, len("orphan"))
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan still present after Prune (stat err=%v)", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("reachable recipe was deleted: %v", err)
	}
	if _, err := os.Stat(young); err != nil {
		t.Fatalf("young unreferenced recipe was deleted: %v", err)
	}
}

func TestPruneDryRunDoesNotDelete(t *testing.T) {
	_, orphan, _ := setupPruneCache(t)
	count, _, err := Prune(nil, PruneOpts{DryRun: true, MinAge: DefaultPruneMinAge})
	if err != nil || count != 1 {
		t.Fatalf("dry-run Prune = %d, %v; want 1, nil", count, err)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("dry-run deleted the orphan: %v", err)
	}
}

func TestPruneAllIgnoresAge(t *testing.T) {
	keep, orphan, young := setupPruneCache(t)
	count, _, err := Prune(nil, PruneOpts{}) // MinAge 0: no age guard
	if err != nil || count != 2 {
		t.Fatalf("Prune --all = %d, %v; want 2, nil", count, err)
	}
	for _, p := range []string{orphan, young} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s still present after Prune --all", p)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("reachable recipe was deleted: %v", err)
	}
}

func TestPruneKeepsLockedRecipe(t *testing.T) {
	_, orphan, _ := setupPruneCache(t)
	lf, err := os.OpenFile(orphan+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	count, _, err := Prune(nil, PruneOpts{MinAge: DefaultPruneMinAge})
	if err != nil || count != 0 {
		t.Fatalf("Prune with build lock held = %d, %v; want 0, nil", count, err)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("locked recipe was deleted: %v", err)
	}
}

func TestPruneAbortsOnUnreadableBackingChain(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img not available")
	}
	_, orphan, _ := setupPruneCache(t)
	bad := filepath.Join(os.Getenv("XDG_STATE_HOME"), "microvm", "vm-bad")
	if err := os.MkdirAll(filepath.Join(bad, "disk.qcow2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Prune(nil, PruneOpts{MinAge: DefaultPruneMinAge}); err == nil {
		t.Fatal("Prune succeeded despite unreadable backing chain, want abort")
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("Prune deleted despite abort: %v", err)
	}
}

func TestPruneNoCacheIsNoop(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if count, _, err := Prune(nil, PruneOpts{MinAge: DefaultPruneMinAge}); err != nil || count != 0 {
		t.Fatalf("Prune with no cache = %d, %v; want 0, nil", count, err)
	}
}
