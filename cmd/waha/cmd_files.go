package main

import (
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

func newPutCmd(g *globals) *cobra.Command {
	var to string
	cmd := &cobra.Command{
		Use:     "put <local file or folder>... [--to /pool/folder]",
		Short:   "Store local files or folders in the pool",
		Example: "  waha put ~/Documents/taxes --to /backup\n  waha put photo.jpg",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			res, err := b.PutLocal(cmd.Context(), args, to)
			if g.json {
				return printJSON(cmd.OutOrStdout(), res)
			}
			if err != nil {
				return fmt.Errorf("%w\n%d file(s) were stored before the error; run the same command again to continue", err, res.Files)
			}
			fmt.Printf("%s Stored %d file(s), %s.\n", green("✓"), res.Files, human(res.Bytes))
			if s := res.Stats; s.BytesIn > 0 {
				fmt.Printf("  %d new chunk(s), %d already stored (deduplicated); %s after compression and encryption.\n",
					s.ChunksNew, s.ChunksDeduped, human(s.BytesSealed))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&to, "to", "/", "destination folder in the pool")
	return cmd
}

func newGetCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:     "get <pool path> [local destination]",
		Short:   "Download a file or folder from the pool",
		Example: "  waha get /backup/taxes ~/Restore/\n  waha get /photo.jpg ./photo.jpg",
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			dest := "./"
			if len(args) == 2 {
				dest = args[1]
			}
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			n, err := b.GetLocal(cmd.Context(), args[0], dest)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), map[string]int{"files": n})
			}
			fmt.Printf("%s Downloaded and verified %d file(s).\n", green("✓"), n)
			return nil
		},
	}
}

func newLsCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "ls [folder]",
		Short: "List files in the pool",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "/"
			if len(args) == 1 {
				dir = args[0]
			}
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			entries, err := b.List(cmd.Context(), dir)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), entries)
			}
			if len(entries) == 0 {
				fmt.Println(dim("(empty)"))
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			for _, e := range entries {
				name := e.Name
				if e.IsDir {
					name = bold(name + "/")
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", human(e.Size), e.ModTime.Local().Format("2006-01-02 15:04"), name)
			}
			return tw.Flush()
		},
	}
}

func newRmCmd(g *globals) *cobra.Command {
	var recursive bool
	cmd := &cobra.Command{
		Use:   "rm <pool path>",
		Short: "Delete a file (or a folder with -r)",
		Long: "Delete a file, or with -r a folder and everything in it. The space is freed by the next cleanup\n" +
			"(after a safety window of a few hours, during which an older metadata snapshot can still bring it back).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			n, err := b.Remove(cmd.Context(), args[0], recursive)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), map[string]int{"removed": n})
			}
			fmt.Printf("%s Deleted %d file(s).\n", green("✓"), n)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false, "delete a folder and its contents")
	return cmd
}

func newMkdirCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "mkdir <pool folder>",
		Short: "Create an empty folder",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			return b.Mkdir(cmd.Context(), args[0])
		},
	}
}

func newMvCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "mv <from> <to>",
		Short: "Move or rename a file or folder (no data is copied)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := openBackend(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()
			n, err := b.Rename(cmd.Context(), args[0], args[1])
			if err == nil && !g.json {
				fmt.Printf("%s Moved %d file(s).\n", green("✓"), n)
			}
			return err
		},
	}
}
