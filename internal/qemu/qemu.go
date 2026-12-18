// Package qemu builds and launches QEMU microVM instances.
package qemu

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"microvm/internal/config"
)

// Share is a host directory shared into the guest over virtio-9p.
type Share struct {
	HostPath string
	Tag      string // mount_tag the guest expects (hostshare/hostbootstrap)
}

// Launch describes a QEMU instance.
type Launch struct {
	Kernel       string // bzImage path
	Append       string // kernel command line
	CmdLine      string // alternate: pre-computed command line (unused when empty)
	Machine      string // microvm | q35
	CPU          string // host (default)
	CPUs         int
	Mem          int64  // starting guest RAM (bytes)
	MaxMem       int64  // memory backend size / virtio-mem total (bytes)
	MemMode      string // balloon | virtio-mem
	Disk         string // rootfs ext4 image
	Forwards     []config.Forward
	Shares       []Share
	SerialLog    string // log file for the serial console ("" = none)
	SerialSock   string // unix socket path for attaching ("" = none)
	QMPPath      string
	ConsoleStdio bool // foreground mode: serial on stdio
	NoReboot     bool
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

	// memory backend: sized for the ceiling so both ballooning and virtio-mem
	// can hand memory to the guest without hotplug of the backend itself
	backend := l.MaxMem
	if backend <= 0 {
		backend = l.Mem
	}
	if l.Mem > backend {
		return nil, fmt.Errorf("mem (%d) greater than max_mem (%d)", l.Mem, backend)
	}

	args := []string{"-name", "microvm"}
	if l.Machine == "q35" {
		args = append(args, "-machine", "q35,memory-backend=mem0")
	} else {
		args = append(args, "-machine", "microvm,memory-backend=mem0")
	}
	args = append(args, "-cpu", cpu)
	if _, err := os.Stat("/dev/kvm"); err == nil {
		args = append(args, "-enable-kvm")
	}
	args = append(args,
		"-smp", strconv.Itoa(max(1, l.CPUs)),
		"-m", fmt.Sprintf("%d", l.Mem),
		"-object", fmt.Sprintf("memory-backend-memfd,id=mem0,size=%d", backend),
	)
	args = append(args, "-kernel", l.Kernel)
	if l.Append != "" {
		args = append(args, "-append", l.Append)
	}
	args = append(args, "-no-reboot")
	if l.NoReboot {
		args = append(args, "-no-shutdown")
	}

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
			"-fsdev", fmt.Sprintf("local,id=%s,path=%s,security_model=mapped-xattr", id, s.HostPath),
			"-device", dev("virtio-9p-device", "virtio-9p-pci")+fmt.Sprintf(",fsdev=%s,mount_tag=%s", id, s.Tag))
	}

	// memory
	switch l.MemMode {
	case "virtio-mem":
		unplugged := backend - l.Mem
		if unplugged < 0 {
			unplugged = 0
		}
		args = append(args, "-device", dev("virtio-mem", "virtio-mem-pci")+
			fmt.Sprintf(",memdev=mem0,unplugged-size=%d", unplugged))
	default: // balloon
		args = append(args, "-device", dev("virtio-balloon-device", "virtio-balloon-pci")+",free-page-reporting=on")
	}

	// serial console
	switch {
	case l.ConsoleStdio:
		args = append(args, "-serial", "mon:stdio")
	default:
		cds := []string{"socket"}
		if l.SerialSock != "" {
			cds = append(cds, "id=ser0", "path="+l.SerialSock, "server=on", "wait=off")
		}
		if l.SerialLog != "" {
			cds = append(cds, "logfile="+l.SerialLog, "logfile-append")
		}
		// a single chardev can do both socket + logfile
		args = append(args, "-chardev", strings.Join(cds, ","), "-serial", "chardev:ser0")
	}

	if l.QMPPath != "" {
		args = append(args, "-qmp", "unix:"+l.QMPPath+",server=on,wait=off")
	}
	args = append(args, "-display", "none", "-daemonize")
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
