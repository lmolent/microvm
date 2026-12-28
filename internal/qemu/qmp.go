package qemu

import (
	"encoding/json"
	"fmt"
	"net"
	"time"
)

// Client is a minimal QMP (QEMU Machine Protocol) client over a unix socket.
type Client struct {
	conn net.Conn
	dec  *json.Decoder
	seq  int
}

// Dial connects to a QMP unix socket (QEMU started with server=on,wait=off,
// so we may need to retry until the socket appears).
func Dial(path string, timeout time.Duration) (*Client, error) {
	deadline := time.Now().Add(timeout)
	var conn net.Conn
	var err error
	for {
		conn, err = net.Dial("unix", path)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("qmp dial %s: %w", path, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	c := &Client{conn: conn, dec: json.NewDecoder(conn)}
	// read the Greeting (raw first line: {"QMP": {...}})
	greeting, err := c.recvRaw()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("qmp greeting: %w", err)
	}
	if greeting["QMP"] == nil {
		conn.Close()
		return nil, fmt.Errorf("qmp: unexpected greeting %v", greeting)
	}
	if _, err := c.Call("qmp_capabilities", nil); err != nil {
		conn.Close()
		return nil, fmt.Errorf("qmp handshake: %w", err)
	}
	return c, nil
}

// recvRaw decodes one JSON object into a generic map (used for the greeting).
func (c *Client) recvRaw() (map[string]any, error) {
	var m map[string]any
	if err := c.dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

func (c *Client) recv() (map[string]any, error) {
	for {
		var msg struct {
			Return json.RawMessage `json:"return"`
			Error  *struct {
				Class string `json:"class"`
				Desc  string `json:"desc"`
			} `json:"error"`
			Event string         `json:"event"`
			Data  map[string]any `json:"data"`
		}
		if err := c.dec.Decode(&msg); err != nil {
			return nil, err
		}
		if msg.Event != "" {
			continue // skip async events
		}
		if msg.Error != nil {
			return nil, fmt.Errorf("qmp error: %s: %s", msg.Error.Class, msg.Error.Desc)
		}
		out := map[string]any{}
		if len(msg.Return) > 0 {
			json.Unmarshal(msg.Return, &out) //nolint:errcheck
		}
		return out, nil
	}
}

// Call executes a QMP command and waits for the response.
func (c *Client) Call(cmd string, args map[string]any) (map[string]any, error) {
	c.seq++
	req := map[string]any{"execute": cmd}
	if args != nil {
		req["arguments"] = args
	}
	b, _ := json.Marshal(req)
	b = append(b, '\n')
	if _, err := c.conn.Write(b); err != nil {
		return nil, err
	}
	return c.recv()
}

func (c *Client) Close() {
	if c.conn != nil {
		c.conn.Close()
	}
}

// WaitReady blocks until QEMU answers query-status (i.e. it booted and the
// socket is live). Returns the status map.
func WaitReady(path string, timeout time.Duration) (map[string]any, error) {
	c, err := Dial(path, timeout)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	st, err := c.Call("query-status", nil)
	if err != nil {
		return nil, err
	}
	return st, nil
}

// Powerdown asks the guest to shut down gracefully.
func Powerdown(path string) error {
	c, err := Dial(path, 3*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Call("system_powerdown", nil)
	return err
}

// Balloon sets the virtio-balloon size to n bytes (0 = deflate fully).
func Balloon(path string, n int64) error {
	c, err := Dial(path, 3*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Call("balloon", map[string]any{"value": n})
	return err
}

// DialSerial connects to a QEMU serial unix socket (retrying until timeout).
func DialSerial(path string, timeout time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.Dial("unix", path)
		if err == nil {
			return conn, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// SetVirtioMem resizes a virtio-mem device (id=vmem0) via QMP qom-set.
// requested-size is a host-side property: without this call the guest stays
// capped at the boot-time requested-size regardless of the backend's max.
func SetVirtioMem(path string, n int64) error {
	c, err := Dial(path, 3*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Call("qom-set", map[string]any{
		"path":     "/machine/peripheral/vmem0",
		"property": "requested-size",
		"value":    n,
	})
	return err
}

// BalloonStats returns the query-balloon result.
func BalloonStats(path string) (map[string]any, error) {
	c, err := Dial(path, 3*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.Call("query-balloon", nil)
}
