package qemu

import (
	"strings"
	"testing"
)

func TestQPropDoublesComma(t *testing.T) {
	// QEMU QemuOpts escapes a comma by doubling it, not with a backslash.
	if got := qprop("/data/a,b.qcow2"); got != "/data/a,,b.qcow2" {
		t.Fatalf("qprop(comma) = %q, want doubled comma", got)
	}
	if got := qprop("/plain/path"); got != "/plain/path" {
		t.Fatalf("qprop(plain) = %q, want unchanged", got)
	}
	if got := qprop("/data/a=b"); !strings.Contains(got, "=") {
		t.Fatalf("qprop(=) = %q, want = preserved", got)
	}
}

func TestBuildArgsCommaPath(t *testing.T) {
	args, err := BuildArgs(Launch{
		Name: "microvm-x", Kernel: "/k/vmlinuz", Disk: "/d/a,b.qcow2",
		Machine: "q35", CPUs: 1, Mem: 1 << 30, MaxMem: 1 << 30,
		Shares: []Share{{HostPath: "/home/u/my,dir", Tag: "hostshare"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "file=/d/a,,b.qcow2") {
		t.Fatalf("disk comma not doubled in argv: %v", args)
	}
	if !strings.Contains(joined, "path=/home/u/my,,dir") {
		t.Fatalf("share comma not doubled in argv: %v", args)
	}
}

func TestBuildArgsMachineForms(t *testing.T) {
	base := Launch{Name: "microvm-x", Kernel: "/k/vmlinuz", Disk: "/d/a.qcow2", CPUs: 1, Mem: 1 << 30, MaxMem: 2 << 30}
	mmio, err := BuildArgs(base) // Machine "" defaults to microvm
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(mmio, " "), "virtio-blk-device") || !strings.Contains(strings.Join(mmio, " "), "virtio-balloon-device") {
		t.Fatalf("microvm machine should use virtio-mmio device forms: %v", mmio)
	}
	q35 := base
	q35.Machine = "q35"
	pci, err := BuildArgs(q35)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(pci, " "), "virtio-blk-pci") || !strings.Contains(strings.Join(pci, " "), "virtio-balloon-pci") {
		t.Fatalf("q35 should use -pci device forms: %v", pci)
	}
}

func TestBuildArgsVirtioMemVsBalloon(t *testing.T) {
	base := Launch{Name: "microvm-x", Kernel: "/k/vmlinuz", Disk: "/d/a.qcow2", Machine: "q35", CPUs: 1, Mem: 1 << 30, MaxMem: 4 << 30}
	balloonArgs, err := BuildArgs(base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(balloonArgs, " "), "virtio-balloon-pci") || strings.Contains(strings.Join(balloonArgs, " "), "virtio-mem") {
		t.Fatalf("default mem mode should be balloon, no virtio-mem: %v", balloonArgs)
	}
	vmem := base
	vmem.MemMode = "virtio-mem"
	vmemArgs, err := BuildArgs(vmem)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(vmemArgs, " "), "virtio-mem-pci") || strings.Contains(strings.Join(vmemArgs, " "), "virtio-balloon") {
		t.Fatalf("virtio-mem mode should use virtio-mem, no balloon: %v", vmemArgs)
	}
}

