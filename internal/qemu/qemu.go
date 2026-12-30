// Package qemu builds and launches QEMU microVM instances.
package qemu

import (
	"fmt"
	"net"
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

// VirtioFS describes a vhost-user-fs (virtiofs) share served by a virtiofsd
// daemon the engine started separately. QEMU connects to the daemon's
// vhost-user socket; the guest mounts the advertised tag. Requires a shared
// memory backend (share=on), which BuildArgs adds automatically.
type VirtioFS struct {
	Socket string // vhost-user unix socket virtiofsd listens on
	Tag    string // mount tag the guest expects (hostshare)
}

// PortForward is a host:guest port mapping (qemu's own type, independent of
// the config source).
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
	Disk         string // rootfs qcow2 (per-VM overlay) or base image for ephemeral
	Snapshot     bool   // ephemeral: write to a temp file instead of Disk (discard on stop)
	Forwards     []PortForward
	NetCIDR      string // user-net subnet (e.g. "10.7.0.0/24"); "" = QEMU default 10.0.2.0/24
	Shares       []Share
	VirtioFS     *VirtioFS // vhost-user-fs workspace share (nil = 9p only)
	SerialLog    string    // log file for the serial console ("" = none)
	SerialSock   string    // unix socket path for attaching ("" = none)
	QMPPath      string
	QGAPath      string // QEMU Guest Agent unix socket; non-empty adds the virtio-serial chardev + port
	PidFile      string // qemu writes its pid here (-pidfile)
	ConsoleStdio bool   // foreground mode: serial on stdio
	NoReboot     bool
	NoDaemonize  bool // run in the foreground (wait for exit) instead of -daemonize — used by the recipe builder
	GPU          bool // gui profile: virtio-gpu (3D via host virglrenderer)
	Audio        bool // gui profile: Intel HDA sound card -> host audio
	AudioCapture bool // gui profile: microphone capture (hda-duplex); false = playback only (hda-output)
	VsockCID     int  // gui profile: vsock guest CID (0 = no vsock device)
	// EgressSock, when set, replaces the user-mode netdev with a stream
	// netdev to the host egress broker (egress: balanced|deny). Host
	// forwards are then served by the broker, not QEMU.
	EgressSock string
}

