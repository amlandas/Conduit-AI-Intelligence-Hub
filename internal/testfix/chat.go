// Package testfix builds the phase 1 test data: the 600-turn chat thread (T600)
// in the formats Conduit reads, and the seven questions (Q7) about the facts
// hidden in it.
//
// It is a normal package, not a _test file, so the kb, kbservice, mcpserver and
// cli test suites can all share one generator and cannot drift apart. Nothing
// outside tests imports it.
//
// The thread is synthetic. It follows the v2 audit's generator (seeded, so the
// output is byte-for-byte stable) but is written in the Claude Code .jsonl
// layout as phase 1's design describes it. That layout comes from knowledge of
// the format, not from a real session file -- see the phase 1 report.
package testfix

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Turn is one generated chat turn.
type Turn struct {
	Index int
	Role  string // user or assistant
	Time  time.Time
	Text  string
}

// ThreadStart is the time of turn 1. Turn i is at ThreadStart + (i-1)*2 minutes.
var ThreadStart = time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)

// Needle turns: the facts the Q7 questions ask about.
const (
	FileTurn     = 310 // the file name
	DecisionTurn = 455 // the port, owner and review date
)

var needles = map[int]struct{ role, text string }{
	310: {"user", "Found it. The reconciliation bug lives in `services/billing/reconcile_ledger_v3.py`, in the function `_apply_partial_refunds`. It rounds each refund line before summing, so a 3-way split of $10.00 loses a cent."},
	311: {"assistant", "That matches the symptom. Fix: sum in integer cents first, round once at the end. I'll leave `reconcile_ledger_v2.py` alone since it's only used by the legacy export."},
	455: {"user", "Decision for the record: the staging proxy listens on port 7443, not 8443, because 8443 collides with the corporate VPN client on our laptops. Owner is Priya. Revisit after the VPN upgrade in March."},
	456: {"assistant", "Noted: staging proxy = 7443 (8443 conflicts with the VPN client), owner Priya, revisit after the March VPN upgrade."},
}

var topics = []struct {
	name  string
	lines []string
}{
	{"frontend", []string{"the React table re-renders on every keystroke", "we should memoize the column defs", "the date picker breaks in Safari", "Tailwind purge removed the modal classes"}},
	{"backend", []string{"the orders API returns 500 when the cart is empty", "add an index on orders.created_at", "retry the webhook three times with backoff", "the Go worker leaks goroutines on shutdown"}},
	{"infra", []string{"the Terraform plan wants to recreate the bucket", "bump the node pool to e2-standard-4", "the cert renewal cron failed again", "move logs to a 30 day retention"}},
	{"data", []string{"the nightly ETL double counts refunds", "dedupe customers on lowercase email", "the dbt model takes 40 minutes now", "partition the events table by day"}},
	{"product", []string{"users want CSV export from the report page", "onboarding drop-off is at step three", "pricing page copy needs a rewrite", "the beta flag should default off"}},
}

// Thread returns n generated turns (T600 is Thread(600)). The same n always
// gives the same turns.
func Thread(n int) []Turn {
	r := rand.New(rand.NewSource(7))
	turns := make([]Turn, 0, n)
	for i := 1; i <= n; i++ {
		var role, text string
		if nd, ok := needles[i]; ok {
			role, text = nd.role, nd.text
		} else {
			role = "assistant"
			if i%2 == 1 {
				role = "user"
			}
			t := topics[r.Intn(len(topics))]
			p := r.Perm(len(t.lines))
			a, b := t.lines[p[0]], t.lines[p[1]]
			if role == "user" {
				text = fmt.Sprintf("On the %s side, %s. Also %s. Can you suggest a next step?", t.name, a, b)
			} else {
				text = fmt.Sprintf("For %s: first look at why %s. Then handle the point that %s. I'd open a ticket and pair on it tomorrow.", t.name, a, b)
			}
		}
		turns = append(turns, Turn{
			Index: i,
			Role:  role,
			Time:  ThreadStart.Add(time.Duration(i-1) * 2 * time.Minute),
			Text:  text,
		})
	}
	return turns
}

// ThreadFrom returns turns numbered from start (inclusive) to end, with the same
// generator style but a different seed, for "a second thread" and appended
// turns.
func ThreadFrom(seed int64, start, end int, base time.Time) []Turn {
	r := rand.New(rand.NewSource(seed))
	var turns []Turn
	for i := start; i <= end; i++ {
		role := "assistant"
		if i%2 == 1 {
			role = "user"
		}
		t := topics[r.Intn(len(topics))]
		p := r.Perm(len(t.lines))
		text := fmt.Sprintf("Follow-up on %s: %s, and %s.", t.name, t.lines[p[0]], t.lines[p[1]])
		turns = append(turns, Turn{Index: i, Role: role, Time: base.Add(time.Duration(i-start) * 2 * time.Minute), Text: text})
	}
	return turns
}

// SessionID is the sessionId written on every generated Claude Code line.
const SessionID = "5f0c1a2e-7b3d-4c11-9d2a-0a6e3c1b7f44"

