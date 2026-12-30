package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/spf13/cobra"

	"microvm/internal/paths"
	"microvm/internal/qemu"
	"microvm/internal/vm"
)

func newStatusCmd() *cobra.Command {
	var jsonFlag bool
	var outFmt string
	cmd := &cobra.Command{
		Use:   "status <vm>",
		Short: "Show guest status via the QEMU guest agent",
		Long:  "Report a VM's guest IP, hostname and load, plus VPN up/down and rx/tx activity, via the QEMU guest agent. Stopped VMs are reported from their configuration without contacting a guest.",
		Example: `  microvm status myvm
  microvm status myvm -o json
  microvm status myvm --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStatus(args[0], jsonFlag, outFmt)
		},
	}
	addOutputFlags(cmd, &jsonFlag, &outFmt)
	return cmd
}

// statusReport is the structured `status` output. Interfaces and VPN are
// always emitted (possibly empty) so the shape is stable for stopped VMs.
type statusReport struct {
	Name       string            `json:"name" yaml:"name"`
	Running    bool              `json:"running" yaml:"running"`
	Hostname   string            `json:"hostname,omitempty" yaml:"hostname,omitempty"`
	Load       *statusLoad       `json:"load,omitempty" yaml:"load,omitempty"`
	Interfaces []statusInterface `json:"interfaces" yaml:"interfaces"`
	VPN        []vm.VPNStatus    `json:"vpn" yaml:"vpn"`
}

type statusLoad struct {
	Load1m  float64 `json:"load1m" yaml:"load1m"`
	Load5m  float64 `json:"load5m" yaml:"load5m"`
	Load15m float64 `json:"load15m" yaml:"load15m"`
}

type statusIPAddr struct {
	IP     string `json:"ip-address" yaml:"ip-address"`
	Type   string `json:"ip-address-type" yaml:"ip-address-type"`
	Prefix int    `json:"prefix" yaml:"prefix"`
}

type statusInterfaceStats struct {
	RxBytes   uint64 `json:"rx-bytes" yaml:"rx-bytes"`
	RxPackets uint64 `json:"rx-packets" yaml:"rx-packets"`
	RxErrs    uint64 `json:"rx-errs" yaml:"rx-errs"`
	RxDropped uint64 `json:"rx-dropped" yaml:"rx-dropped"`
	TxBytes   uint64 `json:"tx-bytes" yaml:"tx-bytes"`
	TxPackets uint64 `json:"tx-packets" yaml:"tx-packets"`
	TxErrs    uint64 `json:"tx-errs" yaml:"tx-errs"`
	TxDropped uint64 `json:"tx-dropped" yaml:"tx-dropped"`
}

type statusInterface struct {
	Name            string                `json:"name" yaml:"name"`
	HardwareAddress string                `json:"hardware-address,omitempty" yaml:"hardware-address,omitempty"`
	IPAddresses     []statusIPAddr        `json:"ip-addresses,omitempty" yaml:"ip-addresses,omitempty"`
	Statistics      *statusInterfaceStats `json:"statistics,omitempty" yaml:"statistics,omitempty"`
}

func runStatus(name string, jsonFlag bool, outFmt string) error {
	if err := validateName(name); err != nil {
		return usageErr("%v", err)
	}
	format, ferr := outputFormat(outFmt, jsonFlag)
	if ferr != nil {
		return ferr
	}
	e, err := newEngine()
	if err != nil {
		return err
	}
	st := vm.LoadState(name)
	if st != nil && st.Running() {
		return runStatusRunning(name, e, st, format)
	}
	return runStatusStopped(name, e, st, format)
}

func runStatusRunning(name string, e *vm.Engine, st *vm.State, format string) error {
	if st.QGAPath == "" {
		return fmt.Errorf("VM %q has no guest agent device (machine: microvm or image predating QGA support)", name)
	}
	client, err := qemu.DialQGA(st.QGAPath, 3*time.Second)
	if err != nil {
		return fmt.Errorf("guest agent did not respond: rebuild the guest image (make image): %w", err)
	}
	defer client.Close()

	info, err := client.Info()
	if err != nil {
		return fmt.Errorf("guest agent info: %w", err)
	}
	// Do not marshal AgentInfo: it has no JSON tags. Only its
	// SupportedCommands list is used, to gate optional commands.
	var routes []qemu.Route
	if slices.Contains(info.SupportedCommands, "guest-network-get-route") {
		if routes, err = client.NetworkRoutes(); err != nil {
			return fmt.Errorf("guest network routes: %w", err)
		}
	}
	ifaces, err := client.NetworkInterfaces()
	if err != nil {
		return fmt.Errorf("guest network interfaces: %w", err)
	}
	// Hostname is best-effort: the report still stands without it.
	hostname, _ := client.HostName()

	var load *statusLoad
	if slices.Contains(info.SupportedCommands, "guest-get-load") {
		raw, err := client.Load()
		if err != nil {
			return fmt.Errorf("guest load: %w", err)
		}
		load = &statusLoad{Load1m: raw.Load1m, Load5m: raw.Load5m, Load15m: raw.Load15m}
	}

	expects := vm.ExpectationsFromState(st)
	if len(expects.VPN) == 0 {
		// Old state.json without a boot-time snapshot: fall back to
		// the live merged definition.
		merged, merr := e.Loaded.Merge(name)
		if merr != nil {
			return merr
		}
		expects = vm.ExpectationsFromVM(merged)
	}

	prev := vm.LoadBaseline(name)
	if !prev.StartedAt.Equal(st.StartedAt) {
		prev = vm.Baseline{} // counters belong to a previous boot
	}
	statuses, next := vm.DeriveVPN(expects, ifaces, routes, prev, time.Now())
	// DeriveVPN preserves prev.StartedAt, which is zero after the
	// discard above; the saved baseline always belongs to this boot.
	next.StartedAt = st.StartedAt
	vm.SaveBaseline(name, next)

	report := statusReport{
		Name:       name,
		Running:    true,
		Hostname:   hostname,
		Load:       load,
		Interfaces: convertStatusInterfaces(ifaces),
		VPN:        statuses,
	}
	if report.VPN == nil {
		report.VPN = []vm.VPNStatus{}
	}
	return printStatusReport(format, report)
}

func runStatusStopped(name string, e *vm.Engine, st *vm.State, format string) error {
	if vmDefined(e, name) {
		merged, err := e.Loaded.Merge(name)
		if err != nil {
			return err
		}
		return printStatusReport(format, stoppedStatusReport(name, vm.ExpectationsFromVM(merged)))
	}
	if _, err := os.Stat(filepath.Join(paths.VMStateDir(name), "disk.qcow2")); err == nil {
		return printStatusReport(format, stoppedStatusReport(name, vm.StatusExpectations{}))
	}
	if st != nil {
		// Known only from a leftover state.json: report the snapshot
		// expectations, if any, without contacting a guest.
		return printStatusReport(format, stoppedStatusReport(name, vm.ExpectationsFromState(st)))
	}
	return fmt.Errorf("VM %q: no such VM", name)
}

func stoppedStatusReport(name string, expects vm.StatusExpectations) statusReport {
	return statusReport{
		Name:       name,
		Running:    false,
		Interfaces: []statusInterface{},
		VPN:        stoppedVPNStatuses(expects),
	}
}

// stoppedVPNStatuses reports one down entry per expected VPN kind, with
// the interface only when a configured hint pins it (mirroring the
// configured candidates DeriveVPN would use). ocserv and unknown kinds
// define no VPN state and are skipped, as in DeriveVPN.
func stoppedVPNStatuses(expects vm.StatusExpectations) []vm.VPNStatus {
	out := []vm.VPNStatus{}
	for _, kind := range expects.VPN {
		st := vm.VPNStatus{Kind: kind, State: "down", Activity: vm.ActivityUnknown}
		switch kind {
		case "tailscale":
			st.Iface, st.Source, st.Candidates = "tailscale0", "configured", []string{"tailscale0"}
		case "wg":
			if expects.WgConf {
				st.Iface, st.Source, st.Candidates = "wg0", "configured", []string{"wg0"}
			} else {
				st.Source = "fallback"
			}
		case "openconnect":
			if expects.OpenConnectIface != "" {
				st.Iface, st.Source, st.Candidates = expects.OpenConnectIface, "configured", []string{expects.OpenConnectIface}
			} else {
				st.Source = "fallback"
			}
		default:
			continue
		}
		out = append(out, st)
	}
	return out
}

func convertStatusInterfaces(ifaces []qemu.Interface) []statusInterface {
	out := make([]statusInterface, 0, len(ifaces))
	for _, iface := range ifaces {
		converted := statusInterface{
			Name:            iface.Name,
			HardwareAddress: iface.HardwareAddress,
		}
		if len(iface.IPAddresses) > 0 {
			converted.IPAddresses = make([]statusIPAddr, 0, len(iface.IPAddresses))
			for _, addr := range iface.IPAddresses {
				converted.IPAddresses = append(converted.IPAddresses, statusIPAddr{
					IP: addr.IP, Type: addr.Type, Prefix: addr.Prefix,
				})
			}
		}
		if iface.Statistics != nil {
			converted.Statistics = &statusInterfaceStats{
				RxBytes: iface.Statistics.RxBytes, RxPackets: iface.Statistics.RxPackets,
				RxErrs: iface.Statistics.RxErrs, RxDropped: iface.Statistics.RxDropped,
				TxBytes: iface.Statistics.TxBytes, TxPackets: iface.Statistics.TxPackets,
				TxErrs: iface.Statistics.TxErrs, TxDropped: iface.Statistics.TxDropped,
			}
		}
		out = append(out, converted)
	}
	return out
}

func printStatusReport(format string, report statusReport) error {
	if format != "text" {
		return printStructured(format, report)
	}
	printStatusText(report)
	return nil
}

func printStatusText(report statusReport) {
	if !report.Running {
		fmt.Printf("%s  stopped\n", report.Name)
		for _, v := range report.VPN {
			printStatusVPN(v)
		}
		return
	}
	fmt.Printf("%s  running", report.Name)
	if report.Hostname != "" {
		fmt.Printf("  %s", report.Hostname)
	}
	if report.Load != nil {
		fmt.Printf("  load %.2f %.2f %.2f", report.Load.Load1m, report.Load.Load5m, report.Load.Load15m)
	}
	fmt.Println()
	for _, iface := range report.Interfaces {
		fmt.Printf("  %s  %s\n", iface.Name, canonicalStatusIP(iface))
	}
	for _, v := range report.VPN {
		printStatusVPN(v)
	}
}

// canonicalStatusIP mirrors vm.CanonicalIP for the converted report
// form: first IPv4 address, else first address, else "-".
func canonicalStatusIP(iface statusInterface) string {
	first := "-"
	for _, addr := range iface.IPAddresses {
		if addr.IP == "" {
			continue
		}
		if first == "-" {
			first = addr.IP
		}
		if ip := net.ParseIP(addr.IP); ip != nil && ip.To4() != nil {
			return addr.IP
		}
	}
	return first
}

func printStatusVPN(v vm.VPNStatus) {
	iface, ip := v.Iface, v.IP
	if iface == "" {
		iface = "-"
	}
	if ip == "" {
		ip = "-"
	}
	rxTx := "rx/tx -"
	if v.Activity == vm.ActivityActive {
		rxTx = fmt.Sprintf("rx %.0f B/s tx %.0f B/s", v.RxRate, v.TxRate)
	}
	fmt.Printf("  %s  %s  %s  %s  %s  %s\n", v.Kind, iface, ip, v.State, rxTx, v.Activity)
}
