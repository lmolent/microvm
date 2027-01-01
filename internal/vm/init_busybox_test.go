package vm

import (
	"os"
	"strings"
	"testing"
)

// init-busybox.sh is a standalone guest init script (no Go harness can
// boot it in unit tests), so these tests pin the security-relevant
// invariants at the source level: the pkg cache must never be mounted
// writable outside a recipe build, and no chown may walk out of
// /home/$GUEST into system directories.
func readInitBusybox(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../image/files/init-busybox.sh")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInitBusyboxPkgCacheReadOnlyOutsideBuild(t *testing.T) {
	script := readInitBusybox(t)
	if strings.Contains(script, `version=9p2000.L,rw hostpkgcache`) {
		t.Fatal("init-busybox.sh mounts hostpkgcache RW unconditionally (cross-VM cache poisoning)")
	}
	// BUILD_MODE must be detected before the pkgcache mount so the mount
	// can be gated on it.
	buildIdx := strings.Index(script, `microvm.build=1) BUILD_MODE=1`)
	pkgIdx := strings.Index(script, `hostpkgcache`)
	if buildIdx < 0 || pkgIdx < 0 || buildIdx > pkgIdx {
		t.Fatalf("BUILD_MODE detection (idx %d) must precede hostpkgcache mount (idx %d)", buildIdx, pkgIdx)
	}
	// Runtime VMs must not even receive the share from Engine.Start;
	// only the recipe builder (recipe.go) mounts it, writable.
	engine, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(engine), `Tag: "hostpkgcache"`) {
		t.Fatal("Engine.Start still shares hostpkgcache with runtime VMs")
	}
}

func TestInitBusyboxGuestSudoOff(t *testing.T) {
	script := readInitBusybox(t)
	if !strings.Contains(script, `microvm.guest_sudo=0`) || !strings.Contains(script, `rm -f /etc/sudoers.d/90-microvm`) {
		t.Fatal("init-busybox.sh must drop /etc/sudoers.d/90-microvm when microvm.guest_sudo=0")
	}
	engine, err := os.ReadFile("engine_start.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(engine), `microvm.guest_sudo=0`) {
		t.Fatal("Engine.Start must pass microvm.guest_sudo=0 when guest_sudo: false")
	}
}

func TestInitBusyboxClonePassesDestAsArgument(t *testing.T) {
	script := readInitBusybox(t)
	// $WS_DEST must reach git clone as a "$1" argument, never interpolated
	// into the su -c string (a path with quotes/$ would inject shell code).
	if strings.Contains(script, `su "$GUEST" -c "PATH=`) {
		t.Fatal("git clone command interpolates $WS_DEST into su -c (shell injection)")
	}
	if !strings.Contains(script, `sh "$WS_DEST"`) || !strings.Contains(script, `git clone /mnt/host "$1"`) {
		t.Fatal("git clone must pass the destination as $1 (explicit sh $0 placeholder) and use \"$1\"")
	}
}

func TestInitBusyboxHostnameFromCmdline(t *testing.T) {
	script := readInitBusybox(t)
	if !strings.Contains(script, `microvm.name=*)`) {
		t.Fatal("init-busybox.sh must read microvm.name= from the cmdline for the guest hostname")
	}
	if strings.Contains(script, "echo microvm >/proc/sys/kernel/hostname") {
		t.Fatal("init-busybox.sh hardcodes the guest hostname to microvm")
	}
	engine, err := os.ReadFile("engine_start.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(engine), `appendCmd += " hostname=" + name`) {
		t.Fatal("buildCmdline must pass hostname=<vm name> on the kernel cmdline")
	}
}

func TestInitBusyboxComposeAutostart(t *testing.T) {
	script := readInitBusybox(t)
	for _, want := range []string{
		`microvm.compose=*)`,
		`mount -t cgroup2`,
		`docker compose -f`,
		`docker info`,
		`command -v docker`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("init-busybox.sh missing %q (compose autostart block)", want)
		}
	}
	// The autostart must run in the background and never gate boot readiness:
	// a slow first image pull must not delay MICROVM_READY / SSH.
	hookIdx := strings.Index(script, `microvm.compose=*)`)
	readyIdx := strings.Index(script, `echo "MICROVM_READY`)
	if hookIdx < 0 || readyIdx < 0 || hookIdx > readyIdx {
		t.Fatalf("compose autostart (idx %d) must precede the MICROVM_READY echo (idx %d)", hookIdx, readyIdx)
	}
	engine, err := os.ReadFile("engine_start.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(engine), `microvm.compose=`) {
		t.Fatal("buildCmdline must pass microvm.compose= when compose: is set")
	}
}

