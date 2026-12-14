package system

// Phase 2 system tests: lineage through the real binary. The log is read
// through the CLI (conduit lineage ... --json), never by opening the database,
// except in TestSystem_P2_LogNeverBreaksCalls, which opens it only to plant a
// fault. That is the GUI rule applied to tests: if the CLI cannot show it, the
// user cannot see it.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/simpleflo/conduit/internal/testfix"
)

var stampRe = regexp.MustCompile(`^\[conduit handover (h_[0-9A-Z]{16}) · (\d+) passages?`)

// stampOf reads the stamp from the first line of a response.
func stampOf(t *testing.T, out string) (string, int) {
	t.Helper()
	m := stampRe.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("response does not start with a stamp line:\n%.300s", out)
	}
	var n int
	fmt.Sscan(m[2], &n)
	return m[1], n
}

type lineageItem struct {
	PassageID  string `json:"passage_id"`
	DocumentID string `json:"document_id"`
	Status     string `json:"status"`
	CharsSent  int    `json:"chars_sent"`
	TextHash   string `json:"text_hash"`
}

type lineageEntry struct {
	ID             string        `json:"handover_id"`
	Tool           string        `json:"tool"`
	FrontEnd       string        `json:"front_end"`
	ClientName     string        `json:"client_name"`
	ClientVersion  string        `json:"client_version"`
	ConnectionID   string        `json:"connection_id"`
	ConduitVersion string        `json:"conduit_version"`
	Query          string        `json:"query"`
	Kind           string        `json:"kind"`
	SentCount      int           `json:"sent_count"`
	Items          []lineageItem `json:"items"`
}

func (h *home) lineageList(args ...string) []lineageEntry {
	h.t.Helper()
	out := h.run(append([]string{"lineage", "list", "--json", "--limit", "1000"}, args...)...)
	var resp struct {
		Handovers []lineageEntry `json:"handovers"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		h.t.Fatalf("lineage list --json: %v\n%s", err, out)
	}
	return resp.Handovers
}

func (h *home) lineageShow(id string, text bool) (lineageEntry, map[string]string, map[string]bool) {
	h.t.Helper()
	args := []string{"lineage", "show", id, "--json"}
	if text {
		args = append(args, "--text")
	}
	out := h.run(args...)
	var resp struct {
		Handover lineageEntry      `json:"handover"`
		Texts    map[string]string `json:"texts"`
		Purged   map[string]bool   `json:"purged"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		h.t.Fatalf("lineage show --json: %v\n%s", err, out)
	}
	return resp.Handover, resp.Texts, resp.Purged
}

type verifyResult struct {
	OK         bool `json:"ok"`
	Entries    int  `json:"entries"`
	Gaps       int  `json:"gaps"`
	LostLogged int  `json:"lost_logged"`
}

func (h *home) verify() verifyResult {
	h.t.Helper()
	out, errOut, err := h.runRaw(h.bin, "lineage", "verify", "--json")
	var v verifyResult
	if jerr := json.Unmarshal([]byte(out), &v); jerr != nil {
		h.t.Fatalf("lineage verify --json: %v %v\n%s\n%s", err, jerr, out, errOut)
	}
	return v
}

// blocks returns a tool response's text blocks, as an MCP client sees them.
func blocks(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) []string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", tool, err)
	}
	var out []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			out = append(out, tc.Text)
		}
	}
	return out
}

func printedIDs(out string) []string {
	var ids []string
	for _, m := range passageIDRe.FindAllStringSubmatch(out, -1) {
		ids = append(ids, m[1])
	}
	return ids
}

func sentIDs(e lineageEntry) []string {
	var ids []string
	for _, it := range e.Items {
		if it.Status == "sent" || it.Status == "cut" {
			ids = append(ids, it.PassageID)
		}
	}
	return ids
}

func byID(entries []lineageEntry) map[string]lineageEntry {
	m := map[string]lineageEntry{}
	for _, e := range entries {
		m[e.ID] = e
	}
	return m
}

// ---------------------------------------------------------------------------
// AC-41, 42, 46, 52: every tool over MCP is stamped and logged once
// ---------------------------------------------------------------------------

