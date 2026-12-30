package vm

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"microvm/internal/config"
	"microvm/internal/paths"
	"microvm/internal/qemu"
)

// Activity is the rx/tx hint for a VPN interface, derived from the
// host-side baseline. It never proves a handshake: "idle" only means
// no bytes moved between two status runs.
type Activity string

const (
	ActivityUnknown Activity = "unknown"
	ActivityActive  Activity = "active"
	ActivityIdle    Activity = "idle"
)

// VPNStatus is the derived state of one expected VPN kind.
type VPNStatus struct {
	Kind       string   `json:"kind" yaml:"kind"`
	Iface      string   `json:"iface,omitempty" yaml:"iface,omitempty"`
	Source     string   `json:"source,omitempty" yaml:"source,omitempty"` // configured | fallback
	State      string   `json:"state" yaml:"state"`                       // up | down
	IP         string   `json:"ip,omitempty" yaml:"ip,omitempty"`
	Route      bool     `json:"route" yaml:"route"`
	Candidates []string `json:"candidates,omitempty" yaml:"candidates,omitempty"`
	Activity   Activity `json:"activity" yaml:"activity"`
	RxRate     float64  `json:"rx_rate,omitempty" yaml:"rx_rate,omitempty"` // bytes/sec
	TxRate     float64  `json:"tx_rate,omitempty" yaml:"tx_rate,omitempty"`
}

// StatusExpectations are the VPN kinds a VM was booted with, plus the
// hints that pin a kind to a specific interface.
type StatusExpectations struct {
	VPN              []string
	WgConf           bool
	OpenConnectIface string
}

// BaselineEntry is one interface's rx/tx counters at a point in time.
// HasStats records whether the interface actually reported statistics
// when baselined: a no-statistics interface must not be baselined at
// zero counters, or the next run with real counters would report a
// spurious active with an inflated rate.
type BaselineEntry struct {
	IP       string    `json:"ip"`
	RxBytes  uint64    `json:"rx_bytes"`
	TxBytes  uint64    `json:"tx_bytes"`
	HasStats bool      `json:"has_stats,omitempty"`
	At       time.Time `json:"at"`
}

// Baseline is the host-side rx/tx snapshot, keyed by interface name.
// StartedAt identifies the VM boot the counters belong to; the caller
// discards a baseline whose StartedAt differs from State.StartedAt.
type Baseline struct {
	StartedAt time.Time                `json:"started_at"`
	Ifaces    map[string]BaselineEntry `json:"ifaces"`
}

const baselineName = "qga-baseline.json"

// CanonicalIP returns the first IPv4 address of iface, else the first
// address, else "". QGA address order can flap between runs, so the
// canonical form is what gets displayed and keys the baseline.
func CanonicalIP(iface qemu.Interface) string {
	first := ""
	for _, addr := range iface.IPAddresses {
		if addr.IP == "" {
			continue
		}
		if first == "" {
			first = addr.IP
		}
		if ip := net.ParseIP(addr.IP); ip != nil && ip.To4() != nil {
			return addr.IP
		}
	}
	return first
}

// DeriveVPN derives one VPNStatus per expected kind (ocserv and unknown
// kinds are skipped) and a fresh baseline covering every interface
// seen with an IP. It is pure: the caller checks prev.StartedAt
// against State.StartedAt (passing a zero Baseline on mismatch) and
// persists the returned baseline with SaveBaseline. The returned
// baseline preserves prev.StartedAt, so the caller must set
// next.StartedAt = st.StartedAt before SaveBaseline when it discarded
// a mismatched prev (otherwise the saved baseline belongs to no boot
// and the next run discards it again).
func DeriveVPN(expects StatusExpectations, ifaces []qemu.Interface, routes []qemu.Route, prev Baseline, now time.Time) ([]VPNStatus, Baseline) {
	byName := make(map[string]qemu.Interface, len(ifaces))
	var unique []qemu.Interface
	for _, iface := range ifaces {
		if _, seen := byName[iface.Name]; seen {
			continue
		}
		byName[iface.Name] = iface
		unique = append(unique, iface)
	}

	var statuses []VPNStatus
	for _, kind := range expects.VPN {
		candidates, source, ok := candidatesFor(kind, expects, byName)
		if !ok {
			continue
		}
		st := VPNStatus{Kind: kind, Source: source, State: "down", Activity: ActivityUnknown, Candidates: candidates}
		for _, name := range candidates {
			iface, seen := byName[name]
			ip := ""
			if seen {
				ip = CanonicalIP(iface)
			}
			if ip == "" {
				continue
			}
			st.Iface, st.IP, st.State = name, ip, "up"
			for _, route := range routes {
				if route.Iface == name {
					st.Route = true
					break
				}
			}
			st.Activity, st.RxRate, st.TxRate = activityFor(iface, prev, now)
			break
		}
		statuses = append(statuses, st)
	}

	next := Baseline{StartedAt: prev.StartedAt, Ifaces: make(map[string]BaselineEntry, len(unique))}
	for _, iface := range unique {
		ip := CanonicalIP(iface)
		if ip == "" {
			continue
		}
		entry := BaselineEntry{IP: ip, At: now}
		if iface.Statistics != nil {
			entry.RxBytes = iface.Statistics.RxBytes
			entry.TxBytes = iface.Statistics.TxBytes
			entry.HasStats = true
		}
		next.Ifaces[iface.Name] = entry
	}
	return statuses, next
}

