package kbservice

// Regression tests for the findings of the third phase 2 review pass. Each
// names the finding it guards.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/simpleflo/conduit/internal/kb"
	"github.com/simpleflo/conduit/internal/testfix"
)

func sourceIDs(t *testing.T, e *phase1Env) (docs, chat string) {
	t.Helper()
	srcs, _ := e.svc.ListSources(context.Background())
	for _, s := range srcs.Sources {
		if s.Path == e.docDir {
			docs = s.SourceID
		} else if s.Profile == "chat" {
			chat = s.SourceID
		}
	}
	if docs == "" || chat == "" {
		t.Fatal("fixture: sources not found")
	}
	return
}

func firstDocOf(t *testing.T, e *phase1Env, sourceID string) string {
	t.Helper()
	var id string
	if err := e.svc.DB().QueryRow(`SELECT document_id FROM kb_documents WHERE source_id = ? LIMIT 1`, sourceID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// R3-1: a graph entity merged from several files names them in one comma
// list. Removing any one of those sources must purge the graph text.
func TestReview3_GraphMergedSourcesPurgedOnRemove(t *testing.T) {
	e := newPhase1Env(t)
	docsSrc, chatSrc := sourceIDs(t, e)
	docsDoc, chatDoc := firstDocOf(t, e, docsSrc), firstDocOf(t, e, chatSrc)
	res := &kb.KAGSearchResult{Entities: []kb.EntityResult{
		{Name: "Priya", Type: "person", SourceDocumentID: chatDoc},
		{Name: "staging proxy", Type: "system", SourceDocumentID: docsDoc + "," + chatDoc},
	}}
	h, err := e.svc.DeliverGraph(ctxFor("c"), "kag_query", "who owns the proxy", res, "graph text naming Priya and the staging proxy")
	if err != nil {
		t.Fatal(err)
	}
	e.svc.FlushLineage()
	rec := lastRecord(t, e.svc)
	if rec.ID != h.ID || rec.SentCount != 2 {
		t.Errorf("graph entry counts %d entities, want 2", rec.SentCount)
	}
	if _, err := e.svc.RemoveSource(context.Background(), docsSrc); err != nil {
		t.Fatal(err)
	}
	var n int
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handover_text`).Scan(&n)
	show := mustShow(t, e.svc, h.ID)
	if len(show.Texts) != 0 {
		t.Errorf("graph text of a removed source survived (%d texts left in total)", n)
	}
}

// R3-2: with lineage turned off, an existing log still ages out at start,
// and `lineage prune` still works.
func TestReview3_RetentionRunsWithLineageOff(t *testing.T) {
	cfg := testConfig(t)
	today := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	clock := &testClock{t: today.AddDate(0, 0, -40)}
	svc, err := OpenWith(cfg, OpenOptions{Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Deliver(ctxFor("c"), &Handover{Tool: "test", NoBudget: true,
		Passages: []Passage{{ID: "chunk_0000000000000040", Text: "sent forty days ago"}}}); err != nil {
		t.Fatal(err)
	}
	svc.Close()

	cfg.Lineage.Enabled = false
	clock.t = today
	svc, err = OpenWith(cfg, OpenOptions{Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	var texts int
	svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handover_text`).Scan(&texts)
	if texts != 0 {
		t.Errorf("lineage off: %d texts older than keep_text_days survived program start", texts)
	}
	if _, err := svc.LineagePrune(context.Background(), today); err != nil {
		t.Errorf("lineage prune with lineage off: %v", err)
	}
	var entries int
	svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handovers`).Scan(&entries)
	if entries != 0 {
		t.Errorf("prune --before today left %d entries", entries)
	}
}

// R3-6: --before adds to retention; it never keeps what retention removes.
func TestReview3_PruneBeforeIsUnionWithRetention(t *testing.T) {
	cfg := testConfig(t)
	today := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	clock := &testClock{t: today.AddDate(0, 0, -100)}
	svc, err := OpenWith(cfg, OpenOptions{Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	if _, err := svc.Deliver(ctxFor("c"), &Handover{Tool: "test", NoBudget: true,
		Passages: []Passage{{ID: "chunk_0000000000000100", Text: "sent a hundred days ago"}}}); err != nil {
		t.Fatal(err)
	}
	svc.FlushLineage()
	clock.t = today
	rep, err := svc.LineagePrune(context.Background(), today.AddDate(-1, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if rep.EntriesRemoved != 1 || rep.TextsPurged != 1 {
		t.Errorf("prune --before a year ago kept a 100-day entry: %+v", rep)
	}
}

// R3-3: one passage handed over twice (search, then read) is one passage;
// when it matches, it is not also listed as matched by no sentence.
func TestReview3_CheckCountsDistinctPassages(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	h, err := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy port"})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Passages) == 0 {
		t.Fatal("fixture: recall returned nothing")
	}
	p := h.Passages[0]
	// The same passage handed over again by a second call.
	if _, err := e.svc.Deliver(ctx, &Handover{Tool: "kb_get_passages", Kind: KindRead, NoBudget: true,
		Passages: []Passage{{ID: p.ID, DocumentID: p.DocumentID, Text: p.Text}}}); err != nil {
		t.Fatal(err)
	}
	quote := strings.Join(strings.Fields(p.Text)[:12], " ") + "."
	rep, err := e.svc.CheckAnswer(ctx, CheckRequest{Answer: quote, ConnectionID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Sentences[0].Verdict != VerdictQuoted {
		t.Fatalf("fixture: verdict %q", rep.Sentences[0].Verdict)
	}
	for _, id := range rep.Unmatched {
		if id == p.ID {
			t.Errorf("passage %s quoted, yet listed as matched by no sentence", p.ID)
		}
	}
	distinct := map[string]bool{}
	for _, q := range h.Passages {
		distinct[q.ID] = true
	}
	if rep.Passages != len(distinct) {
		t.Errorf("checked against %d passages, want %d distinct", rep.Passages, len(distinct))
	}
}

// R3-4 and R3-7: list describes reads and audits by what they did.
func TestReview3_ListDescribesReadsAndAudits(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	h, err := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy port"})
	if err != nil {
		t.Fatal(err)
	}
	p := h.Passages[0]
	if _, err := e.svc.Passages(ctx, PassagesRequest{PassageID: p.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.LineageShow(context.Background(), h.ID, true); err != nil {
		t.Fatal(err)
	}
	recs, err := e.svc.LineageList(context.Background(), LineageFilter{WithItems: true})
	if err != nil {
		t.Fatal(err)
	}
	out := RenderLineageList(recs)
	if strings.Contains(out, "read: nothing") {
		t.Errorf("a read is described as nothing:\n%s", out)
	}
	if !strings.Contains(out, "audit: "+h.ID) {
		t.Errorf("audit entry does not say what it showed:\n%s", out)
	}
	// The audit's items carry the passage's title and position.
	audit := recs[0]
	if audit.Kind != KindAudit || len(audit.Items) == 0 || audit.Items[0].Title == "" && audit.Items[0].Path == "" {
		t.Errorf("audit items lost title and path: %+v", audit)
	}
}

// R3-5: showing text in a terminal does not restart its retention clock.
func TestReview3_ShowTextDoesNotExtendRetention(t *testing.T) {
	cfg := testConfig(t)
	today := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	clock := &testClock{t: today.AddDate(0, 0, -20)}
	svc, err := OpenWith(cfg, OpenOptions{Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	h, err := svc.Deliver(ctxFor("c"), &Handover{Tool: "test", NoBudget: true,
		Passages: []Passage{{ID: "chunk_0000000000000020", Text: "sent twenty days ago"}}})
	if err != nil {
		t.Fatal(err)
	}
	svc.FlushLineage()
	var before string
	svc.DB().QueryRow(`SELECT last_sent FROM kb_handover_text`).Scan(&before)
	clock.t = today
	cliCtx := WithCaller(context.Background(), Caller{FrontEnd: "cli", ClientName: "conduit-cli", Tool: "cli:lineage show"})
	if _, err := svc.LineageShow(cliCtx, h.ID, true); err != nil {
		t.Fatal(err)
	}
	svc.FlushLineage()
	var after string
	svc.DB().QueryRow(`SELECT last_sent FROM kb_handover_text WHERE text_hash = ?`, lastRecordOf(t, svc, h.ID).Items[0].TextHash).Scan(&after)
	if after != before {
		t.Errorf("lineage show --text moved last_sent %s -> %s", before, after)
	}
}

func lastRecordOf(t *testing.T, s *Service, id string) HandoverRecord {
	t.Helper()
	r, err := s.LineageGet(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return *r
}

// AC-78 (in process): a knowledge base built before phase 2 has no lineage
// tables. Opening it with lineage on adds them, keeps every passage ID and
// does not re-index; search and recall work and are stamped. The system
// test AC38 does the same against a real v2.0.0-beta.6 binary on the Mac.
func TestAC78_OlderDatabaseGainsLineageWithoutReindex(t *testing.T) {
	cfg := testConfig(t)
	cfg.Lineage.Enabled = false
	svc := openTestService(t, cfg)
	dir := t.TempDir()
	testfix.WriteFile(dir, "t.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), ""))
	ctx := context.Background()
	src, err := svc.AddSource(ctx, kb.AddSourceRequest{Path: dir, Profile: kb.SourceProfileChat})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, src.SourceID, false); err != nil {
		t.Fatal(err)
	}
	chunkIDs := func(s *Service) string {
		rows, err := s.DB().Query(`SELECT chunk_id FROM kb_chunks ORDER BY chunk_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			rows.Scan(&id)
			ids = append(ids, id)
		}
		return strings.Join(ids, ",")
	}
	before := chunkIDs(svc)
	if lineageTablesExist(ctx, svc.DB()) || before == "" {
		t.Fatal("fixture: expected an indexed database without lineage tables")
	}
	svc.Close()

	cfg.Lineage.Enabled = true
	svc2 := openTestService(t, cfg)
	if !lineageTablesExist(ctx, svc2.DB()) {
		t.Fatal("lineage tables not created on open")
	}
	if chunkIDs(svc2) != before {
		t.Error("passage IDs changed: the database was re-indexed")
	}
	h, err := svc2.Recall(ctxFor("c"), RecallRequest{Query: "staging proxy"})
	if err != nil || len(h.Passages) == 0 || h.ID == "" {
		t.Fatalf("recall after upgrade: %v, %d passages, id %q", err, len(h.Passages), h.ID)
	}
	if !strings.HasPrefix(RenderHandover(h), "[conduit handover "+h.ID) {
		t.Error("recall after upgrade not stamped first")
	}
}