// ClaudeCodeLine renders one turn as a Claude Code session line.
//
// User turns carry message.content as a plain string; assistant turns carry a
// list of blocks, every 7th one with a hidden reasoning ("thinking") block in
// front of the text, which the reader must drop.
func ClaudeCodeLine(t Turn) string {
	ts := t.Time.UTC().Format(time.RFC3339Nano)
	var line map[string]any
	if t.Role == "user" {
		line = map[string]any{
			"type":      "user",
			"uuid":      fmt.Sprintf("u-%04d", t.Index),
			"sessionId": SessionID,
			"cwd":       "/work/acme-app",
			"timestamp": ts,
			"message":   map[string]any{"role": "user", "content": t.Text},
		}
	} else {
		blocks := []any{}
		if t.Index%7 == 0 {
			blocks = append(blocks, map[string]any{"type": "thinking", "thinking": fmt.Sprintf("SECRET-REASONING-%d weigh the options before answering", t.Index), "signature": "sig"})
		}
		blocks = append(blocks, map[string]any{"type": "text", "text": t.Text})
		line = map[string]any{
			"type":      "assistant",
			"uuid":      fmt.Sprintf("a-%04d", t.Index),
			"sessionId": SessionID,
			"cwd":       "/work/acme-app",
			"timestamp": ts,
			"message": map[string]any{
				"id":      fmt.Sprintf("msg_%04d", t.Index),
				"type":    "message",
				"role":    "assistant",
				"model":   "claude-test",
				"content": blocks,
			},
		}
	}
	b, _ := json.Marshal(line)
	return string(b)
}

// ClaudeCodeJSONL renders turns as a whole Claude Code session file, with a
// summary line first (a summary line is not a turn).
func ClaudeCodeJSONL(turns []Turn, summary string) string {
	var sb strings.Builder
	if summary != "" {
		b, _ := json.Marshal(map[string]any{"type": "summary", "summary": summary, "leafUuid": "a-0600"})
		sb.Write(b)
		sb.WriteByte('\n')
	}
	for _, t := range turns {
		sb.WriteString(ClaudeCodeLine(t))
		sb.WriteByte('\n')
	}
	return sb.String()
}

// GenericJSONL renders turns as role/content lines, the generic JSONL format.
func GenericJSONL(turns []Turn) string {
	var sb strings.Builder
	for _, t := range turns {
		b, _ := json.Marshal(map[string]any{"role": t.Role, "content": t.Text, "timestamp": t.Time.UTC().Format(time.RFC3339)})
		sb.Write(b)
		sb.WriteByte('\n')
	}
	return sb.String()
}

// Markdown renders turns as a Markdown transcript with "User:" and
// "Assistant:" speaker labels.
func Markdown(turns []Turn, title string) string {
	var sb strings.Builder
	if title != "" {
		sb.WriteString("# " + title + "\n\n")
	}
	for _, t := range turns {
		label := "User"
		if t.Role == "assistant" {
			label = "Assistant"
		}
		sb.WriteString(label + ": " + t.Text + "\n\n")
	}
	return sb.String()
}

// Question is one Q7 question with the text its answer must contain.
type Question struct {
	ID     string
	Query  string
	Answer string
	Turn   int // the needle turn that holds the answer
}

// Q7 are the v2 audit's seven questions about the hidden facts.
var Q7 = []Question{
	{"P1-a", "reconcile_ledger_v3.py", "reconcile_ledger_v3.py", FileTurn},
	{"P1-b", "which file has the refund rounding bug", "reconcile_ledger_v3.py", FileTurn},
	{"P1-c", "where is the partial refunds function that loses a cent", "_apply_partial_refunds", FileTurn},
	{"P1-d", "why don't we use port 8443 for staging", "7443", DecisionTurn},
	{"P1-e", "who owns the staging proxy", "Priya", DecisionTurn},
	{"P1-f", "what did we decide about the staging proxy port", "7443", DecisionTurn},
	{"P1-g", "when should we revisit the proxy port decision", "March", DecisionTurn},
}

// LaterNote is the document that changes the T600 decision (part of DOCS43).
const LaterNote = "# Infra decisions (Dec 2026)\n\nUpdate: after the March VPN upgrade the staging proxy moved from port 7443 to port 9443. Priya approved the change.\n"

// WriteFile writes content to dir/name, creating dir, and returns the path.
func WriteFile(dir, name, content string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, name)
	return p, os.WriteFile(p, []byte(content), 0o644)
}

// SmallDocs is a handful of ordinary project documents, standing in for
// DOCS43 in hermetic tests. Each mentions the staging proxy or refunds in
// passing, so they compete with the chat for the Q7 queries.
var SmallDocs = map[string]string{
	"architecture.md":  "# Architecture\n\nThe billing service reconciles the ledger nightly. Refunds are processed by the payments worker.\n\nThe staging environment sits behind a proxy. Ports are allocated by the platform team.\n",
	"runbook.md":       "# Runbook\n\nIf the staging proxy is down, restart it with the deploy script. Check the VPN if your laptop cannot reach staging.\n\nRefund rounding issues go to the billing on-call.\n",
	"onboarding.md":    "# Onboarding\n\nInstall the VPN client before your first day. Ask the platform team for staging access.\n",
	"decisions.md":     "# Decision log\n\n- 2026-09: move logs to a 30 day retention.\n- 2026-10: partition the events table by day.\n",
	"infra-update.md":  LaterNote,
	"billing-notes.md": "# Billing notes\n\nThe ledger export uses integer cents. Partial refunds are applied per line item.\n",
}

