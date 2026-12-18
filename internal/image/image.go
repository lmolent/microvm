// Package image builds and caches guest rootfs images.
//
// Pipeline: base OCI image (parametric --from/--base) -> container build with
// a provisioning script -> podman export -> rootfs tar -> ext4 disk image
// (mkfs.ext4 -d, no root/loop needed). Everything is content-hashed and cached.
package image

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"microvm/internal/config"
)

//go:embed files
var files embed.FS

// apiVersion bumps invalidate caches when the pipeline changes.
const apiVersion = "1"

// Spec describes the desired guest image.
type Spec struct {
	Base       string   // OCI base tag (debian:trixie-slim, alpine:3.22, ...)
	Prebuilt   string   // when set: this image tag already contains a full rootfs; export only
	VPN        string   // none | wg | tailscale
	SSHUser    string   // guest user name (default guest)
	SSHKeys    []string // public key contents (already resolved from paths)
	Pull       bool     // force re-pull of the base image
	ForceBuild bool     // rebuild even on cache hit
	Logf       func(string, ...any)
}

// Built describes a cached guest image ready for QEMU.
type Built struct {
	RootfsTar string // exported rootfs tar
	DiskImg   string // ext4 disk image built from the rootfs
	InitMode  string // busybox | systemd (detected during provisioning)
	CacheDir  string
	BaseID    string
}

// runtimeCmd is the validated container CLI to use.
type runtimeCmd struct {
	Bin string
}

// DetectRuntime finds a usable container runtime (podman preferred).
func DetectRuntime() (*runtimeCmd, error) {
	var failed []string
	for _, cand := range []struct {
		bin   string
		probe []string
	}{
		{"podman", []string{"info", "--format", "{{.Host.Arch}}"}},
		{"docker", []string{"version", "--format", "{{.Server.Version}}"}},
	} {
		if _, err := exec.LookPath(cand.bin); err != nil {
			failed = append(failed, cand.bin+": not installed")
			continue
		}
		cmd := exec.Command(cand.bin, cand.probe...)
		if out, err := cmd.CombinedOutput(); err != nil {
			failed = append(failed, fmt.Sprintf("%s: %s", cand.bin, strings.TrimSpace(string(out))))
			continue
		}
		return &runtimeCmd{Bin: cand.bin}, nil
	}
	return nil, fmt.Errorf("no usable container runtime found (tried: %s)", strings.Join(failed, "; "))
}

func (r *runtimeCmd) run(logf func(string, ...any), stdout bool, args ...string) error {
	cmd := exec.Command(r.Bin, args...)
	if stdout {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	} else if logf != nil {
		cmd.Stdout = sinkWriter{logf}
		cmd.Stderr = sinkWriter{logf}
	}
	return cmd.Run()
}

