package egress

import (
	"testing"
)

func TestRecordAndReadGatewayHealth(t *testing.T) {
	dir := t.TempDir()
	b := &Broker{healthDir: dir}
	if err := b.recordGatewayHealth("gw-att", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := b.recordGatewayHealth("gw-osk", false, "dial gateway gw-osk:1080: connection refused"); err != nil {
		t.Fatal(err)
	}
	// A second write for the same client replaces only its entry.
	if err := b.recordGatewayHealth("gw-att", false, "timeout"); err != nil {
		t.Fatal(err)
	}
	health, err := ReadGatewayHealth(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(health) != 2 {
		t.Fatalf("health entries = %d, want 2 (%v)", len(health), health)
	}
	if health["gw-att"].OK || health["gw-att"].Error != "timeout" {
		t.Fatalf("gw-att health = %+v, want down/timeout", health["gw-att"])
	}
	if health["gw-osk"].OK || health["gw-osk"].Error == "" {
		t.Fatalf("gw-osk health = %+v, want down with error", health["gw-osk"])
	}
	if health["gw-att"].CheckedAt.IsZero() {
		t.Fatal("CheckedAt not set")
	}
}

func TestRecordGatewayHealthNoDir(t *testing.T) {
	b := &Broker{}
	if err := b.recordGatewayHealth("gw-att", true, ""); err != nil {
		t.Fatalf("record with empty healthDir = %v, want nil (no-op)", err)
	}
}

func TestReadGatewayHealthMissing(t *testing.T) {
	health, err := ReadGatewayHealth(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(health) != 0 {
		t.Fatalf("health = %v, want empty map for missing file", health)
	}
}
