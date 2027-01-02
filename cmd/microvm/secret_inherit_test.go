package main

import (
	"strings"
	"testing"

	"microvm/internal/config"
	"microvm/internal/secrets"
)

func TestInheritGlobalSecretsFalse(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/microvm-test-bus")
	if err := secrets.Set(secrets.Scope{}, "GLOBAL_ONLY", "g"); err != nil {
		t.Fatal(err)
	}
	if err := secrets.Set(secrets.Scope{Kind: "vm", Name: "dev"}, "VM_ONLY", "v"); err != nil {
		t.Fatal(err)
	}
	noInherit := false
	v := &config.VM{Name: "dev", InheritGlobalSecrets: &noInherit}
	out := resolveSessionSecrets(v, nil)
	for _, kv := range out {
		if kv == "GLOBAL_ONLY=g" {
			t.Fatalf("global secret auto-injected despite inherit_global_secrets: false: %v", out)
		}
	}
	foundVM := false
	for _, kv := range out {
		if kv == "VM_ONLY=v" {
			foundVM = true
		}
	}
	if !foundVM {
		t.Fatalf("vm-scope secret not injected: %v", out)
	}
	// Notice must not list the global secret.
	if n := injectedSecretNotice(v, nil); strings.Contains(n, "GLOBAL_ONLY") {
		t.Fatalf("notice lists global secret: %s", n)
	}
}