func (r *runtimeCmd) out(args ...string) (string, error) {
	cmd := exec.Command(r.Bin, args...)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if ok := asExitError(err, &ee); ok {
			return "", fmt.Errorf("%s %s: %s", r.Bin, strings.Join(args, " "), strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

type sinkWriter struct{ f func(string, ...any) }

func (w sinkWriter) Write(p []byte) (int, error) {
	w.f("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func asExitError(err error, target **exec.ExitError) bool {
	if ee, ok := err.(*exec.ExitError); ok {
		*target = ee
		return true
	}
	return false
}

// Ensure builds (or returns from cache) the guest image for the spec.
func Ensure(spec Spec) (*Built, error) {
	logf := spec.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	rt, err := DetectRuntime()
	if err != nil {
		return nil, err
	}
	if spec.SSHUser == "" {
		spec.SSHUser = "guest"
	}

	base := spec.Base
	if spec.Prebuilt != "" {
		base = spec.Prebuilt
	}
	if base == "" {
		return nil, fmt.Errorf("image spec needs Base or Prebuilt")
	}

	// pull/update base when asked or when absent
	exists, err := rt.out("image", "exists", base)
	_ = exists
	if err != nil || spec.Pull || spec.Prebuilt != "" {
		if !imageExists(rt, base) {
			logf("pulling base image %s ...", base)
			if err := rt.run(logf, false, "pull", base); err != nil {
				return nil, fmt.Errorf("pull %s: %w", base, err)
			}
		} else if spec.Pull || spec.Prebuilt != "" {
			logf("refreshing base image %s ...", base)
			rt.run(logf, false, "pull", base) // best-effort refresh
		}
	}
	baseID, err := rt.out("image", "inspect", "--format", "{{.Id}}", base)
	if err != nil {
		baseID = "unknown"
	}

	prov, err := files.ReadFile("files/provision.sh")
	if err != nil {
		return nil, err
	}
	initSh, err := files.ReadFile("files/init-busybox.sh")
	if err != nil {
		return nil, err
	}
	netStart, err := files.ReadFile("files/microvm-net-start.sh")
	if err != nil {
		return nil, err
	}

	keys := append([]string(nil), spec.SSHKeys...)
	sort.Strings(keys)
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%s\n",
		apiVersion, baseID, spec.VPN, spec.SSHUser, strings.Join(keys, "\n"), 0, prov, initSh, netStart)
	hash := hex.EncodeToString(h.Sum(nil))[:16]

	dir := filepath.Join(config.CacheDir(), "images", hash)
	metaPath := filepath.Join(dir, "meta.json")
	if !spec.ForceBuild {
		if b, err := os.ReadFile(metaPath); err == nil {
			var built Built
			if json.Unmarshal(b, &built) == nil &&
				fileExists(built.RootfsTar) && fileExists(built.DiskImg) {
				built.CacheDir = dir
				built.BaseID = baseID
				logf("image cache hit: %s", dir)
				return &built, nil
			}
		}
	}

	if spec.Prebuilt != "" {
		// export only: image is expected to already contain rootfs + init + ssh
		return exportPrebuilt(rt, spec, dir, baseID, logf)
	}
	return buildProvisioned(rt, spec, dir, hash, baseID, prov, initSh, netStart, logf)
}

func imageExists(rt *runtimeCmd, tag string) bool {
	out, err := rt.out("image", "exists", tag)
	return err == nil && out == "true"
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func buildProvisioned(rt *runtimeCmd, spec Spec, dir, hash, baseID string,
	prov, initSh, netStart []byte, logf func(string, ...any)) (*Built, error) {

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	ctx := filepath.Join(config.CacheDir(), "build", hash)
	if err := os.MkdirAll(ctx, 0o755); err != nil {
		return nil, err
	}
	writeCtx := func(name string, data []byte, mode os.FileMode) string {
		p := filepath.Join(ctx, name)
		if err := os.WriteFile(p, data, mode); err != nil {
			return ""
		}
		return p
	}
	if writeCtx("provision.sh", prov, 0o755) == "" ||
		writeCtx("init", initSh, 0o755) == "" ||
		writeCtx("microvm-net-start", netStart, 0o755) == "" {
		return nil, fmt.Errorf("cannot write build context")
	}
	keysData := []byte(strings.Join(spec.SSHKeys, "\n"))
	if keysData != nil && !strings.HasSuffix(string(keysData), "\n") {
		keysData = append(keysData, '\n')
	}
	writeCtx("ssh-keys.txt", keysData, 0o644)
	options := fmt.Sprintf("BASE=%q\nVPN=%q\nGUEST_USER=%q\n", spec.Base, spec.VPN, spec.SSHUser)
	writeCtx("options", []byte(options), 0o644)

	dockerfile := fmt.Sprintf("FROM %s\n"+
		"COPY provision.sh /usr/local/sbin/microvm-provision\n"+
		"COPY init /init\n"+
		"COPY microvm-net-start /usr/local/sbin/microvm-net-start\n"+
		"COPY ssh-keys.txt /etc/microvm/ssh-keys.txt\n"+
		"COPY options /etc/microvm/options\n", spec.Base)
	if w := writeCtx("Dockerfile", []byte(dockerfile), 0o644); w == "" {
		return nil, fmt.Errorf("cannot write Dockerfile")
	}

	tag := "microvm-build:" + hash
	logf("building image layer from %s ...", spec.Base)
	if err := rt.run(logf, false, "build", "-t", tag, "-f", filepath.Join(ctx, "Dockerfile"), ctx); err != nil {
		return nil, fmt.Errorf("podman build: %w", err)
	}

	name := fmt.Sprintf("microvm-prov-%s-%d", hash[:8], os.Getpid())
	defer rt.run(nil, false, "rm", "-f", name)
	defer rt.run(nil, false, "rmi", tag)

	logf("provisioning (installs packages, user, ssh keys) ...")
	if err := rt.run(logf, false, "create", "--name", name, tag); err != nil {
		return nil, err
	}
	cmd := exec.Command(rt.Bin, "start", "-a", name)
	cmd.Stdout = sinkWriter{logf}
	cmd.Stderr = sinkWriter{logf}
	if err := cmd.Run(); err != nil {
		code, _ := rt.out("inspect", "--format", "{{.State.ExitCode}}", name)
		return nil, fmt.Errorf("provisioning failed (exit %s): %w — see output above", code, err)
	}

	rootfsTar := filepath.Join(dir, "rootfs.tar")
	logf("exporting rootfs ...")
	if err := rt.run(logf, false, "export", "-o", rootfsTar, name); err != nil {
		return nil, fmt.Errorf("podman export: %w", err)
	}

	initMode := "busybox"
	if merr := copyFromContainer(rt, name, "/etc/microvm/init-mode", filepath.Join(dir, "init-mode")); merr == nil {
		if b, rerr := os.ReadFile(filepath.Join(dir, "init-mode")); rerr == nil {
			initMode = strings.TrimSpace(string(b))
		}
	}
	if initMode == "" {
		initMode = "busybox"
	}

	built := &Built{
		RootfsTar: rootfsTar,
		InitMode:  initMode,
		CacheDir:  dir,
		BaseID:    baseID,
	}
	if err := buildDisk(built, logf); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	b, _ := json.MarshalIndent(built, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o644); err != nil {
		return nil, err
	}
	return built, nil
}

func copyFromContainer(rt *runtimeCmd, name, src, dst string) error {
	cmd := exec.Command(rt.Bin, "cp", name+":"+src, dst)
	return cmd.Run()
}

func exportPrebuilt(rt *runtimeCmd, spec Spec, dir, baseID string, logf func(string, ...any)) (*Built, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	name := fmt.Sprintf("microvm-exp-%d", os.Getpid())
	defer rt.run(nil, false, "rm", "-f", name)
	if err := rt.run(logf, false, "create", "--name", name, spec.Prebuilt); err != nil {
		return nil, err
	}
	rootfsTar := filepath.Join(dir, "rootfs.tar")
	if err := rt.run(logf, false, "export", "-o", rootfsTar, name); err != nil {
		return nil, err
	}
	built := &Built{
		RootfsTar: rootfsTar,
		InitMode:  "auto", // prebuilt images: unknown, let engine probe/init decide
		CacheDir:  dir,
		BaseID:    baseID,
	}
	if err := buildDisk(built, logf); err != nil {
		return nil, err
	}
	b, _ := json.MarshalIndent(built, "", "  ")
	os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o644) //nolint:errcheck
	return built, nil
}

// buildDisk turns rootfs.tar into an ext4 image with mkfs.ext4 -d (no root,
// no loop device). Files end up owned by the invoking uid inside the image;
// the guest provisions its user accordingly (documented in README).
func buildDisk(b *Built, logf func(string, ...any)) error {
	img := filepath.Join(b.CacheDir, "rootfs.img")
	if fileExists(img) {
		b.DiskImg = img
		return nil
	}
	extract := b.CacheDir + "-extract"
	os.RemoveAll(extract)
	if err := os.MkdirAll(extract, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(extract)
	logf("extracting rootfs for disk image ...")
	tar := exec.Command("tar", "-xf", b.RootfsTar, "-C", extract)
	if out, err := tar.CombinedOutput(); err != nil {
		return fmt.Errorf("extract rootfs: %w\n%s", err, out)
	}
	used, err := dirSize(extract)
	if err != nil {
		return err
	}
	// 1.5x headroom + 256M, min 512M, rounded to MiB
	size := used + used/2 + 256*1024*1024
	if size < 512*1024*1024 {
		size = 512 * 1024 * 1024
	}
	size = ((size + (1 << 20) - 1) / (1 << 20)) * (1 << 20)
	f, err := os.OpenFile(img, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		return err
	}
	f.Close()
	logf("creating ext4 disk (%d MB) ...", size>>20)
	cmd := exec.Command("mkfs.ext4", "-q", "-F", "-d", extract, "-L", "rootfs", img)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("mkfs.ext4: %w\n%s", err, out)
	}
	b.DiskImg = img
	return nil
}

func dirSize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries don't matter for sizing
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			total += fi.Size()
		}
		return nil
	})
	return total, err
}

// NumProcs is exported for reuse (build jobs).
func NumProcs() int { return runtime.NumCPU() }
