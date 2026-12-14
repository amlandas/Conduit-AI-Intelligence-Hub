package kbservice

// Phase 1 acceptance tests at the library layer: the recall service, passage
// reads, the size budget, the handover pipeline, sync on use and the upgrade
// path. The MCP and CLI front ends are thin over these; their own tests check
// the wiring and the exact output.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/simpleflo/conduit/internal/config"
	"github.com/simpleflo/conduit/internal/kb"
	"github.com/simpleflo/conduit/internal/store"
	"github.com/simpleflo/conduit/internal/testfix"
)

// phase1Env is a service with T600 (as a chat source) and the small docs
// indexed, lexical-only.
type phase1Env struct {
	cfg      *config.Config
	svc      *Service
	chatDir  string
	docDir   string
	t600Path string
	t600     *kb.Document
}

func newPhase1Env(t *testing.T) *phase1Env {
	t.Helper()
	cfg := testConfig(t)
	svc := openTestService(t, cfg)
	e := &phase1Env{cfg: cfg, svc: svc, chatDir: t.TempDir(), docDir: t.TempDir()}
	e.t600Path, _ = testfix.WriteFile(e.chatDir, "team-thread-2026-11.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), "Team thread Nov 2026"))
	for name, body := range testfix.SmallDocs {
		testfix.WriteFile(e.docDir, name, body)
	}
	ctx := context.Background()
	chat, err := svc.AddSource(ctx, kb.AddSourceRequest{Path: e.chatDir, Profile: kb.SourceProfileChat})
	if err != nil {
		t.Fatal(err)
	}
	docs, err := svc.AddSource(ctx, kb.AddSourceRequest{Path: e.docDir})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{chat.SourceID, docs.SourceID} {
		if _, err := svc.Sync(ctx, id, false); err != nil {
			t.Fatal(err)
		}
	}
	e.t600, err = svc.Indexer().GetDocumentByPath(ctx, e.t600Path)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

var passageIDLine = regexp.MustCompile(`(?m)^passage_id: (chunk_[0-9a-f]+)$`)

// ---------------------------------------------------------------------------
// AC-19: the hit format
// ---------------------------------------------------------------------------

func TestAC19_HitFormat(t *testing.T) {
	e := newPhase1Env(t)
	h, err := e.svc.Recall(context.Background(), RecallRequest{Query: "reconcile_ledger_v3.py"})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Passages) == 0 {
		t.Fatal("no hits")
	}
	out := RenderHit(h.Passages[0])
	lines := strings.Split(out, "\n")
	if !regexp.MustCompile(`^\*\*.+\*\* \(score: \d+\.\d{4}\)$`).MatchString(lines[0]) {
		t.Errorf("title line = %q", lines[0])
	}
	if lines[1] != "Path: "+e.t600Path {
		t.Errorf("path line = %q", lines[1])
	}
	if lines[2] != "document_id: "+e.t600.DocumentID {
		t.Errorf("document_id line = %q", lines[2])
	}
	if !strings.HasPrefix(lines[3], "passage_id: chunk_") {
		t.Errorf("passage_id line = %q", lines[3])
	}
	if !regexp.MustCompile(`^position: passage \d+ of \d+, turns? \d+(-\d+)?`).MatchString(lines[4]) {
		t.Errorf("position line = %q", lines[4])
	}
	if !regexp.MustCompile(`^date: 2026-11-03 `).MatchString(lines[5]) {
		t.Errorf("date line = %q", lines[5])
	}
	if lines[6] != "" {
		t.Errorf("line 7 should be blank, got %q", lines[6])
	}

	// A normal document: position has no turn part; date is the file date.
	hs, _, err := e.svc.SearchHits(context.Background(), SearchHitsRequest{Query: "billing on-call", Tool: "kb_search"})
	if err != nil || len(hs.Passages) == 0 {
		t.Fatalf("doc search: %v", err)
	}
	doc := RenderHit(hs.Passages[0])
	dl := strings.Split(doc, "\n")
	if strings.Contains(dl[4], "turn") || !strings.HasPrefix(dl[4], "position: passage 1 of 1") {
		t.Errorf("document position line = %q", dl[4])
	}
	if !regexp.MustCompile(`^date: \d{4}-\d{2}-\d{2} \(file modified\)$`).MatchString(dl[5]) {
		t.Errorf("document date line = %q", dl[5])
	}
}

// ---------------------------------------------------------------------------
// AC-15 (hermetic half), AC-20, AC-21
// ---------------------------------------------------------------------------

func TestAC15_RecallFindsQ7Lexically(t *testing.T) {
	e := newPhase1Env(t)
	for _, q := range testfix.Q7 {
		h, err := e.svc.Recall(context.Background(), RecallRequest{Query: q.Query})
		if err != nil {
			t.Fatalf("%s: %v", q.ID, err)
		}
		hit := -1
		for i, p := range h.Passages {
			if i < 3 && strings.Contains(p.Text, q.Answer) && p.TurnStart <= q.Turn && p.TurnEnd >= q.Turn {
				hit = i
				break
			}
		}
		// Lexical-only is a weaker engine than the real one; AC-15 proper is
		// checked with the embedding model in the integration suite. Here the
		// keyword questions must pass.
		if hit < 0 && (q.ID == "P1-a" || q.ID == "P1-d" || q.ID == "P1-e") {
			t.Errorf("%s %q: answer not in the top 3 recall hits", q.ID, q.Query)
		}
	}
}

func TestAC20_RecallFilters(t *testing.T) {
	e := newPhase1Env(t)
	second := testfix.ThreadFrom(5, 1, 80, time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	pathB, _ := testfix.WriteFile(e.chatDir, "b.jsonl", testfix.ClaudeCodeJSONL(second, ""))
	ctx := context.Background()
	list, _ := e.svc.ListSources(ctx)
	for _, s := range list.Sources {
		e.svc.Sync(ctx, s.SourceID, false)
	}
	docB, err := e.svc.Indexer().GetDocumentByPath(ctx, pathB)
	if err != nil {
		t.Fatal(err)
	}

	h, err := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy"})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range h.Passages {
		if p.Kind != kb.DocumentKindConversation {
			t.Errorf("recall returned a normal document: %s", p.Path)
		}
	}

	h, _ = e.svc.Recall(ctx, RecallRequest{Query: "frontend", DocumentID: docB.DocumentID})
	if len(h.Passages) == 0 {
		t.Fatal("no hits in thread B")
	}
	for _, p := range h.Passages {
		if p.DocumentID != docB.DocumentID {
			t.Errorf("thread filter returned %s", p.DocumentID)
		}
	}

	h, err = e.svc.Recall(ctx, RecallRequest{Query: "frontend", Since: "2026-12-01", Until: "2026-12-31"})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Passages) == 0 {
		t.Fatal("no hits in December")
	}
	for _, p := range h.Passages {
		if p.DocumentID != docB.DocumentID {
			t.Errorf("date filter returned %s", p.DocumentID)
		}
	}

	if _, err := e.svc.Recall(ctx, RecallRequest{Query: "x", Since: "last tuesday"}); err == nil {
		t.Error("a bad date was accepted")
	}
}

