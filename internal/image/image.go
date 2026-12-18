// Package image builds and caches guest rootfs images.
//
// Pipeline: template (Containerfile with a base image) -> podman build with
// provisioning baked in at build time -> podman create + export -> rootfs
// tar -> ext4 disk image (mkfs.ext4 -d under `podman unshare`, so files are
// root-owned without needing a root host). Everything is content-hashed and
// cached.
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
	"sort"
	"strings"

	"microvm/internal/config"
	"microvm/templates"
)

//go:embed files
var files embed.FS

// apiVersion bumps invalidate caches when the pipeline changes.
const apiVersion = "2"

// Spec describes the desired guest image.
type Spec struct {
	Template   string   // template name (debian, ubuntu, alpine, ...)
	VPN        string   // none | wg | tailscale
	SSHUser    string   // guest user name (default guest)
	SSHKeys    []string // public key contents (already resolved from paths)
	HostUID    int      // host user uid — guest user is matched to it so RW shares work
	HostGID    int      // host user gid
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
	Template  string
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
	if spec.Template == "" {
		return nil, fmt.Errorf("image spec needs Template")
	}

	tmpl, tmplSrc, err := templates.Resolve(spec.Template)
	if err != nil {
		return nil, err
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
	udhcpc, err := files.ReadFile("files/udhcpc-default.script")
	if err != nil {
		return nil, err
	}

	keys := append([]string(nil), spec.SSHKeys...)
	sort.Strings(keys)
	// The template owns FROM + pre-provisioning customization; the pipeline
	// appends provisioning (baked in at build time) and the runtime bits.
	dockerfile := tmpl +
		"COPY provision.sh /usr/local/sbin/microvm-provision\n" +
		"COPY ssh-keys.txt /etc/microvm/ssh-keys.txt\n" +
		"COPY options /etc/microvm/options\n" +
		"RUN /usr/local/sbin/microvm-provision\n" +
		"COPY init /init\n" +
		"COPY microvm-net-start /usr/local/sbin/microvm-net-start\n" +
		"COPY udhcpc-default.script /usr/share/udhcpc/default.script\n" +
		"CMD [\"/init\"]\n"
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%d\x00%s\x00%s\x00%s\x00%s\x00%s\n",
		apiVersion, spec.Template, tmplSrc, spec.VPN, spec.SSHUser, strings.Join(keys, "\n"),
		spec.HostUID, spec.HostGID, prov, initSh, netStart, udhcpc, dockerfile)
	hash := hex.EncodeToString(h.Sum(nil))[:16]

	dir := filepath.Join(config.CacheDir(), "images", hash)
	metaPath := filepath.Join(dir, "meta.json")
	if !spec.ForceBuild {
		if b, err := os.ReadFile(metaPath); err == nil {
			var built Built
			if json.Unmarshal(b, &built) == nil &&
				fileExists(built.RootfsTar) && fileExists(built.DiskImg) {
				built.CacheDir = dir
				logf("image cache hit: %s", dir)
				return &built, nil
			}
		}
	}
	return buildProvisioned(rt, spec, dir, hash, tmpl, prov, initSh, netStart, udhcpc, dockerfile, logf)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func buildProvisioned(rt *runtimeCmd, spec Spec, dir, hash, tmpl string,
	prov, initSh, netStart, udhcpc []byte, dockerfile string, logf func(string, ...any)) (*Built, error) {

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ctx := filepath.Join(config.CacheDir(), "build", hash)
	if err := os.MkdirAll(ctx, 0o700); err != nil {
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
		writeCtx("microvm-net-start", netStart, 0o755) == "" ||
		writeCtx("udhcpc-default.script", udhcpc, 0o755) == "" {
		return nil, fmt.Errorf("cannot write build context")
	}
	keysData := []byte(strings.Join(spec.SSHKeys, "\n"))
	if keysData != nil && !strings.HasSuffix(string(keysData), "\n") {
		keysData = append(keysData, '\n')
	}
	writeCtx("ssh-keys.txt", keysData, 0o644)
	options := fmt.Sprintf("TEMPLATE=%q\nVPN=%q\nGUEST_USER=%q\nHOST_UID=%d\nHOST_GID=%d\n",
		spec.Template, spec.VPN, spec.SSHUser, spec.HostUID, spec.HostGID)
	writeCtx("options", []byte(options), 0o644)

	if w := writeCtx("Containerfile", []byte(dockerfile), 0o644); w == "" {
		return nil, fmt.Errorf("cannot write Containerfile")
	}

	tag := "microvm-build:" + hash
	logf("building guest image from template %q ...", spec.Template)
	buildArgs := []string{"build", "-t", tag, "-f", filepath.Join(ctx, "Containerfile")}
	if spec.Pull {
		buildArgs = append(buildArgs, "--pull-always")
	}
	buildArgs = append(buildArgs, ctx)
	if err := rt.run(logf, false, buildArgs...); err != nil {
		return nil, fmt.Errorf("podman build: %w", err)
	}
	baseID, err := rt.out("image", "inspect", "--format", "{{.Id}}", tag)
	if err != nil {
		baseID = "unknown"
	}

	name := fmt.Sprintf("microvm-exp-%s-%d", hash[:8], os.Getpid())
	defer rt.run(nil, false, "rm", "-f", name)
	defer rt.run(nil, false, "rmi", tag)

	// Export the fully provisioned filesystem without starting the container.
	logf("exporting rootfs ...")
	if err := rt.run(logf, false, "create", "--name", name, tag); err != nil {
		return nil, err
	}
	rootfsTar := filepath.Join(dir, "rootfs.tar")
	if err := rt.run(logf, false, "export", "-o", rootfsTar, name); err != nil {
		return nil, fmt.Errorf("podman export: %w", err)
	}

	initMode := "busybox"
	if b, err := readFromTar(rootfsTar, "etc/microvm/init-mode"); err == nil {
		if m := strings.TrimSpace(string(b)); m != "" {
			initMode = m
		}
	}

	built := &Built{
		RootfsTar: rootfsTar,
		InitMode:  initMode,
		CacheDir:  dir,
		BaseID:    baseID,
		Template:  spec.Template,
	}
	if err := buildDisk(rt, built, logf); err != nil {
		return nil, err
	}
	b, _ := json.MarshalIndent(built, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o600); err != nil {
		return nil, err
	}
	return built, nil
}

// readFromTar extracts a single file from a tar archive (member paths may
// or may not carry a ./ prefix depending on the producer).
func readFromTar(tarPath, member string) ([]byte, error) {
	for _, m := range []string{member, "./" + member} {
		cmd := exec.Command("tar", "-xf", tarPath, "-O", m)
		if out, err := cmd.Output(); err == nil {
			return out, nil
		}
	}
	return nil, fmt.Errorf("member %s not found in %s", member, tarPath)
}

// buildDisk turns rootfs.tar into an ext4 image with mkfs.ext4 -d (no root,
// no loop device). Under `podman unshare` extraction and mkfs both run as
// uid 0 inside the namespace, so ownership and setuid bits (sudo!) survive
// into the image. Without a user-namespace-capable runtime, a non-root tar
// drops setuid bits and files keep the invoking uid.
func buildDisk(rt *runtimeCmd, b *Built, logf func(string, ...any)) error {
	img := filepath.Join(b.CacheDir, "rootfs.img")
	if fileExists(img) {
		b.DiskImg = img
		return nil
	}
	extract := b.CacheDir + "-extract"
	os.RemoveAll(extract)
	if err := os.MkdirAll(extract, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(extract)
	logf("extracting rootfs for disk image ...")
	if rt.Bin == "podman" {
		if out, err := exec.Command(rt.Bin, "unshare", "tar", "-xf", b.RootfsTar, "-C", extract).CombinedOutput(); err != nil {
			return fmt.Errorf("extract rootfs: %w\n%s", err, out)
		}
	} else {
		tar := exec.Command("tar", "-xf", b.RootfsTar, "-C", extract)
		if out, err := tar.CombinedOutput(); err != nil {
			return fmt.Errorf("extract rootfs: %w\n%s", err, out)
		}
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
	f, err := os.OpenFile(img, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		return err
	}
	f.Close()
	logf("creating ext4 disk (%d MB) ...", size>>20)
	mkfsArgs := []string{"mkfs.ext4", "-q", "-F", "-d", extract, "-L", "rootfs", img}
	var cmd *exec.Cmd
	if rt.Bin == "podman" {
		cmd = exec.Command(rt.Bin, append([]string{"unshare"}, mkfsArgs...)...)
	} else {
		cmd = exec.Command(mkfsArgs[0], mkfsArgs[1:]...)
	}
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
