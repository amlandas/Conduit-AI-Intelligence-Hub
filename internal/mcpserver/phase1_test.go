package mcpserver

// Phase 1 system tests through the MCP protocol: the two new tools, the new
// hit format, paging in kb_get_document, sync on use, and the one exit path.

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/simpleflo/conduit/internal/config"
	"github.com/simpleflo/conduit/internal/kb"
	"github.com/simpleflo/conduit/internal/kbservice"
	"github.com/simpleflo/conduit/internal/testfix"
)

type p1 struct {
	cfg     *config.Config
	svc     *kbservice.Service
	srv     *Server
	cs      *mcp.ClientSession
	chatDir string
	t600    string
	docID   string
}

func p1Config(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = dir
	cfg.DBPath = filepath.Join(dir, "kb.db")
	cfg.Embed.Provider = config.EmbedProviderNone
	cfg.Telemetry.LocalQueryLog = false
	return cfg
}

func p1Open(t *testing.T, cfg *config.Config) *kbservice.Service {
	t.Helper()
	svc, err := kbservice.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	return svc
}

func newP1(t *testing.T, opts Options) *p1 {
	t.Helper()
	cfg := p1Config(t)
	svc := p1Open(t, cfg)
	e := &p1{cfg: cfg, svc: svc, chatDir: t.TempDir()}
	e.t600, _ = testfix.WriteFile(e.chatDir, "team-thread-2026-11.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), "Team thread Nov 2026"))
	docDir := t.TempDir()
	for name, body := range testfix.SmallDocs {
		testfix.WriteFile(docDir, name, body)
	}
	ctx := context.Background()
	chat, err := svc.AddSource(ctx, kb.AddSourceRequest{Path: e.chatDir, Profile: kb.SourceProfileChat, SyncMode: kb.SyncModeAuto})
	if err != nil {
		t.Fatal(err)
	}
	docs, _ := svc.AddSource(ctx, kb.AddSourceRequest{Path: docDir, SyncMode: kb.SyncModeManual})
	svc.Sync(ctx, chat.SourceID, false)
	svc.Sync(ctx, docs.SourceID, false)
	doc, err := svc.Indexer().GetDocumentByPath(ctx, e.t600)
	if err != nil {
		t.Fatal(err)
	}
	e.docID = doc.DocumentID
	opts.Service = svc
	e.srv = NewWithOptions(svc.DB(), svc.Hybrid(), opts)
	e.cs = connect(t, e.srv)
	return e
}

func (e *p1) call(t *testing.T, name string, args map[string]any) (string, bool) {
	t.Helper()
	res := callText(t, e.cs, name, args)
	return resultText(t, res), res.IsError
}

func TestP1_ToolListHasRecallAndPassages(t *testing.T) {
	e := newP1(t, Options{})
	res, err := e.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		have[tool.Name] = tool
	}
	for _, name := range []string{ToolRecall, ToolGetPassages} {
		if have[name] == nil {
			t.Errorf("tool %s not registered", name)
		}
	}
	// Phase 2 added kb_sources_used and kb_check_answer (design, tools table).
	if len(res.Tools) != 11 {
		t.Errorf("%d tools, want 11", len(res.Tools))
	}
}

// AC-19 and AC-15 through MCP.
func TestP1_RecallThroughMCP(t *testing.T) {
	e := newP1(t, Options{})
	out, isErr := e.call(t, ToolRecall, map[string]any{"query": "reconcile_ledger_v3.py"})
	if isErr {
		t.Fatalf("error: %s", out)
	}
	// Phase 2: the response starts with the stamp line; the first hit follows.
	out = stripStamp(t, out)
	blocks := strings.Split(out, "\n**")
	first := blocks[0]
	if !strings.Contains(first, "reconcile_ledger_v3.py") {
		t.Errorf("first hit lacks the answer:\n%s", first)
	}
	for _, want := range []string{"Path: " + e.t600, "document_id: " + e.docID, "passage_id: chunk_", "position: passage ", "turns ", "date: 2026-11-03"} {
		if !strings.Contains(first, want) {
			t.Errorf("first hit lacks %q:\n%s", want, first)
		}
	}
	// Recall never returns normal documents.
	if strings.Contains(out, "runbook.md") || strings.Contains(out, "architecture.md") {
		t.Error("recall returned a normal document")
	}
}