func TestInitBusyboxK3sAutostart(t *testing.T) {
	script := readInitBusybox(t)
	for _, want := range []string{
		`microvm.k3s=1)`,
		`mount -t cgroup2`,
		`k3s server --disable=servicelb >/var/log/k3s.log 2>&1 &`,
		`command -v k3s`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("init-busybox.sh missing %q (k3s autostart block)", want)
		}
	}
	// Backgrounded: first system-image pull can take minutes and must
	// never gate MICROVM_READY / SSH.
	hookIdx := strings.Index(script, `microvm.k3s=1)`)
	readyIdx := strings.Index(script, `echo "MICROVM_READY`)
	if hookIdx < 0 || readyIdx < 0 || hookIdx > readyIdx {
		t.Fatalf("k3s autostart (idx %d) must precede the MICROVM_READY echo (idx %d)", hookIdx, readyIdx)
	}
	engine, err := os.ReadFile("engine_start.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(engine), `microvm.k3s=1`) {
		t.Fatal("buildCmdline must pass microvm.k3s=1 when k3s: is set")
	}
}

func TestInitBusyboxK3sManifestsAutostart(t *testing.T) {
	script := readInitBusybox(t)
	// Preseed via k3s's own deploy controller: stage the workspace
	// manifests into /var/lib/rancher/k3s/server/manifests (isolated
	// microvm/ subdir, refreshed every boot) BEFORE `k3s server`
	// starts, so k3s applies them itself as AddOns. No kubectl call,
	// no waiting for the API.
	for _, want := range []string{
		`microvm.k3s_manifests=*)`,
		`/var/lib/rancher/k3s/server/manifests/microvm`,
		`busybox cp`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("init-busybox.sh missing %q (k3s manifests staging block)", want)
		}
	}
	if strings.Contains(script, `kubectl apply`) {
		t.Fatal("init-busybox.sh must not call kubectl apply (k3s deploy controller applies staged manifests)")
	}
	stageIdx := strings.Index(script, `/var/lib/rancher/k3s/server/manifests/microvm`)
	serverIdx := strings.Index(script, `k3s server --disable=servicelb`)
	if stageIdx < 0 || serverIdx < 0 || stageIdx > serverIdx {
		t.Fatalf("manifest staging (idx %d) must precede `k3s server` start (idx %d)", stageIdx, serverIdx)
	}
	engine, err := os.ReadFile("engine_start.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(engine), `microvm.k3s_manifests=`) {
		t.Fatal("buildCmdline must pass microvm.k3s_manifests= when k3s_manifests: is set")
	}
}

func TestInitBusyboxStartsQemuGa(t *testing.T) {
	script := readInitBusybox(t)
	for _, want := range []string{
		`qemu-ga`,
		`-m virtio-serial`,
		`/dev/virtio-ports/org.qemu.guest_agent.0`,
		`command -v qemu-ga`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("init-busybox.sh missing %q (qemu-ga start block)", want)
		}
	}
	// devtmpfs does not always create the virtio-ports node, so the
	// start must wait for the sysfs entry and mknod the node itself.
	for _, want := range []string{`/sys/class/virtio-ports/`, `mknod /dev/virtio-ports/org.qemu.guest_agent.0`} {
		if !strings.Contains(script, want) {
			t.Fatalf("init-busybox.sh missing %q (virtio-ports node creation)", want)
		}
	}
	// The start must run before the MICROVM_READY echo, but must never
	// gate it: the agent start is backgrounded and best-effort.
	gaIdx := strings.Index(script, `qemu-ga -r`)
	readyIdx := strings.Index(script, `echo "MICROVM_READY`)
	if gaIdx < 0 || readyIdx < 0 || gaIdx > readyIdx {
		t.Fatalf("qemu-ga start (idx %d) must precede the MICROVM_READY echo (idx %d)", gaIdx, readyIdx)
	}
}

func TestInitBusyboxChownGuardedToGuestHome(t *testing.T) {
	script := readInitBusybox(t)
	// Extra-mount and staged-file parent chains may only be chown'd
	// when the target itself lives under /home/$GUEST/.
	for _, guard := range []string{`case "$_tgt" in`, `case "$_dst" in`} {
		if !strings.Contains(script, guard) || !strings.Contains(script, `"/home/$GUEST/"*)`) {
			t.Fatalf("init-busybox.sh missing %q guard for /home/$GUEST/ chown", guard)
		}
	}
	// The staged-file chown must live inside the /home/$GUEST/ case arm:
	// its first occurrence must come after the guard, not before it.
	guardIdx := strings.Index(script, `case "$_dst" in`)
	chownIdx := strings.Index(script, `chown "$GUEST" "$_dst"`)
	if chownIdx < 0 || guardIdx < 0 || chownIdx < guardIdx {
		t.Fatalf("staged-file chown (idx %d) is not guarded by case (idx %d)", chownIdx, guardIdx)
	}
}
