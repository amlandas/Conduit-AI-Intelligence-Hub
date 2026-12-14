package kbservice

// The Claude Code session report (phase 2): read a Claude Code session file,
// find Conduit's own stamps in it, and check each reply against the
// handovers made in its own turn. It needs no trust in the AI: the session
// file holds the real text and the real order of tool calls and replies.
//
// Rules:
//   - A turn runs from one user message to the next. Tool results are not
//     user messages, even though Claude Code stores them as user lines.
//   - A stamp counts only as the FIRST line of a tool result. Indexed chats
//     and pasted files hold old stamps; a stamp anywhere else is ignored.
//   - The reply is every text block the assistant wrote in the turn, plus
//     the full text of replies sent through a messaging tool (a tool call
//     whose input has "text" or "message"). The raw file is read, so nothing
//     is cut at 1,000 characters (P2-B9).
//   - A reply in a turn with no stamp is "Conduit not used" and is not checked.
//   - A stamp whose ID is not in the log is flagged.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// SessionTurn is one turn of a session report.
type SessionTurn struct {
	Index       int          `json:"turn"`
	User        string       `json:"user"`
	Handovers   []string     `json:"handovers"`
	Unknown     []string     `json:"unknown_stamps,omitempty"`
	ConduitUsed bool         `json:"conduit_used"`
	ReplyChars  int          `json:"reply_chars"`
	Check       *CheckReport `json:"check,omitempty"`
	reply       string
}

// SessionReport is a whole session's report.
type SessionReport struct {
	Path           string        `json:"path"`
	HandoverID     string        `json:"handover_id,omitempty"`
	Turns          []SessionTurn `json:"turns"`
	UnknownStamps  []string      `json:"unknown_stamps,omitempty"`
	MeaningSkipped bool          `json:"meaning_skipped"`
	MeaningNote    string        `json:"meaning_note"`
	SkippedLines   int           `json:"skipped_lines,omitempty"`

	audit *Handover
}

type ccLine struct {
	Type             string          `json:"type"`
	IsMeta           bool            `json:"isMeta"`
	IsCompactSummary bool            `json:"isCompactSummary"`
	Message          json.RawMessage `json:"message"`
}

type ccBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"`
}

// SessionReport reads a Claude Code session file and checks each reply.
func (s *Service) SessionReport(ctx context.Context, path string) (*SessionReport, error) {
	if s.lin == nil {
		return nil, ErrLineageOff
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the session file: %w", err)
	}
	turns, skipped, err := readSessionTurns(data)
	if err != nil {
		return nil, err
	}
	s.FlushLineage()
	rep := &SessionReport{Path: path, SkippedLines: skipped}
	known := map[string]bool{}
	for i := range turns {
		t := &turns[i]
		var ids []string
		for _, id := range t.Handovers {
			if known[id] {
				ids = append(ids, id)
				continue
			}
			recs, err := s.lineageScan(ctx, "h.handover_id = ?", []any{id}, false)
			if err != nil {
				return nil, err
			}
			if len(recs) == 0 {
				t.Unknown = append(t.Unknown, id)
				rep.UnknownStamps = append(rep.UnknownStamps, id)
				continue
			}
			known[id] = true
			ids = append(ids, id)
		}
		t.Handovers = ids
		t.ConduitUsed = len(ids) > 0
		if !t.ConduitUsed || strings.TrimSpace(t.reply) == "" {
			continue
		}
		scope, err := s.checkScope(ctx, CheckRequest{HandoverIDs: ids})
		if err != nil {
			return nil, err
		}
		chk, err := s.checkAgainst(ctx, t.reply, scope)
		if err != nil {
			return nil, err
		}
		t.Check = chk
		rep.MeaningSkipped, rep.MeaningNote = chk.MeaningSkipped, chk.MeaningNote
	}
	rep.Turns = turns
	if rep.MeaningNote == "" {
		probe, _ := s.checkAgainst(ctx, "", nil)
		rep.MeaningSkipped, rep.MeaningNote = probe.MeaningSkipped, probe.MeaningNote
	}
	// Every quote in the report leaves through the pipeline in one audit read.
	h := &Handover{Tool: "cli:lineage session", Kind: KindAudit, NoBudget: true, Query: path}
	// Each quote is tagged with its turn and sentence (Section), so it comes
	// back to the right place even if a policy filter drops or reorders
	// passages; a quote that does not come back is cleared.
	for ti, t := range rep.Turns {
		if t.Check == nil {
			continue
		}
		for si, sc := range t.Check.Sentences {
			if sc.Quote != "" {
				h.Passages = append(h.Passages, auditPassage(sc, fmt.Sprintf("%d/%d", ti, si)))
				t.Check.Sentences[si].Quote = ""
			}
		}
	}
	h, err = s.Deliver(ctx, h)
	if err != nil {
		return nil, err
	}
	for _, p := range h.Passages {
		var ti, si int
		if _, err := fmt.Sscanf(p.Section, "%d/%d", &ti, &si); err == nil && ti < len(rep.Turns) && rep.Turns[ti].Check != nil && si < len(rep.Turns[ti].Check.Sentences) {
			rep.Turns[ti].Check.Sentences[si].Quote = p.Text
		}
	}
	rep.HandoverID, rep.audit = h.ID, h
	return rep, nil
}

