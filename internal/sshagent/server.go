package sshagent

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// ServeListener accepts guest connections on ln and proxies each to the
// host agent at upstream (SSH_AUTH_SOCK), filtering by f. Mutating and
// unknown operations are refused.
const (
	agentFailure           = 5
	agentIdentitiesAnswer  = 12
	agentRequestIdentities = 11
	agentSignRequest       = 13
	agentSignResponse      = 14
	agentExtension         = 27
)

func ServeListener(ln net.Listener, upstream string, f *Filter) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go handleConn(c, upstream, f)
	}
}

func handleConn(c net.Conn, upstream string, f *Filter) {
	defer c.Close()
	up, err := net.Dial("unix", upstream)
	if err != nil {
		return
	}
	defer up.Close()
	client := agent.NewClient(up)
	r := bufio.NewReader(c)
	for {
		payload, err := readAgentFrame(r)
		if err != nil {
			return
		}
		if err := handleAgentRequest(c, client, f, payload); err != nil {
			_ = writeAgentFrame(c, []byte{agentFailure})
			return
		}
	}
}

func readAgentFrame(r *bufio.Reader) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n == 0 || n > 1<<20 {
		return nil, errors.New("bad agent frame length")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func writeAgentFrame(w io.Writer, payload []byte) error {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func handleAgentRequest(w io.Writer, client agent.ExtendedAgent, f *Filter, payload []byte) error {
	if len(payload) == 0 {
		return errors.New("empty agent request")
	}
	switch payload[0] {
	case agentRequestIdentities:
		keys, err := client.List()
		if err != nil {
			return err
		}
		filtered := f.FilterKeys(keys)
		out := []byte{agentIdentitiesAnswer}
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(filtered)))
		out = append(out, n[:]...)
		for _, k := range filtered {
			blob := k.Marshal()
			out = appendUint32(out, uint32(len(blob)))
			out = append(out, blob...)
			out = appendUint32(out, 0) // empty comment
		}
		return writeAgentFrame(w, out)
	case agentSignRequest:
		keyBlob, data, flags, err := parseSignRequest(payload[1:])
		if err != nil {
			return err
		}
		if !f.Allowed(keyBlob) {
			return errors.New("key not allowed for this VM")
		}
		pub, err := ssh.ParsePublicKey(keyBlob)
		if err != nil {
			return err
		}
		sig, err := client.SignWithFlags(pub, data, agent.SignatureFlags(flags))
		if err != nil {
			return err
		}
		blob := ssh.Marshal(sig)
		out := []byte{agentSignResponse}
		out = appendUint32(out, uint32(len(blob)))
		out = append(out, blob...)
		return writeAgentFrame(w, out)
	case agentExtension:
		// Modern clients probe extensions first; PROTOCOL.agent
		// requires a failure reply and a live connection, not a close.
		return writeAgentFrame(w, []byte{agentFailure})
	default:
		// Add/Remove/Lock/Unlock and anything else: refuse.
		return errors.New("agent operation not allowed")
	}
}

func appendUint32(b []byte, v uint32) []byte {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], v)
	return append(b, n[:]...)
}

// parseSignRequest decodes string(keyBlob), string(data), uint32(flags).
func parseSignRequest(b []byte) (keyBlob, data []byte, flags uint32, err error) {
	keyBlob, rest, err := readAgentString(b)
	if err != nil {
		return nil, nil, 0, err
	}
	data, rest, err = readAgentString(rest)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(rest) < 4 {
		return nil, nil, 0, errors.New("short sign request")
	}
	flags = binary.BigEndian.Uint32(rest[:4])
	return keyBlob, data, flags, nil
}

func readAgentString(b []byte) ([]byte, []byte, error) {
	if len(b) < 4 {
		return nil, nil, errors.New("short agent string")
	}
	n := binary.BigEndian.Uint32(b[:4])
	if uint32(len(b)-4) < n {
		return nil, nil, errors.New("short agent string")
	}
	return b[4 : 4+n], b[4+n:], nil
}