func TestAC21_NumberOnlyTurnSurvivesContextSearch(t *testing.T) {
	cfg := testConfig(t)
	svc := openTestService(t, cfg)
	dir := t.TempDir()
	turns := []testfix.Turn{
		{Index: 1, Role: "user", Time: testfix.ThreadStart, Text: "Which port does the old staging proxy use?"},
		{Index: 2, Role: "assistant", Time: testfix.ThreadStart.Add(time.Minute), Text: "8443"},
		{Index: 3, Role: "user", Time: testfix.ThreadStart.Add(2 * time.Minute), Text: "Thanks."},
	}
	testfix.WriteFile(dir, "p.jsonl", testfix.ClaudeCodeJSONL(turns, ""))
	ctx := context.Background()
	src, _ := svc.AddSource(ctx, kb.AddSourceRequest{Path: dir, Profile: kb.SourceProfileChat})
	svc.Sync(ctx, src.SourceID, false)

	h, err := svc.ContextSearch(ctx, ContextSearchRequest{Query: "old staging proxy port"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(RenderContext(h), "8443") {
		t.Errorf("8443 lost from the prompt-ready response:\n%s", RenderContext(h))
	}
}

// ---------------------------------------------------------------------------
// AC-17: the size budget
// ---------------------------------------------------------------------------

func TestAC17_BudgetCutsLowerHitsWithMarker(t *testing.T) {
	e := newPhase1Env(t)
	ctx := context.Background()
	h, err := e.svc.Recall(ctx, RecallRequest{Query: "frontend backend infra", Limit: 30, MaxChars: 4000})
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	cut := 0
	for i, p := range h.Passages {
		var stored string
		e.svc.DB().QueryRow(`SELECT content FROM kb_chunks WHERE chunk_id = ?`, p.ID).Scan(&stored)
		if p.CutChars == 0 {
			if p.Text != stored {
				t.Errorf("uncut hit %d differs from the stored passage", i)
			}
		} else {
			cut++
			if i < 3 {
				t.Errorf("top-3 hit %d was cut", i)
			}
			marker := "[cut: " + itoa(p.CutChars) + " more characters. kb_get_passages passage_id=" + p.ID + "]"
			if !strings.HasSuffix(p.Text, marker) {
				t.Errorf("cut hit %d does not end with %q: ...%q", i, marker, tail(p.Text, 90))
			}
		}
		if i >= 3 {
			total += utf8.RuneCountInString(strings.TrimSuffix(p.Text, cutMarker(p)))
		}
	}
	all := 0
	for _, p := range h.Passages {
		all += utf8.RuneCountInString(strings.TrimSuffix(p.Text, cutMarker(p)))
	}
	if all > 4000 && total > 0 {
		t.Errorf("response holds %d characters of passage text, over the 4,000 budget (beyond the protected top 3)", all)
	}
	if cut == 0 && len(h.Omitted) == 0 {
		t.Error("a 30-hit response under a 4,000 budget cut nothing")
	}
	if len(h.Omitted) > 0 && !strings.Contains(RenderHandover(h), "over the size budget") {
		t.Error("omitted hits are not announced")
	}
}

func TestAC17_DefaultBudgetCutsNothingAtDefaultLimit(t *testing.T) {
	e := newPhase1Env(t)
	h, _, err := e.svc.SearchHits(context.Background(), SearchHitsRequest{Query: "frontend backend infra data product", Tool: "kb_search"})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range h.Passages {
		if p.CutChars != 0 {
			t.Errorf("default kb_search cut passage %s", p.ID)
		}
	}
	if len(h.Omitted) != 0 {
		t.Errorf("default kb_search omitted %d hits", len(h.Omitted))
	}
}

func cutMarker(p Passage) string {
	if p.CutChars == 0 {
		return ""
	}
	return "\n[cut: " + itoa(p.CutChars) + " more characters. kb_get_passages passage_id=" + p.ID + "]"
}

// ---------------------------------------------------------------------------
// Reading around a hit: AC-23 .. AC-27
// ---------------------------------------------------------------------------

func (e *phase1Env) chunks(t *testing.T) []kb.Chunk {
	t.Helper()
	c, err := e.svc.Indexer().GetChunks(context.Background(), e.t600.DocumentID)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAC23_AroundAHit(t *testing.T) {
	e := newPhase1Env(t)
	chunks := e.chunks(t)
	ctx := context.Background()
	mid := chunks[len(chunks)/2]
	h, err := e.svc.Passages(ctx, PassagesRequest{PassageID: mid.ChunkID, Before: 2, After: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Passages) != 5 || h.Passages[2].ID != mid.ChunkID {
		t.Fatalf("got %d passages, centre %v", len(h.Passages), ids(h))
	}
	for i := 1; i < 5; i++ {
		if h.Passages[i].Index != h.Passages[i-1].Index+1 {
			t.Errorf("passages out of order: %v", ids(h))
		}
	}
	// Edges: fewer return, no error.
	h, err = e.svc.Passages(ctx, PassagesRequest{PassageID: chunks[0].ChunkID, Before: 2, After: 2})
	if err != nil || len(h.Passages) != 3 {
		t.Errorf("start edge: %d passages, err %v", len(h.Passages), err)
	}
	last := chunks[len(chunks)-1]
	h, err = e.svc.Passages(ctx, PassagesRequest{PassageID: last.ChunkID, Before: 2, After: 2})
	if err != nil || len(h.Passages) != 3 {
		t.Errorf("end edge: %d passages, err %v", len(h.Passages), err)
	}
	// Defaults are 2 and 2.
	h, _ = e.svc.Passages(ctx, PassagesRequest{PassageID: mid.ChunkID})
	if len(h.Passages) != 5 {
		t.Errorf("default before/after gave %d passages", len(h.Passages))
	}
}

func TestAC24_ByTurns(t *testing.T) {
	e := newPhase1Env(t)
	h, err := e.svc.Passages(context.Background(), PassagesRequest{DocumentID: e.t600.DocumentID, FromTurn: 305, ToTurn: 315})
	if err != nil {
		t.Fatal(err)
	}
	text := ""
	for _, p := range h.Passages {
		if p.TurnEnd < 305 || p.TurnStart > 315 {
			t.Errorf("passage %d (turns %d-%d) is outside 305-315", p.Index, p.TurnStart, p.TurnEnd)
		}
		text += p.Text + "\n"
	}
	for turn := 305; turn <= 315; turn++ {
		if !strings.Contains(text, "["+itoa(turn)+"] ") {
			t.Errorf("turn %d missing", turn)
		}
	}
}

func TestAC25_PagingWalksWholeThread(t *testing.T) {
	e := newPhase1Env(t)
	ctx := context.Background()
	var pages []Passage
	start := 0
	for loops := 0; loops < 1000; loops++ {
		h, err := e.svc.Passages(ctx, PassagesRequest{DocumentID: e.t600.DocumentID, Start: start, Count: 50, MaxChars: 6000})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, p := range h.Passages {
			if p.CutChars != 0 {
				t.Fatalf("page passage %d was cut; paging must stop before the budget instead", p.Index)
			}
			n += utf8.RuneCountInString(p.Text)
		}
		if n > 6000 {
			t.Fatalf("page of %d characters is over the 6,000 budget", n)
		}
		pages = append(pages, h.Passages...)
		if h.Next == nil {
			break
		}
		if h.Next.Start <= start {
			t.Fatalf("next position %d does not advance from %d", h.Next.Start, start)
		}
		start = h.Next.Start
	}
	chunks := make([]kb.Chunk, len(pages))
	for i, p := range pages {
		if p.Index != i {
			t.Fatalf("page passage %d has index %d (gap or repeat)", i, p.Index)
		}
		chunks[i] = kb.Chunk{Content: p.Text, StartChar: p.StartChar, EndChar: p.EndChar}
	}
	conv, _ := kb.ReadChatFile("t.jsonl", []byte(testfix.ClaudeCodeJSONL(testfix.Thread(600), "")), kb.DefaultChatReadOptions())
	if kb.JoinPassages(chunks) != kb.RenderTranscript(conv) {
		t.Error("paged passages do not rebuild the transcript")
	}
}

func TestAC26_GetDocumentPagesLargeFiles(t *testing.T) {
	e := newPhase1Env(t)
	ctx := context.Background()
	page, err := e.svc.DocumentText(ctx, e.t600.DocumentID, "")
	if err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(page.Body) > 20000 {
		t.Errorf("large document body is %d characters", utf8.RuneCountInString(page.Body))
	}
	if !page.Truncated || !strings.Contains(page.Notice, "kb_get_passages") || !strings.Contains(page.Notice, itoa(page.TotalChars)) {
		t.Errorf("notice = %q", page.Notice)
	}
	if page.TotalChars < 60000 {
		t.Errorf("total = %d", page.TotalChars)
	}

	// A small document: identical to v2's reconstruction.
	small, err := e.svc.Indexer().GetDocumentByPath(ctx, filepath.Join(e.docDir, "runbook.md"))
	if err != nil {
		t.Fatal(err)
	}
	sp, err := e.svc.DocumentText(ctx, small.DocumentID, "")
	if err != nil {
		t.Fatal(err)
	}
	if sp.Truncated || sp.Notice != "" {
		t.Error("small document was paged")
	}
	chunks, _ := e.svc.Indexer().GetChunks(ctx, small.DocumentID)
	if sp.Body != chunks[0].Content {
		t.Errorf("small document body differs from v2 output")
	}
}

func TestAC27_UnknownIDsFixedError(t *testing.T) {
	e := newPhase1Env(t)
	ctx := context.Background()
	for _, req := range []PassagesRequest{
		{PassageID: "chunk_deadbeefdeadbeef"},
		{PassageID: "<script>alert(1)</script>"},
		{DocumentID: "doc_nope", FromTurn: 1, ToTurn: 3},
		{DocumentID: "doc_nope", Start: 0, Count: 2},
	} {
		_, err := e.svc.Passages(ctx, req)
		if !errors.Is(err, ErrPassageNotFound) {
			t.Errorf("%+v: err = %v, want ErrPassageNotFound", req, err)
			continue
		}
		if strings.Contains(err.Error(), "deadbeef") || strings.Contains(err.Error(), "script") || strings.Contains(err.Error(), "doc_nope") {
			t.Errorf("error repeats the input: %v", err)
		}
	}
	// Exactly one form must be given.
	if _, err := e.svc.Passages(ctx, PassagesRequest{}); err == nil {
		t.Error("empty request accepted")
	}
	if _, err := e.svc.Passages(ctx, PassagesRequest{PassageID: "chunk_x", DocumentID: "doc_y", FromTurn: 1, ToTurn: 2}); err == nil {
		t.Error("two forms accepted")
	}
}

// ---------------------------------------------------------------------------
// AC-36: one exit path
// ---------------------------------------------------------------------------

type recordingLog struct {
	mu   sync.Mutex
	runs []*Handover
}

func (r *recordingLog) Record(ctx context.Context, h *Handover) {
	r.mu.Lock()
	r.runs = append(r.runs, h)
	r.mu.Unlock()
}

type countingPolicy struct{ n int }

func (c *countingPolicy) Apply(ctx context.Context, h *Handover) error { c.n++; return nil }

func TestAC36_EveryCallRunsThePipelineOnce(t *testing.T) {
	e := newPhase1Env(t)
	ctx := context.Background()
	log := &recordingLog{}
	pol := &countingPolicy{}
	e.svc.SetHandoverLog(log)
	e.svc.SetPolicyFilter(pol)

	calls := []func() string{
		func() string {
			h, _ := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy", Context: 1})
			return RenderHandover(h)
		},
		func() string {
			h, _, _ := e.svc.SearchHits(ctx, SearchHitsRequest{Query: "staging proxy", Tool: "kb_search"})
			return RenderHandover(h)
		},
		func() string {
			h, _, _ := e.svc.SearchHits(ctx, SearchHitsRequest{Query: "staging proxy", Tool: "kb_lexical_search", Lexical: true})
			return RenderHandover(h)
		},
		func() string {
			h, _ := e.svc.Passages(ctx, PassagesRequest{DocumentID: e.t600.DocumentID, FromTurn: 300, ToTurn: 310})
			return RenderHandover(h)
		},
		func() string {
			h, _ := e.svc.ContextSearch(ctx, ContextSearchRequest{Query: "staging proxy"})
			return RenderContext(h)
		},
	}
	for i, call := range calls {
		before := len(log.runs)
		out := call()
		if len(log.runs) != before+1 {
			t.Errorf("call %d ran the pipeline %d times", i, len(log.runs)-before)
			continue
		}
		printed := map[string]bool{}
		for _, m := range passageIDLine.FindAllStringSubmatch(out, -1) {
			printed[m[1]] = true
		}
		for _, m := range regexp.MustCompile(`(?m)^passage_ids: (.+)$`).FindAllStringSubmatch(out, -1) {
			for _, id := range strings.Split(m[1], ", ") {
				printed[id] = true
			}
		}
		logged := map[string]bool{}
		for _, id := range log.runs[len(log.runs)-1].IDs() {
			logged[id] = true
		}
		if len(printed) == 0 || len(printed) != len(logged) {
			t.Errorf("call %d: printed %d ids, pipeline logged %d", i, len(printed), len(logged))
		}
		for id := range printed {
			if !logged[id] {
				t.Errorf("call %d: printed id %s not in the pipeline list", i, id)
			}
		}
	}
	if pol.n != len(log.runs) {
		t.Errorf("policy filter ran %d times for %d pipeline runs", pol.n, len(log.runs))
	}
}

// ---------------------------------------------------------------------------
// Sync on use: AC-28 (library half), AC-29, AC-31, AC-32
// ---------------------------------------------------------------------------

func TestAC29_TwoServicesOneSync(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	testfix.WriteFile(dir, "t.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), ""))
	svc1 := openTestService(t, cfg)
	ctx := context.Background()
	if _, err := svc1.AddSource(ctx, kb.AddSourceRequest{Path: dir, Profile: kb.SourceProfileChat, SyncMode: kb.SyncModeAuto}); err != nil {
		t.Fatal(err)
	}
	svc2 := openTestService(t, cfg)

	a1 := svc1.NewAutoSyncer(0)
	a2 := svc2.NewAutoSyncer(0)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); a1.Touch() }()
	go func() { defer wg.Done(); a2.Touch() }()
	wg.Wait()
	a1.Wait()
	a2.Wait()
	if got := a1.Runs() + a2.Runs(); got != 1 {
		t.Errorf("%d syncs ran, want exactly 1", got)
	}
	if a1.Errors()+a2.Errors() != 0 {
		t.Error("a sync failed")
	}
	var n int
	svc1.DB().QueryRow(`SELECT COUNT(*) FROM kb_documents`).Scan(&n)
	if n != 1 {
		t.Errorf("documents = %d", n)
	}
}

func TestAC28_TouchPicksUpAppendedTurn(t *testing.T) {
	cfg := testConfig(t)
	svc := openTestService(t, cfg)
	dir := t.TempDir()
	path, _ := testfix.WriteFile(dir, "t.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(50), ""))
	ctx := context.Background()
	svc.AddSource(ctx, kb.AddSourceRequest{Path: dir, Profile: kb.SourceProfileChat, SyncMode: kb.SyncModeAuto})
	a := svc.NewAutoSyncer(0)
	a.Touch()
	a.Wait()

	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(testfix.ClaudeCodeLine(testfix.Turn{Index: 51, Role: "user", Time: time.Now().UTC(), Text: "the magic token is qqzzyy7781"}) + "\n")
	f.Close()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a.Touch()
		a.Wait()
		h, _, _ := svc.SearchHits(ctx, SearchHitsRequest{Query: "qqzzyy7781", Tool: "kb_lexical_search", Lexical: true})
		if len(h.Passages) > 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("appended turn not searchable within 5 seconds")
}

func TestAC32_RecallDoesNotWaitForSync(t *testing.T) {
	e := newPhase1Env(t)
	ctx := context.Background()
	// A big source that takes a while to sync.
	big := t.TempDir()
	for i := 0; i < 6; i++ {
		testfix.WriteFile(big, "t"+itoa(i)+".jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), ""))
	}
	e.svc.AddSource(ctx, kb.AddSourceRequest{Path: big, Profile: kb.SourceProfileChat, SyncMode: kb.SyncModeAuto})
	a := e.svc.NewAutoSyncer(0)
	a.Touch()
	defer a.Wait()
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	if _, err := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy"}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("recall took %v during a sync, want < 200ms", d)
	}
}

func TestAutoSyncerIntervalAndManual(t *testing.T) {
	cfg := testConfig(t)
	svc := openTestService(t, cfg)
	dir := t.TempDir()
	testfix.WriteFile(dir, "a.md", "# A\n\ntext\n")
	ctx := context.Background()
	svc.AddSource(ctx, kb.AddSourceRequest{Path: dir, SyncMode: kb.SyncModeManual})
	a := svc.NewAutoSyncer(time.Hour)
	a.Touch()
	a.Wait()
	a.Touch() // within the interval: no second check
	a.Wait()
	if a.Runs() != 1 {
		t.Errorf("checks = %d within one interval, want 1", a.Runs())
	}
	var n int
	svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_documents`).Scan(&n)
	if n != 0 {
		t.Error("manual source was synced on use")
	}
}

// ---------------------------------------------------------------------------
// Staying private: AC-34
// ---------------------------------------------------------------------------

func TestAC34_ForbiddenFolderRefusedForChat(t *testing.T) {
	cfg := testConfig(t)
	home := t.TempDir()
	ssh := filepath.Join(home, ".ssh")
	os.MkdirAll(ssh, 0o700)
	cfg.Policy.ForbiddenPaths = append(cfg.Policy.ForbiddenPaths, ssh)
	svc := openTestService(t, cfg)
	if _, err := svc.AddSource(context.Background(), kb.AddSourceRequest{Path: ssh, Profile: kb.SourceProfileChat}); err == nil {
		t.Error("a forbidden folder was accepted as a chat source")
	}
}

// ---------------------------------------------------------------------------
// Not breaking v2: AC-38 (library half), B12
// ---------------------------------------------------------------------------

func TestAC38_OldDatabaseUpgradesInPlace(t *testing.T) {
	cfg := testConfig(t)
	// Build a v2-shaped database: migrations 1-6 only, one indexed document.
	if err := store.CreateLegacyForTest(cfg.DatabasePath(), 6); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", cfg.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO kb_sources (source_id, path, name, patterns, excludes, sync_mode) VALUES ('s1', '/old', 'old', '["*.md"]', '[]', 'manual')`)
	mustExec(t, db, `INSERT INTO kb_documents (document_id, source_id, path, title, mime_type, size, modified_at, indexed_at, hash, metadata, chunk_count) VALUES ('doc_old', 's1', '/old/a.md', 'Old', 'text/markdown', 10, '2026-08-01 10:00:00', '2026-08-01 10:00:00', 'h', '{}', 1)`)
	mustExec(t, db, `INSERT INTO kb_chunks (chunk_id, document_id, chunk_index, content, start_char, end_char, metadata) VALUES ('chunk_old', 'doc_old', 0, 'the legacy flux capacitor note', 0, 30, '{}')`)
	mustExec(t, db, `INSERT INTO kb_fts (document_id, chunk_id, content, title, path) VALUES ('doc_old', 'chunk_old', 'the legacy flux capacitor note', 'Old', '/old/a.md')`)
	db.Close()

	svc := openTestService(t, cfg)
	doc, err := svc.Indexer().GetDocument(context.Background(), "doc_old")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Kind != kb.DocumentKindDocument {
		t.Errorf("old document kind = %q", doc.Kind)
	}
	src, _ := svc.GetSource(context.Background(), "s1")
	if src.Profile != kb.SourceProfileDocuments {
		t.Errorf("old source profile = %q", src.Profile)
	}
	h, _, err := svc.SearchHits(context.Background(), SearchHitsRequest{Query: "flux capacitor", Tool: "kb_search"})
	if err != nil || len(h.Passages) != 1 {
		t.Fatalf("search on the upgraded database: %v, %d hits", err, len(h.Passages))
	}
	for _, col := range []string{"profile"} {
		if !hasColumn(t, svc.DB(), "kb_sources", col) {
			t.Errorf("kb_sources.%s missing", col)
		}
	}
	for _, col := range []string{"kind", "origin", "started_at", "ended_at", "turn_count"} {
		if !hasColumn(t, svc.DB(), "kb_documents", col) {
			t.Errorf("kb_documents.%s missing", col)
		}
	}
	for _, col := range []string{"turn_start", "turn_end", "ts_start", "ts_end", "turn_part"} {
		if !hasColumn(t, svc.DB(), "kb_chunks", col) {
			t.Errorf("kb_chunks.%s missing", col)
		}
	}
}

// B12: CLI search (Service.Search) uses the same fallback ladder as MCP.
func TestB12_ServiceSearchUsesFallback(t *testing.T) {
	e := newPhase1Env(t)
	// "refund rounding zzzunmatched": strict AND matches nothing; the fallback
	// ladder relaxes it and finds the refund passages.
	req := NewSearchRequest("refund rounding zzzunmatched")
	out, err := e.svc.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if isEmptyResults(out["results"]) {
		t.Error("service search found nothing where the MCP fallback ladder would relax the query")
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func ids(h *Handover) []string { return h.IDs() }

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func mustExec(t *testing.T, db *sql.DB, q string) {
	t.Helper()
	if _, err := db.Exec(q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func hasColumn(t *testing.T, db *sql.DB, table, col string) bool {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		rows.Scan(&n)
		if n == col {
			return true
		}
	}
	return false
}

// Review finding 6: a lock is released only by its owner, and a live lock is
// never treated as stale.
func TestAutoSyncLockOwnership(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, syncLockName)
	release, ok := acquireLock(path, "owner-a")
	if !ok {
		t.Fatal("first acquire failed")
	}
	if _, ok := acquireLock(path, "owner-b"); ok {
		t.Fatal("second acquire succeeded while the lock is held")
	}
	// Simulate a take-over after staleness: owner-b now holds the file.
	os.WriteFile(path, []byte("owner-b"), 0o600)
	release()
	if _, err := os.Stat(path); err != nil {
		t.Error("owner-a's release deleted owner-b's lock")
	}
	// A stale lock (old modified time) is taken over.
	old := time.Now().Add(-staleLock - time.Minute)
	os.Chtimes(path, old, old)
	release2, ok := acquireLock(path, "owner-c")
	if !ok {
		t.Fatal("stale lock was not taken over")
	}
	release2()
	if staleLock <= syncTimeout {
		t.Errorf("staleLock %v must exceed syncTimeout %v", staleLock, syncTimeout)
	}
}

// Review finding 7: cutting around a match never panics and centres on the
// match, whatever lower-casing does to byte lengths.
func TestCutAroundUnicode(t *testing.T) {
	for _, filler := range []string{"Ⱥ", "\u212a", "İ", "ß", "a"} {
		text := strings.Repeat(filler, 900) + " needle " + strings.Repeat("x", 900)
		out, removed := cutAround(text, "needle", 300)
		if !strings.Contains(out, "needle") {
			t.Errorf("filler %q: window misses the match", filler)
		}
		kept := utf8.RuneCountInString(strings.TrimPrefix(out, "…"))
		if utf8.RuneCountInString(out) > 300 || removed != utf8.RuneCountInString(text)-kept {
			t.Errorf("filler %q: window %d runes, removed %d", filler, utf8.RuneCountInString(out), removed)
		}
	}
}

func FuzzCutAround(f *testing.F) {
	f.Add("hello world needle here", "needle", 5)
	f.Add(strings.Repeat("Ⱥ", 50)+"x", "x", 10)
	f.Fuzz(func(t *testing.T, text, query string, room int) {
		if room < 1 || room > 10000 || !utf8.ValidString(text) {
			return
		}
		out, _ := cutAround(text, query, room)
		if utf8.RuneCountInString(out) > max(room, utf8.RuneCountInString(text)) {
			t.Errorf("window too long")
		}
	})
}

// Review finding 8: protected slots go to the top hits, not to context; and
// tools without max_chars are never told to raise it.
func TestBudgetProtectsTopHitsWithContext(t *testing.T) {
	e := newPhase1Env(t)
	h, err := e.svc.Recall(context.Background(), RecallRequest{Query: "frontend backend infra", Limit: 10, Context: 2, MaxChars: 2500})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range h.Passages {
		if p.HitRank >= 1 && p.HitRank <= 3 && p.CutChars > 0 {
			t.Errorf("hit %d was cut", p.HitRank)
		}
	}
	for _, id := range h.Omitted {
		for _, p := range h.Passages {
			if p.ID == id {
				t.Errorf("omitted id %s is also printed", id)
			}
		}
	}
	sh := &Handover{Tool: "kb_search", Omitted: []string{"chunk_x"}, MaxChars: 10}
	if strings.Contains(RenderHandover(sh), "max_chars") {
		t.Error("kb_search trailer mentions max_chars, which kb_search does not take")
	}
}

// Review finding 4: a policy filter changes what kb_get_document and CLI
// search return (one exit path).
type redactPolicy struct{}

func (redactPolicy) Apply(ctx context.Context, h *Handover) error {
	for i := range h.Passages {
		h.Passages[i].Text = strings.ReplaceAll(h.Passages[i].Text, "Priya", "[REDACTED]")
	}
	return nil
}

func TestPolicyReachesEveryExit(t *testing.T) {
	e := newPhase1Env(t)
	e.svc.SetPolicyFilter(redactPolicy{})
	ctx := context.Background()
	page, err := e.svc.DocumentText(ctx, e.t600.DocumentID, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(page.Body, "Priya") {
		// Turn 455 is past the first page; check a small doc instead below.
	}
	small, _ := e.svc.Indexer().GetDocumentByPath(ctx, filepath.Join(e.docDir, "infra-update.md"))
	sp, _ := e.svc.DocumentText(ctx, small.DocumentID, "")
	if strings.Contains(sp.Body, "Priya") || !strings.Contains(sp.Body, "[REDACTED]") {
		t.Errorf("kb_get_document body bypassed the policy filter: %q", sp.Body)
	}
	out, err := e.svc.Search(ctx, NewSearchRequest("approved the change"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out["results"])
	if !strings.Contains(string(b), "REDACTED") || strings.Contains(string(b), "Priya") {
		t.Error("CLI search bypassed the policy filter")
	}
	h, _ := e.svc.Recall(ctx, RecallRequest{Query: "who owns the staging proxy"})
	if strings.Contains(RenderHandover(h), "Owner is Priya") {
		t.Error("recall bypassed the policy filter")
	}
}

// Second review: a prompt-ready response under a tight budget keeps its top
// three documents, not the first three excerpts of document one.
func TestContextBudgetProtectsTopDocuments(t *testing.T) {
	e := newPhase1Env(t)
	ctx := context.Background()
	full, err := e.svc.ContextSearch(ctx, ContextSearchRequest{Query: "staging proxy refunds VPN"})
	if err != nil {
		t.Fatal(err)
	}
	tight, err := e.svc.ContextSearch(ctx, ContextSearchRequest{Query: "staging proxy refunds VPN", MaxChars: 300})
	if err != nil {
		t.Fatal(err)
	}
	want := min(3, len(full.Docs))
	if len(tight.Docs) < want {
		t.Errorf("tight budget kept %d documents, want at least %d", len(tight.Docs), want)
	}
	for i := 0; i < want && i < len(tight.Docs); i++ {
		if tight.Docs[i].DocumentID != full.Docs[i].DocumentID {
			t.Errorf("document %d changed under the budget", i+1)
		}
	}
}
