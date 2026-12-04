package main

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/3zzozi/waha-pool/internal/engine"
	"github.com/3zzozi/waha-pool/internal/service"
)

func newKeyCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "key",
		Short: "Change your passphrase or get a new recovery key",
		Long: "Both changes are instant: your data stays encrypted with the same master key, and only the\n" +
			"small key envelope stored on each provider is rewritten. You need your current passphrase\n" +
			"or recovery key.",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "passphrase",
		Short: "Change the passphrase (the recovery key stays the same)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !isTerminal(os.Stdin) {
				return errors.New("`waha key passphrase` is interactive; run it in a terminal, or use the dashboard")
			}
			current, err := promptSecret("Current passphrase or recovery key: ")
			if err != nil {
				return err
			}
			var next string
			for {
				p1, err := promptSecret("New passphrase: ")
				if err != nil {
					return err
				}
				if err := service.ValidatePassphrase(p1); err != nil {
					fmt.Println(red(err.Error()))
					continue
				}
				p2, err := promptSecret("New passphrase again: ")
				if err != nil {
					return err
				}
				if p1 != p2 {
					fmt.Println(red("The passphrases don't match."))
					continue
				}
				next = p1
				break
			}
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			res, err := b.ChangePassphrase(cmd.Context(), current, next)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), res)
			}
			fmt.Println(green("✓ Passphrase changed."))
			printRewrap(res, "passphrase")
			if os.Getenv("WAHA_PASSPHRASE_FILE") != "" {
				fmt.Println(yellow("! WAHA_PASSPHRASE_FILE is set: put the new passphrase in that file too."))
			}
			return nil
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "recovery",
		Short: "Create a new recovery key (the old one stops working)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !isTerminal(os.Stdin) {
				return errors.New("`waha key recovery` is interactive; run it in a terminal, or use the dashboard")
			}
			current, err := promptSecret("Current passphrase or recovery key: ")
			if err != nil {
				return err
			}
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			rk, res, err := b.NewRecoveryKey(cmd.Context(), current)
			if err != nil {
				return err
			}
			fmt.Println(green("✓ New recovery key created. The old one no longer works."))
			fmt.Println("Store it somewhere safe, away from this computer. It is shown only once.")
			fmt.Println("\n    " + bold(rk) + "\n")
			printRewrap(res, "recovery key")
			for {
				ans, err := prompt(`Type "I SAVED IT" once it is stored safely: `)
				if err != nil {
					return err
				}
				if strings.EqualFold(strings.TrimSpace(ans), "I SAVED IT") {
					break
				}
			}
			fmt.Print("\x1b[2J\x1b[H") // clear the screen so the key doesn't stay visible
			return nil
		},
	})
	return cmd
}

// printRewrap tells the user about providers that still hold the old key
// envelope (and so still accept the old secret) until they're reachable.
func printRewrap(res engine.RewrapResult, what string) {
	if len(res.Pending) == 0 {
		fmt.Printf("Updated on all %d providers.\n", len(res.Updated))
		return
	}
	ids := make([]string, 0, len(res.Pending))
	for id := range res.Pending {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	fmt.Println(yellow(fmt.Sprintf("! Not yet updated on: %s (unreachable).", strings.Join(ids, ", "))))
	fmt.Printf("  Until they are, the old %s still unlocks the pool through them. The daily check\n", what)
	fmt.Println("  retries automatically; `waha doctor` shows whether they are reachable again.")
}
