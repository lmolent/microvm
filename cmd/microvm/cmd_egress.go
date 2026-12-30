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
	var deniedOnly, follow bool
	var outFmt string
	cmd := &cobra.Command{
		Use:   "log <vm> [-f] [-n N] [--denied-only] [-o json]",
		Short: "Show the broker audit log (stateDir/egress/log.jsonl)",
		Example: `  microvm egress log devbox
  microvm egress log devbox -n 5 --denied-only -f`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runEgressLog(args[0], n, deniedOnly, outFmt, follow)
		},
	}
	cmd.Flags().IntVarP(&n, "n", "n", 20, "number of most recent entries to show")
	cmd.Flags().BoolVar(&deniedOnly, "denied-only", false, "show only deny / secret_leak_blocked entries")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep following new entries")
	cmd.Flags().StringVarP(&outFmt, "output", "o", "text", "output format: text|json")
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
	return &cobra.Command{
		Use:   "status <vm>",
		Short: "Show egress broker status for a VM (pid, policy, audit counts)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runEgressStatus(args[0])
		},
	}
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

func runEgressLog(name string, n int, deniedOnly bool, outFmt string, follow bool) error {
	path := egressLogPath(name)
	seen := 0
	for {
		entries, err := readEgressLog(path)
		if err != nil {
			return err
		}
		if !follow {
			for _, e := range filterEgressLog(entries, deniedOnly, n) {
				printEgressLogEntry(e, outFmt == "json")
			}
			return nil
		}
		for seen < len(entries) {
			e := entries[seen]
			seen++
			if deniedOnly && e.Action != "deny" && e.Action != "secret_leak_blocked" {
				continue
			}
			printEgressLogEntry(e, outFmt == "json")
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func runEgressStatus(name string) error {
	st := vm.LoadState(name)
	dir := filepath.Join(paths.VMStateDir(name), "egress")
	policy, perr := egress.LoadPolicyFile(dir)
	brokerAlive := false
	if b, err := os.ReadFile(filepath.Join(dir, "broker.pid")); err == nil {
		if p, err := os.FindProcess(mustAtoi(string(b))); err == nil {
			brokerAlive = p.Signal(syscall.Signal(0)) == nil
		}
	}
	fmt.Printf("VM %s: egress=%s running=%v broker=%v\n", name, policy.Mode, st != nil && st.Running(), brokerAlive)
	if perr != nil {
		fmt.Printf("  policy: (none: %v)\n", perr)
	} else {
		fmt.Printf("  allow=%d deny=%d udp=%v forwards=%d\n", len(policy.Allow), len(policy.Deny), policy.UDP, len(policy.Forwards))
	}
	entries, _ := readEgressLog(egressLogPath(name))
	counts := map[string]int{}
	for _, e := range entries {
		counts[e.Action]++
	}
	fmt.Printf("  audit entries=%d allow=%d deny=%d secret_injected=%d secret_leak_blocked=%d\n",
		len(entries), counts["allow"], counts["deny"], counts["secret_injected"], counts["secret_leak_blocked"])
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
