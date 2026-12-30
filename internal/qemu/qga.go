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
	conn    net.Conn
	r       *bufio.Reader
	timeout time.Duration // per-operation read deadline
}

// SupportedCommand is one entry of guest-info's supported_commands:
// a command may be listed yet disabled (e.g. guest-get-load on an
// older guest), so callers must gate on Enabled, not mere presence.
type SupportedCommand struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

// AgentInfo is the guest-info result.
type AgentInfo struct {
	Version           string             `json:"version"`
	SupportedCommands []SupportedCommand `json:"supported_commands"`
}

// CommandEnabled reports whether name is listed and enabled.
func (info AgentInfo) CommandEnabled(name string) bool {
	for _, cmd := range info.SupportedCommands {
		if cmd.Name == name {
			return cmd.Enabled
		}
	}
	return false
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
// guest-sync-delimited with a random id and verifies the echo. Reads after
// the connection is established are bounded by timeout, so a socket that
// accepts but whose agent never responds fails instead of hanging.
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
	c := &QGAClient{conn: conn, r: bufio.NewReader(conn), timeout: timeout}
	if err := c.sync(); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// readLine reads one response line, stripping a single leading 0xFF delimiter
// byte (guest-sync-delimited prefixes its response with it).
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

// sync sends guest-sync-delimited and waits for the echoed id, ignoring all
// other output until it arrives (per the protocol: stale data from a previous
// client must be skipped, not treated as a mismatch). The id is a required
// integer under "arguments" (QAPI GuestSyncDelimited); the agent answers
// with the id echoed in "return", prefixed by a 0xFF sentinel that
// readLine strips. No 0xFF prefix is sent on the request: qemu-ga parses
// it as stray input and errors.
func (c *QGAClient) sync() error {
	if err := c.conn.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
		return fmt.Errorf("qga sync: %w", err)
	}
	defer c.conn.SetReadDeadline(time.Time{}) //nolint:errcheck
	id := rand.Int63()
	req, _ := json.Marshal(map[string]any{
		"execute":   "guest-sync-delimited",
		"arguments": map[string]any{"id": id},
	})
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
			continue // stale or non-sync output; ignore until the echo arrives
		}
		if *msg.Return != id {
			continue // stale response from a previous client; keep waiting
		}
		return nil
	}
}

// call executes a QGA command and decodes its "return" value into out. Reads
// are bounded by a fresh timeout deadline per call. Async event messages are
// skipped; error responses become errors.
func (c *QGAClient) call(cmd string, out any) error {
	if err := c.conn.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
		return err
	}
	defer c.conn.SetReadDeadline(time.Time{}) //nolint:errcheck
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
		if len(msg.Return) == 0 {
			return fmt.Errorf("qga %s: response has no return value", cmd)
		}
		if out != nil {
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

// Info returns the guest-info result (agent version and supported commands),
// preserving each command's enabled flag from the wire.
func (c *QGAClient) Info() (AgentInfo, error) {
	var info AgentInfo
	if err := c.call("guest-info", &info); err != nil {
		return AgentInfo{}, err
	}
	return info, nil
}

// NetworkInterfaces returns the guest's interfaces with addresses and stats.
// The agent returns a bare array of interfaces.
func (c *QGAClient) NetworkInterfaces() ([]Interface, error) {
	var ifaces []Interface
	if err := c.call("guest-network-get-interfaces", &ifaces); err != nil {
		return nil, err
	}
	return ifaces, nil
}

// NetworkRoutes returns the guest's routing table entries. The agent returns
// a bare array of routes (QAPI: guest-network-get-route -> [GuestNetworkRoute]).
func (c *QGAClient) NetworkRoutes() ([]Route, error) {
	var routes []Route
	if err := c.call("guest-network-get-route", &routes); err != nil {
		return nil, err
	}
	return routes, nil
}

// HostName returns the guest's hostname. The command is guest-get-host-name
// (QAPI: GuestHostName { "host-name" }).
func (c *QGAClient) HostName() (string, error) {
	var wrap struct {
		HostName string `json:"host-name"`
	}
	if err := c.call("guest-get-host-name", &wrap); err != nil {
		return "", err
	}
	return wrap.HostName, nil
}

// Load returns the guest's 1/5/15-minute load averages.
func (c *QGAClient) Load() (Load, error) {
	var load Load
	if err := c.call("guest-get-load", &load); err != nil {
		return Load{}, err
	}
	return load, nil
}
