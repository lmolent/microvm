package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"microvm/internal/paths"
	"microvm/internal/qemu"
	"microvm/internal/vm"
)

// dialQGA is a package-level seam for tests: a fake QGA unix-socket
// server can be substituted without touching production dialing.
var dialQGA = qemu.DialQGA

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
		return runStatusRunning(name, st, format)
	}
	return runStatusStopped(name, e, st, format)
}

func runStatusRunning(name string, st *vm.State, format string) error {
	if st.QGAPath == "" {
		return fmt.Errorf("VM %q has no guest agent device (machine: microvm or image predating QGA support)", name)
	}
	client, err := dialQGA(st.QGAPath, 3*time.Second)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Socket gone: QEMU exited between LoadState and dial.
			return fmt.Errorf("guest agent socket %s is gone: the VM may have stopped: %w", st.QGAPath, err)
		}
		return fmt.Errorf("guest agent did not respond: rebuild the guest image (make image): %w", err)
	}
	defer client.Close()

	info, err := client.Info()
	if err != nil {
		return fmt.Errorf("guest agent info: %w", err)
	}
	// Routes and load are optional: gate on enabled (a command may be
	// listed but disabled) and treat failures as best-effort like
	// hostname, so a missing/disabled/transiently failing optional
	// command never kills the whole report (route stays false, load
	// is omitted) and the baseline below is still saved.
	var routes []qemu.Route
	if info.CommandEnabled("guest-network-get-route") {
		routes, _ = client.NetworkRoutes()
	}
	ifaces, err := client.NetworkInterfaces()
	if err != nil {
		return fmt.Errorf("guest network interfaces: %w", err)
	}
	// Hostname is best-effort: the report still stands without it.
	hostname, _ := client.HostName()

	var load *statusLoad
	if info.CommandEnabled("guest-get-load") {
		if raw, lerr := client.Load(); lerr == nil {
			load = &statusLoad{Load1m: raw.Load1m, Load5m: raw.Load5m, Load15m: raw.Load15m}
		}
	}

	// The boot-time snapshot in State is authoritative: QGAPath and
	// the snapshot fields were added together, so any state reaching
	// here (past the QGAPath check) has one. Re-deriving from live
	// config would let post-boot edits (or a broken/deleted config)
	// change expectations mid-run.
	expects := vm.ExpectationsFromState(st)

	prev := vm.LoadBaseline(name)
	if !prev.StartedAt.Equal(st.StartedAt) {
		prev = vm.Baseline{} // counters belong to a previous boot
	}
	statuses, next := vm.DeriveVPN(expects, ifaces, routes, prev, st.StartedAt, time.Now())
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
	if st != nil {
		// A leftover state.json carries the boot-time snapshot, which
		// is authoritative; prefer it over the disk-only case below,
		// whose expectations are empty.
		return printStatusReport(format, stoppedStatusReport(name, vm.ExpectationsFromState(st)))
	}
	if _, err := os.Stat(filepath.Join(paths.VMStateDir(name), "disk.qcow2")); err == nil {
		return printStatusReport(format, stoppedStatusReport(name, vm.StatusExpectations{}))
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

// canonicalStatusIP reuses vm.CanonicalIP for the converted report
// form, mapping the converted addresses back to qemu.IPAddr first.
func canonicalStatusIP(iface statusInterface) string {
	addrs := make([]qemu.IPAddr, 0, len(iface.IPAddresses))
	for _, addr := range iface.IPAddresses {
		addrs = append(addrs, qemu.IPAddr{IP: addr.IP, Type: addr.Type, Prefix: addr.Prefix})
	}
	if ip := vm.CanonicalIP(qemu.Interface{IPAddresses: addrs}); ip != "" {
		return ip
	}
	return "-"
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
