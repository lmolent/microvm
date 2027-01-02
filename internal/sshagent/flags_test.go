package sshagent

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"net"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

type recordingAgent struct {
	agent.ExtendedAgent
	lastFlags agent.SignatureFlags
	seen      bool
}

func (r *recordingAgent) SignWithFlags(key ssh.PublicKey, data []byte, flags agent.SignatureFlags) (*ssh.Signature, error) {
	r.lastFlags, r.seen = flags, true
	return r.ExtendedAgent.SignWithFlags(key, data, flags)
}

func TestSignForwardsRSAFlags(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	ring := agent.NewKeyring()
	if err := ring.Add(agent.AddedKey{PrivateKey: key}); err != nil {
		t.Fatal(err)
	}
	rec := &recordingAgent{ExtendedAgent: ring.(agent.ExtendedAgent)}
	f, err := NewFilter([]string{string(ssh.MarshalAuthorizedKey(signer.PublicKey()))})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	payload := []byte{agentSignRequest}
	payload = append(payload, encodeString(signer.PublicKey().Marshal())...)
	payload = append(payload, encodeString([]byte("data"))...)
	var fb [4]byte
	binary.BigEndian.PutUint32(fb[:], uint32(agent.SignatureFlagRsaSha256))
	payload = append(payload, fb[:]...)
	if err := handleAgentRequest(&out, rec, f, payload); err != nil {
		t.Fatal(err)
	}
	if !rec.seen || rec.lastFlags != agent.SignatureFlagRsaSha256 {
		t.Fatalf("upstream flags = %v seen=%v, want RsaSha256", rec.lastFlags, rec.seen)
	}
	if len(out.Bytes()) == 0 {
		t.Fatal("no sign response written")
	}
	_ = net.IPv4zero
}

func TestExtensionProbeKeepsConnection(t *testing.T) {
	// Modern OpenSSH clients send an extension probe (27) before
	// listing identities; the proxy must reply failure and stay
	// usable, not close the connection.
	var out bytes.Buffer
	if err := handleAgentRequest(&out, nil, &Filter{}, []byte{agentExtension}); err != nil {
		t.Fatal(err)
	}
	if len(out.Bytes()) < 5 || out.Bytes()[4] != agentFailure {
		t.Fatalf("extension reply = %v, want failure frame", out.Bytes())
	}
}

func encodeString(b []byte) []byte {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(b)))
	return append(n[:], b...)
}
