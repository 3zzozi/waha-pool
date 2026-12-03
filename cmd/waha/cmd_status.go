package main

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/3zzozi/waha-pool/internal/health"
	"github.com/3zzozi/waha-pool/internal/service"
)

func newStatusCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show capacity (raw and usable), provider health and alerts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			ov, err := b.Overview(cmd.Context(), true)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), ov)
			}
			printOverview(ov)
			return nil
		},
	}
}

func printOverview(ov service.Overview) {
	st := ov.Status
	if st == nil {
		fmt.Println("Pool state:", ov.State)
		return
	}
	fmt.Println(bold("Capacity") + dim("  (honest numbers: parity and safety reserves are subtracted)"))
	fmt.Printf("  Raw (what the accounts report):  %s total, %s free\n", human(st.RawTotal), human(st.RawFree))
	fmt.Printf("  Usable with %s (%d data + %d parity):  %s total, %s free\n",
		st.Profile, st.K, st.M, human(st.UsableTotal), human(st.UsableFree))
	if st.CompressionRatio > 0 && st.CompressionRatio < 1 {
		fmt.Printf("  With compression like so far:  about %s free %s\n", human(st.EstimatedFreeWithCompression), dim("(estimate)"))
	}
	fmt.Printf("  Files: %d, %s; stored as %s; saved %s by compression and %s by deduplication\n",
		st.Files, human(st.LogicalBytes), human(st.StoredBytes), human(st.CompressionSaved), human(st.DedupSaved))
	if st.Warning != "" {
		fmt.Println(" ", yellow("! "+st.Warning))
	}
	fmt.Println()
	fmt.Println(bold("Providers"))
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, h := range ov.Health {
		state := string(h.State)
		switch {
		case h.AuthProblem:
			state = red("✗ reconnect needed")
		case h.State == health.Healthy:
			state = green("✓ healthy")
		case h.State == health.Dead:
			state = red("✗ unreachable")
		default:
			state = yellow("! " + state)
		}
		quota := human(h.QuotaUsed) + " / " + human(h.QuotaTotal)
		if h.QuotaUnlimited {
			quota = human(h.QuotaUsed) + " / unlimited"
		}
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\tlast ok %s\n", h.ID, state, quota, ago(h.LastSuccess))
	}
	ids := make([]string, 0, len(ov.Unbuilt))
	for id := range ov.Unbuilt {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\n", id, red("✗ not loaded"), ov.Unbuilt[id])
	}
	_ = tw.Flush()
	fmt.Printf("  Repairs waiting: %d. Last file-list backup: %s\n", st.RepairQueue, snapshotAge(st.LastSnapshot))
	if len(ov.Alerts) > 0 {
		fmt.Println()
		fmt.Println(bold("Needs your attention"))
		for _, a := range ov.Alerts {
			fmt.Printf("  %s  %s\n     %s\n", severityMark(a.Severity), a.Title, strings.ReplaceAll(a.Message, "\n", "\n     "))
		}
	}
}

func snapshotAge(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return "never"
	}
	return ago(t)
}

func newScrubCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "scrub",
		Short: "Verify a sample of every provider's data now and repair damage",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			res, rep, err := b.ScrubAll(cmd.Context())
			if g.json {
				return printJSON(cmd.OutOrStdout(), map[string]any{"providers": res, "repair": rep, "error": errString(err)})
			}
			ids := make([]string, 0, len(res))
			for id := range res {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			for _, id := range ids {
				r := res[id]
				ok := r.Missing+r.Corrupt == 0 && r.Heartbeat
				fmt.Printf("%s %s: checked %d piece(s), %d missing, %d corrupt, heartbeat %v\n", okMark(ok), id, r.Checked, r.Missing, r.Corrupt, r.Heartbeat)
			}
			fmt.Printf("Repaired %d, re-encoded %d, %d waiting for retry.\n", rep.Repaired, rep.Reencoded, rep.Failed)
			return err
		},
	}
}

func newRepairCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "repair",
		Short: "Rebuild missing or damaged pieces now",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			rep, err := b.Repair(cmd.Context())
			if g.json {
				return printJSON(cmd.OutOrStdout(), rep)
			}
			fmt.Printf("%s Repaired %d piece(s), re-encoded %d chunk(s); %d will be retried; %d chunk(s) can't be repaired right now.\n",
				okMark(err == nil && rep.Unrecoverable == 0), rep.Repaired, rep.Reencoded, rep.Failed, rep.Unrecoverable)
			return err
		},
	}
}

func newDoctorCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check the setup and explain how to fix problems",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var checks []service.Check
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				paths, perr := g.paths()
				if perr != nil {
					return perr
				}
				s, serr := newService(g, paths)
				if serr != nil {
					return serr
				}
				checks = s.Doctor(cmd.Context())
				checks = append(checks, service.Check{Name: "open pool", OK: false, Detail: err.Error()})
			} else {
				defer func() { _ = b.Close() }()
				if checks, err = b.Doctor(cmd.Context()); err != nil {
					return err
				}
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), checks)
			}
			bad := 0
			for _, c := range checks {
				fmt.Printf("%s %s: %s\n", okMark(c.OK), c.Name, c.Detail)
				if !c.OK {
					bad++
					if c.Fix != "" {
						fmt.Printf("    → %s\n", c.Fix)
					}
				}
			}
			if bad == 0 {
				fmt.Println(green("Everything looks good."))
			}
			return nil
		},
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
