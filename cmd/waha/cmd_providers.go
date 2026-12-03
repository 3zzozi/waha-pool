package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/3zzozi/waha-pool/internal/registry"
	"github.com/3zzozi/waha-pool/internal/service"
)

func newAddCmd(g *globals) *cobra.Command {
	var reconnect, confirmPhrase string
	cmd := &cobra.Command{
		Use:   "add [provider type]",
		Short: "Connect another provider account (or reconnect one with --reconnect <id>)",
		Long: "Connect a provider to an existing pool. Data is then rebalanced onto it.\n" +
			"A second account at the same provider shows a warning about the provider's terms and\n" +
			"needs --i-understand-the-risk (or typing I UNDERSTAND). One account per provider is the\n" +
			"recommended setup.\n\nProvider types: " + typeList(),
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isTerminal(os.Stdin) {
				return errors.New("`waha add` is interactive; run it in a terminal, or use the dashboard (`waha ui`)")
			}
			ctx := cmd.Context()
			if reconnect != "" {
				return reconnectProvider(cmd, g, reconnect)
			}
			kind := ""
			if len(args) == 1 {
				kind = args[0]
			}
			t, ok := registry.Lookup(kind)
			if !ok {
				return fmt.Errorf("choose a provider type: %s", typeList())
			}
			b, err := openBackend(ctx, g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			req, err := askConnect(t)
			if err != nil {
				return err
			}
			req.Confirm = confirmPhrase
			for {
				p, err := b.AddProvider(ctx, req, func(u string) { fmt.Println("Sign in here if your browser didn't open:\n  " + u) })
				var ce *service.ConfirmationError
				if errors.As(err, &ce) {
					fmt.Println("\n" + yellow(ce.Warning))
					ans, perr := prompt("Type I UNDERSTAND to continue, or press Enter to cancel: ")
					if perr != nil || strings.TrimSpace(ans) != service.Confirmation {
						return errors.New("cancelled")
					}
					req.Confirm = service.Confirmation
					continue
				}
				if err != nil {
					return err
				}
				fmt.Println(green("✓ Connected " + t.Name + " as " + p.ID + ". Existing data is being spread onto it."))
				return nil
			}
		},
	}
	cmd.Flags().StringVar(&reconnect, "reconnect", "", "renew the credentials of an existing provider (by id)")
	cmd.Flags().StringVar(&confirmPhrase, "i-understand-the-risk", "", `confirm a risky choice by passing "I UNDERSTAND"`)
	return cmd
}

func typeList() string {
	var ks []string
	for _, t := range registry.Types() {
		if t.Available {
			ks = append(ks, t.Kind)
		}
	}
	return strings.Join(ks, ", ")
}

func reconnectProvider(cmd *cobra.Command, g *globals, id string) error {
	paths, err := g.paths()
	if err != nil {
		return err
	}
	s, err := newService(g, paths)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	if err := s.UnlockUnattended(cmd.Context()); err != nil {
		return fmt.Errorf("%w (if the daemon is running, reconnect from the dashboard instead)", err)
	}
	cfg := s.Config()
	pc, ok := cfg.Provider(id)
	if !ok {
		return fmt.Errorf("unknown provider %q", id)
	}
	t, _ := registry.Lookup(pc.Type)
	req, err := askConnect(t)
	if err != nil {
		return err
	}
	if err := s.ReconnectProvider(cmd.Context(), id, req.Fields, nil); err != nil {
		return err
	}
	fmt.Println(green("✓ Reconnected " + id + "."))
	return nil
}

func newRmProviderCmd(g *globals) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "rm-provider <id>",
		Short: "Move all data off a provider, then disconnect it and forget its credentials",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes && !confirm("Move all data off "+args[0]+" and disconnect it?", false) {
				return errors.New("cancelled")
			}
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			if err := b.RemoveProvider(cmd.Context(), args[0]); err != nil {
				return err
			}
			fmt.Println(green("✓ Removed " + args[0] + "."))
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask for confirmation")
	return cmd
}

func newProviderCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "provider", Short: "Provider housekeeping"}
	cmd.AddCommand(&cobra.Command{
		Use:   "confirm-login <id>",
		Short: "Record that you signed in on the provider's website (resets the inactivity reminder)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			if err := b.ConfirmLogin(cmd.Context(), args[0]); err != nil {
				return err
			}
			fmt.Println(green("✓ Thanks. The reminder for " + args[0] + " is reset."))
			return nil
		},
	})
	return cmd
}
