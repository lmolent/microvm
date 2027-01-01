package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"microvm/internal/config"
	"microvm/internal/paths"
)

// groupTargetPath is the file `group add`/`rm` edit: the explicit
// $MICROVM_CONFIG when set (it may not exist yet), else the loaded
// global config's path, else the default global location.
func groupTargetPath() (string, error) {
	if gp := os.Getenv("MICROVM_CONFIG"); gp != "" {
		return gp, nil
	}
	loaded, err := config.Load(globalProject)
	if err != nil {
		return "", err
	}
	if loaded.Global != nil {
		return loaded.Global.Path, nil
	}
	return paths.GlobalConfig(), nil
}

type groupRow struct {
	Name         string `json:"name" yaml:"name"`
	LoginServer  string `json:"login_server,omitempty" yaml:"login_server,omitempty"`
	AcceptRoutes bool   `json:"accept_routes,omitempty" yaml:"accept_routes,omitempty"`
	Egress       string `json:"egress,omitempty" yaml:"egress,omitempty"`
	Via          string `json:"via,omitempty" yaml:"via,omitempty"`
}

func groupRows(f *config.File) []groupRow {
	var rows []groupRow
	for _, name := range config.ListGroups(f) {
		g := f.Groups[name]
		r := groupRow{Name: name}
		if g.VPN != nil && g.VPN.Tailscale != nil {
			r.LoginServer = g.VPN.Tailscale.LoginServer
			r.AcceptRoutes = g.VPN.Tailscale.AcceptRoutes != nil && *g.VPN.Tailscale.AcceptRoutes
		}
		if g.Egress != nil {
			r.Egress = *g.Egress
		}
		if g.Via != nil {
			r.Via = *g.Via
		}
		rows = append(rows, r)
	}
	return rows
}

func loadGlobalGroups() (*config.File, error) {
	loaded, err := config.Load(globalProject)
	if err != nil {
		return nil, err
	}
	if loaded.Global == nil {
		return &config.File{Groups: map[string]config.Spec{}}, nil
	}
	return loaded.Global, nil
}

func newGroupCmd() *cobra.Command {
	var bareJSON bool
	var bareFmt string
	cmd := &cobra.Command{
		Use:   "group",
		Short: "Manage group profiles (global config groups:)",
		Long: "List, create, inspect or remove group profiles in the global config.\n" +
			"A group profile carries the network pair (tailscale VPN or a broker via)\n" +
			"and egress policy applied to adhoc VMs started with `run --group`.\n" +
			"The auth key stays separate: `microvm secret set --group <name> TS_AUTHKEY`.",
		Example: `  microvm group add zakaznik1 --login-server https://headscale.example --accept-routes
  microvm group add corp --via headscale:gw-1 --egress balanced
  microvm group ls
  microvm group show zakaznik1`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGroupListWith(bareJSON, bareFmt)
		},
	}
	addOutputFlags(cmd, &bareJSON, &bareFmt)

	var loginServer, egress, via string
	var acceptRoutes bool
	add := &cobra.Command{
		Use:   "add NAME",
		Short: "Create or update a group profile (tailscale / egress / via)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGroupAdd(cmd, args[0], loginServer, acceptRoutes, egress, via)
		},
	}
	add.Flags().StringVar(&loginServer, "login-server", "", "tailscale control server URL (headscale or Tailscale)")
	add.Flags().BoolVar(&acceptRoutes, "accept-routes", false, "accept routes from peers")
	add.Flags().StringVar(&egress, "egress", "", "egress policy: open|balanced|deny|learn")
	add.Flags().StringVar(&via, "via", "", "route via a gateway VM: headscale:<gateway>")
	cmd.AddCommand(add)

	var lsJSON bool
	var lsFmt string
	ls := &cobra.Command{
		Use:   "ls",
		Short: "List group profiles",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGroupListWith(lsJSON, lsFmt)
		},
	}
	addOutputFlags(ls, &lsJSON, &lsFmt)
	cmd.AddCommand(ls)

	var showJSON bool
	var showFmt string
	show := &cobra.Command{
		Use:   "show NAME",
		Short: "Show one group profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGroupShow(showJSON, showFmt, args[0])
		},
	}
	addOutputFlags(show, &showJSON, &showFmt)
	cmd.AddCommand(show)

	rm := &cobra.Command{
		Use:   "rm NAME",
		Short: "Remove a group profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGroupRm(args[0])
		},
	}
	cmd.AddCommand(rm)
	return cmd
}

func runGroupAdd(cmd *cobra.Command, name, loginServer string, acceptRoutes bool, egress, via string) error {
	if !paths.ValidName(name) {
		return usageErr("invalid group name %q (single path segment, no '/', '..' or leading '-')", name)
	}
	patch := config.GroupPatch{}
	if cmd.Flags().Changed("login-server") {
		patch.LoginServer = &loginServer
	}
	if cmd.Flags().Changed("accept-routes") {
		patch.AcceptRoutes = &acceptRoutes
	}
	if cmd.Flags().Changed("egress") {
		patch.Egress = &egress
	}
	if cmd.Flags().Changed("via") {
		patch.Via = &via
	}
	target, err := groupTargetPath()
	if err != nil {
		return err
	}
	if err := config.EditGroup(target, name, patch); err != nil {
		return err
	}
	fmt.Printf("group %q written to %s\n", name, target)
	return nil
}

func runGroupListWith(jsonFlag bool, outFmt string) error {
	format, err := outputFormat(outFmt, jsonFlag)
	if err != nil {
		return err
	}
	f, err := loadGlobalGroups()
	if err != nil {
		return err
	}
	rows := groupRows(f)
	if rows == nil {
		rows = []groupRow{}
	}
	if format != "text" {
		return printStructured(format, rows)
	}
	if len(rows) == 0 {
		fmt.Println("no groups defined")
		return nil
	}
	for _, r := range rows {
		var parts []string
		if r.LoginServer != "" {
			parts = append(parts, "login_server="+r.LoginServer)
		}
		if r.AcceptRoutes {
			parts = append(parts, "accept_routes=true")
		}
		if r.Egress != "" {
			parts = append(parts, "egress="+r.Egress)
		}
		if r.Via != "" {
			parts = append(parts, "via="+r.Via)
		}
		fmt.Printf("%-16s %s\n", r.Name, strings.Join(parts, " "))
	}
	return nil
}

func runGroupShow(jsonFlag bool, outFmt, name string) error {
	format, err := outputFormat(outFmt, jsonFlag)
	if err != nil {
		return err
	}
	f, err := loadGlobalGroups()
	if err != nil {
		return err
	}
	g, ok := f.Groups[name]
	if !ok {
		if avail := config.ListGroups(f); len(avail) > 0 {
			return usageErr("no group %q (available: %s)", name, strings.Join(avail, ", "))
		}
		return usageErr("no group %q (no groups defined)", name)
	}
	rows := groupRows(f)
	var row groupRow
	for _, r := range rows {
		if r.Name == name {
			row = r
		}
	}
	_ = g
	if format == "text" {
		b, merr := yaml.Marshal(row)
		if merr != nil {
			return merr
		}
		fmt.Print(string(b))
		return nil
	}
	return printStructured(format, row)
}

func runGroupRm(name string) error {
	if !paths.ValidName(name) {
		return usageErr("invalid group name %q (single path segment, no '/', '..' or leading '-')", name)
	}
	target, err := groupTargetPath()
	if err != nil {
		return err
	}
	if err := config.RemoveGroup(target, name); err != nil {
		return err
	}
	fmt.Printf("removed group %q from %s\n", name, target)
	return nil
}
