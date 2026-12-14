package cli

// Phase 2: `conduit lineage`, the CLI over the handover log. Every command is a
// thin front end over kbservice: it parses flags, calls one library method and
// prints with the library's renderer (or its --json data).

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/simpleflo/conduit/internal/kbservice"
)

func lineageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "lineage",
		Short: "See which passages Conduit handed to AI clients",
		Long: `Conduit logs every response that hands passage text to an AI client or the
terminal: when, to which client, through which tool, and exactly which passages.
These commands read that log. It lives in the knowledge base file and never
leaves this machine.

Examples:
  conduit lineage list --since 2026-12-01
  conduit lineage show h_01JF3K9Q2ZB7M4XA --text
  conduit lineage passage chunk_0123456789abcdef
  conduit lineage check --answer-file answer.txt
  conduit lineage session ~/.claude/projects/<project>/<session>.jsonl
  conduit lineage verify`,
	}
	cmd.AddCommand(lineageListCmd(), lineageShowCmd(), lineagePassageCmd(), lineageCheckCmd(),
		lineageSessionCmd(), lineageVerifyCmd(), lineagePruneCmd())
	return cmd
}

// parseSince reads a date (2026-12-01) or a time (RFC 3339).
func parseSince(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%q is not a date (2026-12-01) or a time (2026-12-01T09:00:00Z)", v)
}

func printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

func lineageListCmd() *cobra.Command {
	var since, client, tool string
	var limit int
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "Recent handovers, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := parseSince(since)
			if err != nil {
				return err
			}
			svc, err := openKB()
			if err != nil {
				return err
			}
			defer svc.Close()
			recs, err := svc.LineageList(cmd.Context(), kbservice.LineageFilter{Since: t, Client: client, Tool: tool, Limit: limit, WithItems: !jsonOutput})
			if err != nil {
				return err
			}
			if jsonOutput {
				if recs == nil {
					recs = []kbservice.HandoverRecord{}
				}
				return printJSON(map[string]any{"handovers": recs})
			}
			if len(recs) == 0 {
				fmt.Println("No handovers logged.")
				return nil
			}
			fmt.Println(kbservice.RenderLineageList(recs))
			return nil
		},
	}
	cmd.Flags().StringVar(&since, "since", "", "Only handovers on or after this date or time")
	cmd.Flags().StringVar(&client, "client", "", "Only this client (as it names itself, e.g. claude-code)")
	cmd.Flags().StringVar(&tool, "tool", "", "Only this tool (e.g. kb_recall, cli:kb search)")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum handovers to list")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

func lineageShowCmd() *cobra.Command {
	var withText, jsonOutput bool
	cmd := &cobra.Command{
		Use:   "show <handover_id>",
		Short: "One handover: its passages, and with --text the exact text sent",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openKB()
			if err != nil {
				return err
			}
			defer svc.Close()
			res, err := svc.LineageShow(cmd.Context(), args[0], withText)
			if err != nil {
				return err
			}
			if jsonOutput {
				return printJSON(res)
			}
			fmt.Println(kbservice.RenderLineageShow(res))
			return nil
		},
	}
	cmd.Flags().BoolVar(&withText, "text", false, "Also print the exact text that was sent")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

func lineagePassageCmd() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "passage <passage_id or document_id>",
		Short: "Every handover that carried this passage or document",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openKB()
			if err != nil {
				return err
			}
			defer svc.Close()
			uses, err := svc.LineagePassage(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if jsonOutput {
				if uses == nil {
					uses = []kbservice.PassageUse{}
				}
				return printJSON(map[string]any{"uses": uses})
			}
			fmt.Println(kbservice.RenderPassageUses(uses))
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

func lineageCheckCmd() *cobra.Command {
	var answerFile, handover, since string
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "check --answer-file FILE",
		Short: "Check an answer against what Conduit handed over",
		Long: `Marks each sentence of an answer: quoted, facts match, facts differ, similar
meaning, or not found in what Conduit handed over. Checks every [passage_id]
citation too. Use --answer-file - to read the answer from standard input.

With no --handover and no --since, the answer is checked against the newest 50
searches and reads of the last 24 hours, from every client.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if answerFile == "" {
				return errors.New("give the answer with --answer-file FILE (or - for standard input)")
			}
			var data []byte
			var err error
			if answerFile == "-" {
				data, err = io.ReadAll(cmd.InOrStdin())
			} else {
				data, err = os.ReadFile(answerFile)
			}
			if err != nil {
				return fmt.Errorf("read answer: %w", err)
			}
			t, err := parseSince(since)
			if err != nil {
				return err
			}
			svc, err := openKB()
			if err != nil {
				return err
			}
			defer svc.Close()
			rep, err := svc.CheckAnswer(cmd.Context(), kbservice.CheckRequest{
				Answer: string(data), HandoverID: handover, AllClients: true, Since: t,
			})
			if err != nil {
				return err
			}
			if jsonOutput {
				return printJSON(rep)
			}
			fmt.Println(kbservice.RenderCheckReport(rep))
			return nil
		},
	}
	cmd.Flags().StringVar(&answerFile, "answer-file", "", "File holding the answer; - reads standard input")
	cmd.Flags().StringVar(&handover, "handover", "", "Check only against this handover")
	cmd.Flags().StringVar(&since, "since", "", "Check against handovers on or after this date or time")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

func lineageSessionCmd() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "session <Claude Code session file>",
		Short: "Report which Conduit handovers each reply in a Claude Code session used",
		Long: `Reads a Claude Code session file (.jsonl), finds the Conduit responses in it
by their stamp lines, pairs them with the reply that followed, and checks each
reply against them. It reads the file only; it does not index it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openKB()
			if err != nil {
				return err
			}
			defer svc.Close()
			rep, err := svc.SessionReport(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if jsonOutput {
				return printJSON(rep)
			}
			fmt.Println(kbservice.RenderSessionReport(rep))
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

func lineageVerifyCmd() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Check the handover log's hash chain",
		Long: `Recomputes every entry's hash and checks the chain. Prints OK, or the first
broken entry, plus any gaps (entries that could not be written). Exits 1 when
the chain is broken.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openKB()
			if err != nil {
				return err
			}
			defer svc.Close()
			rep, err := svc.LineageVerify(cmd.Context())
			if err != nil {
				return err
			}
			if jsonOutput {
				if err := printJSON(rep); err != nil {
					return err
				}
			} else {
				fmt.Println(kbservice.RenderVerify(rep))
			}
			if !rep.OK {
				return exitWith(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

func lineagePruneCmd() *cobra.Command {
	var before string
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Apply retention now",
		Long: `Removes handover entries older than lineage.keep_days and sent text older than
lineage.keep_text_days. With --before, also removes every entry before that
date. Retention also runs by itself when a Conduit program starts, at most
once a day.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := parseSince(before)
			if err != nil {
				return err
			}
			if t.After(time.Now()) {
				return fmt.Errorf("--before %s is in the future; that would remove every entry. Use today's date to clear the log up to now", before)
			}
			svc, err := openKB()
			if err != nil {
				return err
			}
			defer svc.Close()
			rep, err := svc.LineagePrune(cmd.Context(), t)
			if err != nil {
				return err
			}
			fmt.Printf("Removed %d entries and %d stored texts.\n", rep.EntriesRemoved, rep.TextsPurged)
			return nil
		},
	}
	cmd.Flags().StringVar(&before, "before", "", "Also remove every entry before this date or time")
	return cmd
}
