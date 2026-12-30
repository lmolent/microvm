package vm

import (
	"fmt"
	"os"
	"sync"
	"testing"

	"microvm/internal/config"
)

func TestQEMUInstName(t *testing.T) {
	if got := qemuInstName("devbox"); got != "microvm-devbox" {
		t.Fatalf("qemuInstName(%q) = %q, want %q", "devbox", got, "microvm-devbox")
	}
}

func TestCmdlineMatchesQEMU(t *testing.T) {
	// Real QEMU cmdline: argv is NUL-separated, -name takes the next token.
	match := []byte("qemu-system-x86_64\x00-name\x00microvm-foo\x00-machine\x00q35\x00")
	if !cmdlineMatchesQEMU(match, qemuInstName("foo")) {
		t.Fatal("cmdlineMatchesQEMU(microvm-foo) = false, want true")
	}
	// A longer VM name must not match a shorter prefix: token equality only.
	other := []byte("qemu-system-x86_64\x00-name\x00microvm-foobar\x00")
	if cmdlineMatchesQEMU(other, qemuInstName("foo")) {
		t.Fatal("cmdlineMatchesQEMU(microvm-foobar, foo) = true, want false (prefix collision)")
	}
	// The name must be a whole argv token, not a substring of a path.
	substr := []byte("qemu-system-x86_64\x00-drive\x00file=/tmp/microvm-foo.qcow2\x00")
	if cmdlineMatchesQEMU(substr, qemuInstName("foo")) {
		t.Fatal("cmdlineMatchesQEMU(substring in path) = true, want false")
	}
	// Non-QEMU binaries never match, even with a -name token.
	notQEMU := []byte("/usr/bin/foo\x00-name\x00microvm-foo\x00")
	if cmdlineMatchesQEMU(notQEMU, qemuInstName("foo")) {
		t.Fatal("cmdlineMatchesQEMU(non-qemu binary) = true, want false")
	}
	if cmdlineMatchesQEMU(nil, qemuInstName("foo")) || cmdlineMatchesQEMU([]byte(""), qemuInstName("foo")) {
		t.Fatal("cmdlineMatchesQEMU(empty) = true, want false")
	}
}

func TestStateRunningRejectsNonPositivePID(t *testing.T) {
	for _, pid := range []int{-1, 0} {
		if (&State{Name: "devbox", PID: pid}).Running() {
			t.Fatalf("State{PID: %d}.Running() = true, want false", pid)
		}
	}
	zero := State{}
	if zero.Running() || (*State)(nil).Running() {
		t.Fatal("zero/nil State.Running() = true, want false")
	}
}

func TestAllocLockedPortConcurrent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const n = 4
	ports := make([]int, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ports[i], errs[i] = allocLockedPort(fmt.Sprintf("vm%d", i), 2300, map[int]bool{})
		}(i)
	}
	wg.Wait()
	seen := map[int]bool{}
	for i, p := range ports {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}
		if seen[p] {
			t.Fatalf("duplicate locked port %d allocated", p)
		}
		seen[p] = true
	}
}

func TestAllocLockedVsockCIDConcurrent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const n = 4
	cids := make([]int, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cids[i], errs[i] = allocLockedVsockCID(fmt.Sprintf("vm%d", i))
		}(i)
	}
	wg.Wait()
	seen := map[int]bool{}
	for i, c := range cids {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}
		if seen[c] {
			t.Fatalf("duplicate locked CID %d allocated", c)
		}
		seen[c] = true
	}
}

func TestEgressGate(t *testing.T) {
	if err := egressGate(&config.VM{Egress: "open"}); err != nil {
		t.Fatalf("egressGate(open) = %v, want nil", err)
	}
	if err := egressGate(&config.VM{Egress: ""}); err != nil {
		t.Fatalf("egressGate(\"\") = %v, want nil", err)
	}
	for _, mode := range []string{"balanced", "deny"} {
		if err := egressGate(&config.VM{Egress: mode}); err != nil {
			t.Fatalf("egressGate(%s) = %v, want nil (broker implemented)", mode, err)
		}
	}
	// Secret injection lands in P2: bindings still fail the gate.
	if err := egressGate(&config.VM{Egress: "deny", EgressSecrets: map[string]config.EgressSecret{"K": {Hosts: []string{"api.example.com"}}}}); err == nil {
		t.Fatal("egressGate with egress_secrets = nil, want P2 not-implemented error")
	}
}

func TestStateRunningRejectsForeignLivePID(t *testing.T) {
	// A live process that is not this VM's QEMU (here: the test binary
	// itself) must not count as running, even though Signal(0) succeeds.
	if (&State{Name: "devbox", PID: os.Getpid()}).Running() {
		t.Fatal("State{PID: own pid}.Running() = true, want false (not QEMU)")
	}
	if (&State{Name: "devbox", PID: 999999}).Running() {
		t.Fatal("State{PID: 999999}.Running() = true, want false")
	}
}
