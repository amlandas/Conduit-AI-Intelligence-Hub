package cli

// Phase 1 CLI twins of the kb_recall and kb_get_passages MCP tools, plus
// `kb set-sync`. Each one parses flags, calls one kbservice method and prints
// the delivered handover with the shared renderer, so the CLI and the MCP
// server cannot drift apart.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/simpleflo/conduit/internal/kb"
	"github.com/simpleflo/conduit/internal/kbservice"
)

// passageJSON is the --json shape of one passage.
type passageJSON struct {
	PassageID  string   `json:"passage_id"`
	PassageIDs []string `json:"passage_ids,omitempty"`
	DocumentID string   `json:"document_id"`
	Title      string   `json:"title"`
	Path       string   `json:"path"`
	Kind       string   `json:"kind"`
	Position   int      `json:"position"`
	Total      int      `json:"total"`
	TurnStart  int      `json:"turn_start,omitempty"`
	TurnEnd    int      `json:"turn_end,omitempty"`
	TurnPart   int      `json:"turn_part,omitempty"`
	TsStart    string   `json:"ts_start,omitempty"`
	TsEnd      string   `json:"ts_end,omitempty"`
	Score      float64  `json:"score"`
	Text       string   `json:"text"`
	CutChars   int      `json:"cut_chars,omitempty"`
}

type handoverJSON struct {
	// HandoverID is the lineage ID (phase 2); empty when lineage is off.
	HandoverID string        `json:"handover_id,omitempty"`
	Query      string        `json:"query,omitempty"`
	Passages   []passageJSON `json:"passages"`
	Omitted    []string      `json:"omitted,omitempty"`
	Next       *struct {
		DocumentID string `json:"document_id"`
		Start      int    `json:"start"`
	} `json:"next,omitempty"`
	Notes []string `json:"notes,omitempty"`
}

func toHandoverJSON(h *kbservice.Handover) handoverJSON {
	out := handoverJSON{HandoverID: h.ID, Query: h.Query, Omitted: h.Omitted, Notes: h.Notes, Passages: []passageJSON{}}
	for _, p := range h.Passages {
		pj := passageJSON{
			PassageID: p.ID, DocumentID: p.DocumentID, Title: p.Title, Path: p.Path, Kind: p.Kind,
			Position: p.Index, Total: p.Total, TurnStart: p.TurnStart, TurnEnd: p.TurnEnd, TurnPart: p.TurnPart,
			TsStart: kb.FormatChatTime(p.TsStart), TsEnd: kb.FormatChatTime(p.TsEnd),
			Score: p.Score, Text: p.Text, CutChars: p.CutChars,
		}
		if len(p.ChunkIDs) > 1 {
			pj.PassageIDs = p.ChunkIDs
		}
		out.Passages = append(out.Passages, pj)
	}
	if h.Next != nil {
		out.Next = &struct {
			DocumentID string `json:"document_id"`
			Start      int    `json:"start"`
		}{h.Next.DocumentID, h.Next.Start}
	}
	return out
}

