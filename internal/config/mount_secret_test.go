package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMountSecretUnmarshal(t *testing.T) {
	var m Mount
	if err := yaml.Unmarshal([]byte("secret: AGY_OAUTH_TOKEN\nto: ~/.gemini/token\nmode: copy\noptional: true\n"), &m); err != nil {
		t.Fatal(err)
	}
	if m.Secret != "AGY_OAUTH_TOKEN" || m.To != "~/.gemini/token" || !m.Optional || m.Mode != "copy" {
		t.Fatalf("secret mount = %+v", m)
	}
	var bad Mount
	if err := yaml.Unmarshal([]byte("secret: X\nto: /tmp/x\nmode: bogus\n"), &bad); err == nil {
		t.Fatal("invalid mount mode accepted")
	}
}
