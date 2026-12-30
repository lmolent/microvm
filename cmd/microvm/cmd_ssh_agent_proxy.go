package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"microvm/internal/config"
	"microvm/internal/sshagent"
)

// newSSHAgentProxyCmd is the hidden filtered agent proxy spawned by
// Engine.Start: it listens on <stateDir>/ssh-agent/agent.sock and
// forwards only the listed public keys to $SSH_AUTH_SOCK.
func newSSHAgentProxyCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "ssh-agent-proxy <stateDir> <pubkey-file>...",
		Hidden: true,
		Args:   cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			upstream := os.Getenv("SSH_AUTH_SOCK")
			if upstream == "" {
				return fmt.Errorf("ssh-agent-proxy: SSH_AUTH_SOCK not set on the host")
			}
			var pubKeys []string
			for _, p := range args[1:] {
				if expanded, err := config.ExpandPath(p); err == nil {
					p = expanded
				}
				data, err := os.ReadFile(p)
				if err != nil {
					return fmt.Errorf("ssh-agent-proxy: read %s: %w", p, err)
				}
				pubKeys = append(pubKeys, string(data))
			}
			filter, err := sshagent.NewFilter(pubKeys)
			if err != nil {
				return fmt.Errorf("ssh-agent-proxy: %w", err)
			}
			dir := filepath.Join(args[0], "ssh-agent")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			sock := filepath.Join(dir, "agent.sock")
			os.Remove(sock)
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return fmt.Errorf("ssh-agent-proxy: listen: %w", err)
			}
			if err := os.WriteFile(filepath.Join(args[0], "ssh-agent.pid"), []byte(fmt.Sprintf("%d", os.Getpid())), 0o600); err != nil {
				return err
			}
			return sshagent.ServeListener(ln, upstream, filter)
		},
	}
}