func printHandover(h *kbservice.Handover, jsonOutput bool, empty string) error {
	if jsonOutput {
		b, err := json.MarshalIndent(toHandoverJSON(h), "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil
	}
	if len(h.Passages) == 0 {
		// Phase 2: an empty answer is logged too, and still opens with its
		// stamp line ("· 0 passages").
		if st := kbservice.StampLine(h); st != "" {
			fmt.Println(st)
			fmt.Println()
		}
		fmt.Println(empty)
		return nil
	}
	fmt.Println(kbservice.RenderHandover(h))
	return nil
}

func kbRecallCmd() *cobra.Command {
	var thread, since, until string
	var limit, contextN, maxChars int
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "recall <query>",
		Short: "Search past conversations, word for word",
		Long: `Search indexed chat logs (sources added with --chat) for something said
earlier. Hits are the exact turns, with speaker, turn numbers and date --
never a summary. This is the CLI twin of the kb_recall MCP tool and returns
the same passages in the same order.

Examples:
  conduit kb recall "which file has the refund rounding bug"
  conduit kb recall "staging proxy port" --since 2026-11-01
  conduit kb recall "Priya" --thread doc_1a2b3c4d5e6f7a8b --context 1
  conduit kb recall "reconcile_ledger" --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openKB()
			if err != nil {
				return err
			}
			defer svc.Close()
			h, err := svc.Recall(cmd.Context(), kbservice.RecallRequest{
				Query: args[0], Limit: limit, DocumentID: thread, Since: since, Until: until,
				Context: contextN, MaxChars: maxChars,
			})
			if err != nil {
				return err
			}
			return printHandover(h, jsonOutput, "No past conversation matches: "+args[0]+
				"\n\nRecall searches chat sources only. Add a chat folder with: conduit kb add <folder> --chat")
		},
	}
	cmd.Flags().StringVar(&thread, "thread", "", "Search inside one conversation (its document_id)")
	cmd.Flags().StringVar(&since, "since", "", "Only turns on or after this ISO date or time")
	cmd.Flags().StringVar(&until, "until", "", "Only turns on or before this ISO date or time")
	cmd.Flags().IntVar(&limit, "limit", 0, "Number of hits (default 8, max 30)")
	cmd.Flags().IntVar(&contextN, "context", 0, "Also show this many passages before and after each hit (max 2)")
	cmd.Flags().IntVar(&maxChars, "max-chars", 0, "Response budget in characters (default 12000, max 40000)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

func kbPassagesCmd() *cobra.Command {
	var id, doc, turns string
	var before, after, start, count, maxChars int
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "passages",
		Short: "Read stored passages around a hit, by turns, or by position",
		Long: `Read stored passages word for word without loading a whole file. Give one
form. This is the CLI twin of the kb_get_passages MCP tool.

Examples:
  conduit kb passages --id chunk_0123456789abcdef --before 2 --after 2
  conduit kb passages --doc doc_1a2b3c4d5e6f7a8b --turns 300-320
  conduit kb passages --doc doc_1a2b3c4d5e6f7a8b --start 40 --count 10`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			req := kbservice.PassagesRequest{PassageID: id, Before: before, After: after,
				DocumentID: doc, Start: start, Count: count, MaxChars: maxChars}
			if turns != "" {
				from, to, err := parseTurnRange(turns)
				if err != nil {
					return err
				}
				req.FromTurn, req.ToTurn = from, to
			}
			svc, err := openKB()
			if err != nil {
				return err
			}
			defer svc.Close()
			h, err := svc.Passages(cmd.Context(), req)
			if err != nil {
				return err
			}
			return printHandover(h, jsonOutput, "No passages in that range.")
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "A passage_id from a hit (read around it)")
	cmd.Flags().IntVar(&before, "before", 0, "Passages before --id (default 2, max 10)")
	cmd.Flags().IntVar(&after, "after", 0, "Passages after --id (default 2, max 10)")
	cmd.Flags().StringVar(&doc, "doc", "", "A document_id (with --turns, or --start/--count)")
	cmd.Flags().StringVar(&turns, "turns", "", "Turn range of a conversation, e.g. 300-320")
	cmd.Flags().IntVar(&start, "start", 0, "First passage position, from 0")
	cmd.Flags().IntVar(&count, "count", 0, "Number of passages (default 20, max 100)")
	cmd.Flags().IntVar(&maxChars, "max-chars", 0, "Response budget in characters (default 12000, max 40000)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

func parseTurnRange(s string) (int, int, error) {
	parts := strings.SplitN(s, "-", 2)
	from, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, errors.New("--turns must look like 300-320")
	}
	to := from
	if len(parts) == 2 {
		if to, err = strconv.Atoi(strings.TrimSpace(parts[1])); err != nil {
			return 0, 0, errors.New("--turns must look like 300-320")
		}
	}
	return from, to, nil
}

func kbSetSyncCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set-sync <source> <auto|manual>",
		Short: "Choose how a source is kept fresh",
		Long: `Set a source's sync mode.

  auto    the MCP server re-checks the source for changed files when an AI tool
          calls Conduit (at most once a minute; kb.sync_interval). Only changed
          files are read, and only changed passages are re-embedded.
  manual  the source changes only when you run 'conduit kb sync'.

Sources added before phase 1 are manual. Example:
  conduit kb set-sync "Project Docs" auto`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openKB()
			if err != nil {
				return err
			}
			defer svc.Close()
			src, err := svc.FindSource(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if err := svc.SetSyncMode(cmd.Context(), src.SourceID, args[1]); err != nil {
				return err
			}
			fmt.Printf("✓ %s: sync mode is now %s\n", src.Name, args[1])
			return nil
		},
	}
}
