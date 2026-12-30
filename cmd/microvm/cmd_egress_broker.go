package main

import (
	"fmt"
	"net"
	"os"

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
			conn, err := ln.Accept()
			if err != nil {
				return fmt.Errorf("egress-broker: accept: %w", err)
			}
			defer conn.Close()
			return egress.RunBroker(conn, policy, args[0])
		},
	}
}