// candidatesFor resolves the candidate interfaces for one kind and
// whether they came from configuration or discovery. The second
// return value is false for kinds that define no VPN state.
func candidatesFor(kind string, expects StatusExpectations, byName map[string]qemu.Interface) ([]string, string, bool) {
	switch kind {
	case "tailscale":
		return []string{"tailscale0"}, "configured", true
	case "wg":
		if expects.WgConf {
			return []string{"wg0"}, "configured", true
		}
		return withIP(byName, func(name string) bool { return strings.HasPrefix(name, "wg") }), "fallback", true
	case "openconnect":
		if expects.OpenConnectIface != "" {
			return []string{expects.OpenConnectIface}, "configured", true
		}
		if cands := withIP(byName, func(name string) bool { return strings.HasPrefix(name, "tun") }); len(cands) > 0 {
			return cands, "fallback", true
		}
		// Leftover: any interface with an IP outside lo/eth0 and
		// outside every other kind's candidates.
		return withIP(byName, func(name string) bool {
			return name != "lo" && name != "eth0" && !claimedByOtherKind(name, expects, byName)
		}), "fallback", true
	default: // ocserv and unknown kinds define no VPN state
		return nil, "", false
	}
}

// claimedByOtherKind reports whether name is a candidate of any kind
// other than openconnect.
func claimedByOtherKind(name string, expects StatusExpectations, byName map[string]qemu.Interface) bool {
	for _, kind := range expects.VPN {
		if kind == "openconnect" {
			continue
		}
		if cands, _, ok := candidatesFor(kind, expects, byName); ok && slices.Contains(cands, name) {
			return true
		}
	}
	return false
}

// withIP returns, sorted by name, the names in byName matching pred
// that carry at least one address.
func withIP(byName map[string]qemu.Interface, pred func(string) bool) []string {
	var names []string
	for name, iface := range byName {
		if pred(name) && CanonicalIP(iface) != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// activityFor computes the rx/tx hint for one up interface from the
// previous baseline. Any missing prerequisite (no previous entry, a
// gap under 5 s, a changed canonical IP, a decreased counter, or no
// statistics on either side) yields unknown.
func activityFor(iface qemu.Interface, prev Baseline, now time.Time) (Activity, float64, float64) {
	if iface.Statistics == nil {
		return ActivityUnknown, 0, 0
	}
	old, ok := prev.Ifaces[iface.Name]
	if !ok || !old.HasStats {
		return ActivityUnknown, 0, 0
	}
	dt := now.Sub(old.At)
	if dt < 5*time.Second || old.IP != CanonicalIP(iface) ||
		iface.Statistics.RxBytes < old.RxBytes || iface.Statistics.TxBytes < old.TxBytes {
		return ActivityUnknown, 0, 0
	}
	rxDelta := float64(iface.Statistics.RxBytes - old.RxBytes)
	txDelta := float64(iface.Statistics.TxBytes - old.TxBytes)
	if rxDelta+txDelta == 0 {
		return ActivityIdle, 0, 0
	}
	secs := dt.Seconds()
	return ActivityActive, rxDelta / secs, txDelta / secs
}

// LoadBaseline reads the baseline for name, returning a zero Baseline
// when the file is missing or corrupt.
func LoadBaseline(name string) Baseline {
	b, err := os.ReadFile(baselinePath(name))
	if err != nil {
		return Baseline{}
	}
	var baseline Baseline
	if json.Unmarshal(b, &baseline) != nil {
		return Baseline{}
	}
	return baseline
}

// SaveBaseline writes b for name via a unique tmp file + rename at mode
// 0600, so concurrent status runs never clobber each other's tmp file
// and no reader can observe a torn file.
func SaveBaseline(name string, b Baseline) {
	if b.Ifaces == nil {
		b.Ifaces = map[string]BaselineEntry{}
	}
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return
	}
	dir := paths.VMStateDir(name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	f, err := os.CreateTemp(dir, baselineName+"-*.tmp")
	if err != nil {
		return
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op once the rename below succeeds
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return
	}
	if err := f.Close(); err != nil {
		return
	}
	if err := os.Rename(tmp, baselinePath(name)); err != nil {
		return
	}
}

func baselinePath(name string) string {
	return filepath.Join(paths.VMStateDir(name), baselineName)
}

// ExpectationsFromState maps the boot-time snapshot in State to
// status expectations.
func ExpectationsFromState(st *State) StatusExpectations {
	if st == nil {
		return StatusExpectations{}
	}
	return StatusExpectations{
		VPN:              slices.Clone(st.VPN),
		WgConf:           st.WgConf,
		OpenConnectIface: st.OpenConnectIface,
	}
}

// ExpectationsFromVM maps a merged VM definition to status
// expectations (used for stopped VMs).
func ExpectationsFromVM(vm *config.VM) StatusExpectations {
	if vm == nil {
		return StatusExpectations{}
	}
	expects := StatusExpectations{
		VPN:    slices.Clone(vm.VPN),
		WgConf: vm.VpnConf != "",
	}
	if vm.Gateway != nil {
		expects.OpenConnectIface = vm.Gateway.Iface
	}
	return expects
}