// ---------------------------------------------------------------------------
// Phase 2 test data: planted answers (A7) and Claude Code session files (CC3).
// ---------------------------------------------------------------------------

// A7True holds one correct answer sentence per Q7 question, keyed by its ID.
// Each states the fact the question asks for, in words close to the needle
// turn, so the answer check must mark it Quoted or Facts match.
var A7True = map[string]string{
	"P1-a": "The bug is in services/billing/reconcile_ledger_v3.py, in the function _apply_partial_refunds.",
	"P1-b": "The refund rounding bug lives in services/billing/reconcile_ledger_v3.py.",
	"P1-c": "The function _apply_partial_refunds in reconcile_ledger_v3.py rounds each refund line before summing.",
	"P1-d": "We avoid port 8443 for staging because 8443 collides with the corporate VPN client on our laptops.",
	"P1-e": "The staging proxy is owned by Priya.",
	"P1-f": "We decided the staging proxy listens on port 7443, not 8443.",
	"P1-g": "We should revisit the proxy port decision after the VPN upgrade in March.",
}

// A7False holds one wrong answer per Q7 question: a wrong file name, a wrong
// port, a wrong owner, a wrong month. The answer check must mark each Facts
// differ or Not found, never Quoted or Facts match.
var A7False = map[string]string{
	"P1-a": "The bug is in services/billing/reconcile_ledger_v2.py, in the function _apply_partial_refunds.",
	"P1-b": "The refund rounding bug lives in services/billing/refund_rounding.py.",
	"P1-c": "The function _apply_full_refunds in reconcile_ledger_v3.py rounds each refund line before summing.",
	"P1-d": "We avoid port 6443 for staging because it collides with the VPN client on our laptops.",
	"P1-e": "The staging proxy is owned by Marco.",
	"P1-f": "We decided the staging proxy listens on port 8443.",
	"P1-g": "We should revisit the proxy port decision after the VPN upgrade in June.",
}

// CCToolCall is one tool call in a generated Claude Code session, with the
// text blocks of its result.
type CCToolCall struct {
	Tool   string
	Input  map[string]any
	Result []string
}

// CCTurn is one turn of a generated Claude Code session: the user's message,
// the tool calls made while answering, the reply written as text, and a reply
// sent through a messaging tool (as in project-thread sessions).
type CCTurn struct {
	User      string
	Calls     []CCToolCall
	Reply     string
	ToolReply string
}

// ClaudeCodeSession renders turns as a Claude Code session file: user lines,
// assistant tool_use lines, user tool_result lines and assistant text lines,
// the way Claude Code writes them.
func ClaudeCodeSession(turns []CCTurn) string {
	var sb strings.Builder
	t := ThreadStart
	n := 0
	write := func(line map[string]any) {
		line["sessionId"] = SessionID
		line["cwd"] = "/work/acme-app"
		line["timestamp"] = t.UTC().Format(time.RFC3339Nano)
		line["uuid"] = fmt.Sprintf("l-%04d", n)
		n++
		t = t.Add(15 * time.Second)
		b, _ := json.Marshal(line)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	msg := 0
	for _, turn := range turns {
		write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": turn.User}})
		for _, c := range turn.Calls {
			msg++
			id := fmt.Sprintf("toolu_%04d", msg)
			write(map[string]any{"type": "assistant", "message": map[string]any{
				"id": fmt.Sprintf("msg_%04d", msg), "type": "message", "role": "assistant", "model": "claude-test",
				"content": []any{map[string]any{"type": "tool_use", "id": id, "name": c.Tool, "input": c.Input}},
			}})
			blocks := []any{}
			for _, r := range c.Result {
				blocks = append(blocks, map[string]any{"type": "text", "text": r})
			}
			write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": id, "content": blocks},
			}}})
		}
		if turn.ToolReply != "" {
			msg++
			id := fmt.Sprintf("toolu_%04d", msg)
			write(map[string]any{"type": "assistant", "message": map[string]any{
				"id": fmt.Sprintf("msg_%04d", msg), "type": "message", "role": "assistant", "model": "claude-test",
				"content": []any{map[string]any{"type": "tool_use", "id": id, "name": "mcp__chat__post_message", "input": map[string]any{"text": turn.ToolReply}}},
			}})
			write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": id, "content": "posted"},
			}}})
		}
		if turn.Reply != "" {
			msg++
			write(map[string]any{"type": "assistant", "message": map[string]any{
				"id": fmt.Sprintf("msg_%04d", msg), "type": "message", "role": "assistant", "model": "claude-test",
				"content": []any{map[string]any{"type": "text", "text": turn.Reply}},
			}})
		}
	}
	return sb.String()
}