func TestP1_KBSearchShowsNewLines(t *testing.T) {
	e := newP1(t, Options{})
	out, _ := e.call(t, ToolSearch, map[string]any{"query": "staging proxy"})
	if !regexp.MustCompile(`(?m)^document_id: doc_[0-9a-f]+\npassage_id: chunk_[0-9a-f]+\nposition: passage \d+ of \d+.*\ndate: .+\n\n`).MatchString(out) {
		t.Errorf("kb_search hit format wrong:\n%s", out[:min(len(out), 800)])
	}
	lex, _ := e.call(t, ToolLexicalSearch, map[string]any{"query": "staging proxy"})
	if !strings.Contains(lex, "passage_id: chunk_") {
		t.Error("kb_lexical_search lacks passage_id")
	}
}

func TestP1_SearchWithContextFindsDecision(t *testing.T) {
	e := newP1(t, Options{})
	out, _ := e.call(t, ToolSearchWithContext, map[string]any{"query": "staging proxy port 8443 decision"})
	if !strings.Contains(out, "7443") {
		t.Errorf("prompt-ready result lost the decision:\n%s", out)
	}
	if !strings.Contains(out, "passage_ids: ") && !strings.Contains(out, "passage_id: ") {
		t.Error("prompt-ready excerpts carry no passage ids")
	}
}

// AC-23, AC-24, AC-27 through MCP.
func TestP1_GetPassages(t *testing.T) {
	e := newP1(t, Options{})
	ctx := context.Background()
	chunks, _ := e.svc.Indexer().GetChunks(ctx, e.docID)
	mid := chunks[100]
	out, isErr := e.call(t, ToolGetPassages, map[string]any{"passage_id": mid.ChunkID})
	if isErr {
		t.Fatal(out)
	}
	if n := len(regexp.MustCompile(`(?m)^passage_id: `).FindAllString(out, -1)); n != 5 {
		t.Errorf("around a hit: %d passages, want 5", n)
	}
	out, _ = e.call(t, ToolGetPassages, map[string]any{"document_id": e.docID, "from_turn": 305, "to_turn": 315})
	for turn := 305; turn <= 315; turn++ {
		if !strings.Contains(out, "["+itoa(turn)+"] ") {
			t.Errorf("turn %d missing from by-turns read", turn)
		}
	}
	out, isErr = e.call(t, ToolGetPassages, map[string]any{"passage_id": "chunk_ffffffffffffffff"})
	if !isErr || strings.Contains(out, "ffffffff") {
		t.Errorf("unknown id: isError=%v, text=%q", isErr, out)
	}
	out, isErr = e.call(t, ToolGetPassages, map[string]any{})
	if !isErr {
		t.Errorf("no form accepted: %q", out)
	}
}

// AC-26 through MCP.
func TestP1_GetDocumentPaged(t *testing.T) {
	e := newP1(t, Options{})
	out, _ := e.call(t, ToolGetDocument, map[string]any{"document_id": e.docID})
	if len(out) > 21500 {
		t.Errorf("kb_get_document returned %d characters for a large thread", len(out))
	}
	if !strings.Contains(out, "kb_get_passages") {
		t.Error("no continuation notice")
	}
}

