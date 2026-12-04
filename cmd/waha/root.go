package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/spf13/cobra"

	"github.com/3zzozi/waha-pool/internal/browser"
	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/redact"
	"github.com/3zzozi/waha-pool/internal/service"
	"github.com/3zzozi/waha-pool/internal/version"
)

type globals struct {
	json    bool
	home    string
	verbose bool
}

func (g *globals) paths() (config.Paths, error) {
	if g.home != "" {
		return config.PathsIn(g.home, g.home+"/cache"), nil
	}
	return config.DefaultPaths()
}

func (g *globals) logger() *slog.Logger {
	level := slog.LevelWarn
	if g.verbose {
		level = slog.LevelInfo
	}
	return slog.New(redact.Handler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
}

func newService(g *globals, paths config.Paths) (*service.Service, error) {
	return service.New(paths, service.Options{
		OpenURL: func(u string) error {
			fmt.Println("\nOpening your browser to sign in. If it doesn't open, visit this link:\n  " + u)
			_ = browser.Open(u)
			return nil
		},
		Log: g.logger(),
	})
}

func newRootCmd() *cobra.Command {
	g := &globals{}
	root := &cobra.Command{
		Use:   "waha",
		Short: "Multi-cloud storage pooling with redundancy and encryption",
		Long: `Waha Pool (واحة, "oasis") combines storage from several cloud providers
that you already have accounts with into one encrypted, compressed and
redundant storage space. Files are split, compressed, encrypted on this
machine and spread across providers with parity, so losing a whole provider
loses no data.

You bring your own provider accounts and app credentials. Waha Pool uses only
official provider APIs and respects each provider's terms and limits.

Start with:  waha init      (or  waha ui  for the same setup in your browser)`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().BoolVar(&g.json, "json", false, "machine-readable JSON output")
	root.PersistentFlags().StringVar(&g.home, "home", "", "configuration directory (default: your OS config dir; or $WAHA_HOME)")
	root.PersistentFlags().BoolVarP(&g.verbose, "verbose", "v", false, "log more detail to stderr")
	root.AddCommand(
		newVersionCmd(),
		newInitCmd(g), newRecoverCmd(g), newUnlockCmd(g),
		newPutCmd(g), newGetCmd(g), newLsCmd(g), newRmCmd(g), newMkdirCmd(g), newMvCmd(g),
		newStatusCmd(g), newScrubCmd(g), newRepairCmd(g), newDoctorCmd(g), newKeyCmd(g),
		newAddCmd(g), newRmProviderCmd(g), newProviderCmd(g),
		newDaemonCmd(g), newUICmd(g), newServeCmd(g), newServiceCmd(g),
	)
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
