package config

import "testing"

func TestBalancedPresetNoGoogleWildcardAndTelemetryDeny(t *testing.T) {
	allow, _ := EgressPresetAllow("balanced")
	for _, r := range allow {
		if r == "*.googleapis.com" {
			t.Fatal("balanced preset still has blanket *.googleapis.com wildcard")
		}
	}
	deny, ok := EgressPresetDeny("balanced")
	if !ok {
		t.Fatal("balanced preset deny missing")
	}
	for _, want := range []string{"play.googleapis.com", "firebaselogging-pa.googleapis.com", "*.ingest.sentry.io", "api.segment.io"} {
		found := false
		for _, r := range deny {
			if r == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("preset deny missing %s (%v)", want, deny)
		}
	}
	vm := &VM{Egress: "balanced"}
	if vm.EgressHostAllowed("play.googleapis.com") {
		t.Fatal("telemetry host allowed under balanced")
	}
	vm.EgressAllow = []string{"play.googleapis.com"}
	if !vm.EgressHostAllowed("play.googleapis.com") {
		t.Fatal("user allow should opt back in over preset deny")
	}
	vm.EgressDeny = []string{"play.googleapis.com"}
	if vm.EgressHostAllowed("play.googleapis.com") {
		t.Fatal("explicit deny must win over user allow")
	}
	if !(&VM{Egress: "balanced"}).EgressHostAllowed("api.openai.com") {
		t.Fatal("api.openai.com should remain allowed")
	}
}