// AC-28: an appended turn is found within 5 seconds with nobody running sync.
func TestP1_AC28_SyncOnUse(t *testing.T) {
	e := newP1(t, Options{AutoSync: true, SyncInterval: 0})
	f, _ := os.OpenFile(e.t600, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(testfix.ClaudeCodeLine(testfix.Turn{Index: 601, Role: "user", Time: time.Now().UTC(), Text: "remember the token vvkkpp4412"}) + "\n")
	f.Close()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out, _ := e.call(t, ToolLexicalSearch, map[string]any{"query": "vvkkpp4412"})
		if strings.Contains(out, "vvkkpp4412") && !strings.Contains(out, "No results") {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("appended token not searchable within 5 seconds")
}

// AC-29: two MCP servers on one data folder, called at once: exactly one sync.
func TestP1_AC29_TwoServersOneSync(t *testing.T) {
	cfg := p1Config(t)
	dir := t.TempDir()
	testfix.WriteFile(dir, "t.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), ""))
	svc1 := p1Open(t, cfg)
	svc1.AddSource(context.Background(), kb.AddSourceRequest{Path: dir, Profile: kb.SourceProfileChat, SyncMode: kb.SyncModeAuto})
	svc2 := p1Open(t, cfg)
	s1 := NewWithOptions(svc1.DB(), svc1.Hybrid(), Options{Service: svc1, AutoSync: true, SyncInterval: 0, NoStartupSync: true})
	s2 := NewWithOptions(svc2.DB(), svc2.Hybrid(), Options{Service: svc2, AutoSync: true, SyncInterval: 0, NoStartupSync: true})
	c1, c2 := connect(t, s1), connect(t, s2)

	var wg sync.WaitGroup
	errs := make([]bool, 2)
	for i, cs := range []*mcp.ClientSession{c1, c2} {
		wg.Add(1)
		go func(i int, cs *mcp.ClientSession) {
			defer wg.Done()
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolStats, Arguments: map[string]any{}})
			errs[i] = err != nil || res.IsError
		}(i, cs)
	}
	wg.Wait()
	s1.WaitSync()
	s2.WaitSync()
	if errs[0] || errs[1] {
		t.Error("a tool call failed")
	}
	if got := s1.SyncRuns() + s2.SyncRuns(); got != 1 {
		t.Errorf("%d syncs ran, want 1", got)
	}
}

// AC-32: kb_recall answers in under 200 ms while a sync runs.
func TestP1_AC32_RecallDuringSync(t *testing.T) {
	e := newP1(t, Options{AutoSync: true, SyncInterval: 0, NoStartupSync: true})
	big := t.TempDir()
	for i := 0; i < 6; i++ {
		testfix.WriteFile(big, "t"+itoa(i)+".jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), ""))
	}
	e.svc.AddSource(context.Background(), kb.AddSourceRequest{Path: big, Profile: kb.SourceProfileChat, SyncMode: kb.SyncModeAuto})
	e.call(t, ToolStats, map[string]any{}) // starts the sync
	defer e.srv.WaitSync()
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	e.call(t, ToolRecall, map[string]any{"query": "staging proxy"})
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("kb_recall took %v during a sync", d)
	}
}

// AC-36 through MCP: the pipeline ran once and its ids are the printed ids.
func TestP1_AC36_OneExitPath(t *testing.T) {
	e := newP1(t, Options{})
	log := &idLog{}
	e.svc.SetHandoverLog(log)
	calls := []struct {
		tool string
		args map[string]any
	}{
		{ToolSearch, map[string]any{"query": "staging proxy"}},
		{ToolLexicalSearch, map[string]any{"query": "staging proxy"}},
		{ToolSearchWithContext, map[string]any{"query": "staging proxy"}},
		{ToolRecall, map[string]any{"query": "staging proxy", "context": 1}},
		{ToolGetPassages, map[string]any{"document_id": e.docID, "from_turn": 450, "to_turn": 460}},
		{ToolKAGQuery, map[string]any{"query": "staging proxy"}},
		{ToolGetDocument, map[string]any{"document_id": e.docID}},
	}
	idRe := regexp.MustCompile(`(?m)^passage_ids?: (.+)$`)
	for _, c := range calls {
		before := log.count()
		out, _ := e.call(t, c.tool, c.args)
		if log.count() != before+1 {
			t.Errorf("%s ran the pipeline %d times", c.tool, log.count()-before)
			continue
		}
		if c.tool == ToolGetDocument {
			continue // prints document text, not passage ids
		}
		printed := map[string]bool{}
		for _, m := range idRe.FindAllStringSubmatch(out, -1) {
			for _, id := range strings.Split(m[1], ", ") {
				printed[id] = true
			}
		}
		logged := log.last()
		if len(printed) != len(logged) {
			t.Errorf("%s: printed %d ids, logged %d", c.tool, len(printed), len(logged))
		}
		for _, id := range logged {
			if !printed[id] {
				t.Errorf("%s: logged id %s not printed", c.tool, id)
			}
		}
	}
}

type idLog struct {
	mu   sync.Mutex
	runs [][]string
}

func (l *idLog) Record(ctx context.Context, h *kbservice.Handover) {
	l.mu.Lock()
	l.runs = append(l.runs, h.IDs())
	l.mu.Unlock()
}
func (l *idLog) count() int { l.mu.Lock(); defer l.mu.Unlock(); return len(l.runs) }
func (l *idLog) last() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.runs[len(l.runs)-1]
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	s := ""
	for i > 0 {
		s = string(rune('0'+i%10)) + s
		i /= 10
	}
	return s
}
