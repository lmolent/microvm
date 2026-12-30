package sshagent

import (
	"crypto"
	"crypto/ed25519"
	"net"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func makeKey(t *testing.T) (crypto.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return priv, string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
}

func TestProxyFiltersIdentitiesAndSigns(t *testing.T) {
	allowed, allowedPub := makeKey(t)
	denied, deniedPub := makeKey(t)
	_ = deniedPub

	upstream := agent.NewKeyring()
	if err := upstream.Add(agent.AddedKey{PrivateKey: allowed}); err != nil {
		t.Fatal(err)
	}
	if err := upstream.Add(agent.AddedKey{PrivateKey: denied}); err != nil {
		t.Fatal(err)
	}
	upSock := filepath.Join(t.TempDir(), "upstream.sock")
	upLn, err := net.Listen("unix", upSock)
	if err != nil {
		t.Fatal(err)
	}
	defer upLn.Close()
	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			go agent.ServeAgent(upstream, c)
		}
	}()

	f, err := NewFilter([]string{allowedPub})
	if err != nil {
		t.Fatal(err)
	}
	proxySock := filepath.Join(t.TempDir(), "proxy.sock")
	ln, err := net.Listen("unix", proxySock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { _ = ServeListener(ln, upSock, f) }()

	conn, err := net.Dial("unix", proxySock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := agent.NewClient(conn)

	keys, err := client.List()
	if err != nil {
		t.Fatal(err)
	}
	allowedSigner, _ := ssh.NewSignerFromKey(allowed)
	if len(keys) != 1 || string(keys[0].Blob) != string(allowedSigner.PublicKey().Marshal()) {
		t.Fatalf("List() = %v, want only the allowed key", keys)
	}
	if _, err := client.Sign(allowedSigner.PublicKey(), []byte("hello")); err != nil {
		t.Fatalf("sign with allowed key: %v", err)
	}
	deniedSigner, _ := ssh.NewSignerFromKey(denied)
	if _, err := client.Sign(deniedSigner.PublicKey(), []byte("hello")); err == nil {
		t.Fatal("sign with denied key succeeded, want refusal")
	}
	// Mutating operations are refused.
	if err := client.Add(agent.AddedKey{PrivateKey: denied}); err == nil {
		t.Fatal("Add through proxy succeeded, want refusal")
	}
}
