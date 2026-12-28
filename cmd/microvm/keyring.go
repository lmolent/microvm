package main

import (
	"fmt"
	"strings"

	"github.com/godbus/dbus/v5"
)

// OS keyring backend for the secret store (Secret Service via D-Bus).
// Secrets are stored under service "microvm" with username
// "<scope>:<NAME>" (e.g. "global:TOKEN", "vm:akv:TOKEN"). When no
// session bus / keyring is available (headless OS), callers fall back
// to the file store — every helper returns stored=false in that case.

const keyringService = "microvm"

type keyringSession struct {
	conn    *dbus.Conn
	session dbus.ObjectPath
}

func keyringUsername(sc secretScope, name string) string {
	return sc.label() + ":" + name
}

// parseKeyringUsername splits a keyring username back into scope+name:
// "global:<NAME>" or "<kind>:<scope-name>:<NAME>". The name may itself
// contain colons, so the global form splits only on the first colon and
// the scoped form takes everything after the second colon as the name.
func parseKeyringUsername(u string) (secretScope, string, bool) {
	if rest, ok := strings.CutPrefix(u, "global:"); ok {
		if rest == "" {
			return secretScope{}, "", false
		}
		return secretScope{}, rest, true
	}
	parts := strings.SplitN(u, ":", 3)
	if len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] != "" {
		return secretScope{Kind: parts[0], Name: parts[1]}, parts[2], true
	}
	return secretScope{}, "", false
}

func keyringOpen() (*keyringSession, error) {
	conn, err := dbus.SessionBus()
	if err != nil {
		return nil, err
	}
	svc := conn.Object("org.freedesktop.secrets", "/org/freedesktop/secrets")
	resp := svc.Call("org.freedesktop.Secret.Service.OpenSession", 0, "plain", dbus.MakeVariant(""))
	if resp.Err != nil {
		conn.Close()
		return nil, resp.Err
	}
	var session dbus.ObjectPath
	if len(resp.Body) == 2 {
		session, _ = resp.Body[1].(dbus.ObjectPath)
	} else if len(resp.Body) == 1 {
		if inner, ok := resp.Body[0].([]interface{}); ok && len(inner) > 0 {
			session, _ = inner[0].(dbus.ObjectPath)
		}
	}
	if session == "" {
		conn.Close()
		return nil, errNoSession
	}
	return &keyringSession{conn: conn, session: session}, nil
}

type errType string

func (e errType) Error() string { return string(e) }

const errNoSession errType = "no keyring session"

func (k *keyringSession) Close() {
	k.conn.Object("org.freedesktop.secrets", "/org/freedesktop/secrets").
		Call("org.freedesktop.Secret.Service.CloseSession", 0, k.session) //nolint:errcheck
	k.conn.Close()
}

// find returns every item for username, unlocked first then locked.
// Locked items are included so set/delete cannot leave a stale secret
// behind that resurfaces on unlock (reads prefer the keyring over the
// file store). A locked item reports the same D-Bus error for
// SetSecret/GetSecret/Delete as an absent one, so callers fall back
// to the file store instead of reporting success.
func (k *keyringSession) find(username string) ([]dbus.ObjectPath, error) {
	svc := k.conn.Object("org.freedesktop.secrets", "/org/freedesktop/secrets")
	var unlocked, locked []dbus.ObjectPath
	if err := svc.Call("org.freedesktop.Secret.Service.SearchItems", 0,
		map[string]string{"service": keyringService, "username": username}).Store(&unlocked, &locked); err != nil {
		return nil, err
	}
	return append(unlocked, locked...), nil
}

