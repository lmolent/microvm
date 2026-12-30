package egress

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// GatewayHealth is the last-known health of one gateway client
// (<gateway VM name>), recorded by the broker for `microvm ls` to display
// without making network calls. It is last-known, not live: it
// refreshes on every routed dial and on a periodic health probe.
type GatewayHealth struct {
	Client    string    `json:"client"`
	OK        bool      `json:"ok"`
	CheckedAt time.Time `json:"checked_at"`
	Error     string    `json:"error,omitempty"`
}

// GatewayHealthFile is the broker-side health file name (in the
// broker's state dir, <stateDir>/egress/).
const GatewayHealthFile = "gw-health.json"

// recordGatewayHealth merges one client's health into the health
// file. A no-op when the broker has no health dir (tests).
func (b *Broker) recordGatewayHealth(client string, ok bool, errText string) error {
	if b.healthDir == "" {
		return nil
	}
	b.healthMu.Lock()
	defer b.healthMu.Unlock()
	health, _ := ReadGatewayHealth(b.healthDir)
	if health == nil {
		health = map[string]GatewayHealth{}
	}
	health[client] = GatewayHealth{Client: client, OK: ok, CheckedAt: time.Now().UTC(), Error: errText}
	data, err := json.Marshal(health)
	if err != nil {
		return err
	}
	tmp := filepath.Join(b.healthDir, GatewayHealthFile+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(b.healthDir, GatewayHealthFile))
}

// ReadGatewayHealth loads the health file; a missing file is an
// empty map (no gateway probed yet), a corrupt file is an error.
func ReadGatewayHealth(dir string) (map[string]GatewayHealth, error) {
	data, err := os.ReadFile(filepath.Join(dir, GatewayHealthFile))
	if os.IsNotExist(err) {
		return map[string]GatewayHealth{}, nil
	}
	if err != nil {
		return nil, err
	}
	health := map[string]GatewayHealth{}
	if err := json.Unmarshal(data, &health); err != nil {
		return nil, err
	}
	return health, nil
}

// gatewayHealthLoop probes the gateway once, then every interval,
// until the broker stops. Health is recorded either way; failures
// are also audit-logged by checkGatewayHealth.
func (b *Broker) gatewayHealthLoop(dc *TsnetClient, gateway string) {
	b.checkGatewayHealth(dc, gateway)
	if b.done == nil {
		return // Broker not started via RunBroker (tests): single probe only.
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-b.done:
			return
		case <-ticker.C:
			b.checkGatewayHealth(dc, gateway)
		}
	}
}
