package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// GroupPatch edits a group profile in place: a nil field means
// "leave the existing value alone".
type GroupPatch struct {
	LoginServer  *string
	AcceptRoutes *bool
	Egress       *string
	Via          *string
}

// ListGroups returns the sorted names of the groups in f.
func ListGroups(f *File) []string {
	if f == nil {
		return nil
	}
	names := make([]string, 0, len(f.Groups))
	for n := range f.Groups {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// EditGroup upserts a group profile in the config file at path,
// editing the YAML node tree so comments, ordering, and every
// untouched section survive. The file is created (parent dirs,
// mode 0600) when absent. The edited document is re-parsed before
// writing, and the write is atomic (temp file + rename).
func EditGroup(path, name string, patch GroupPatch) error {
	if err := validateGroupPatch(patch); err != nil {
		return err
	}
	doc, err := readDoc(path)
	if err != nil {
		return err
	}
	if err := validateMergedGroup(doc, name, patch); err != nil {
		return err
	}
	groups := ensureMapping(doc.Content[0], "groups")
	group := ensureMapping(groups, name)
	if patch.Egress != nil {
		setScalar(group, "egress", *patch.Egress)
	}
	if patch.Via != nil {
		setScalar(group, "via", *patch.Via)
	}
	if patch.LoginServer != nil || patch.AcceptRoutes != nil {
		ts := ensureMapping(ensureMapping(group, "vpn"), "tailscale")
		if patch.LoginServer != nil {
			setScalar(ts, "login_server", *patch.LoginServer)
		}
		if patch.AcceptRoutes != nil {
			setBool(ts, "accept_routes", *patch.AcceptRoutes)
		}
	}
	return writeDoc(path, doc)
}

// validateMergedGroup checks the state the group would have after
// applying patch to the existing group node (if any) — upserting
// must not write a profile that Merge would reject.
func validateMergedGroup(doc *yaml.Node, name string, patch GroupPatch) error {
	var existing *yaml.Node
	if groups, ok := findMappingEntry(doc.Content[0], "groups"); ok && groups.Kind == yaml.MappingNode {
		if g, ok := findMappingEntry(groups, name); ok && g.Kind == yaml.MappingNode {
			existing = g
		}
	}
	effVia, effEgress := patch.Via, patch.Egress
	hasVPN := patch.LoginServer != nil || patch.AcceptRoutes != nil
	if existing != nil {
		if effVia == nil {
			if v, ok := getScalar(existing, "via"); ok {
				effVia = &v
			}
		}
		if effEgress == nil {
			if v, ok := getScalar(existing, "egress"); ok {
				effEgress = &v
			}
		}
		if vpn, ok := findMappingEntry(existing, "vpn"); ok && vpn.Kind == yaml.MappingNode {
			for _, kind := range []string{"openconnect", "wg", "tailscale", "ocserv"} {
				if _, ok := findMappingEntry(vpn, kind); ok {
					hasVPN = true
					break
				}
			}
		}
	}
	if effVia != nil && hasVPN {
		return fmt.Errorf("group %q: via: and a VPN conflict: a group carries either a tailscale VPN or a broker via, not both", name)
	}
	if effVia != nil && effEgress != nil && *effEgress == "open" {
		return fmt.Errorf("group %q: via: requires a broker egress (balanced|deny|learn), not open", name)
	}
	if hasVPN && effEgress != nil && *effEgress != "open" {
		return fmt.Errorf("group %q: VPN conflicts with egress: %s (VPN and egress are mutually exclusive trust domains)", name, *effEgress)
	}
	return nil
}

func getScalar(mapping *yaml.Node, key string) (string, bool) {
	v, ok := findMappingEntry(mapping, key)
	if !ok || v.Kind != yaml.ScalarNode {
		return "", false
	}
	return v.Value, true
}

func validateGroupPatch(p GroupPatch) error {
	if p.LoginServer == nil && p.AcceptRoutes == nil && p.Egress == nil && p.Via == nil {
		return fmt.Errorf("nothing to set: pass at least one of --login-server, --accept-routes, --egress, --via")
	}
	if p.Egress != nil {
		switch *p.Egress {
		case "open", "balanced", "deny", "learn":
		default:
			return fmt.Errorf("invalid egress %q (want open|balanced|deny|learn)", *p.Egress)
		}
	}
	if p.Via != nil {
		if p.LoginServer != nil || p.AcceptRoutes != nil {
			return fmt.Errorf("--via and --login-server/--accept-routes conflict: a group carries either a tailscale VPN or a broker via, not both")
		}
		if p.Egress != nil && *p.Egress == "open" {
			return fmt.Errorf("--via requires a broker egress (balanced|deny|learn), not open")
		}
	}
	return nil
}

// RemoveGroup deletes a group profile from the config file at path.
// When the last group goes, the groups: key is removed too. An
// unknown name errors, listing the groups that exist.
func RemoveGroup(path, name string) error {
	doc, err := readDoc(path)
	if err != nil {
		return err
	}
	root := doc.Content[0]
	var avail []string
	if entry, ok := findMappingEntry(root, "groups"); ok && entry.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(entry.Content); i += 2 {
			avail = append(avail, entry.Content[i].Value)
		}
	}
	if !containsString(avail, name) {
		if len(avail) == 0 {
			return fmt.Errorf("no group %q (no groups defined)", name)
		}
		sort.Strings(avail)
		return fmt.Errorf("no group %q (available: %s)", name, joinStrings(avail, ", "))
	}
	removeMappingEntry(root, "groups", name)
	// Drop the now-empty groups: key.
	if entry, ok := findMappingEntry(root, "groups"); ok && len(entry.Content) == 0 {
		removeMappingEntry(root, "groups", "")
	}
	return writeDoc(path, doc)
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func joinStrings(list []string, sep string) string {
	out := ""
	for i, v := range list {
		if i > 0 {
			out += sep
		}
		out += v
	}
	return out
}

// readDoc parses path into a yaml.DocumentNode; a missing file
// yields a fresh empty document.
func readDoc(path string) (*yaml.Node, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &yaml.Node{
			Kind: yaml.DocumentNode,
			Content: []*yaml.Node{
				{Kind: yaml.MappingNode, Tag: "!!map"},
			},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return &yaml.Node{
			Kind: yaml.DocumentNode,
			Content: []*yaml.Node{
				{Kind: yaml.MappingNode, Tag: "!!map"},
			},
		}, nil
	}
	if doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: config root must be a mapping, got YAML kind %d", path, int(doc.Content[0].Kind))
	}
	return &doc, nil
}

// writeDoc marshals doc, re-parses it into a File as a sanity
// gate, then writes atomically (temp file + rename, mode 0600).
// Marshal the root mapping, not the DocumentNode: yaml.v3 rejects
// manually constructed DocumentNodes.
func writeDoc(path string, doc *yaml.Node) error {
	var buf strings.Builder
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc.Content[0]); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	data := []byte(buf.String())
	var check File
	if err := yaml.Unmarshal(data, &check); err != nil {
		return fmt.Errorf("refusing to write invalid config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".microvm-config-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// findMappingEntry returns the value node for key in a mapping
// node, or false when the mapping or key is absent.
func findMappingEntry(mapping *yaml.Node, key string) (*yaml.Node, bool) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil, false
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1], true
		}
	}
	return nil, false
}