func TestSystem_P2_EveryToolLogged(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	_, t600 := h.seed()
	_ = t600
	cs, _ := h.mcpClientAs("test-client", "9.9")
	recall, _ := call(t, cs, "kb_recall", map[string]any{"query": "staging proxy"})
	docID := regexp.MustCompile(`(?m)^document_id: (doc_[0-9a-f]+)$`).FindStringSubmatch(recall)[1]
	calls := []struct {
		tool string
		args map[string]any
	}{
		{"kb_search", map[string]any{"query": "staging proxy"}},
		{"kb_lexical_search", map[string]any{"query": "staging proxy"}},
		{"kb_search_with_context", map[string]any{"query": "staging proxy"}},
		{"kb_recall", map[string]any{"query": "reconcile_ledger_v3.py"}},
		{"kb_get_passages", map[string]any{"document_id": docID, "from_turn": 300, "to_turn": 310}},
		{"kb_get_document", map[string]any{"document_id": docID}},
		{"kag_query", map[string]any{"query": "staging proxy"}},
	}
	stamps := map[string]string{}
	outs := map[string]string{}
	for _, c := range calls {
		out, isErr := call(t, cs, c.tool, c.args)
		if isErr {
			t.Fatalf("%s errored: %s", c.tool, out)
		}
		id, _ := stampOf(t, out)
		if nl := strings.IndexByte(out, '\n'); nl > 500 {
			t.Errorf("%s: stamp line ends past 500 characters", c.tool)
		}
		stamps[c.tool], outs[c.tool] = id, out
	}
	before := len(h.lineageList())
	call(t, cs, "kb_list_sources", map[string]any{})
	call(t, cs, "kb_stats", map[string]any{})
	entries := h.lineageList()
	if len(entries) != before {
		t.Errorf("AC-52: kb_list_sources and kb_stats wrote %d handovers", len(entries)-before)
	}
	if len(entries) != len(calls)+1 { // + the first recall
		t.Errorf("%d handovers logged for %d calls", len(entries), len(calls)+1)
	}
	logged := byID(entries)
	for _, c := range calls {
		e, ok := logged[stamps[c.tool]]
		if !ok {
			t.Errorf("%s: stamp %s not in the log", c.tool, stamps[c.tool])
			continue
		}
		if e.Tool != c.tool || e.FrontEnd != "mcp" || e.ClientName != "test-client" || e.ClientVersion != "9.9" {
			t.Errorf("%s logged as tool %s, %s %s via %s", c.tool, e.Tool, e.ClientName, e.ClientVersion, e.FrontEnd)
		}
		if c.tool == "kb_get_document" || c.tool == "kb_search_with_context" {
			continue
		}
		full, _, _ := h.lineageShow(e.ID, false) // list has no item rows
		if got, want := strings.Join(sentIDs(full), ","), strings.Join(printedIDs(outs[c.tool]), ","); got != want {
			t.Errorf("%s: logged %s, printed %s", c.tool, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// AC-46: the CLI is a client too
// ---------------------------------------------------------------------------

func TestSystem_P2_CLIIsAClient(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	h.seed()
	out := h.run("kb", "search", "staging proxy port")
	sID, _ := stampOf(t, out)
	out = h.run("kb", "recall", "who owns the staging proxy")
	rID, _ := stampOf(t, out)
	logged := byID(h.lineageList()) // read right after the commands returned
	for id, tool := range map[string]string{sID: "cli:kb search", rID: "cli:kb recall"} {
		e, ok := logged[id]
		if !ok {
			t.Errorf("%s: %s not in the log as soon as the command returned", tool, id)
			continue
		}
		if e.FrontEnd != "cli" || e.ClientName != "conduit-cli" || e.Tool != tool || e.Query == "" {
			t.Errorf("%s logged as %+v", tool, e)
		}
	}
}

// ---------------------------------------------------------------------------
// AC-49: kb_get_document names its passages; the last logged one is cut
// ---------------------------------------------------------------------------

func TestSystem_P2_GetDocumentPaging(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	h.seed()
	cs := h.mcpClient()
	recall, _ := call(t, cs, "kb_recall", map[string]any{"query": "staging proxy"})
	docID := regexp.MustCompile(`(?m)^document_id: (doc_[0-9a-f]+)$`).FindStringSubmatch(recall)[1]
	out, _ := call(t, cs, "kb_get_document", map[string]any{"document_id": docID})
	id, _ := stampOf(t, out)
	m := regexp.MustCompile(`(?m)^Passages: (\d+) of (\d+) \((chunk_[0-9a-f]+) to (chunk_[0-9a-f]+)\)$`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no passage line:\n%.600s", out)
	}
	e, _, _ := h.lineageShow(id, false)
	sent := sentIDs(e)
	if len(sent) == 0 || sent[0] != m[3] || sent[len(sent)-1] != m[4] || fmt.Sprint(len(sent)) != m[1] {
		t.Errorf("passage line %q vs log %d items %v..", m[0], len(sent), sent[:min(2, len(sent))])
	}
	last := e.Items[len(e.Items)-1]
	if last.Status != "cut" {
		t.Errorf("last item of a 20,000-character page is %s, want cut", last.Status)
	}
}

// ---------------------------------------------------------------------------
// AC-50: the build version reaches the handshake and the log
// ---------------------------------------------------------------------------

func TestSystem_P2_VersionStamped(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	h.seed()
	cs := h.mcpClient()
	if v := cs.InitializeResult().ServerInfo.Version; v != systemVersion {
		t.Errorf("handshake version %q, want %q", v, systemVersion)
	}
	out, _ := call(t, cs, "kb_recall", map[string]any{"query": "staging proxy"})
	id, _ := stampOf(t, out)
	if e, _, _ := h.lineageShow(id, false); e.ConduitVersion != systemVersion {
		t.Errorf("log version %q, want %q", e.ConduitVersion, systemVersion)
	}
}

// ---------------------------------------------------------------------------
// AC-53: a failing log never breaks a call
// ---------------------------------------------------------------------------

func TestSystem_P2_LogNeverBreaksCalls(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	h.seed()
	good := h.mcpClient()
	var want []string
	for i := 0; i < 10; i++ {
		out, _ := call(t, good, "kb_recall", map[string]any{"query": testfix.Q7[i%len(testfix.Q7)].Query})
		want = append(want, dropStampLine(out))
	}
	// Plant the fault: every insert into kb_handovers fails.
	db, err := sql.Open("sqlite3", filepath.Join(h.data, "conduit.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER p2_fail BEFORE INSERT ON kb_handovers BEGIN SELECT RAISE(ABORT, 'planted fault'); END`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	bad, cmd := h.mcpClientAs("test-client", "9.9")
	for i := 0; i < 10; i++ {
		out, isErr := call(t, bad, "kb_recall", map[string]any{"query": testfix.Q7[i%len(testfix.Q7)].Query})
		if isErr || dropStampLine(out) != want[i] {
			t.Errorf("call %d differs with a failing log:\n%.300s", i, out)
		}
	}
	bad.Close()
	cmd.Wait()
	lost, _ := os.ReadFile(filepath.Join(h.data, "lineage-lost.log"))
	total := 0
	for _, line := range strings.Split(strings.TrimSpace(string(lost)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) >= 2 {
			var n int
			fmt.Sscan(f[1], &n)
			total += n
		}
	}
	if total != 10 {
		t.Errorf("lineage-lost.log counts %d lost entries, want 10:\n%s", total, lost)
	}
	doctor, _, _ := h.runRaw(h.bin, "doctor")
	if !strings.Contains(doctor, "10 entries could not be written") {
		t.Errorf("doctor does not report the 10 lost entries:\n%s", doctor)
	}

	// The fault goes away; the next entry records the gap. Doctor must
	// still say 10, not count the same losses twice (review finding).
	db, err = sql.Open("sqlite3", filepath.Join(h.data, "conduit.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	db.Exec(`DROP TRIGGER p2_fail`)
	db.Close()
	h.run("kb", "recall", "staging proxy")
	doctor, _, _ = h.runRaw(h.bin, "doctor")
	if !strings.Contains(doctor, "10 entries could not be written") {
		t.Errorf("after recovery, doctor does not report exactly 10 lost entries:\n%s", doctor)
	}
}

// ---------------------------------------------------------------------------
// AC-56: two servers and a CLI write one chain
// ---------------------------------------------------------------------------

func TestSystem_P2_ThreeWritersOneChain(t *testing.T) {
	h := newHome(t, conduitBin(t), "embed:\n  provider: none\nkb:\n  sync_interval: 1h\ntelemetry:\n  local_query_log: false\n")
	h.seed()
	base := len(h.lineageList())
	a, b := h.mcpClient(), h.mcpClient()
	const n = 200
	var wg sync.WaitGroup
	var mu sync.Mutex
	failures := 0
	fail := func() { mu.Lock(); failures++; mu.Unlock() }
	for _, cs := range []*mcp.ClientSession{a, b} {
		wg.Add(1)
		go func(cs *mcp.ClientSession) {
			defer wg.Done()
			for j := 0; j < n; j++ {
				res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "kb_recall",
					Arguments: map[string]any{"query": testfix.Q7[j%len(testfix.Q7)].Query}})
				if err != nil || res.IsError {
					fail()
				}
			}
		}(cs)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < n; j++ {
			if _, _, err := h.runRaw(h.bin, "kb", "recall", testfix.Q7[j%len(testfix.Q7)].Query, "--json"); err != nil {
				fail()
			}
		}
	}()
	wg.Wait()
	a.Close()
	b.Close()
	if failures > 0 {
		t.Errorf("%d calls failed", failures)
	}
	if got := len(h.lineageList()) - base; got != 3*n {
		t.Errorf("%d handover rows, want %d", got, 3*n)
	}
	if v := h.verify(); !v.OK || v.Gaps != 0 {
		t.Errorf("verify after three writers: %+v", v)
	}
}

// ---------------------------------------------------------------------------
// AC-58: verify on an untouched log
// ---------------------------------------------------------------------------

func TestSystem_P2_Tamper(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	h.seed()
	cs := h.mcpClient()
	for i := 0; i < 50; i++ {
		call(t, cs, "kb_recall", map[string]any{"query": testfix.Q7[i%len(testfix.Q7)].Query})
	}
	out := h.run("lineage", "verify")
	if !strings.HasPrefix(out, "OK: ") {
		t.Errorf("verify on an untouched log:\n%s", out)
	}
}

// ---------------------------------------------------------------------------
// AC-62, AC-64: edited files and removed sources
// ---------------------------------------------------------------------------

func TestSystem_P2_EditedAndRemovedSources(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	h.seed()
	docDir := filepath.Join(h.dir, "docs")
	out := h.run("kb", "search", "billing on-call", "--json")
	var resp struct {
		HandoverID string `json:"handover_id"`
	}
	json.Unmarshal([]byte(out), &resp)
	if resp.HandoverID == "" {
		t.Fatalf("kb search --json has no handover_id:\n%.300s", out)
	}
	e, texts, _ := h.lineageShow(resp.HandoverID, true)
	if len(e.Items) == 0 || len(texts) == 0 {
		t.Fatalf("show --text returned nothing: %+v", e)
	}
	first := e.Items[0]
	sentBefore := texts[first.TextHash]

	// Edit every document: the passages are gone from the index.
	entries, _ := os.ReadDir(docDir)
	for _, de := range entries {
		os.WriteFile(filepath.Join(docDir, de.Name()), []byte("# Rewritten\n\nNothing from before.\n"), 0o644)
	}
	h.run("kb", "sync")
	_, texts, _ = h.lineageShow(resp.HandoverID, true)
	if texts[first.TextHash] != sentBefore {
		t.Error("AC-62: the sent text changed or vanished after the file was edited")
	}
	uses := h.run("lineage", "passage", first.PassageID, "--json")
	if !strings.Contains(uses, resp.HandoverID) {
		t.Errorf("AC-62: lineage passage with the old ID:\n%s", uses)
	}

	// Remove the source: its sent text is purged, its rows stay, verify is OK.
	h.run("kb", "remove", "docs", "--force")
	e2, texts2, purged := h.lineageShow(resp.HandoverID, true)
	if len(e2.Items) != len(e.Items) {
		t.Errorf("AC-64: handover rows changed after the source was removed")
	}
	if len(texts2) != 0 || !purged[first.TextHash] {
		t.Errorf("AC-64: sent text not purged: %d texts, purged %v", len(texts2), purged)
	}
	if v := h.verify(); !v.OK {
		t.Errorf("AC-64: verify after removing a source: %+v", v)
	}
}

// ---------------------------------------------------------------------------
// AC-65, AC-68: connections are separate; CLI and MCP agree on one handover
// ---------------------------------------------------------------------------

func TestSystem_P2_ConnectionsAreSeparate(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	h.seed()
	a, _ := h.mcpClientAs("client-a", "1")
	b, _ := h.mcpClientAs("client-b", "1")
	outA, _ := call(t, a, "kb_recall", map[string]any{"query": "reconcile_ledger_v3.py"})
	outB, _ := call(t, b, "kb_recall", map[string]any{"query": "who owns the staging proxy"})
	idA, _ := stampOf(t, outA)
	idB, _ := stampOf(t, outB)
	usedA, _ := call(t, a, "kb_sources_used", map[string]any{})
	usedB, _ := call(t, b, "kb_sources_used", map[string]any{})
	if !strings.Contains(usedA, idA) || strings.Contains(usedA, idB) {
		t.Errorf("A's list:\n%s", usedA)
	}
	if !strings.Contains(usedB, idB) || strings.Contains(usedB, idA) {
		t.Errorf("B's list:\n%s", usedB)
	}
	// AC-68: lineage show --json and kb_sources_used list the same passages,
	// in the same order, with the same statuses.
	e, _, _ := h.lineageShow(idA, false)
	var cli []string
	for _, it := range e.Items {
		cli = append(cli, it.PassageID+" "+it.Status)
	}
	var mcpList []string
	for _, m := range regexp.MustCompile(`(?m)^\s+- (chunk_[0-9a-f]+) · .* · (sent|cut|omitted|derived|withheld)$`).FindAllStringSubmatch(usedA, -1) {
		mcpList = append(mcpList, m[1]+" "+m[2])
	}
	if strings.Join(cli, ",") != strings.Join(mcpList, ",") {
		t.Errorf("AC-68: CLI %v\nMCP %v", cli, mcpList)
	}
}

// ---------------------------------------------------------------------------
// AC-69, AC-70: the answer check with the real model, Q7 through kb_search
// ---------------------------------------------------------------------------

func TestSystem_P2_Q7AnswerCheck(t *testing.T) {
	bin := conduitBin(t)
	model := os.Getenv("CONDUIT_IT_MODEL")
	if model == "" {
		t.Skip("set CONDUIT_IT_MODEL to run the real-model system checks")
	}
	cfg := fmt.Sprintf("embed:\n  provider: llama-server\n  llama_server:\n    model_path: %s\n    idle_timeout: 1m\ntelemetry:\n  local_query_log: false\n", model)
	h := newHome(t, bin, cfg)
	h.seed()
	cs := h.mcpClient()
	dir := t.TempDir()
	for _, q := range testfix.Q7 {
		out, _ := call(t, cs, "kb_search", map[string]any{"query": q.Query})
		id, _ := stampOf(t, out)
		for _, c := range []struct {
			name, answer string
			ok           []string
		}{
			{"A7-true", testfix.A7True[q.ID], []string{"quoted", "facts match"}},
			{"A7-false", testfix.A7False[q.ID], []string{"facts differ", "not found"}},
		} {
			f := filepath.Join(dir, q.ID+c.name+".txt")
			os.WriteFile(f, []byte(c.answer), 0o644)
			rep := h.run("lineage", "check", "--answer-file", f, "--handover", id, "--json")
			var r struct {
				Sentences []struct {
					Verdict string `json:"verdict"`
				} `json:"sentences"`
			}
			if err := json.Unmarshal([]byte(rep), &r); err != nil || len(r.Sentences) == 0 {
				t.Fatalf("%s %s: %v\n%s", q.ID, c.name, err, rep)
			}
			v := r.Sentences[0].Verdict
			if v != c.ok[0] && v != c.ok[1] {
				t.Errorf("%s %s: %s (%s)", q.ID, c.name, v, c.answer)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// AC-71: lineage check and session open no network connection (macOS)
// ---------------------------------------------------------------------------

func TestSystem_P2_NoNetwork(t *testing.T) {
	bin := conduitBin(t)
	if runtime.GOOS != "darwin" {
		t.Skip("uses macOS sandbox-exec")
	}
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		t.Skip("sandbox-exec not available")
	}
	h := newHome(t, bin, "")
	h.seed()
	out := h.run("kb", "recall", "staging proxy port")
	id, _ := stampOf(t, out)
	answer := filepath.Join(h.dir, "answer.txt")
	os.WriteFile(answer, []byte(testfix.A7True["P1-f"]), 0o644)
	session := filepath.Join(h.dir, "session.jsonl")
	os.WriteFile(session, []byte(testfix.ClaudeCodeSession([]testfix.CCTurn{{User: "port?",
		Calls: []testfix.CCToolCall{{Tool: "mcp__conduit-kb__kb_recall", Input: map[string]any{"query": "port"}, Result: []string{out}}},
		Reply: testfix.A7True["P1-f"]}})), 0o644)

	profile := "(version 1)(allow default)(deny network-outbound (remote ip))(deny network-inbound (local ip))"
	sandboxed := func(args ...string) string {
		all := append([]string{"-p", profile, bin}, args...)
		cmd := exec.Command("sandbox-exec", all...)
		cmd.Env = h.env()
		cmd.Dir = h.dir
		var o, e bytes.Buffer
		cmd.Stdout, cmd.Stderr = &o, &e
		if err := cmd.Run(); err != nil {
			t.Fatalf("sandboxed conduit %v: %v\n%s\n%s", args, err, o.String(), e.String())
		}
		return o.String()
	}
	sandboxed("kb", "sync")
	if rep := sandboxed("lineage", "check", "--answer-file", answer, "--handover", id); !strings.Contains(rep, "[quoted]") && !strings.Contains(rep, "[facts match]") {
		t.Errorf("sandboxed check:\n%s", rep)
	}
	if rep := sandboxed("lineage", "session", session); !strings.Contains(rep, id) {
		t.Errorf("sandboxed session report:\n%s", rep)
	}
}

// ---------------------------------------------------------------------------
// AC-76: the session report on a recorded-style Claude Code session
// ---------------------------------------------------------------------------

func TestSystem_P2_SessionReport(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	h.seed()
	cs, _ := h.mcpClientAs("claude-code", "2.1.0")
	b1 := blocks(t, cs, "kb_search", map[string]any{"query": "which file has the refund rounding bug"})
	b2 := blocks(t, cs, "kb_recall", map[string]any{"query": "who owns the staging proxy"})
	b3 := blocks(t, cs, "kb_recall", map[string]any{"query": "what did we decide about the staging proxy port"})
	id1, _ := stampOf(t, b1[0])
	id2, _ := stampOf(t, b2[0])
	id3, _ := stampOf(t, b3[0])
	unknown := "h_0000000000ZZZZZZ"
	session := testfix.ClaudeCodeSession([]testfix.CCTurn{
		{User: "which file has the refund rounding bug?", Calls: []testfix.CCToolCall{{Tool: "mcp__conduit-kb__kb_search", Input: map[string]any{"query": "refund rounding bug"}, Result: b1}}, Reply: testfix.A7True["P1-b"]},
		{User: "who owns the staging proxy?", Calls: []testfix.CCToolCall{{Tool: "mcp__conduit-kb__kb_recall", Input: map[string]any{"query": "owner"}, Result: b2}}, Reply: testfix.A7False["P1-e"]},
		{User: "and the port?", Calls: []testfix.CCToolCall{{Tool: "mcp__conduit-kb__kb_recall", Input: map[string]any{"query": "port"}, Result: b3}}, Reply: testfix.A7True["P1-f"]},
		{User: "unrelated: a good name for a cat?", Reply: "Many people like the name Biscuit for a friendly cat."},
		{User: "check this file", Calls: []testfix.CCToolCall{
			{Tool: "Bash", Input: map[string]any{"command": "cat notes.txt"}, Result: []string{"line one\n[conduit handover " + id1 + " · 3 passages · cite a passage as [passage_id]]\nline three"}},
			{Tool: "mcp__conduit-kb__kb_search", Input: map[string]any{"query": "x"}, Result: []string{"[conduit handover " + unknown + " · 2 passages · cite a passage as [passage_id]]", "stale"}},
		}, Reply: "The file has three lines and nothing about the staging proxy at all."},
	})
	path := filepath.Join(h.dir, "session.jsonl")
	os.WriteFile(path, []byte(session), 0o600)
	out := h.run("lineage", "session", path, "--json")
	var rep struct {
		Turns []struct {
			Handovers   []string `json:"handovers"`
			Unknown     []string `json:"unknown_stamps"`
			ConduitUsed bool     `json:"conduit_used"`
			Check       *struct {
				Sentences []struct {
					Verdict string `json:"verdict"`
				} `json:"sentences"`
			} `json:"check"`
		} `json:"turns"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("session --json: %v\n%s", err, out)
	}
	if len(rep.Turns) != 5 {
		t.Fatalf("%d turns, want 5", len(rep.Turns))
	}
	want := []string{id1, id2, id3, "", ""}
	for i, turn := range rep.Turns {
		if strings.Join(turn.Handovers, ",") != want[i] {
			t.Errorf("turn %d: handovers %v, want %q", i+1, turn.Handovers, want[i])
		}
	}
	if rep.Turns[0].Check == nil || rep.Turns[1].Check == nil || rep.Turns[2].Check == nil {
		t.Fatal("a turn with Conduit calls has no answer check")
	}
	if v := rep.Turns[1].Check.Sentences[0].Verdict; v != "facts differ" && v != "not found" {
		t.Errorf("turn 2 wrong owner: %s", v)
	}
	if rep.Turns[3].ConduitUsed || rep.Turns[3].Check != nil {
		t.Error("turn 4 has no Conduit call but was checked")
	}
	if len(rep.Turns[4].Unknown) != 1 || rep.Turns[4].Unknown[0] != unknown {
		t.Errorf("unknown stamp not flagged: %+v", rep.Turns[4])
	}
	if plain := h.run("lineage", "session", path); !strings.Contains(plain, "Conduit not used") {
		t.Errorf("plain report lacks \"Conduit not used\":\n%s", plain)
	}
}

// ---------------------------------------------------------------------------
// AC-79, AC-83: empty searches and the CLI's output forms
// ---------------------------------------------------------------------------

func TestSystem_P2_EmptySearchAndCLIOutput(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	h.seed()
	cs := h.mcpClient()
	const nothing = "zzqqxxnothingmatches"
	out, _ := call(t, cs, "kb_search", map[string]any{"query": nothing})
	mID, n := stampOf(t, out)
	if n != 0 || !strings.HasPrefix(out, "[conduit handover "+mID+" · 0 passages]") {
		t.Errorf("MCP empty search stamp:\n%s", out)
	}
	plain := h.run("kb", "search", nothing)
	cID, n := stampOf(t, plain)
	if n != 0 {
		t.Errorf("CLI empty search stamp:\n%s", plain)
	}
	var js struct {
		HandoverID string `json:"handover_id"`
	}
	jsonOut := h.run("kb", "search", nothing, "--json")
	if err := json.Unmarshal([]byte(jsonOut), &js); err != nil || js.HandoverID == "" {
		t.Errorf("kb search --json: %v\n%s", err, jsonOut)
	}
	logged := byID(h.lineageList())
	for _, id := range []string{mID, cID, js.HandoverID} {
		e, ok := logged[id]
		if ok {
			e, _, _ = h.lineageShow(id, false)
		}
		if !ok || e.Query != nothing || len(e.Items) != 0 {
			t.Errorf("empty search %s logged as %+v (found %v)", id, e, ok)
		}
	}
	used, _ := call(t, cs, "kb_sources_used", map[string]any{})
	if !strings.Contains(used, mID) || !strings.Contains(used, "no passages returned") {
		t.Errorf("kb_sources_used on an empty search:\n%s", used)
	}

	// AC-83: kb search, kb recall and kb passages, plain and --json; and the
	// new handover_id in kb kag-query's JSON.
	recallJSON := h.run("kb", "recall", "staging proxy", "--json")
	var rj struct {
		Passages []struct {
			DocumentID string `json:"document_id"`
		} `json:"passages"`
	}
	json.Unmarshal([]byte(recallJSON), &rj)
	if len(rj.Passages) == 0 {
		t.Fatal("fixture: recall found nothing")
	}
	for _, args := range [][]string{{"kb", "recall", "staging proxy"}, {"kb", "search", "staging proxy"},
		{"kb", "passages", "--doc", rj.Passages[0].DocumentID, "--turns", "450-460"}} {
		plain := h.run(args...)
		stampOf(t, plain)
		jsonOut := h.run(append(args, "--json")...)
		var js struct {
			HandoverID string `json:"handover_id"`
		}
		if err := json.Unmarshal([]byte(jsonOut), &js); err != nil || js.HandoverID == "" {
			t.Errorf("%v --json: %v\n%.300s", args, err, jsonOut)
		} else if _, ok := byID(h.lineageList())[js.HandoverID]; !ok {
			t.Errorf("%v --json handover_id %s not in the log", args, js.HandoverID)
		}
	}
	kag := h.run("kb", "kag-query", "staging proxy", "--format", "json")
	var kj struct {
		HandoverID string `json:"handover_id"`
	}
	if err := json.Unmarshal([]byte(kag), &kj); err != nil || kj.HandoverID == "" {
		t.Errorf("kag-query --format json: %v\n%.300s", err, kag)
	} else if e, ok := byID(h.lineageList())[kj.HandoverID]; !ok || e.Tool != "cli:kb kag-query" {
		t.Errorf("kag-query handover %s logged as %+v (found %v)", kj.HandoverID, e, ok)
	}
}

// ---------------------------------------------------------------------------
// AC-81: another connection's handover is refused
// ---------------------------------------------------------------------------

func TestSystem_P2_OtherConnectionRefused(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	h.seed()
	a, _ := h.mcpClientAs("client-a", "1")
	b, _ := h.mcpClientAs("client-b", "1")
	call(t, a, "kb_recall", map[string]any{"query": "reconcile_ledger_v3.py"})
	outB, _ := call(t, b, "kb_recall", map[string]any{"query": "who owns the staging proxy"})
	idB, _ := stampOf(t, outB)
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"kb_sources_used", map[string]any{"handover_id": idB}},
		{"kb_check_answer", map[string]any{"answer": "The staging proxy is owned by Priya.", "handover_id": idB}},
	} {
		out, _ := call(t, a, c.tool, c.args)
		if !strings.Contains(out, "not found in this session") || strings.Contains(out, "chunk_") || strings.Contains(out, "Priya") && c.tool == "kb_sources_used" {
			t.Errorf("%s with B's handover:\n%s", c.tool, out)
		}
	}
}

// ---------------------------------------------------------------------------
// AC-84: uninstall --keep-data removes the log and keeps the knowledge base
// ---------------------------------------------------------------------------

func TestSystem_P2_UninstallKeepsDataNotLog(t *testing.T) {
	bin := conduitBin(t)
	// uninstall without --prefix also removes the machine-wide symlink
	// /usr/local/bin/conduit. HOME is a temp folder, but that path is not, so
	// on a machine with a real install this test must not run: the library
	// test TestAC84 covers the same rule without touching the machine.
	if _, err := os.Lstat("/usr/local/bin/conduit"); err == nil {
		t.Skip("/usr/local/bin/conduit exists; uninstall would remove this machine's real install")
	}
	h := newHome(t, bin, "")
	h.seed()
	h.run("kb", "recall", "staging proxy")
	if len(h.lineageList()) == 0 {
		t.Fatal("fixture: nothing logged")
	}
	os.WriteFile(filepath.Join(h.data, "lineage-lost.log"), []byte("2026-12-14T00:00:00Z\t1\tplanted\n"), 0o600)
	// --prefix is not used (it leaves shared data alone by design). The
	// binary under test lives outside the temp home, and uninstall removes
	// only ~/.local/bin and ~/bin copies, so the build stays intact.
	out, errOut, err := h.runRaw(h.bin, "uninstall", "--keep-data", "--force")
	if err != nil {
		t.Fatalf("uninstall --keep-data: %v\n%s\n%s", err, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(h.data, "lineage-lost.log")); !os.IsNotExist(err) {
		t.Error("lineage-lost.log survived uninstall")
	}
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(h.data, "conduit.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var tables int
	db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('kb_handovers','kb_handover_items','kb_handover_text','kb_lineage_head')`).Scan(&tables)
	db.Close()
	if tables != 0 {
		t.Errorf("%d lineage tables survived uninstall --keep-data", tables)
	}
	// Set up again: search works with no re-index, and the log starts afresh.
	search := h.run("kb", "search", "staging proxy port")
	if !strings.Contains(search, "7443") {
		t.Errorf("search after reinstall found nothing:\n%s", search)
	}
	if n := len(h.lineageList()); n != 1 {
		t.Errorf("log after reinstall has %d entries, want 1 (the search)", n)
	}
}
