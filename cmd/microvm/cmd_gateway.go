package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/spf13/cobra"

	"microvm/internal/gateway"
	"microvm/internal/vm"
)

func newGatewayProxyCmd() *cobra.Command {
	var listen, resolv, health string
	cmd := &cobra.Command{
		Use:    "gateway-proxy",
		Hidden: true,
		Short:  "Guest-side SOCKS5 proxy for gateway VMs (remote DNS)",
		RunE: func(cmd *cobra.Command, args []string) error {
			ln, err := net.Listen("tcp", listen)
			if err != nil {
				return err
			}
			defer ln.Close()
			go func() {
				mux := http.NewServeMux()
				mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write([]byte(fmt.Sprintf(`{"iface":"%s","pid":%d,"resolv_conf":%q}`,
						listen, os.Getpid(), resolv)))
				})
				_ = http.ListenAndServe(health, mux)
			}()
			return (&gateway.Server{ListenAddr: listen, ResolvConf: resolv}).Serve(ln)
		},
	}
	cmd.Flags().StringVar(&listen, "listen", ":1080", "SOCKS5 listen address (guest: tailscale0:1080)")
	cmd.Flags().StringVar(&resolv, "resolv", "/run/microvm-gw/resolv.conf", "VPN resolv.conf for remote DNS")
	cmd.Flags().StringVar(&health, "health", ":1081", "health HTTP listen address")
	return cmd
}

func newGWCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gw",
		Short: "Customer gateway microVMs",
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:   "status [name]",
			Short: "Show gateway VM status (all, or one by name)",
			Args:  cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				e, err := newEngine()
				if err != nil {
					return err
				}
				names := args
				if len(names) == 0 {
					names = e.Loaded.VMNames()
				}
				for _, n := range names {
					v, err := e.Loaded.Merge(n)
					if err != nil {
						fmt.Fprintf(os.Stderr, "  %-16s ERROR: %v\n", n, err)
						continue
					}
					if v.Gateway == nil {
						fmt.Printf("  %-16s (no vpn.openconnect: block)\n", n)
						continue
					}
					st := vm.LoadState(n)
					fmt.Printf("  %-16s proto=%s iface=%s server=%s running=%v\n",
						n, v.Gateway.Protocol, v.Gateway.Iface, v.Gateway.Server, st != nil && st.Running())
				}
				return nil
			},
		},
		&cobra.Command{
			Use:   "login <name>",
			Short: "Start a gateway VM and attach for interactive VPN login (PIN/OTP/SAML)",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				e, err := newEngine()
				if err != nil {
					return err
				}
				injectTsAuthkey(e, args[0])
				if st := vm.LoadState(args[0]); st == nil || !st.Running() {
					if _, serr := e.Start(args[0], vm.StartOptions{}); serr != nil {
						return serr
					}
					// Start returns at QMP-ready, before sshd banners;
					// runSession's 5s ConnectTimeout would race init.
					if !waitGuestReady(args[0], 25*time.Second) {
						return guestNotReadyErr(args[0])
					}
				}
				fmt.Fprintf(os.Stderr, "gateway %s is up — running the generated connect script (answer PIN/OTP when prompted)\n", args[0])
				code, serr := runSession(e, args[0], sessionOpts{
					tty:     true,
					command: "sudo /usr/local/sbin/microvm-gw-connect",
				})
				if serr != nil {
					return serr
				}
				if code != 0 {
					return fmt.Errorf("gateway connect exited %d", code)
				}
				return nil
			},
		},
		&cobra.Command{
			Use:   "logout <name>",
			Short: "Stop a gateway VM (logs out of the VPN)",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				e, err := newEngine()
				if err != nil {
					return err
				}
				return e.Stop(args[0])
			},
		},
		newGWLogsCmd(),
	)
	return cmd
}

func newGWLogsCmd() *cobra.Command {
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs <name> [-f]",
		Short: "Show gateway VM serial log",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runLogs(args[0], 100, follow)
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow logs")
	return cmd
}