// ensureMapping returns the child mapping node for key, creating
// an empty mapping when the key is absent.
func ensureMapping(parent *yaml.Node, key string) *yaml.Node {
	if v, ok := findMappingEntry(parent, key); ok && v.Kind == yaml.MappingNode {
		return v
	}
	child := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	setNode(parent, key, child)
	return child
}

// setNode replaces (or appends) the value node for key.
func setNode(parent *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			parent.Content[i+1] = value
			return
		}
	}
	parent.Content = append(parent.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

func setScalar(parent *yaml.Node, key, value string) {
	setNode(parent, key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
}

func setBool(parent *yaml.Node, key string, value bool) {
	v := "false"
	if value {
		v = "true"
	}
	setNode(parent, key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: v})
}

func removeMappingEntry(parent *yaml.Node, key, childKey string) {
	// Remove the (key, childKey) pair from the mapping at parent.
	// When childKey is "", remove the key entry itself.
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			if childKey == "" {
				parent.Content = append(parent.Content[:i], parent.Content[i+2:]...)
				return
			}
			child := parent.Content[i+1]
			if child.Kind != yaml.MappingNode {
				return
			}
			for j := 0; j+1 < len(child.Content); j += 2 {
				if child.Content[j].Value == childKey {
					child.Content = append(child.Content[:j], child.Content[j+2:]...)
					return
				}
			}
			return
		}
	}
}
