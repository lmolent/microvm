package secrets

import (
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/godbus/dbus/v5"
)

// readKeyringToken reads a credential document from the host OS keyring
// (Secret Service, attributes service/username), trying username first and
// fallbackUsername if set. The returned document is the raw JSON (unwrapped
// from go-keyring's base64 envelope when present) and must hold a
// token.refresh_token. ok=false when no session bus, no item, or no usable
// document is found.
func ReadKeyringToken(service, username, fallbackUsername string) ([]byte, bool) {
	conn, err := dbus.SessionBus()
	if err != nil {
		return nil, false
	}
	defer conn.Close()
	svc := conn.Object("org.freedesktop.secrets", "/org/freedesktop/secrets")
	resp := svc.Call("org.freedesktop.Secret.Service.OpenSession", 0, "plain", dbus.MakeVariant(""))
	if resp.Err != nil {
		return nil, false
	}
	// OpenSession returns (input, session path) — or, on some daemons, a
	// single struct wrapping both. Accept either shape.
	var session dbus.ObjectPath
	if len(resp.Body) == 2 {
		session, _ = resp.Body[1].(dbus.ObjectPath)
	} else if len(resp.Body) == 1 {
		if inner, ok := resp.Body[0].([]interface{}); ok && len(inner) > 0 {
			session, _ = inner[0].(dbus.ObjectPath)
		}
	}
	if session == "" {
		return nil, false
	}
	defer svc.Call("org.freedesktop.Secret.Service.CloseSession", 0, session) //nolint:errcheck

	for _, acct := range []string{username, fallbackUsername} {
		if acct == "" {
			continue
		}
		if doc, ok := secretServiceGet(conn, svc, session, service, acct); ok {
			return doc, true
		}
	}
	return nil, false
}

// secretServiceGet fetches and decodes one Secret Service item by
// (service, username) attributes.
func secretServiceGet(conn *dbus.Conn, svc dbus.BusObject, session dbus.ObjectPath, service, username string) ([]byte, bool) {
	var unlocked, locked []dbus.ObjectPath
	if err := svc.Call("org.freedesktop.Secret.Service.SearchItems", 0,
		map[string]string{"service": service, "username": username}).Store(&unlocked, &locked); err != nil {
		return nil, false
	}
	for _, p := range unlocked {
		item := conn.Object("org.freedesktop.secrets", p)
		resp := item.Call("org.freedesktop.Secret.Item.GetSecret", 0, session)
		if resp.Err != nil || len(resp.Body) != 1 {
			continue
		}
		inner, ok := resp.Body[0].([]interface{})
		if !ok {
			continue
		}
		for _, v := range inner {
			if secret, isBytes := v.([]byte); isBytes && len(secret) > 0 {
				if doc, ok := decodeKeyringSecret(secret); ok {
					return doc, true
				}
			}
		}
	}
	return nil, false
}

// decodeKeyringSecret unwraps go-keyring's base64 envelope (or a raw JSON
// document) and validates it holds a refresh token.
func decodeKeyringSecret(secret []byte) ([]byte, bool) {
	txt := string(secret)
	if strings.HasPrefix(txt, "go-keyring-base64:") {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(txt[len("go-keyring-base64:"):]))
		if err != nil {
			return nil, false
		}
		txt = string(decoded)
	}
	var doc struct {
		Token struct {
			RefreshToken string `json:"refresh_token"`
		} `json:"token"`
	}
	if json.Unmarshal([]byte(txt), &doc) != nil || doc.Token.RefreshToken == "" {
		return nil, false
	}
	return []byte(txt), true
}
