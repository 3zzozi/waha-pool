package main

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/3zzozi/waha-pool/internal/version"
)

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "waha",
		Short: "Multi-cloud storage pooling with redundancy and encryption",
		Long: `Waha Pool (واحة, "oasis") combines storage from several cloud providers
that you already have accounts with into one encrypted, compressed and
redundant storage space. Files are split, compressed, encrypted on this
machine and spread across providers with parity, so losing a whole provider
loses no data.

You bring your own provider accounts and app credentials. Waha Pool uses only
official provider APIs and respects each provider's terms and limits.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newVersionCmd())
	return root
}

func newVersionCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return printVersion(cmd.OutOrStdout(), asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output as JSON")
	return cmd
}

func printVersion(w io.Writer, asJSON bool) error {
	info := version.Get()
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(info)
	}
	_, err := fmt.Fprintf(w, "waha %s (%s, %s)\n", info.Version, info.Platform, info.GoVersion)
	if err == nil && info.Commit != "" {
		_, err = fmt.Fprintf(w, "commit %s\n", info.Commit)
	}
	return err
}
