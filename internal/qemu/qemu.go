// Package qemu builds and launches QEMU microVM instances.
package qemu

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// Share is a host directory shared into the guest over virtio-9p.
type Share struct {
	HostPath string
	Tag      string // mount_tag the guest expects (hostshare/hostbootstrap)
}

// PortForward is a host:guest port mapping (qemu's own type, independent of
// the config layer).
type PortForward struct {
	Proto string // "tcp" (default) or "udp"
	Host  int
	Guest int
}

// Launch describes a QEMU instance.
type Launch struct {
	Name         string // unique instance name ("microvm-<vm>"); shown as -name
	Kernel       string // bzImage path
	Append       string // kernel command line
	Machine      string // microvm | q35
	CPU          string // host (default)
	CPUs         int
	Mem          int64  // starting guest RAM (bytes)
	MaxMem       int64  // memory backend size / virtio-mem total (bytes)
	MemMode      string // balloon | virtio-mem
	Disk         string // rootfs ext4 image
	Forwards     []PortForward
	Shares       []Share
	SerialLog    string // log file for the serial console ("" = none)
	SerialSock   string // unix socket path for attaching ("" = none)
	QMPPath      string
	PidFile      string // qemu writes its pid here (-pidfile)
	ConsoleStdio bool   // foreground mode: serial on stdio
	NoReboot     bool
	GPU          bool // gui profile: virtio-gpu (3D via host virglrenderer)
	Audio        bool // gui profile: Intel HDA sound card -> host audio
	AudioCapture bool // gui profile: microphone capture (hda-duplex); false = playback only (hda-output)
	VsockCID     int  // gui profile: vsock guest CID (0 = no vsock device)
}