// qprop escapes a value embedded in a comma-separated QEMU property
// list: a literal `,` or `=` in a path would otherwise be parsed as
// a new property (injection), and `'`/`\` must be escaped too. QEMU's
// QemuOpts escapes a comma by doubling it (`,,`), not with a backslash.
func qprop(v string) string {
	if !strings.ContainsAny(v, ",='\\") {
		return v
	}
	r := strings.NewReplacer("\\", "\\\\", ",", ",,", "=", "\\=", "'", "\\'")
	return r.Replace(v)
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
	// A NUL or newline in a path would corrupt argv / the kernel cmdline
	// word-split; reject instead of letting QEMU fail obscurely.
	for _, p := range []struct{ field, v string }{
		{"Kernel", l.Kernel}, {"Disk", l.Disk}, {"SerialLog", l.SerialLog},
		{"SerialSock", l.SerialSock}, {"QMPPath", l.QMPPath}, {"QGAPath", l.QGAPath}, {"PidFile", l.PidFile},
	} {
		if strings.ContainsAny(p.v, "\x00\n") {
			return nil, fmt.Errorf("qemu %s contains NUL or newline", p.field)
		}
	}
	for _, s := range l.Shares {
		if strings.ContainsAny(s.HostPath, "\x00\n") {
			return nil, fmt.Errorf("qemu share %s path contains NUL or newline", s.Tag)
		}
	}
	if l.VirtioFS != nil && strings.ContainsAny(l.VirtioFS.Socket, "\x00\n") {
		return nil, fmt.Errorf("qemu virtiofs socket contains NUL or newline")
	}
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
	//    virtio-balloon + free-page reporting: the guest sees the full mem
	//    (no OOM cap) and returns idle pages to the host automatically.
	//  - virtio-mem mode: fixed 256M main RAM plus a virtio-mem device backed
	//    by up to l.MaxMem; the guest sees ~l.Mem at boot (main + requested).
	//    The requested-size is a host-side QOM property: the guest cannot
	//    grow into max_mem on its own — resize via QMP (microvm mem).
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
	// vhost-user-fs requires the guest memory to be shareable with the
	// virtiofsd process (memfd + share=on); without it QEMU refuses the device.
	shareOn := ""
	if l.VirtioFS != nil {
		shareOn = ",share=on"
	}
	args = append(args,
		"-smp", strconv.Itoa(max(1, l.CPUs)),
		"-m", mSize,
		"-object", fmt.Sprintf("memory-backend-memfd,id=mem0,size=%s%s", sizeArg(mainRAM), shareOn),
	)
	args = append(args, "-kernel", l.Kernel)
	if l.Append != "" {
		args = append(args, "-append", l.Append)
	}
	args = append(args, "-no-reboot")

	// root disk: a qcow2 image — the per-VM overlay backed by the shared
	// immutable base, or the base itself for ephemeral runs. discard=unmap +
	// detect-zeroes=unmap let guest TRIMs punch holes back into the host file
	// (elastic disk); the base stays read-only so many VMs share it safely.
	args = append(args,
		"-drive", fmt.Sprintf("file=%s,if=none,id=rootfs,format=qcow2,cache=none,aio=threads,discard=unmap,detect-zeroes=unmap", qprop(l.Disk)),
		"-device", dev("virtio-blk-device", "virtio-blk-pci")+",drive=rootfs")
	if l.Snapshot {
		args = append(args, "-snapshot")
	}

	// network: user-mode NAT + host forwards, or the egress broker
	// stream netdev (egress: balanced|deny; forwards handled broker-side).
	if l.EgressSock != "" {
		args = append(args, "-netdev",
			fmt.Sprintf("stream,id=net0,addr.type=unix,addr.path=%s", qprop(l.EgressSock)),
			"-device", dev("virtio-net-device", "virtio-net-pci")+",netdev=net0")
	} else {
		nd := "user,id=net0"
		if l.NetCIDR != "" {
			nd += ",net=" + l.NetCIDR
			// Pin the DHCP start to base+15 so slirp's hostfwd uses
			// the lease address from the start (its default guest
			// IP stays 10.0.2.15 otherwise).
			if ip, _, err := net.ParseCIDR(l.NetCIDR); err == nil && ip.To4() != nil {
				b := ip.To4()
				b[3] = 15
				nd += ",dhcpstart=" + b.String()
			}
		}
		for _, f := range l.Forwards {
			proto := f.Proto
			if proto == "" {
				proto = "tcp"
			}
			if l.NetCIDR != "" {
				// Pin the guest IP explicitly (base+15, the
				// dhcpstart above): slirp's lease-tracked
				// guest_ip loses hostfwd delivery when a
				// second user-net instance starts.
				if ip, _, err := net.ParseCIDR(l.NetCIDR); err == nil && ip.To4() != nil {
					b := ip.To4()
					b[3] = 15
					nd += fmt.Sprintf(",hostfwd=%s:127.0.0.1:%d-%s:%d", proto, f.Host, b.String(), f.Guest)
					continue
				}
			}
			nd += fmt.Sprintf(",hostfwd=%s:127.0.0.1:%d-:%d", proto, f.Host, f.Guest)
		}
		args = append(args, "-netdev", nd, "-device", dev("virtio-net-device", "virtio-net-pci")+",netdev=net0")
	}

	// 9p shares
	for i, s := range l.Shares {
		id := fmt.Sprintf("fs%d", i)
		args = append(args,
			"-fsdev", fmt.Sprintf("local,id=%s,path=%s,security_model=none", id, qprop(s.HostPath)),
			"-device", dev("virtio-9p-device", "virtio-9p-pci")+fmt.Sprintf(",fsdev=%s,mount_tag=%s", id, s.Tag))
	}

	// virtiofs (vhost-user-fs): QEMU connects to the virtiofsd daemon's socket.
	// The device follows the machine's bus: vhost-user-fs-pci on q35,
	// vhost-user-fs-device (virtio-mmio) on the microvm machine.
	if l.VirtioFS != nil {
		args = append(args,
			"-chardev", "socket,id=char_vfs0,path="+qprop(l.VirtioFS.Socket),
			"-device", dev("vhost-user-fs-device", "vhost-user-fs-pci")+
				",chardev=char_vfs0,tag="+l.VirtioFS.Tag+",queue-size=1024")
	}

	// memory devices
	switch {
	case vmem:
		// memaddr pins the device region above the 4G boundary: QEMU's
		// auto-assignment picks 0 on the microvm machine (region would
		// overlap main RAM and the guest driver refuses to probe).
		args = append(args,
			"-object", fmt.Sprintf("memory-backend-memfd,id=vmem,size=%s%s", sizeArg(vmemTotal), shareOn),
			"-device", dev("virtio-mem", "virtio-mem-pci")+fmt.Sprintf(
				",id=vmem0,memdev=vmem,requested-size=%s,memaddr=4294967296", sizeArg(vmemRequested)),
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

	// QEMU Guest Agent: a socket chardev plus its virtserialport, so the
	// guest's qemu-ga can be reached over virtio-serial (server=on, wait=off:
	// QEMU listens without blocking boot on a client). The port name is the
	// fixed channel the guest agent's udev rules look for.
	if l.QGAPath != "" {
		args = append(args,
			"-chardev", "socket,id=qga0,path="+qprop(l.QGAPath)+",server=on,wait=off",
			"-device", dev("virtio-serial-device", "virtio-serial-pci"),
			"-device", "virtserialport,chardev=qga0,name=org.qemu.guest_agent.0")
	}

	// serial console
	switch {
	case l.ConsoleStdio:
		args = append(args, "-serial", "mon:stdio")
	case l.SerialSock != "":
		cds := []string{"socket", "id=ser0", "path=" + qprop(l.SerialSock), "server=on", "wait=off"}
		if l.SerialLog != "" {
			cds = append(cds, "logfile="+qprop(l.SerialLog), "logappend=on")
		}
		args = append(args, "-chardev", strings.Join(cds, ","), "-serial", "chardev:ser0")
	case l.SerialLog != "":
		args = append(args, "-serial", "file:"+l.SerialLog)
	default:
		args = append(args, "-serial", "null")
	}

	if l.QMPPath != "" {
		args = append(args, "-qmp", "unix:"+qprop(l.QMPPath)+",server=on,wait=off")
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
	args = append(args, "-vga", "none", "-display", display)
	if !l.NoDaemonize {
		args = append(args, "-daemonize")
	}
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