func TestBuildArgsMicrovmMMIOBudget(t *testing.T) {
	// The microvm machine has 8 virtio-mmio slots. A maximal default VM
	// (blk, net, balloon, 3 9p shares, virtiofs, vsock) must stay <= 8.
	args, err := BuildArgs(Launch{
		Name: "microvm-x", Kernel: "/k/vmlinuz", Disk: "/d/a.qcow2",
		Machine: "microvm", CPUs: 1, Mem: 1 << 30, MaxMem: 1 << 30,
		Shares: []Share{
			{HostPath: "/a", Tag: "hostbootstrap"},
			{HostPath: "/b", Tag: "hostvpn"},
			{HostPath: "/c", Tag: "hostfiles"},
		},
		VirtioFS: &VirtioFS{Socket: "/tmp/vfs.sock", Tag: "hostshare"},
		VsockCID: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	mmio := 0
	for i, a := range args {
		if a == "-device" && i+1 < len(args) && strings.Contains(args[i+1], "-device,") {
			mmio++
		}
	}
	if mmio > 8 {
		t.Fatalf("microvm machine: %d virtio-mmio devices, budget is 8: %v", mmio, args)
	}
}

func TestBuildArgsEgressStreamNetdev(t *testing.T) {
	args, err := BuildArgs(Launch{
		Name: "microvm-x", Kernel: "/k/vmlinuz", Disk: "/d/a.qcow2",
		Machine: "q35", CPUs: 1, Mem: 1 << 30, MaxMem: 1 << 30,
		Forwards:   []PortForward{{Proto: "tcp", Host: 2222, Guest: 22}},
		EgressSock: "/state/devbox/egress/net.sock",
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-netdev stream,id=net0,addr.type=unix,addr.path=/state/devbox/egress/net.sock") {
		t.Fatalf("expected stream netdev to broker socket, got: %v", args)
	}
	if strings.Contains(joined, "hostfwd") {
		t.Fatalf("stream netdev must not carry hostfwd (broker serves forwards): %v", args)
	}
}

func TestBuildArgsUserNetCIDR(t *testing.T) {
	args, err := BuildArgs(Launch{
		Name: "microvm-x", Kernel: "/k/vmlinuz", Disk: "/d/a.qcow2",
		Machine: "q35", CPUs: 1, Mem: 1 << 30, MaxMem: 1 << 30,
		NetCIDR:  "10.42.0.0/24",
		Forwards: []PortForward{{Proto: "tcp", Host: 2222, Guest: 22}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(args, " "); !strings.Contains(joined, "-netdev user,id=net0,net=10.42.0.0/24,dhcpstart=10.42.0.15,hostfwd=tcp:127.0.0.1:2222-10.42.0.15:22") {
		t.Fatalf("expected user netdev with net= + hostfwd, got: %v", args)
	}
}

func TestBuildArgsQGAPath(t *testing.T) {
	base := Launch{Name: "microvm-x", Kernel: "/k/vmlinuz", Disk: "/d/a.qcow2", Machine: "q35", CPUs: 1, Mem: 1 << 30, MaxMem: 1 << 30}
	withQGA := base
	withQGA.QGAPath = "/state/vm/qga.sock"
	args, err := BuildArgs(withQGA)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"id=qga0,path=/state/vm/qga.sock,server=on,wait=off",
		"virtio-serial-pci",
		"virtserialport,chardev=qga0,name=org.qemu.guest_agent.0",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("QGAPath set: expected %q in argv, got: %v", want, args)
		}
	}
	// No QGAPath: no guest-agent chardev or port anywhere.
	noQGA, err := BuildArgs(base)
	if err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(noQGA, " "); strings.Contains(joined, "qga0") || strings.Contains(joined, "virtserialport") {
		t.Fatalf("empty QGAPath must not add QGA devices: %v", noQGA)
	}
	// NUL/newline in QGAPath is rejected like the other paths.
	bad := base
	bad.QGAPath = "/bad\npath"
	if _, err := BuildArgs(bad); err == nil {
		t.Fatal("QGAPath with newline: expected error")
	}
}

func TestBuildArgsRejectsControlCharsInPaths(t *testing.T) {
	base := Launch{Name: "microvm-x", Kernel: "/k/vmlinuz", Disk: "/d/a.qcow2", Machine: "q35", CPUs: 1, Mem: 1 << 30, MaxMem: 1 << 30}
	for field, mutate := range map[string]func(*Launch){
		"Kernel":  func(l *Launch) { l.Kernel = "/k/bad\nkernel" },
		"Disk":    func(l *Launch) { l.Disk = "/d/bad\x00.qcow2" },
		"QGAPath": func(l *Launch) { l.QGAPath = "/state/bad\x00qga.sock" },
		"Share":   func(l *Launch) { l.Shares = []Share{{HostPath: "/x\n", Tag: "t"}} },
	} {
		l := base
		mutate(&l)
		if _, err := BuildArgs(l); err == nil {
			t.Fatalf("BuildArgs with control char in %s: expected error", field)
		}
	}
	if _, err := BuildArgs(base); err != nil {
		t.Fatalf("clean Launch rejected: %v", err)
	}
}
