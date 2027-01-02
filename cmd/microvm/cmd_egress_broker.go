package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"microvm/internal/egress"
)

// newEgressBrokerCmd is the hidden broker process spawned by
// Engine.Start: fd 3 is the pre-bound Unix listener (see
// startEgressBroker); it accepts the single QEMU stream connection and
// serves it until QEMU exits, then the process ends on its own.
func newEgressBrokerCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "egress-broker <stateDir>",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f := os.NewFile(3, "egress-net.sock")
			if f == nil {
				return fmt.Errorf("egress-broker: no listener on fd 3")
			}
			defer f.Close()
			ln, err := net.FileListener(f)
			if err != nil {
				return fmt.Errorf("egress-broker: fd 3 is not a listener: %w", err)
			}
			defer ln.Close()
			policy, err := egress.LoadPolicyFile(args[0])
			if err != nil {
				return fmt.Errorf("egress-broker: %w", err)
			}
			var opts egress.BrokerOpts
			// Secret bindings (fd 4) and CA (fd 5) arrive over pipes
			// written by Engine.Start; empty when no secrets are bound.
			if f4 := os.NewFile(4, "egress-secrets"); f4 != nil {
				defer f4.Close()
				bindings, err := egress.ReadSecretPipe(f4)
				if err != nil {
					return fmt.Errorf("egress-broker: secrets: %w", err)
				}
				for _, b := range bindings {
					if b.DLP {
						opts.DLP = append(opts.DLP, egress.DLPValue{Name: b.Name, Value: b.Value})
					} else {
						opts.Secrets = append(opts.Secrets, b)
					}
				}
			}
			if f5 := os.NewFile(5, "egress-ca"); f5 != nil {
				defer f5.Close()
				ca, err := egress.LoadCAPipe(f5)
				if err != nil {
					return fmt.Errorf("egress-broker: CA: %w", err)
				}
				opts.CA = ca
			}
			if f6 := os.NewFile(6, "egress-via"); f6 != nil {
				defer f6.Close()
				data, err := io.ReadAll(f6)
				if err == nil && len(bytes.TrimSpace(data)) > 0 {
					var vc struct {
						ControlURL string `json:"control_url"`
						AuthKey    string `json:"auth_key"`
					}
					if err := json.Unmarshal(data, &vc); err == nil {
						opts.ViaControlURL = vc.ControlURL
						opts.ViaAuthKey = vc.AuthKey
						opts.ViaStateDir = filepath.Join(args[0], "tsnet")
					}
				}
			}
			if f7 := os.NewFile(7, "egress-oauth"); f7 != nil {
				defer f7.Close()
				data, err := io.ReadAll(f7)
				if err == nil && len(bytes.TrimSpace(data)) > 0 {
					var bindings []egress.OAuthBinding
					if err := json.Unmarshal(data, &bindings); err == nil {
						opts.OAuth = bindings
					}
				}
			}
			conn, err := ln.Accept()
			if err != nil {
				return fmt.Errorf("egress-broker: accept: %w", err)
			}
			defer conn.Close()
			return egress.RunBroker(conn, policy, args[0], opts)
		},
	}
}
