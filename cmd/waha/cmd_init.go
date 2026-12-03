package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/3zzozi/waha-pool/internal/api"
	"github.com/3zzozi/waha-pool/internal/i18n"
	"github.com/3zzozi/waha-pool/internal/registry"
	"github.com/3zzozi/waha-pool/internal/service"
)

func newInitCmd(g *globals) *cobra.Command {
	var profile string
	var noService bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Set up Waha Pool (one-time wizard)",
		Long: "Interactive one-time setup: choose a passphrase, save your recovery key, connect providers,\n" +
			"see your real capacity, choose redundancy, and install the background service.\n" +
			"Prefer a browser? Run `waha ui` instead.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !isTerminal(os.Stdin) {
				return errors.New("`waha init` is interactive; run it in a terminal, or use `waha ui`")
			}
			paths, err := g.paths()
			if err != nil {
				return err
			}
			s, err := newService(g, paths)
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			if s.State() != service.Uninitialized {
				return errors.New("this computer already has a pool; use `waha add` to connect more providers, or `waha status`")
			}
			ctx := cmd.Context()
			fmt.Println(bold("Waha Pool setup") + "\n" + i18n.T("en", "setup.intro") + "\n")

			// 1. Passphrase and recovery key.
			fmt.Println(bold("1. Passphrase"))
			fmt.Println(i18n.T("en", "setup.pass.help"))
			var rk string
			for {
				p1, err := promptSecret("Passphrase: ")
				if err != nil {
					return err
				}
				if err := service.ValidatePassphrase(p1); err != nil {
					fmt.Println(red(err.Error()))
					continue
				}
				p2, err := promptSecret("Passphrase again: ")
				if err != nil {
					return err
				}
				if p1 != p2 {
					fmt.Println(red(i18n.T("en", "setup.pass.mismatch")))
					continue
				}
				if rk, err = s.BeginSetup(p1); err != nil {
					return err
				}
				break
			}
			fmt.Println("\n" + bold("2. "+i18n.T("en", "setup.rk.title")))
			fmt.Println(i18n.T("en", "setup.rk.help"))
			fmt.Println("\n    " + bold(rk) + "\n")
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

			// 2. Providers.
			fmt.Println(bold("3. Providers"))
			fmt.Println(i18n.T("en", "setup.providers.help"))
			if err := providerLoop(ctx, func(req service.ConnectRequest) (string, error) {
				p, err := s.SetupConnect(ctx, req)
				return p.ID, err
			}, func() int { return len(s.SetupProviders()) }); err != nil {
				return err
			}

			// 3. Capacity and profile.
			fmt.Println("\n" + bold("4. Redundancy"))
			fmt.Println(i18n.T("en", "setup.profile.help"))
			previews, err := s.Preview(ctx)
			if err != nil {
				return err
			}
			fmt.Printf("   Raw capacity of your accounts: %s\n", human(previews[0].Raw))
			for i, p := range previews {
				fmt.Printf("   %d) %-28s %s; %s usable%s\n", i+1, i18n.T("en", "profile."+string(p.Profile)),
					i18n.T("en", "profile."+string(p.Profile)+".desc"), human(p.Usable), warnSuffix(p.Warning))
			}
			if profile == "" {
				profile = "balanced"
				ans, _ := prompt("Choose 1, 2 or 3 [2]: ")
				if n, err := strconv.Atoi(ans); err == nil && n >= 1 && n <= len(previews) {
					profile = string(previews[n-1].Profile)
				}
			}
			install := !noService && confirm("\n"+i18n.T("en", "setup.finish.service"), true)
			note, err := s.FinishSetup(ctx, profile, install)
			if err != nil {
				return err
			}
			fmt.Println("\n" + green("✓ "+i18n.T("en", "setup.finish.done")))
			if note != "" {
				fmt.Println(note)
			}
			fmt.Println("\nNext: `waha put <folder>` to store files, `waha status` for capacity and health, `waha ui` for the dashboard.")
			return nil
		},
	}
	cmd.Flags().StringVar(&profile, "profile", "", "redundancy profile: max-capacity, balanced or safe")
	cmd.Flags().BoolVar(&noService, "no-service", false, "don't install the background service")
	return cmd
}

func warnSuffix(w string) string {
	if w == "" {
		return ""
	}
	return "\n      " + yellow("! "+w)
}

