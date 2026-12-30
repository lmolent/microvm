package qemu

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"time"
)

// QGAClient is a minimal QEMU Guest Agent (QGA) client over a virtio-serial
// unix socket. It mirrors the QMP client: JSON-line requests, line-wise
// responses, with guest-sync-delimited establishing stream sync first.
type QGAClient struct {
	conn net.Conn
	r    *bufio.Reader
}

// AgentInfo is the guest-info result: agent version and supported commands.
type AgentInfo struct {
	Version           string   `json:"version"`
	SupportedCommands []string `json:"supported_commands"`
}

// IPAddr is one address assigned to an interface.
type IPAddr struct {
	IP     string `json:"ip-address"`
	Type   string `json:"ip-address-type"`
	Prefix int    `json:"prefix"`
}

// InterfaceStats are the per-interface counters (rx/tx).
type InterfaceStats struct {
	RxBytes   uint64 `json:"rx-bytes"`
	RxPackets uint64 `json:"rx-packets"`
	RxErrs    uint64 `json:"rx-errs"`
	RxDropped uint64 `json:"rx-dropped"`
	TxBytes   uint64 `json:"tx-bytes"`
	TxPackets uint64 `json:"tx-packets"`
	TxErrs    uint64 `json:"tx-errs"`
	TxDropped uint64 `json:"tx-dropped"`
}

// Interface is one guest network interface.
type Interface struct {
	Name            string          `json:"name"`
	HardwareAddress string          `json:"hardware-address"`
	IPAddresses     []IPAddr        `json:"ip-addresses"`
	Statistics      *InterfaceStats `json:"statistics"`
}

// Route is one guest routing table entry.
type Route struct {
	Iface       string `json:"iface"`
	Destination string `json:"destination"`
	Metric      int    `json:"metric"`
	Gateway     string `json:"gateway"`
	Mask        string `json:"mask"`
	MTU         int    `json:"mtu"`
	Version     int    `json:"version"`
}

// Load is the guest-get-load result.
type Load struct {
	Load1m  float64 `json:"load1m"`
	Load5m  float64 `json:"load5m"`
	Load15m float64 `json:"load15m"`
}

// DialQGA connects to a QGA unix socket, retrying every 100 ms until the
// deadline (the guest agent may start after QEMU), then sends
// guest-sync-delimited with a random id and verifies the echo.
func DialQGA(path string, timeout time.Duration) (*QGAClient, error) {
	deadline := time.Now().Add(timeout)
	var conn net.Conn
	var err error
	for {
		conn, err = net.Dial("unix", path)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("qga dial %s: %w", path, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	c := &QGAClient{conn: conn, r: bufio.NewReader(conn)}
	if err := c.sync(); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// readLine reads one response line, stripping a single leading 0xFF delimiter
// byte (guest-sync-delimited prefixes responses with it).
func (c *QGAClient) readLine() ([]byte, error) {
	line, err := c.r.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	if len(line) > 0 && line[0] == 0xFF {
		line = line[1:]
	}
	return line, nil
}

// sync sends guest-sync-delimited and verifies the echoed id, discarding any
// stale lines the agent may emit first.
func (c *QGAClient) sync() error {
	id := rand.Int63()
	req, _ := json.Marshal(map[string]any{"execute": "guest-sync-delimited", "id": id})
	req = append(req, '\n')
	if _, err := c.conn.Write(req); err != nil {
		return fmt.Errorf("qga sync: %w", err)
	}
	for {
		line, err := c.readLine()
		if err != nil {
			return fmt.Errorf("qga sync: %w", err)
		}
		var msg struct {
			Return *int64 `json:"return"`
		}
		if json.Unmarshal(line, &msg) != nil || msg.Return == nil {
			continue // stale or non-sync output; keep looking for the echo
		}
		if *msg.Return != id {
			return fmt.Errorf("qga sync: echo mismatch: got %d, want %d", *msg.Return, id)
		}
		return nil
	}
}

// call executes a QGA command and decodes its "return" value into out (which
// may be nil). Async event messages are skipped; error responses become errors.
func (c *QGAClient) call(cmd string, out any) error {
	req, _ := json.Marshal(map[string]string{"execute": cmd})
	req = append(req, '\n')
	if _, err := c.conn.Write(req); err != nil {
		return err
	}
	for {
		line, err := c.readLine()
		if err != nil {
			return err
		}
		var msg struct {
			Return json.RawMessage `json:"return"`
			Error  *struct {
				Class string `json:"class"`
				Desc  string `json:"desc"`
			} `json:"error"`
			Event string `json:"event"`
		}
		if err := json.Unmarshal(line, &msg); err != nil {
			return fmt.Errorf("qga %s: bad response: %w", cmd, err)
		}
		if msg.Event != "" {
			continue // skip async events
		}
		if msg.Error != nil {
			return fmt.Errorf("qga error: %s: %s", msg.Error.Class, msg.Error.Desc)
		}
		if out != nil && len(msg.Return) > 0 {
			if err := json.Unmarshal(msg.Return, out); err != nil {
				return fmt.Errorf("qga %s: decoding return: %w", cmd, err)
			}
		}
		return nil
	}
}

// Close closes the connection.
func (c *QGAClient) Close() {
	if c.conn != nil {
		c.conn.Close()
	}
}

// Info returns the guest-info result (agent version and supported commands).
// The wire format nests each supported command as an object; SupportedCommands
// keeps just the names.
func (c *QGAClient) Info() (AgentInfo, error) {
	var raw struct {
		Version           string `json:"version"`
		SupportedCommands []struct {
			Name string `json:"name"`
		} `json:"supported_commands"`
	}
	if err := c.call("guest-info", &raw); err != nil {
		return AgentInfo{}, err
	}
	info := AgentInfo{Version: raw.Version}
	for _, sc := range raw.SupportedCommands {
		info.SupportedCommands = append(info.SupportedCommands, sc.Name)
	}
	return info, nil
}

// NetworkInterfaces returns the guest's interfaces with addresses and stats.
func (c *QGAClient) NetworkInterfaces() ([]Interface, error) {
	var ifaces []Interface
	if err := c.call("guest-network-get-interfaces", &ifaces); err != nil {
		return nil, err
	}
	return ifaces, nil
}

// NetworkRoutes returns the guest's routing table entries.
func (c *QGAClient) NetworkRoutes() ([]Route, error) {
	var wrap struct {
		Routes []Route `json:"routes"`
	}
	if err := c.call("guest-network-get-route", &wrap); err != nil {
		return nil, err
	}
	return wrap.Routes, nil
}

// HostName returns the guest's hostname.
func (c *QGAClient) HostName() (string, error) {
	var wrap struct {
		Hostname string `json:"hostname"`
	}
	if err := c.call("guest-get-hostname", &wrap); err != nil {
		return "", err
	}
	return wrap.Hostname, nil
}

// Load returns the guest's 1/5/15-minute load averages.
func (c *QGAClient) Load() (Load, error) {
	var load Load
	if err := c.call("guest-get-load", &load); err != nil {
		return Load{}, err
	}
	return load, nil
}
