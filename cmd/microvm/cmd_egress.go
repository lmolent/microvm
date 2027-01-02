package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"microvm/internal/egress"
	"microvm/internal/paths"
	"microvm/internal/vm"
)

// egressLogEntry mirrors the broker's audit JSONL shape.
type egressLogEntry struct {
	TS     time.Time `json:"ts"`
	VM     string    `json:"vm"`
	Action string    `json:"action"`
	Proto  string    `json:"proto"`
	Host   string    `json:"host"`
	Port   int       `json:"port"`
	IP     string    `json:"ip"`
	Reason string    `json:"reason"`
}

func newEgressLogCmd() *cobra.Command {
	var n int
	var deniedOnly, follow, jsonFlag bool
	var outFmt string
	cmd := &cobra.Command{
		Use:   "log <vm> [-f] [-n N] [--denied-only] [-o text|json|yaml]",
		Short: "Show the broker audit log (stateDir/egress/log.jsonl)",
		Example: `  microvm egress log devbox
  microvm egress log devbox -n 5 --denied-only -f`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			format, ferr := outputFormat(outFmt, jsonFlag)
			if ferr != nil {
				return ferr
			}
			return runEgressLog(args[0], n, deniedOnly, format, follow)
		},
	}
	cmd.Flags().IntVarP(&n, "n", "n", 20, "number of most recent entries to show")
	cmd.Flags().BoolVar(&deniedOnly, "denied-only", false, "show only deny / secret_leak_blocked entries")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep following new entries")
	addOutputFlags(cmd, &jsonFlag, &outFmt)
	return cmd
}

func newEgressSuggestCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "suggest <vm>",
		Short:   "Suggest egress_allow additions from the broker audit log (denied hosts)",
		Example: `  microvm egress suggest balvm`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			entries, err := readEgressLog(egressLogPath(args[0]))
			if err != nil {
				return err
			}
			for _, s := range suggestAllow(entries) {
				fmt.Println(s)
			}
			return nil
		},
	}
}

// suggestAllow groups denied DNS/TCP hosts by frequency and renders
// them as egress_allow lines (host only; :443 is the default).
func suggestAllow(entries []egressLogEntry) []string {
	counts := map[string]int{}
	for _, e := range entries {
		if (e.Action == "deny" || e.Action == "secret_leak_blocked") && e.Host != "" && e.Host != "10.0.2.2" {
			counts[e.Host]++
		}
	}
	type kv struct {
		host string
		n    int
	}
	var list []kv
	for h, n := range counts {
		list = append(list, kv{h, n})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].n != list[j].n {
			return list[i].n > list[j].n
		}
		return list[i].host < list[j].host
	})
	var out []string
	for _, e := range list {
		out = append(out, fmt.Sprintf("  - %s  # denied %dx", e.host, e.n))
	}
	return out
}

func newEgressStatusCmd() *cobra.Command {
	var jsonFlag bool
	var outFmt string
	cmd := &cobra.Command{
		Use:   "status <vm>",
		Short: "Show egress broker status for a VM (pid, policy, audit counts)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			format, ferr := outputFormat(outFmt, jsonFlag)
			if ferr != nil {
				return ferr
			}
			return runEgressStatus(args[0], format)
		},
	}
	addOutputFlags(cmd, &jsonFlag, &outFmt)
	return cmd
}

func egressLogPath(name string) string {
	return filepath.Join(paths.VMStateDir(name), "egress", "log.jsonl")
}

func readEgressLog(path string) ([]egressLogEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []egressLogEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e egressLogEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		out = append(out, e)
	}
	return out, sc.Err()
}

