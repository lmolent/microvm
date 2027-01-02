package vm

import (
	"os"
	"strings"
	"testing"
)

func TestInitMaskAndCloneDetach(t *testing.T) {
	script := readInitBusybox(t)
	for _, want := range []string{`mount --bind "/run/microvm-masks/$_src" "$_dst"`, "/run/microvm-masks", `busybox umount /mnt/host`} {
		if !strings.Contains(script, want) {
			t.Fatalf("init-busybox.sh missing %q", want)
		}
	}
	engine, err := os.ReadFile("engine_start.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(engine), `|mask"`) {
		t.Fatal("engine_start.go must stage mask mounts with |mask manifest flag")
	}
	if strings.Contains(string(engine), "antigravity-cli/") {
		t.Fatal("agent-specific antigravity-cli hardcode remains in engine_start.go")
	}
}