// keyringSet stores value in the OS keyring. stored=false means the
// keyring was unavailable and the caller should use the file store.
func keyringSet(sc secretScope, name, value string) (bool, error) {
	k, err := keyringOpen()
	if err != nil {
		return false, nil
	}
	defer k.Close()
	username := keyringUsername(sc, name)
	existing, err := k.find(username)
	if err != nil {
		return false, nil
	}
	if len(existing) > 0 {
		// Update every match (unlocked first): a stale locked copy
		// must not survive a rotation.
		for _, p := range existing {
			if resp := k.conn.Object("org.freedesktop.secrets", p).
				Call("org.freedesktop.Secret.Item.SetSecret", 0, k.session, []byte(value), "text/plain"); resp.Err != nil {
				return false, nil
			}
		}
		return true, nil
	}
	type createSecret struct {
		Session     dbus.ObjectPath
		Input       []byte
		Output      []byte
		ContentType string
	}
	// CreateItem lives on a Collection, not the Service: resolve the
	// default alias (fall back to the first collection).
	var coll dbus.ObjectPath
	svc := k.conn.Object("org.freedesktop.secrets", "/org/freedesktop/secrets")
	if resp := svc.Call("org.freedesktop.Secret.Service.ReadAlias", 0, "default"); resp.Err == nil {
		coll, _ = resp.Body[0].(dbus.ObjectPath)
	}
	if coll == "" {
		v, err := svc.GetProperty("org.freedesktop.Secret.Service.Collections")
		if err != nil {
			return false, nil
		}
		if list, ok := v.Value().([]dbus.ObjectPath); ok && len(list) > 0 {
			coll = list[0]
		}
	}
	if coll == "" {
		return false, nil
	}
	props := map[string]dbus.Variant{
		"org.freedesktop.Secret.Item.Label":      dbus.MakeVariant(name),
		"org.freedesktop.Secret.Item.Attributes": dbus.MakeVariant(map[string]string{"service": keyringService, "username": username}),
	}
	resp := k.conn.Object("org.freedesktop.secrets", coll).Call("org.freedesktop.Secret.Collection.CreateItem", 0,
		props,
		createSecret{Session: k.session, Input: nil, Output: []byte(value), ContentType: "text/plain"},
		true)
	if resp.Err != nil {
		return false, nil
	}
	return true, nil
}

// keyringGet returns the keyring value for (sc, name), if present.
func keyringGet(sc secretScope, name string) (string, bool) {
	k, err := keyringOpen()
	if err != nil {
		return "", false
	}
	defer k.Close()
	items, err := k.find(keyringUsername(sc, name))
	if err != nil || len(items) == 0 {
		return "", false
	}
	resp := k.conn.Object("org.freedesktop.secrets", items[0]).
		Call("org.freedesktop.Secret.Item.GetSecret", 0, k.session)
	if resp.Err != nil || len(resp.Body) != 1 {
		return "", false
	}
	inner, ok := resp.Body[0].([]interface{})
	if !ok {
		return "", false
	}
	for _, v := range inner {
		if secret, isBytes := v.([]byte); isBytes && len(secret) > 0 {
			return strings.TrimRight(string(secret), "\n"), true
		}
	}
	return "", false
}

// keyringDelete removes all keyring items for (sc, name).
func keyringDelete(sc secretScope, name string) (bool, error) {
	k, err := keyringOpen()
	if err != nil {
		return false, nil
	}
	defer k.Close()
	items, err := k.find(keyringUsername(sc, name))
	if err != nil || len(items) == 0 {
		return false, nil
	}
	for _, p := range items {
		if resp := k.conn.Object("org.freedesktop.secrets", p).
			Call("org.freedesktop.Secret.Item.Delete", 0); resp.Err != nil {
			// A locked item cannot be deleted; report failure so the
			// caller keeps the file-store fallback in place instead
			// of claiming the secret is gone.
			return false, fmt.Errorf("keyring delete %s: %w", name, resp.Err)
		}
	}
	return true, nil
}

// keyringList returns "scope NAME" entries from the keyring. ok=false
// when the keyring is unavailable (caller falls back to files only).
func keyringList() ([]string, bool) {
	k, err := keyringOpen()
	if err != nil {
		return nil, false
	}
	defer k.Close()
	svc := k.conn.Object("org.freedesktop.secrets", "/org/freedesktop/secrets")
	var unlocked, locked []dbus.ObjectPath
	if err := svc.Call("org.freedesktop.Secret.Service.SearchItems", 0,
		map[string]string{"service": keyringService}).Store(&unlocked, &locked); err != nil {
		return nil, false
	}
	var out []string
	for _, p := range unlocked {
		v, err := k.conn.Object("org.freedesktop.secrets", p).
			GetProperty("org.freedesktop.Secret.Item.Attributes")
		if err != nil {
			continue
		}
		attrs, ok := v.Value().(map[string]string)
		if !ok {
			continue
		}
		if sc, name, ok := parseKeyringUsername(attrs["username"]); ok {
			out = append(out, sc.label()+" "+name)
		}
	}
	return out, true
}