// providerLoop asks for providers until the user is done.
func providerLoop(ctx context.Context, connect func(service.ConnectRequest) (string, error), count func() int) error {
	types := registry.Types()
	for {
		fmt.Println()
		for i, t := range types {
			note := t.FreeTier
			if !t.Available {
				note = "not in this build"
			}
			fmt.Printf("  %2d) %-22s %s\n", i+1, t.Name, dim(note))
		}
		label := "Add a provider (number), or press Enter when done: "
		if count() == 0 {
			label = "Add a provider (number): "
		}
		ans, err := prompt(label)
		if err != nil {
			return err
		}
		if ans == "" {
			if count() == 0 {
				fmt.Println(red("Connect at least one provider."))
				continue
			}
			if count() == 1 {
				fmt.Println(yellow("! With only one provider there is no redundancy: if it fails, data is lost."))
				if !confirm("Continue anyway?", false) {
					continue
				}
			}
			return nil
		}
		n, err := strconv.Atoi(ans)
		if err != nil || n < 1 || n > len(types) {
			fmt.Println(red("Please enter a number from the list."))
			continue
		}
		t := types[n-1]
		if !t.Available {
			fmt.Println(red("This build doesn't include " + t.Name + "."))
			continue
		}
		req, err := askConnect(t)
		if err != nil {
			return err
		}
		for {
			id, err := connect(req)
			var ce *service.ConfirmationError
			if errors.As(err, &ce) {
				fmt.Println("\n" + yellow(ce.Warning))
				ans, perr := prompt("Type I UNDERSTAND to continue, or press Enter to cancel: ")
				if perr != nil {
					return perr
				}
				if strings.TrimSpace(ans) != service.Confirmation {
					break
				}
				req.Confirm = service.Confirmation
				continue
			}
			if err != nil {
				fmt.Println(red("✗ " + err.Error()))
				break
			}
			fmt.Println(green("✓ Connected " + t.Name + " as " + id + "."))
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// askConnect shows the guide for a provider type and asks for its fields.
func askConnect(t registry.Type) (service.ConnectRequest, error) {
	fmt.Println("\n" + bold(i18n.T("en", "connect.title", t.Name)))
	for i := 1; i <= t.Steps; i++ {
		fmt.Printf("  %d. %s\n", i, i18n.T("en", "guide."+t.Kind+"."+strconv.Itoa(i)))
	}
	for _, l := range t.Links {
		fmt.Printf("     %s: %s\n", l.Label, l.URL)
	}
	req := service.ConnectRequest{Kind: t.Kind, Fields: map[string]string{}}
	for _, f := range t.Fields {
		label := i18n.T("en", "field."+f.Name)
		if !f.Required {
			label += dim(" (optional)")
		}
		label += ": "
		var v string
		var err error
		if f.Secret {
			v, err = promptSecret(label)
		} else {
			v, err = prompt(label)
		}
		if err != nil {
			return req, err
		}
		req.Fields[f.Name] = v
	}
	if t.Auth == "oauth" {
		fmt.Println(dim("Connecting… your browser will open to sign in."))
	} else {
		fmt.Println(dim(i18n.T("en", "connect.testing")))
	}
	return req, nil
}

func newRecoverCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "recover",
		Short: "Restore your pool on a new machine (providers + passphrase or recovery key)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !isTerminal(os.Stdin) {
				return errors.New("`waha recover` is interactive; run it in a terminal, or use `waha ui`")
			}
			paths, err := g.paths()
			if err != nil {
				return err
			}
			s, err := newService(g, paths)
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			ctx := cmd.Context()
			if err := s.BeginRecovery(); err != nil {
				return err
			}
			fmt.Println(bold("Recover a Waha Pool") + "\n" + i18n.T("en", "setup.recover.help"))
			if err := providerLoop(ctx, func(req service.ConnectRequest) (string, error) {
				p, err := s.SetupConnect(ctx, req)
				return p.ID, err
			}, func() int { return len(s.SetupProviders()) }); err != nil {
				return err
			}
			for {
				secret, err := promptSecret("Passphrase or recovery key: ")
				if err != nil {
					return err
				}
				rep, err := s.FinishRecovery(ctx, secret)
				if err != nil {
					fmt.Println(red("✗ " + err.Error()))
					continue
				}
				fmt.Printf("%s Restored pool %s from the file-list backup taken %s.\n", green("✓"), rep.PoolID, rep.SnapshotTime.Local().Format("2006-01-02 15:04"))
				if len(rep.MissingProviders) > 0 {
					fmt.Println(yellow("! Not connected (their data is read from parity): " + strings.Join(rep.MissingProviders, ", ")))
					fmt.Println("  If those accounts are gone, remove them with `waha rm-provider <id>` to rebuild their data elsewhere.")
				}
				if confirm(i18n.T("en", "setup.finish.service"), true) {
					if msg, err := s.InstallService(); err != nil {
						fmt.Println(red("✗ " + err.Error()))
					} else {
						fmt.Println(msg)
					}
				}
				return nil
			}
		},
	}
}

func newUnlockCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "unlock",
		Short: "Unlock the pool (if the background service can't do it by itself)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := g.paths()
			if err != nil {
				return err
			}
			if c, err := api.Dial(cmd.Context(), paths.Runtime); err == nil {
				if st, _ := c.State(cmd.Context()); st == service.Ready {
					fmt.Println(green("✓ The pool is already unlocked."))
					return nil
				}
				return errors.New("the daemon is running but locked; unlock it from the dashboard (`waha ui`)")
			}
			s, err := newService(g, paths)
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			secret, err := promptSecret("Passphrase or recovery key: ")
			if err != nil {
				return err
			}
			if err := s.Unlock(cmd.Context(), secret); err != nil {
				return err
			}
			fmt.Println(green("✓ Unlocked. The key is stored in your OS keyring so the background service can unlock by itself."))
			return nil
		},
	}
}
