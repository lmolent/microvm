package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"microvm/internal/secrets"
)

func newSecretCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secret",
		Short: "Host-side secret store (values from stdin)",
		Long:  "Host-side secret store (OS keyring, falling back to 0600 files). Values are read from stdin only.",
		Example: `  printf '%s' "$TOKEN" | microvm secret set TOKEN
  microvm secret ls`,
		Args: cobra.NoArgs,
	}
	var setVM, setGroup string
	setCmd := &cobra.Command{
		Use:     "set [--vm <name>|--group <name>] <NAME>",
		Short:   "Store a secret (value read from stdin)",
		Long:    "Store a secret (OS keyring, falling back to a 0600 file). The value is read from stdin, never from argv.",
		Example: `  printf '%s' "$TOKEN" | microvm secret set TOKEN --group dev`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sc, err := secrets.ParseScope(setVM, setGroup)
			if err != nil {
				return usageErr("%v", err)
			}
			return runSecretSet(sc, args[0])
		},
	}
	setCmd.Flags().StringVar(&setVM, "vm", "", "store/lookup the secret for this VM only")
	setCmd.Flags().StringVar(&setGroup, "group", "", "store/lookup the secret for this VM group only")
	var listVM, listGroup string
	var listJSON bool
	var listOutFmt string
	listCmd := &cobra.Command{
		Use: "ls [-o text|json|yaml]",

		Short:   "List stored secret names (values are never printed)",
		Long:    "List stored secret names (values are never printed).",
		Example: `  microvm secret ls -o json`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			sc, err := secrets.ParseScope(listVM, listGroup)
			if err != nil {
				return usageErr("%v", err)
			}
			return runSecretList(sc, listJSON, listOutFmt)
		},
	}
	addOutputFlags(listCmd, &listJSON, &listOutFmt)
	listCmd.Flags().StringVar(&listVM, "vm", "", "store/lookup the secret for this VM only")
	listCmd.Flags().StringVar(&listGroup, "group", "", "store/lookup the secret for this VM group only")
	var rmVM, rmGroup string
	rmCmd := &cobra.Command{
		Use:     "rm [--vm <name>|--group <name>] <NAME>",
		Short:   "Delete a secret from the keyring and/or the file store",
		Example: `  microvm secret rm TOKEN`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sc, err := secrets.ParseScope(rmVM, rmGroup)
			if err != nil {
				return usageErr("%v", err)
			}
			return runSecretRm(sc, args[0])
		},
	}
	rmCmd.Flags().StringVar(&rmVM, "vm", "", "store/lookup the secret for this VM only")
	rmCmd.Flags().StringVar(&rmGroup, "group", "", "store/lookup the secret for this VM group only")
	cmd.AddCommand(setCmd, listCmd, rmCmd)
	return cmd
}

func runSecretSet(sc secrets.Scope, name string) error {
	{
		rest := []string{name}
		var b []byte
		if term.IsTerminal(int(os.Stdin.Fd())) {
			fmt.Fprintf(os.Stderr, "Enter value for %s: ", name)
			pw, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			if err != nil {
				return err
			}
			b = pw
		} else {
			var err error
			b, err = io.ReadAll(os.Stdin)
			if err != nil {
				return err
			}
		}
		if len(strings.TrimSpace(string(b))) == 0 {
			fmt.Fprintf(os.Stderr, "warning: storing an empty value for secret %q\n", rest[0])
		}
		if err := secrets.Set(sc, rest[0], string(b)); err != nil {
			return err
		}
		fmt.Printf("secret %q stored (%s)\n", rest[0], sc.Label())
		return nil
	}
}

func runSecretList(sc secrets.Scope, jsonFlag bool, outFmt string) error {
	{
		format, ferr := outputFormat(outFmt, jsonFlag)
		if ferr != nil {
			return ferr
		}
		names, err := secrets.List()
		if err != nil {
			return err
		}
		type secretRow struct {
			Scope string `json:"scope" yaml:"scope"`
			Name  string `json:"name" yaml:"name"`
		}
		// --vm shows every secret that would apply to the VM (global +
		// its group + its own scope), so stored-vs-injected confusion
		// is visible; --group shows group + global.
		applyPrefixes := []string{}
		if sc.Kind == "vm" && sc.Name != "" {
			applyPrefixes = append(applyPrefixes, "global", "vm:"+sc.Name)
			if e, err := newEngine(); err == nil {
				if v, merr := e.Loaded.Merge(sc.Name); merr == nil && v.Group != "" {
					applyPrefixes = append(applyPrefixes, "group:"+v.Group)
				}
			}
		} else if sc.Kind == "group" {
			applyPrefixes = []string{"global", sc.Label()}
		}
		var rows []secretRow
		for _, n := range names {
			if len(applyPrefixes) > 0 {
				matched := false
				for _, pfx := range applyPrefixes {
					if strings.HasPrefix(n, pfx+" ") {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			if i := strings.Index(n, " "); i > 0 {
				rows = append(rows, secretRow{Scope: n[:i], Name: n[i+1:]})
			}
		}
		if format != "text" {
			if rows == nil {
				rows = []secretRow{}
			}
			return printStructured(format, rows)
		}
		if len(rows) == 0 {
			fmt.Println("no secrets stored")
			return nil
		}
		for _, r := range rows {
			fmt.Println(r.Scope + " " + r.Name)
		}
		return nil
	}
}

func runSecretRm(sc secrets.Scope, name string) error {
	{
		rest := []string{name}
		if err := secrets.Delete(sc, rest[0]); err != nil {
			return err
		}
		fmt.Printf("secret %q removed (%s)\n", rest[0], sc.Label())
		return nil
	}
}
