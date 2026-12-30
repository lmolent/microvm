package egress

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

// AuditLog appends structured egress decisions to log.jsonl (0600).
// Entries never contain secret values or placeholders.
type AuditLog struct {
	mu sync.Mutex
	f  *os.File
	vm string
}

type auditEntry struct {
	TS     time.Time `json:"ts"`
	VM     string    `json:"vm"`
	Action string    `json:"action"` // allow | deny | secret_injected | secret_leak_blocked
	Proto  string    `json:"proto"`  // tcp | udp | dns
	Host   string    `json:"host"`
	Port   int       `json:"port"`
	IP     string    `json:"ip"`
	Reason string    `json:"reason"`
}

// OpenAudit opens (creating) <dir>/log.jsonl with owner-only perms.
func OpenAudit(vm, dir string) (*AuditLog, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(dir+"/log.jsonl", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &AuditLog{f: f, vm: vm}, nil
}

// Log records one decision. vm is bound at OpenAudit time via the
// returned logger's caller-supplied value in the entry builder below.
func (a *AuditLog) Log(action, proto, host string, port int, ip, reason string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f == nil {
		return
	}
	_ = json.NewEncoder(a.f).Encode(auditEntry{
		TS: time.Now().UTC(), VM: a.vm, Action: action, Proto: proto,
		Host: host, Port: port, IP: ip, Reason: reason,
	})
}

func (a *AuditLog) Close() error {
	if a == nil || a.f == nil {
		return nil
	}
	return a.f.Close()
}