func filterEgressLog(entries []egressLogEntry, deniedOnly bool, n int) []egressLogEntry {
	var out []egressLogEntry
	for _, e := range entries {
		if deniedOnly && e.Action != "deny" && e.Action != "secret_leak_blocked" {
			continue
		}
		out = append(out, e)
	}
	if n > 0 && len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

func printEgressLogEntry(e egressLogEntry, jsonFmt bool) {
	if jsonFmt {
		data, _ := json.Marshal(e)
		fmt.Println(string(data))
		return
	}
	fmt.Printf("%s %-20s %-4s %-40s %d %s %s\n",
		e.TS.Format("15:04:05"), e.Action, e.Proto, e.Host, e.Port, e.IP, e.Reason)
}

func runEgressLog(name string, n int, deniedOnly bool, format string, follow bool) error {
	path := egressLogPath(name)
	seen := 0
	for {
		entries, err := readEgressLog(path)
		if err != nil {
			return err
		}
		if !follow {
			filtered := filterEgressLog(entries, deniedOnly, n)
			if format != "text" {
				if filtered == nil {
					filtered = []egressLogEntry{}
				}
				return printStructured(format, filtered)
			}
			for _, e := range filtered {
				printEgressLogEntry(e, false)
			}
			return nil
		}
		for seen < len(entries) {
			e := entries[seen]
			seen++
			if deniedOnly && e.Action != "deny" && e.Action != "secret_leak_blocked" {
				continue
			}
			printEgressLogEntry(e, format == "json")
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func runEgressStatus(name string, format string) error {
	st := vm.LoadState(name)
	dir := filepath.Join(paths.VMStateDir(name), "egress")
	policy, perr := egress.LoadPolicyFile(dir)
	brokerAlive := false
	if b, err := os.ReadFile(filepath.Join(dir, "broker.pid")); err == nil {
		if p, err := os.FindProcess(mustAtoi(string(b))); err == nil {
			brokerAlive = p.Signal(syscall.Signal(0)) == nil
		}
	}
	entries, _ := readEgressLog(egressLogPath(name))
	counts := map[string]int{}
	for _, e := range entries {
		counts[e.Action]++
	}
	type egressStatus struct {
		VM                string `json:"vm" yaml:"vm"`
		Egress            string `json:"egress" yaml:"egress"`
		Running           bool   `json:"running" yaml:"running"`
		BrokerAlive       bool   `json:"broker_alive" yaml:"broker_alive"`
		AllowCount        int    `json:"allow_count" yaml:"allow_count"`
		DenyCount         int    `json:"deny_count" yaml:"deny_count"`
		UDP               bool   `json:"udp" yaml:"udp"`
		Forwards          int    `json:"forwards" yaml:"forwards"`
		AuditEntries      int    `json:"audit_entries" yaml:"audit_entries"`
		AuditAllow        int    `json:"audit_allow" yaml:"audit_allow"`
		AuditDeny         int    `json:"audit_deny" yaml:"audit_deny"`
		SecretInjected    int    `json:"secret_injected" yaml:"secret_injected"`
		SecretLeakBlocked int    `json:"secret_leak_blocked" yaml:"secret_leak_blocked"`
	}
	rep := egressStatus{VM: name, Running: st != nil && st.Running(), BrokerAlive: brokerAlive}
	if perr == nil {
		rep.Egress, rep.AllowCount, rep.DenyCount, rep.UDP, rep.Forwards = policy.Mode, len(policy.Allow), len(policy.Deny), policy.UDP, len(policy.Forwards)
	}
	rep.AuditEntries, rep.AuditAllow, rep.AuditDeny = len(entries), counts["allow"], counts["deny"]
	rep.SecretInjected, rep.SecretLeakBlocked = counts["secret_injected"], counts["secret_leak_blocked"]
	if format != "text" {
		return printStructured(format, rep)
	}
	fmt.Printf("VM %s: egress=%s running=%v broker=%v\n", name, rep.Egress, rep.Running, rep.BrokerAlive)
	if perr != nil {
		fmt.Printf("  policy: (none: %v)\n", perr)
	} else {
		fmt.Printf("  allow=%d deny=%d udp=%v forwards=%d\n", rep.AllowCount, rep.DenyCount, rep.UDP, rep.Forwards)
	}
	fmt.Printf("  audit entries=%d allow=%d deny=%d secret_injected=%d secret_leak_blocked=%d\n",
		rep.AuditEntries, rep.AuditAllow, rep.AuditDeny, rep.SecretInjected, rep.SecretLeakBlocked)
	return nil
}

func mustAtoi(s string) int {
	n := 0
	for _, c := range strings.TrimSpace(s) {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}