// Mac run (real model): with embeddings on, search ranked a later note or
// the assistant's restatement above the decision turn, and the answer check
// named whichever came first. It now names the passage that shares the most
// words with the sentence, whatever the order.
func TestReview3_FactsMatchNamesTheBestPassageNotTheFirst(t *testing.T) {
	e := newPhase1Env(t)
	get := func(where string) Passage {
		var p Passage
		if err := e.svc.DB().QueryRow(`SELECT c.chunk_id, c.document_id, c.content, COALESCE(c.turn_start, 0), COALESCE(c.turn_end, 0) FROM kb_chunks c
			JOIN kb_documents d ON d.document_id = c.document_id WHERE `+where).Scan(&p.ID, &p.DocumentID, &p.Text, &p.TurnStart, &p.TurnEnd); err != nil {
			t.Fatal(err)
		}
		return p
	}
	dec := get("c.turn_start <= 455 AND c.turn_end >= 455")
	restate := get("c.turn_start <= 456 AND c.turn_end >= 456")
	note := get("d.path LIKE '%infra-update%'")
	name := map[string]string{dec.ID: "decision", restate.ID: "restatement", note.ID: "later note"}
	for i, order := range [][]Passage{{note, restate, dec}, {restate, note, dec}, {dec, restate, note}} {
		conn := fmt.Sprint("order", i)
		h, err := e.svc.Deliver(ctxFor(conn), &Handover{Tool: "kb_search", NoBudget: true, Passages: order})
		if err != nil {
			t.Fatal(err)
		}
		for ans, want := range map[string][]string{
			testfix.A7True["P1-g"]: {"decision"},
			testfix.A7True["P1-e"]: {"decision", "restatement"}, // both say "owner Priya"
		} {
			r, err := e.svc.CheckAnswer(ctxFor(conn), CheckRequest{Answer: ans, ConnectionID: conn, HandoverID: h.ID})
			if err != nil {
				t.Fatal(err)
			}
			got := name[r.Sentences[0].PassageID]
			if !slices.Contains(want, got) {
				t.Errorf("order %d, %q: named the %s (%s), want %v", i, ans, got, r.Sentences[0].Verdict, want)
			}
		}
	}
}
