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

func TestBuildArgsRejectsControlCharsInPaths(t *testing.T) {
	base := Launch{Name: "microvm-x", Kernel: "/k/vmlinuz", Disk: "/d/a.qcow2", Machine: "q35", CPUs: 1, Mem: 1 << 30, MaxMem: 1 << 30}
	for field, mutate := range map[string]func(*Launch){
		"Kernel": func(l *Launch) { l.Kernel = "/k/bad\nkernel" },
		"Disk":   func(l *Launch) { l.Disk = "/d/bad\x00.qcow2" },
		"Share":  func(l *Launch) { l.Shares = []Share{{HostPath: "/x\n", Tag: "t"}} },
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