// readSessionTurns splits a Claude Code session file into turns.
func readSessionTurns(data []byte) ([]SessionTurn, int, error) {
	var turns []SessionTurn
	skipped := 0
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 1024*1024), 64*1024*1024)
	cur := func() *SessionTurn {
		if len(turns) == 0 {
			turns = append(turns, SessionTurn{Index: 1})
		}
		return &turns[len(turns)-1]
	}
	addReply := func(text string) {
		t := cur()
		if strings.TrimSpace(text) == "" {
			return
		}
		if t.reply != "" {
			t.reply += "\n"
		}
		t.reply += text
	}
	sawCC := false
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var l ccLine
		if err := json.Unmarshal(raw, &l); err != nil {
			skipped++
			continue
		}
		if (l.Type != "user" && l.Type != "assistant") || len(l.Message) == 0 {
			continue
		}
		sawCC = true
		var m struct {
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(l.Message, &m) != nil {
			skipped++
			continue
		}
		var str string
		var blocks []ccBlock
		if json.Unmarshal(m.Content, &str) != nil {
			if json.Unmarshal(m.Content, &blocks) != nil {
				continue
			}
		}
		if l.Type == "user" {
			if l.IsMeta || l.IsCompactSummary {
				continue
			}
			var userText []string
			if str != "" {
				userText = append(userText, str)
			}
			for _, b := range blocks {
				switch b.Type {
				case "text":
					userText = append(userText, b.Text)
				case "tool_result":
					if id, _, ok := ParseStamp(toolResultFull(b.Content)); ok {
						t := cur()
						t.Handovers = appendUnique(t.Handovers, id)
					}
				}
			}
			if len(userText) > 0 {
				turns = append(turns, SessionTurn{Index: len(turns) + 1, User: clip(strings.Join(userText, "\n"), 200)})
			}
			continue
		}
		if str != "" {
			addReply(str)
		}
		for _, b := range blocks {
			switch b.Type {
			case "text":
				addReply(b.Text)
			case "tool_use":
				var in map[string]any
				_ = json.Unmarshal(b.Input, &in)
				for _, k := range []string{"text", "message"} {
					if v, ok := in[k].(string); ok && v != "" {
						addReply(v)
						break
					}
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, skipped, fmt.Errorf("read the session file: %w", err)
	}
	if !sawCC {
		return nil, skipped, fmt.Errorf("this is not a Claude Code session file: no user or assistant message lines")
	}
	// Drop an empty first turn made by lines before the first user message.
	if len(turns) > 0 && turns[0].User == "" && turns[0].reply == "" && len(turns[0].Handovers) == 0 {
		turns = turns[1:]
		for i := range turns {
			turns[i].Index = i + 1
		}
	}
	for i := range turns {
		turns[i].ReplyChars = len([]rune(turns[i].reply))
	}
	return turns, skipped, nil
}

// toolResultFull returns a tool result's whole text: the string, or its text
// blocks joined. The first line is where a stamp must be.
func toolResultFull(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []ccBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// RenderSessionReport renders conduit lineage session.
func RenderSessionReport(r *SessionReport) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Session: %s\n", r.Path)
	sb.WriteString(r.MeaningNote + "\n")
	used := 0
	for _, t := range r.Turns {
		if t.ConduitUsed {
			used++
		}
	}
	fmt.Fprintf(&sb, "%d turns, %d used Conduit.\n", len(r.Turns), used)
	if len(r.UnknownStamps) > 0 {
		fmt.Fprintf(&sb, "Stamps not in the log (another machine, pruned, or not from Conduit): %s\n", strings.Join(r.UnknownStamps, ", "))
	}
	for _, t := range r.Turns {
		fmt.Fprintf(&sb, "\n== Turn %d: %s\n", t.Index, oneLine(t.User))
		for _, id := range t.Unknown {
			fmt.Fprintf(&sb, "   stamp %s is not in the log\n", id)
		}
		switch {
		case !t.ConduitUsed:
			fmt.Fprintf(&sb, "   Conduit not used (reply: %d characters, not checked)\n", t.ReplyChars)
		case t.Check == nil:
			fmt.Fprintf(&sb, "   handovers: %s; no reply text in this turn\n", strings.Join(t.Handovers, ", "))
		default:
			fmt.Fprintf(&sb, "   handovers: %s; reply: %d characters\n", strings.Join(t.Handovers, ", "), t.ReplyChars)
			body := renderCheckBody(t.Check, "   ")
			// The meaning line is said once, at the top.
			if i := strings.Index(body, "\n"); i >= 0 {
				body = body[i+1:]
			}
			sb.WriteString(body)
		}
	}
	sb.WriteString(auditFooter(r.audit))
	return strings.TrimRight(sb.String(), "\n")
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	return clip(s, 100)
}