// sizeArg formats a byte count using an explicit unit suffix. QEMU's machine
// memory check misbehaves when both -m and the backend size are plain byte
// counts (observed on 10.2/microvm), so always pass suffixes when possible.
func sizeArg(n int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n%gib == 0 && n >= gib:
		return fmt.Sprintf("%dG", n/gib)
	case n%mib == 0 && n >= mib:
		return fmt.Sprintf("%dM", n/mib)
	case n%kib == 0 && n >= kib:
		return fmt.Sprintf("%dK", n/kib)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// BuildArgs returns the qemu-system-x86_64 argv for this launch spec.
func BuildArgs(l Launch) ([]string, error) {
	machine := l.Machine
	if machine == "" {
		machine = "microvm"
	}
	dev := func(mmio, pci string) string {
		if machine == "q35" {
			return pci
		}
		return mmio
	}
	cpu := l.CPU
	if cpu == "" {
		cpu = "host"
	}

	// Memory model:
	//  - balloon mode (default): guest boots with exactly l.Mem from a memfd
	//    backend sized to match (QEMU requires the machine backend == -m).
	//    virtio-balloon + free-page reporting steer memory pressure via QMP.
	//  - virtio-mem mode: fixed 256M main RAM plus a virtio-mem device backed
	//    by up to l.MaxMem; the guest sees ~l.Mem at boot (main + requested)
	//    and can grow/shrink towards l.MaxMem from inside the guest.
	const baseRAM = int64(256 * 1024 * 1024)
	if l.MaxMem > 0 && l.Mem > l.MaxMem {
		return nil, fmt.Errorf("mem (%d) greater than max_mem (%d)", l.Mem, l.MaxMem)
	}
	mainRAM := l.Mem
	vmemTotal, vmemRequested := int64(0), int64(0)
	vmem := l.MemMode == "virtio-mem" && l.MaxMem > baseRAM
	if vmem {
		mainRAM = baseRAM
		vmemTotal = align2M(max64(l.MaxMem-baseRAM, 0))
		vmemRequested = min64(align2M(max64(l.Mem-baseRAM, 0)), vmemTotal)
	}

	instName := l.Name
	if instName == "" {
		instName = "microvm"
	}
	args := []string{"-name", instName}
	if l.Machine == "q35" {
		args = append(args, "-machine", "q35,memory-backend=mem0")
	} else {
		args = append(args, "-machine", "microvm,memory-backend=mem0")
	}
	args = append(args, "-cpu", cpu)
	if _, err := os.Stat("/dev/kvm"); err == nil {
		args = append(args, "-enable-kvm")
	}
	mSize := sizeArg(mainRAM)
	if vmem && l.Machine == "q35" {
		// q35 refuses memory devices unless the hotplug address space is
		// reserved up front via maxmem.
		mSize += ",maxmem=" + sizeArg(mainRAM+vmemTotal)
	}
	args = append(args,
		"-smp", strconv.Itoa(max(1, l.CPUs)),
		"-m", mSize,
		"-object", fmt.Sprintf("memory-backend-memfd,id=mem0,size=%s", sizeArg(mainRAM)),
	)
	args = append(args, "-kernel", l.Kernel)
	if l.Append != "" {
		args = append(args, "-append", l.Append)
	}
	args = append(args, "-no-reboot")

	// root disk
	args = append(args,
		"-drive", fmt.Sprintf("file=%s,if=none,id=rootfs,format=raw,cache=none,aio=threads", l.Disk),
		"-device", dev("virtio-blk-device", "virtio-blk-pci")+",drive=rootfs")

	// network (user-mode NAT + host forwards)
	nd := "user,id=net0"
	for _, f := range l.Forwards {
		proto := f.Proto
		if proto == "" {
			proto = "tcp"
		}
		nd += fmt.Sprintf(",hostfwd=%s:127.0.0.1:%d-:%d", proto, f.Host, f.Guest)
	}
	args = append(args, "-netdev", nd, "-device", dev("virtio-net-device", "virtio-net-pci")+",netdev=net0")

	// 9p shares
	for i, s := range l.Shares {
		id := fmt.Sprintf("fs%d", i)
		args = append(args,
			"-fsdev", fmt.Sprintf("local,id=%s,path=%s,security_model=none", id, s.HostPath),
			"-device", dev("virtio-9p-device", "virtio-9p-pci")+fmt.Sprintf(",fsdev=%s,mount_tag=%s", id, s.Tag))
	}

	// memory devices
	switch {
	case vmem:
		// memaddr pins the device region above the 4G boundary: QEMU's
		// auto-assignment picks 0 on the microvm machine (region would
		// overlap main RAM and the guest driver refuses to probe).
		args = append(args,
			"-object", fmt.Sprintf("memory-backend-memfd,id=vmem,size=%s", sizeArg(vmemTotal)),
			"-device", dev("virtio-mem", "virtio-mem-pci")+fmt.Sprintf(
				",memdev=vmem,requested-size=%s,memaddr=4294967296", sizeArg(vmemRequested)),
		)
	default: // balloon
		args = append(args, "-device", dev("virtio-balloon-device", "virtio-balloon-pci")+",free-page-reporting=on")
	}

	// GUI profile: virtio-gpu with virgl (OpenGL 3D) and venus (Vulkan
	// pass-through) backends, both rendered by the host's virglrenderer on the
	// real GPU. GTK4 dropped its GL renderer (needs Vulkan ≥), so venus is what
	// gives hardware-accelerated GTK rendering in the guest. Venus and GL
	// host-memory sharing (blob resources) require the virtio-gpu host memory
	// window (`hostmem`); q35 uses the ICH9 HDA controller for audio.
	if l.GPU {
		args = append(args, "-device",
			dev("virtio-gpu-gl-device", "virtio-gpu-gl-pci")+",venus=on,blob=on,hostmem="+gpuHostMem(l))
	}
	if l.Audio {
		hda := "intel-hda"
		if machine == "q35" {
			hda = "ich9-intel-hda"
		}
		// Codec choice: hda-output is playback-only — the default, so no capture
		// stream is created and the host shows no microphone indicator.
		// audio_capture: true switches to hda-duplex, which adds a microphone
		// capture stream for the guest (the host mic indicator then lights for
		// the VM's lifetime, even while idle — a GNOME false positive).
		codec := "hda-output"
		if l.AudioCapture {
			codec = "hda-duplex"
		}
		args = append(args,
			"-audiodev", "pipewire,id=snd0",
			"-device", hda,
			"-device", codec+",audiodev=snd0",
		)
	}
	// vsock: transport between guest and host for waypipe (GUI display
	// forwarding). The guest connects to the host (CID 2); the host side
	// listens on a vsock port (see the gui helper).
	if l.VsockCID > 0 {
		args = append(args, "-device",
			dev("vhost-vsock-device", "vhost-vsock-pci")+fmt.Sprintf(",guest-cid=%d", l.VsockCID))
	}

	// serial console
	switch {
	case l.ConsoleStdio:
		args = append(args, "-serial", "mon:stdio")
	case l.SerialSock != "":
		cds := []string{"socket", "id=ser0", "path=" + l.SerialSock, "server=on", "wait=off"}
		if l.SerialLog != "" {
			cds = append(cds, "logfile="+l.SerialLog, "logappend=on")
		}
		args = append(args, "-chardev", strings.Join(cds, ","), "-serial", "chardev:ser0")
	case l.SerialLog != "":
		args = append(args, "-serial", "file:"+l.SerialLog)
	default:
		args = append(args, "-serial", "null")
	}

	if l.QMPPath != "" {
		args = append(args, "-qmp", "unix:"+l.QMPPath+",server=on,wait=off")
	}
	if l.PidFile != "" {
		args = append(args, "-pidfile", l.PidFile)
	}
	// GUI profile needs a GL-capable display backend for virtio-gpu-gl (virgl
	// 3D). egl-headless provides EGL/GL with no window; the app itself is
	// displayed separately (waypipe / VNC), not through QEMU's local display.
	display := "none"
	if l.GPU {
		display = "egl-headless,gl=on"
	}
	args = append(args, "-vga", "none", "-display", display, "-daemonize")
	return args, nil
}

// Run launches qemu and returns immediately (QEMU daemonizes).
func Run(l Launch) error {
	args, err := BuildArgs(l)
	if err != nil {
		return err
	}
	cmd := exec.Command("qemu-system-x86_64", args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("qemu launch failed: %w\nargs: %s", err, strings.Join(args, " "))
	}
	return nil
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// gpuHostMem sizes the virtio-gpu host memory window (venus/blob shared GPU
// resources) from the guest memory ceiling, clamped to the documented 256M-8G.
func gpuHostMem(l Launch) string {
	return sizeArg(min64(max64(l.MaxMem, 256<<20), 8<<30))
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// align2M rounds down to a multiple of 2 MiB (virtio-mem block granularity).
func align2M(n int64) int64 {
	const m = 2 * 1024 * 1024
	return n - n%m
}

// SupportedMachine reports whether this QEMU build has the given machine type.
func SupportedMachine(name string) bool {
	out, err := exec.Command("qemu-system-x86_64", "-machine", "help").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, name+" ") || strings.HasPrefix(line, name+"\t") {
			return true
		}
	}
	return false
}
