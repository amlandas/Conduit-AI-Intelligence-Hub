package kbservice

// Phase 2 acceptance tests at the library layer: the handover log (lineage),
// the stamp line, the hash chain, retention, the read side, the answer check
// and the Claude Code session report. Written from the design's acceptance
// criteria (AC-41 .. AC-87) before the code. Each test names its criterion.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/simpleflo/conduit/internal/config"
	"github.com/simpleflo/conduit/internal/kb"
	"github.com/simpleflo/conduit/internal/testfix"
)

// mcpCaller is a caller as the MCP server puts it on the context.
func mcpCaller(conn string) Caller {
	return Caller{FrontEnd: FrontEndMCP, ClientName: "test-client", ClientVersion: "9.9", ConnectionID: conn}
}

func ctxFor(conn string) context.Context {
	return WithCaller(context.Background(), mcpCaller(conn))
}

// records returns every logged handover, oldest first, with items.
func records(t *testing.T, s *Service) []HandoverRecord {
	t.Helper()
	s.FlushLineage()
	recs, err := s.LineageList(context.Background(), LineageFilter{Limit: 100000, WithItems: true})
	if err != nil {
		t.Fatal(err)
	}
	for i, j := 0, len(recs)-1; i < j; i, j = i+1, j-1 {
		recs[i], recs[j] = recs[j], recs[i]
	}
	return recs
}

func lastRecord(t *testing.T, s *Service) HandoverRecord {
	t.Helper()
	recs := records(t, s)
	if len(recs) == 0 {
		t.Fatal("no handover logged")
	}
	return recs[len(recs)-1]
}

func itemIDs(r HandoverRecord, statuses ...string) []string {
	want := map[string]bool{}
	for _, s := range statuses {
		want[s] = true
	}
	var out []string
	for _, it := range r.Items {
		if len(want) == 0 || want[it.Status] {
			out = append(out, it.ChunkID)
		}
	}
	return out
}

var stampLineRe = regexp.MustCompile(`^\[conduit handover (h_[0-9A-HJKMNP-TV-Z]{16}) · (\d+) passages?(?: · cite a passage as \[passage_id\])?\]$`)

// ---------------------------------------------------------------------------
// AC-41, AC-42, AC-43: every producer logs exactly what it printed
// ---------------------------------------------------------------------------

func TestAC41_EveryProducerLogsOneHandoverWithPrintedIDs(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("conn-a")
	type produced struct {
		name string
		h    *Handover
		out  string
	}
	var runs []produced
	add := func(name string, h *Handover, err error, render func(*Handover) string) {
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		runs = append(runs, produced{name, h, render(h)})
	}
	h, err := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy", Context: 1})
	add("kb_recall", h, err, RenderHandover)
	h, _, err = e.svc.SearchHits(ctx, SearchHitsRequest{Tool: "kb_search", Query: "staging proxy"})
	add("kb_search", h, err, RenderHandover)
	h, _, err = e.svc.SearchHits(ctx, SearchHitsRequest{Tool: "kb_lexical_search", Query: "staging proxy", Lexical: true})
	add("kb_lexical_search", h, err, RenderHandover)
	h, err = e.svc.Passages(ctx, PassagesRequest{DocumentID: e.t600.DocumentID, FromTurn: 305, ToTurn: 315})
	add("kb_get_passages", h, err, RenderHandover)
	h, err = e.svc.ContextSearch(ctx, ContextSearchRequest{Query: "staging proxy"})
	add("kb_search_with_context", h, err, RenderContext)

	recs := records(t, e.svc)
	if len(recs) != len(runs) {
		t.Fatalf("%d calls logged %d handovers", len(runs), len(recs))
	}
	for i, r := range runs {
		rec := recs[i]
		if rec.ID != r.h.ID || r.h.ID == "" {
			t.Errorf("%s: logged %q, response %q", r.name, rec.ID, r.h.ID)
		}
		if rec.Tool != r.name {
			t.Errorf("%s: logged tool %q", r.name, rec.Tool)
		}
		printed := printedIDs(r.out)
		logged := itemIDs(rec, "sent", "cut")
		if strings.Join(printed, ",") != strings.Join(logged, ",") {
			t.Errorf("%s: printed %v\nlogged %v", r.name, printed, logged)
		}
		// AC-42: the stamp is the very first line, names the logged ID and
		// ends inside the 500 characters the chat reader keeps.
		first := strings.SplitN(r.out, "\n", 2)[0]
		m := stampLineRe.FindStringSubmatch(first)
		if m == nil || m[1] != rec.ID {
			t.Errorf("%s: first line %q is not the stamp for %s", r.name, first, rec.ID)
		}
		if strings.Index(r.out, "]") >= 500 {
			t.Errorf("%s: stamp ends past 500 characters", r.name)
		}
		if m != nil && m[2] != fmt.Sprint(len(logged)) {
			t.Errorf("%s: stamp says %s passages, %d logged", r.name, m[2], len(logged))
		}
		if rec.ClientName != "test-client" || rec.ClientVersion != "9.9" || rec.FrontEnd != FrontEndMCP || rec.ConnectionID != "conn-a" {
			t.Errorf("%s: caller not logged: %+v", r.name, rec)
		}
		if rec.Kind == "" {
			t.Errorf("%s: no kind", r.name)
		}
	}
	if recs[3].Kind != KindRead || recs[0].Kind != KindQuery {
		t.Errorf("kinds: passages=%s recall=%s", recs[3].Kind, recs[0].Kind)
	}
}

// printedIDs lists passage IDs in printed order (passage_id and passage_ids lines).
func printedIDs(out string) []string {
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "passage_id: "):
			ids = append(ids, strings.TrimPrefix(line, "passage_id: "))
		case strings.HasPrefix(line, "passage_ids: "):
			ids = append(ids, strings.Split(strings.TrimPrefix(line, "passage_ids: "), ", ")...)
		}
	}
	return ids
}

func TestAC42_StampComesBeforeEveryNote(t *testing.T) {
	h := &Handover{ID: "h_01JF3K9Q2ZB7M4XA0B", Notes: []string{"retrieval: degraded\n\nsomething"},
		Passages: []Passage{{ID: "chunk_0123456789abcdef", Text: "x"}}}
	h.ID = "h_01JF3K9Q2ZB7M4XA"
	blocks := RenderHandoverBlocks(h)
	if !stampLineRe.MatchString(blocks[0]) || !strings.HasPrefix(blocks[1], "retrieval: degraded") {
		t.Errorf("blocks: %q", blocks[:2])
	}
	ctx := RenderContext(&Handover{ID: h.ID, Notes: h.Notes, Query: "q"})
	if first := strings.SplitN(ctx, "\n", 2)[0]; !stampLineRe.MatchString(first) {
		t.Errorf("context text starts %q", first)
	}
	// No passages: the short form.
	if got := StampLine(&Handover{ID: h.ID}); got != "[conduit handover "+h.ID+" · 0 passages]" {
		t.Errorf("empty stamp = %q", got)
	}
	if got := StampLine(&Handover{ID: h.ID, Passages: []Passage{{ID: "a", Text: "x"}, {ChunkIDs: []string{"b", "c"}, ID: "b", Text: "y"}}}); got !=
		"[conduit handover "+h.ID+" · 3 passages · cite a passage as [passage_id]]" {
		t.Errorf("stamp = %q", got)
	}
	// No ID (lineage off): no stamp block.
	if b := RenderHandoverBlocks(&Handover{Passages: h.Passages}); strings.HasPrefix(b[0], "[conduit") {
		t.Error("stamp shown with no handover ID")
	}
}

func TestHandoverIDFormatSortsByTime(t *testing.T) {
	g := newIDGen()
	base := time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC)
	var prev string
	for i := 0; i < 200; i++ {
		id := g.next(base.Add(time.Duration(i/3) * time.Millisecond))
		if !regexp.MustCompile(`^h_[0-9A-HJKMNP-TV-Z]{16}$`).MatchString(id) {
			t.Fatalf("bad id %q", id)
		}
		if prev != "" && id <= prev {
			t.Fatalf("ids out of order: %s then %s", prev, id)
		}
		prev = id
	}
}

func TestAC43_LoggedTextEqualsSentText(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	h, err := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy", Limit: 30, MaxChars: 3000})
	if err != nil {
		t.Fatal(err)
	}
	show, err := e.svc.LineageShow(context.Background(), h.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	sent := map[string]string{}
	for _, p := range h.Passages {
		sent[p.ID] = p.Text
	}
	for _, it := range show.Record.Items {
		if it.Status == StatusOmitted {
			continue
		}
		if got := show.Texts[it.TextHash]; got != sent[it.ChunkID] {
			t.Errorf("%s: logged text differs from sent text\nlogged %q\nsent   %q", it.ChunkID, tail(got, 80), tail(sent[it.ChunkID], 80))
		}
		if it.CharsSent != utf8.RuneCountInString(sent[it.ChunkID]) {
			t.Errorf("%s: chars_sent %d, text has %d", it.ChunkID, it.CharsSent, utf8.RuneCountInString(sent[it.ChunkID]))
		}
	}
}

// ---------------------------------------------------------------------------
// AC-44, AC-45: omitted and cut passages (P2-B7)
// ---------------------------------------------------------------------------

func TestAC44_AC45_OmittedAndCutPassagesLogged(t *testing.T) {
	e := newPhase1Env(t)
	h, err := e.svc.Recall(ctxFor("c"), RecallRequest{Query: "frontend backend infra", Limit: 30, MaxChars: 2500})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Omitted) == 0 {
		t.Fatal("fixture: nothing omitted; lower max_chars")
	}
	rec := lastRecord(t, e.svc)
	omitted, cut := 0, 0
	for _, it := range rec.Items {
		switch it.Status {
		case StatusOmitted:
			omitted++
			if it.DocumentID == "" || it.Path == "" || it.HitRank == 0 || it.CharsSent != 0 || it.TextHash != "" {
				t.Errorf("omitted item lacks detail: %+v", it)
			}
		case StatusCut:
			cut++
			var text string
			for _, p := range h.Passages {
				if p.ID == it.ChunkID {
					text = p.Text
				}
			}
			if it.CharsSent != utf8.RuneCountInString(text) || !strings.Contains(text, "[cut:") {
				t.Errorf("cut item chars %d vs text %d", it.CharsSent, utf8.RuneCountInString(text))
			}
		}
	}
	if omitted != len(h.Omitted) || rec.OmittedCount != omitted {
		t.Errorf("omitted: %d logged, %d in handover, count %d", omitted, len(h.Omitted), rec.OmittedCount)
	}
	if len(h.OmittedPassages) != len(h.Omitted) {
		t.Errorf("P2-B7: %d omitted passages kept for %d ids", len(h.OmittedPassages), len(h.Omitted))
	}
	_ = cut
}

// AC-45: a cut passage is logged as cut, with the characters actually sent.
// The budget is chosen by search so the fixture really produces a cut (the
// review found the test above never did).
func TestAC45_CutPassageLogged(t *testing.T) {
	e := newPhase1Env(t)
	for max := 2000; max <= 14000; max += 250 {
		h, err := e.svc.Recall(ctxFor("c"), RecallRequest{Query: "frontend backend infra", Limit: 30, MaxChars: max})
		if err != nil {
			t.Fatal(err)
		}
		var cutP *Passage
		for i := range h.Passages {
			if h.Passages[i].CutChars > 0 {
				cutP = &h.Passages[i]
			}
		}
		if cutP == nil {
			continue
		}
		rec := lastRecord(t, e.svc)
		found := false
		for _, it := range rec.Items {
			if it.ChunkID == cutP.ID {
				found = true
				if it.Status != StatusCut || it.CharsSent != utf8.RuneCountInString(cutP.Text) || !strings.Contains(it.Reason, "cut") {
					t.Errorf("cut passage logged as %+v; sent %d characters", it, utf8.RuneCountInString(cutP.Text))
				}
				if got := mustShow(t, e.svc, rec.ID).Texts[it.TextHash]; got != cutP.Text {
					t.Errorf("logged cut text differs from the sent text (marker included)")
				}
			}
		}
		if !found {
			t.Errorf("cut passage %s not logged", cutP.ID)
		}
		return
	}
	t.Fatal("fixture: no budget between 2,000 and 14,000 produced a cut passage")
}

// ---------------------------------------------------------------------------
// AC-49 and AC-43 for kb_get_document (P2-B4, P2-B6)
// ---------------------------------------------------------------------------

func TestAC49_GetDocumentLogsCutLastPassage(t *testing.T) {
	e := newPhase1Env(t)
	page, err := e.svc.DocumentText(ctxFor("c"), e.t600.DocumentID, "")
	if err != nil {
		t.Fatal(err)
	}
	if page.FirstPassageID == "" || page.LastPassageID == "" || page.PassagesShown == 0 || page.PassagesTotal < page.PassagesShown {
		t.Errorf("P2-B4: page lacks passage range: %+v", page)
	}
	show, err := e.svc.LineageShow(context.Background(), page.HandoverID, true)
	if err != nil {
		t.Fatal(err)
	}
	items := show.Record.Items
	last := items[len(items)-1]
	if last.Status != StatusCut {
		t.Errorf("last item status %s, want cut", last.Status)
	}
	if last.ChunkID != page.LastPassageID || items[0].ChunkID != page.FirstPassageID || len(items) != page.PassagesShown {
		t.Errorf("logged %d items %s..%s, page says %d %s..%s", len(items), items[0].ChunkID, last.ChunkID,
			page.PassagesShown, page.FirstPassageID, page.LastPassageID)
	}
	if items[0].Title == "" || items[0].Path == "" {
		t.Errorf("P2-B6: title/path empty on document passages: %+v", items[0])
	}
	// AC-43: the logged texts, joined by Conduit's join rule, are the body.
	var chunks []kb.Chunk
	for _, it := range items {
		chunks = append(chunks, kb.Chunk{Content: show.Texts[it.TextHash], StartChar: it.StartChar, EndChar: it.EndChar})
	}
	if joined := kb.JoinPassages(chunks); joined != page.Body {
		t.Errorf("logged texts joined (%d chars) differ from the body shown (%d chars)", utf8.RuneCountInString(joined), utf8.RuneCountInString(page.Body))
	}
	if utf8.RuneCountInString(page.Body) != DocumentPageChars {
		t.Errorf("body is %d characters", utf8.RuneCountInString(page.Body))
	}
	if last.CharsSent != utf8.RuneCountInString(show.Texts[last.TextHash]) {
		t.Error("cut item chars_sent differs from its text")
	}
	// The whole document, joined, starts with the page body.
	all, _ := e.svc.Indexer().GetChunks(context.Background(), e.t600.DocumentID)
	if !strings.HasPrefix(kb.JoinPassages(all), page.Body) {
		t.Error("page body is not the start of the document")
	}
}

func TestAC43_SmallDocumentLoggedWhole(t *testing.T) {
	e := newPhase1Env(t)
	small, _ := e.svc.Indexer().GetDocumentByPath(context.Background(), filepath.Join(e.docDir, "runbook.md"))
	page, err := e.svc.DocumentText(ctxFor("c"), small.DocumentID, "")
	if err != nil {
		t.Fatal(err)
	}
	show, _ := e.svc.LineageShow(context.Background(), page.HandoverID, true)
	var parts []string
	for _, it := range show.Record.Items {
		if it.Status != StatusSent {
			t.Errorf("small document item %s", it.Status)
		}
		parts = append(parts, show.Texts[it.TextHash])
	}
	if joinDocumentChunks(parts) != page.Body {
		t.Error("logged text of a small document differs from its body")
	}
}

// ---------------------------------------------------------------------------
// AC-51: sent text stored once per hash
// ---------------------------------------------------------------------------

func TestAC51_TextStoredOncePerHash(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	for i := 0; i < 100; i++ {
		if _, err := e.svc.Passages(ctx, PassagesRequest{DocumentID: e.t600.DocumentID, Start: 40, Count: 1}); err != nil {
			t.Fatal(err)
		}
	}
	e.svc.FlushLineage()
	var texts, items int
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handover_text`).Scan(&texts)
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handover_items`).Scan(&items)
	if texts != 1 || items != 100 {
		t.Errorf("%d text rows, %d item rows; want 1 and 100", texts, items)
	}
}

// ---------------------------------------------------------------------------
// AC-53, AC-54: the log never breaks a response; lost entries are counted
// ---------------------------------------------------------------------------

func TestAC53_FailingLogNeverFailsACall(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	want := func() string {
		h, err := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy"})
		if err != nil {
			t.Fatal(err)
		}
		return stripStamp(RenderHandover(h))
	}
	good := want()
	e.svc.FlushLineage()
	if _, err := e.svc.DB().Exec(`CREATE TRIGGER fail_lineage BEFORE INSERT ON kb_handovers BEGIN SELECT RAISE(ABORT, 'planted fault'); END`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if got := want(); got != good {
			t.Fatalf("call %d output changed under a failing log", i)
		}
	}
	e.svc.FlushLineage()
	if n := e.svc.LineageLostCount(); n != 10 {
		t.Errorf("lost count %d, want 10", n)
	}
	b, err := os.ReadFile(filepath.Join(e.cfg.DataDir, LineageLostFile))
	if err != nil || !strings.Contains(string(b), "\t1\t") {
		t.Errorf("lineage-lost.log: %v %q", err, b)
	}
	if strings.Contains(string(b), "staging") {
		t.Error("lineage-lost.log holds query text")
	}
}

func stripStamp(s string) string {
	if strings.HasPrefix(s, "[conduit handover ") {
		if i := strings.Index(s, "\n"); i >= 0 {
			return strings.TrimLeft(s[i:], "\n")
		}
		return ""
	}
	return s
}

func TestAC54_QueueFullDropsAreAGap(t *testing.T) {
	cfg := testConfig(t)
	svc, err := OpenWith(cfg, OpenOptions{lineageQueue: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	hold := make(chan struct{})
	svc.lin.testHold = hold
	ctx := ctxFor("c")
	deliver := func() {
		if _, err := svc.Deliver(ctx, &Handover{Tool: "test", NoBudget: true, Passages: []Passage{{ID: "chunk_0000000000000001", Text: "one"}}}); err != nil {
			t.Fatal(err)
		}
	}
	deliver() // taken by the writer, which waits on hold
	waitFor(t, func() bool { return len(svc.lin.q) == 0 })
	deliver() // fills the queue
	for i := 0; i < 5; i++ {
		deliver() // dropped
	}
	close(hold)
	svc.FlushLineage()
	deliver()
	recs := records(t, svc)
	if len(recs) != 3 {
		t.Fatalf("%d entries written, want 3", len(recs))
	}
	if recs[2].GapBefore != 5 || recs[0].GapBefore != 0 || recs[1].GapBefore != 0 {
		t.Errorf("gaps %d %d %d, want 0 0 5", recs[0].GapBefore, recs[1].GapBefore, recs[2].GapBefore)
	}
	rep, err := svc.LineageVerify(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.Gaps != 1 || rep.GapEntries != 5 {
		t.Errorf("verify: %+v", rep)
	}
	if svc.LineageLostCount() != 5 {
		t.Errorf("lost log counts %d", svc.LineageLostCount())
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in 5 s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// AC-57, AC-87: lineage off
// ---------------------------------------------------------------------------

func TestAC57_LineageOffWritesNothingAndShowsNoStamp(t *testing.T) {
	cfg := testConfig(t)
	cfg.Lineage.Enabled = false
	svc := openTestService(t, cfg)
	dir := t.TempDir()
	testfix.WriteFile(dir, "t.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), ""))
	ctx := context.Background()
	src, _ := svc.AddSource(ctx, kb.AddSourceRequest{Path: dir, Profile: kb.SourceProfileChat})
	svc.Sync(ctx, src.SourceID, false)
	h, err := svc.Recall(ctxFor("c"), RecallRequest{Query: "staging proxy"})
	if err != nil {
		t.Fatal(err)
	}
	if h.ID != "" || strings.Contains(RenderHandover(h), "[conduit handover") {
		t.Error("stamp shown with lineage off")
	}
	h2, _, _ := svc.SearchHits(ctxFor("c"), SearchHitsRequest{Tool: "kb_search", Query: "zzzqqqnothing"})
	if h2.ID != "" {
		t.Error("empty search stamped with lineage off")
	}
	// A fresh install with lineage off never creates the tables at all.
	if lineageTablesExist(ctx, svc.DB()) {
		t.Error("lineage tables created with lineage off")
	}
	// AC-87
	if _, err := svc.SourcesUsed(ctx, SourcesUsedRequest{ConnectionID: "c"}); err == nil || err.Error() != LineageOffMessage {
		t.Errorf("sources used with lineage off: %v", err)
	}
	if _, err := svc.CheckAnswer(ctx, CheckRequest{Answer: "The staging proxy listens on port 7443.", ConnectionID: "c"}); err == nil || err.Error() != LineageOffMessage {
		t.Errorf("check with lineage off: %v", err)
	}
	if LineageOffMessage != "Lineage is turned off on this Conduit install." {
		t.Error("lineage-off message changed")
	}
}

// ---------------------------------------------------------------------------
// AC-58 .. AC-61: the hash chain
// ---------------------------------------------------------------------------

func fiftyHandovers(t *testing.T, e *phase1Env) []HandoverRecord {
	t.Helper()
	ctx := ctxFor("c")
	for i := 0; i < 50; i++ {
		if _, err := e.svc.Passages(ctx, PassagesRequest{DocumentID: e.t600.DocumentID, Start: i, Count: 2}); err != nil {
			t.Fatal(err)
		}
	}
	return records(t, e.svc)
}

func TestAC58_VerifyCleanLog(t *testing.T) {
	e := newPhase1Env(t)
	fiftyHandovers(t, e)
	rep, err := e.svc.LineageVerify(context.Background())
	if err != nil || !rep.OK || rep.Entries != 50 || rep.Gaps != 0 {
		t.Errorf("verify: %+v %v", rep, err)
	}
}

func TestAC59_EditedItemBreaksChainAtThatEntry(t *testing.T) {
	e := newPhase1Env(t)
	recs := fiftyHandovers(t, e)
	target := recs[20]
	mustExec(t, e.svc.DB(), fmt.Sprintf(`UPDATE kb_handover_items SET chunk_id = 'chunk_ffffffffffffffff' WHERE handover_id = '%s' AND seq = 0`, target.ID))
	rep, _ := e.svc.LineageVerify(context.Background())
	if rep.OK || rep.BrokenAt != target.ID {
		t.Errorf("verify after edit: %+v, want broken at %s", rep, target.ID)
	}
}

func TestAC60_DeletedEntryBreaksChainAtTheNext(t *testing.T) {
	e := newPhase1Env(t)
	recs := fiftyHandovers(t, e)
	mustExec(t, e.svc.DB(), fmt.Sprintf(`DELETE FROM kb_handover_items WHERE handover_id = '%s'`, recs[30].ID))
	mustExec(t, e.svc.DB(), fmt.Sprintf(`DELETE FROM kb_handovers WHERE handover_id = '%s'`, recs[30].ID))
	rep, _ := e.svc.LineageVerify(context.Background())
	if rep.OK || rep.BrokenAt != recs[31].ID {
		t.Errorf("verify after delete: %+v, want broken at %s", rep, recs[31].ID)
	}
	// Deleting the newest entry is caught by the head.
	e2 := newPhase1Env(t)
	recs2 := fiftyHandovers(t, e2)
	mustExec(t, e2.svc.DB(), fmt.Sprintf(`DELETE FROM kb_handovers WHERE handover_id = '%s'`, recs2[49].ID))
	if rep, _ := e2.svc.LineageVerify(context.Background()); rep.OK {
		t.Error("deleting the newest entry went unnoticed")
	}
}

// ---------------------------------------------------------------------------
// AC-85, AC-61: retention on a test clock, verify after pruning
// ---------------------------------------------------------------------------

type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

func TestAC85_AC61_RetentionAtStartOncePerDay(t *testing.T) {
	cfg := testConfig(t)
	today := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	clock := &testClock{t: today.AddDate(0, 0, -91)}
	open := func() *Service {
		s, err := OpenWith(cfg, OpenOptions{Clock: clock.now})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	svc := open()
	ctx := ctxFor("c")
	ids := map[int]string{}
	for _, age := range []int{91, 89, 31, 29} {
		clock.t = today.AddDate(0, 0, -age)
		h, err := svc.Deliver(ctx, &Handover{Tool: "test", NoBudget: true,
			Passages: []Passage{{ID: fmt.Sprintf("chunk_%016d", age), Text: fmt.Sprintf("text sent %d days ago", age)}}})
		if err != nil {
			t.Fatal(err)
		}
		ids[age] = h.ID
	}
	svc.Close()

	clock.t = today
	svc = open() // program start: prunes
	recs := records(t, svc)
	if len(recs) != 3 || recs[0].ID != ids[89] {
		t.Fatalf("after prune: %d entries, first %v", len(recs), recs)
	}
	for age, keep := range map[int]bool{89: false, 31: false, 29: true} {
		show, err := svc.LineageShow(context.Background(), ids[age], true)
		if err != nil {
			t.Fatal(err)
		}
		h := show.Record.Items[0].TextHash
		_, kept := show.Texts[h]
		if kept != keep {
			t.Errorf("text of the %d-day entry kept=%v, want %v", age, kept, keep)
		}
		if !kept && !show.Purged[h] {
			t.Errorf("%d-day entry: purged text not reported as purged", age)
		}
	}
	// AC-61: verify passes after pruning; a purged entry still shows its hash.
	if rep, _ := svc.LineageVerify(context.Background()); !rep.OK {
		t.Errorf("verify after prune: %+v", rep)
	}
	out := RenderLineageShow(mustShow(t, svc, ids[31]))
	if !strings.Contains(out, "no longer kept") || !strings.Contains(out, "sha256:") {
		t.Errorf("show of purged text:\n%s", out)
	}
	svc.Close()

	// A second start the same day does not prune again.
	svc = open()
	defer svc.Close()
	var last string
	svc.DB().QueryRow(`SELECT last_prune FROM kb_lineage_head`).Scan(&last)
	clock.t = today.Add(time.Hour)
	before := len(records(t, svc))
	svc2 := open()
	defer svc2.Close()
	var last2 string
	svc2.DB().QueryRow(`SELECT last_prune FROM kb_lineage_head`).Scan(&last2)
	if last2 != last || len(records(t, svc2)) != before {
		t.Errorf("second start pruned again: %q -> %q", last, last2)
	}
}

func mustShow(t *testing.T, s *Service, id string) *LineageShowResult {
	t.Helper()
	r, err := s.LineageShow(context.Background(), id, true)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// ---------------------------------------------------------------------------
// AC-62, AC-63, AC-64: surviving change
// ---------------------------------------------------------------------------

func TestAC62_EditedFileKeepsSentText(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	runbook := filepath.Join(e.docDir, "runbook.md")
	doc, _ := e.svc.Indexer().GetDocumentByPath(context.Background(), runbook)
	page, err := e.svc.DocumentText(ctx, doc.DocumentID, "")
	if err != nil {
		t.Fatal(err)
	}
	old := lastRecord(t, e.svc)
	oldID := old.Items[0].ChunkID
	os.WriteFile(runbook, []byte("# Runbook\n\nEverything changed.\n"), 0o644)
	srcs, _ := e.svc.ListSources(context.Background())
	for _, s := range srcs.Sources {
		e.svc.Sync(context.Background(), s.SourceID, false)
	}
	var n int
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_chunks WHERE chunk_id = ?`, oldID).Scan(&n)
	if n != 0 {
		t.Fatal("fixture: old passage still stored")
	}
	show := mustShow(t, e.svc, page.HandoverID)
	if got := show.Texts[show.Record.Items[0].TextHash]; got != page.Body {
		t.Errorf("sent text lost after the edit: %q", got)
	}
	uses, err := e.svc.LineagePassage(context.Background(), oldID)
	if err != nil || len(uses) != 1 || uses[0].Handover.ID != page.HandoverID {
		t.Errorf("lineage passage with the old ID: %+v %v", uses, err)
	}
}

func TestAC63_GrowingChatFoundByDocument(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	last := e.t600.ChunkCount - 1
	h, err := e.svc.Passages(ctx, PassagesRequest{DocumentID: e.t600.DocumentID, Start: last, Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(e.t600Path, os.O_APPEND|os.O_WRONLY, 0)
	for _, turn := range testfix.ThreadFrom(9, 601, 610, testfix.ThreadStart.Add(1300*time.Minute)) {
		f.WriteString(testfix.ClaudeCodeLine(turn) + "\n")
	}
	f.Close()
	srcs, _ := e.svc.ListSources(context.Background())
	for _, s := range srcs.Sources {
		e.svc.Sync(context.Background(), s.SourceID, false)
	}
	uses, err := e.svc.LineagePassage(context.Background(), e.t600.DocumentID)
	if err != nil || len(uses) == 0 {
		t.Fatalf("by document: %v %v", uses, err)
	}
	found := false
	for _, u := range uses {
		if u.Handover.ID == h.ID && u.Item.TurnStart > 0 && u.Item.TurnEnd >= u.Item.TurnStart {
			found = true
		}
	}
	if !found {
		t.Errorf("handover %s with a turn range not found: %+v", h.ID, uses)
	}
}

func TestAC64_RemovingASourcePurgesItsSentText(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	if _, _, err := e.svc.SearchHits(ctx, SearchHitsRequest{Tool: "kb_search", Query: "runbook staging VPN"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy"}); err != nil {
		t.Fatal(err)
	}
	e.svc.FlushLineage()
	var docsSrc string
	srcs, _ := e.svc.ListSources(context.Background())
	for _, s := range srcs.Sources {
		if s.Path == e.docDir {
			docsSrc = s.SourceID
		}
	}
	var before, handovers int
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handover_text WHERE source_id = ?`, docsSrc).Scan(&before)
	if before == 0 {
		t.Fatal("fixture: no sent text from the docs source")
	}
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handovers`).Scan(&handovers)
	if _, err := e.svc.RemoveSource(context.Background(), docsSrc); err != nil {
		t.Fatal(err)
	}
	var after, handovers2, otherText int
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handover_text WHERE source_id = ?`, docsSrc).Scan(&after)
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handovers`).Scan(&handovers2)
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handover_text`).Scan(&otherText)
	if after != 0 || handovers2 != handovers || otherText == 0 {
		t.Errorf("after remove: %d texts of the source, %d/%d handovers, %d other texts", after, handovers2, handovers, otherText)
	}
	if rep, _ := e.svc.LineageVerify(context.Background()); !rep.OK {
		t.Errorf("verify after remove: %+v", rep)
	}
}

// ---------------------------------------------------------------------------
// AC-66, AC-79, AC-82: kb_sources_used
// ---------------------------------------------------------------------------

func TestAC66_SourcesUsedListsEveryQueryOfTheConnection(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("conn-a")
	queries := []string{"staging proxy", "refund rounding", "VPN client", "Priya", "reconcile_ledger_v3.py", "onboarding", "March"}
	for _, q := range queries {
		if _, err := e.svc.Recall(ctx, RecallRequest{Query: q}); err != nil {
			t.Fatal(err)
		}
	}
	e.svc.Passages(ctx, PassagesRequest{DocumentID: e.t600.DocumentID, FromTurn: 305, ToTurn: 315})
	e.svc.FlushLineage()
	var before int
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handovers`).Scan(&before)

	res, err := e.svc.SourcesUsed(context.Background(), SourcesUsedRequest{ConnectionID: "conn-a"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Handovers) != 8 {
		t.Fatalf("%d queries listed, want 8", len(res.Handovers))
	}
	if res.Handovers[0].Kind != KindRead || res.Handovers[7].Query != queries[0] {
		t.Errorf("not newest first: %s ... %q", res.Handovers[0].Kind, res.Handovers[7].Query)
	}
	out := RenderSourcesUsed(res)
	if !strings.Contains(out, "read: ") || !strings.Contains(out, "turns 304-317") {
		t.Errorf("read not described:\n%s", out)
	}
	if strings.Contains(out, "listens on port 7443") {
		t.Error("kb_sources_used repeats passage text")
	}
	e.svc.FlushLineage()
	var after int
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handovers`).Scan(&after)
	if after != before {
		t.Error("kb_sources_used wrote a handover")
	}
	none, err := e.svc.SourcesUsed(context.Background(), SourcesUsedRequest{ConnectionID: "conn-b"})
	if err != nil {
		t.Fatal(err)
	}
	if got := RenderSourcesUsed(none); got != NotUsedMessage || NotUsedMessage != "Conduit was not used in this session." {
		t.Errorf("empty connection: %q", got)
	}
	// Paging: 50 per page, with a marker.
	for i := 0; i < 50; i++ {
		e.svc.Recall(ctx, RecallRequest{Query: "staging"})
	}
	e.svc.FlushLineage()
	p1, _ := e.svc.SourcesUsed(context.Background(), SourcesUsedRequest{ConnectionID: "conn-a"})
	if len(p1.Handovers) != 50 || p1.NextPage == "" {
		t.Fatalf("page 1: %d, next %q", len(p1.Handovers), p1.NextPage)
	}
	p2, _ := e.svc.SourcesUsed(context.Background(), SourcesUsedRequest{ConnectionID: "conn-a", Page: p1.NextPage})
	if len(p2.Handovers) != 8 || p2.NextPage != "" {
		t.Errorf("page 2: %d, next %q", len(p2.Handovers), p2.NextPage)
	}
	// last and handover_id
	l3, _ := e.svc.SourcesUsed(context.Background(), SourcesUsedRequest{ConnectionID: "conn-a", Last: 3})
	if len(l3.Handovers) != 3 {
		t.Errorf("last 3: %d", len(l3.Handovers))
	}
	one, _ := e.svc.SourcesUsed(context.Background(), SourcesUsedRequest{ConnectionID: "conn-a", HandoverID: p1.Handovers[4].ID})
	if len(one.Handovers) != 1 || one.Handovers[0].ID != p1.Handovers[4].ID {
		t.Errorf("by handover id: %+v", one.Handovers)
	}
	if _, err := e.svc.SourcesUsed(context.Background(), SourcesUsedRequest{ConnectionID: "conn-b", HandoverID: p1.Handovers[4].ID}); err == nil || err.Error() != NotInSessionMessage {
		t.Errorf("another connection's handover: %v", err)
	}
}

func TestAC79_EmptySearchIsLoggedAndStamped(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	h, _, err := e.svc.SearchHits(ctx, SearchHitsRequest{Tool: "kb_search", Query: "zzzqqqnothingmatches"})
	if err != nil {
		t.Fatal(err)
	}
	if h.ID == "" || RenderHandoverBlocks(h)[0] != "[conduit handover "+h.ID+" · 0 passages]" {
		t.Errorf("empty search stamp: %q", RenderHandoverBlocks(h))
	}
	rec := lastRecord(t, e.svc)
	if rec.ID != h.ID || rec.Query != "zzzqqqnothingmatches" || len(rec.Items) != 0 {
		t.Errorf("empty search record: %+v", rec)
	}
	// The CLI search path (P2-B10): the query is logged, and an empty search too.
	cli := WithCaller(context.Background(), Caller{FrontEnd: FrontEndCLI, ClientName: "conduit-cli", ConnectionID: "cli-1"})
	out, err := e.svc.Search(cli, NewSearchRequest("zzzqqqnothingmatches"))
	if err != nil {
		t.Fatal(err)
	}
	rec = lastRecord(t, e.svc)
	if rec.Tool != "cli:kb search" || rec.Query != "zzzqqqnothingmatches" || rec.FrontEnd != FrontEndCLI || out["handover_id"] != rec.ID {
		t.Errorf("CLI empty search: %+v, handover_id %v", rec, out["handover_id"])
	}
	e.svc.Search(cli, NewSearchRequest("staging proxy"))
	if rec = lastRecord(t, e.svc); rec.Query != "staging proxy" || len(rec.Items) == 0 {
		t.Errorf("CLI search: %+v", rec)
	}
	res, _ := e.svc.SourcesUsed(context.Background(), SourcesUsedRequest{ConnectionID: "c"})
	if !strings.Contains(RenderSourcesUsed(res), "no passages returned") {
		t.Errorf("sources used:\n%s", RenderSourcesUsed(res))
	}
}

func TestAC82_AuditEntriesLeftOutOfSourcesAndChecks(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	e.svc.Recall(ctx, RecallRequest{Query: "staging proxy port"})
	e.svc.Recall(ctx, RecallRequest{Query: "refund rounding"})
	answer := testfix.A7True["P1-f"] + " " + testfix.A7True["P1-b"]
	r1, err := e.svc.CheckAnswer(ctx, CheckRequest{Answer: answer, ConnectionID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	res, _ := e.svc.SourcesUsed(context.Background(), SourcesUsedRequest{ConnectionID: "c"})
	if len(res.Handovers) != 2 {
		t.Errorf("sources used lists %d, want 2", len(res.Handovers))
	}
	r2, err := e.svc.CheckAnswer(ctx, CheckRequest{Answer: answer, ConnectionID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if verdicts(r1) != verdicts(r2) {
		t.Errorf("second check differs:\n%s\n%s", verdicts(r1), verdicts(r2))
	}
	recs := records(t, e.svc)
	audits := 0
	for _, r := range recs {
		if r.Kind == KindAudit {
			audits++
		}
	}
	if len(recs) != 4 || audits != 2 {
		t.Errorf("%d entries, %d audit; want 4 and 2", len(recs), audits)
	}
}

func verdicts(r *CheckReport) string {
	var parts []string
	for _, s := range r.Sentences {
		parts = append(parts, s.Verdict+"@"+s.PassageID)
	}
	return strings.Join(parts, "|")
}

// ---------------------------------------------------------------------------
// AC-67, AC-80: lineage passage
// ---------------------------------------------------------------------------

func TestAC67_PassageHandedToTwoClients(t *testing.T) {
	e := newPhase1Env(t)
	a := WithCaller(context.Background(), Caller{FrontEnd: FrontEndMCP, ClientName: "claude-code", ConnectionID: "a"})
	b := WithCaller(context.Background(), Caller{FrontEnd: FrontEndMCP, ClientName: "cursor", ConnectionID: "b"})
	h, _ := e.svc.Passages(a, PassagesRequest{DocumentID: e.t600.DocumentID, Start: 10, Count: 1})
	e.svc.Passages(b, PassagesRequest{DocumentID: e.t600.DocumentID, Start: 10, Count: 1})
	uses, err := e.svc.LineagePassage(context.Background(), h.Passages[0].ID)
	if err != nil || len(uses) != 2 {
		t.Fatalf("uses: %+v %v", uses, err)
	}
	clients := uses[0].Handover.ClientName + "," + uses[1].Handover.ClientName
	if clients != "cursor,claude-code" || uses[0].Handover.TS.IsZero() {
		t.Errorf("clients newest first = %s", clients)
	}
}

func TestAC80_MergedExcerptOneRowPerPassage(t *testing.T) {
	e := newPhase1Env(t)
	ids := []string{"chunk_00000000000000a1", "chunk_00000000000000a2", "chunk_00000000000000a3"}
	text := "three merged passages of text"
	h, err := e.svc.Deliver(ctxFor("c"), &Handover{Tool: "kb_search_with_context", Query: "q", NoBudget: true, Passages: []Passage{
		{ID: "chunk_0000000000000001", Text: "first excerpt"},
		{ID: ids[0], ChunkIDs: ids, Text: text, DocumentID: "doc_x", Title: "X", Path: "/x"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	rec := lastRecord(t, e.svc)
	if len(rec.Items) != 4 {
		t.Fatalf("%d items", len(rec.Items))
	}
	merged := rec.Items[1:]
	for i, it := range merged {
		if it.ChunkID != ids[i] || it.Block != merged[0].Block || it.TextHash != merged[0].TextHash || it.CharsSent != len(text) {
			t.Errorf("merged row %d: %+v", i, it)
		}
	}
	if rec.Items[0].Block == merged[0].Block {
		t.Error("separate excerpts share a block")
	}
	if rec.CharsSent != len("first excerpt")+len(text) {
		t.Errorf("handover chars_sent %d counts the excerpt more than once", rec.CharsSent)
	}
	for _, id := range ids {
		uses, _ := e.svc.LineagePassage(context.Background(), id)
		if len(uses) != 1 || uses[0].Handover.ID != h.ID {
			t.Errorf("lineage passage %s: %+v", id, uses)
		}
	}
}

// ---------------------------------------------------------------------------
// AC-86: lineage.log_query false
// ---------------------------------------------------------------------------

func TestAC86_QueryNotLoggedWhenOff(t *testing.T) {
	cfg := testConfig(t)
	cfg.Lineage.LogQuery = false
	svc := openTestService(t, cfg)
	h, _, err := svc.SearchHits(ctxFor("c"), SearchHitsRequest{Tool: "kb_search", Query: "secret project name"})
	if err != nil {
		t.Fatal(err)
	}
	rec := lastRecord(t, svc)
	if rec.Query != "" || rec.ID != h.ID || rec.Tool != "kb_search" {
		t.Errorf("record: %+v", rec)
	}
}

// ---------------------------------------------------------------------------
// AC-84: uninstall --keep-data removes the log, keeps the knowledge base
// ---------------------------------------------------------------------------

func TestAC84_RemoveLineageKeepsKnowledgeBase(t *testing.T) {
	e := newPhase1Env(t)
	e.svc.Recall(ctxFor("c"), RecallRequest{Query: "staging proxy"})
	e.svc.FlushLineage()
	os.WriteFile(filepath.Join(e.cfg.DataDir, LineageLostFile), []byte("x\t1\ttest\n"), 0o600)
	e.svc.Close()
	if err := RemoveLineage(e.cfg); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", e.cfg.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"kb_handovers", "kb_handover_items", "kb_handover_text", "kb_lineage_head"} {
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n)
		if n != 0 {
			t.Errorf("%s still exists", table)
		}
	}
	db.Close()
	if _, err := os.Stat(filepath.Join(e.cfg.DataDir, LineageLostFile)); !os.IsNotExist(err) {
		t.Error("lineage-lost.log still exists")
	}
	svc := openTestService(t, e.cfg)
	h, err := svc.Recall(context.Background(), RecallRequest{Query: "staging proxy"})
	if err != nil || len(h.Passages) == 0 {
		t.Errorf("search after removing the log: %v", err)
	}
	if recs := records(t, svc); len(recs) != 1 {
		t.Errorf("fresh log has %d entries", len(recs))
	}
}

// ---------------------------------------------------------------------------
// The answer check: AC-72 .. AC-75, A7 lexically
// ---------------------------------------------------------------------------

func TestAC75_FactsDifferOnWrongPort(t *testing.T) {
	cfg := testConfig(t)
	svc := openTestService(t, cfg)
	dir := t.TempDir()
	testfix.WriteFile(dir, "proxy.md", "# Proxy\n\nThe staging proxy listens on port 7443.\n")
	ctx := context.Background()
	src, _ := svc.AddSource(ctx, kb.AddSourceRequest{Path: dir})
	svc.Sync(ctx, src.SourceID, false)
	h, _, err := svc.SearchHits(ctxFor("c"), SearchHitsRequest{Tool: "kb_search", Query: "staging proxy port"})
	if err != nil || len(h.Passages) == 0 {
		t.Fatalf("search: %v", err)
	}
	rep, err := svc.CheckAnswer(ctxFor("c"), CheckRequest{Answer: "Staging uses port 8443.", ConnectionID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Sentences) != 1 || rep.Sentences[0].Verdict != VerdictFactsDiffer || rep.Sentences[0].PassageID != h.Passages[0].ID {
		t.Errorf("verdict: %+v", rep.Sentences)
	}
	ok, _ := svc.CheckAnswer(ctxFor("c"), CheckRequest{Answer: "The staging proxy listens on port 7443.", ConnectionID: "c"})
	if v := ok.Sentences[0].Verdict; v != VerdictFactsMatch && v != VerdictQuoted {
		t.Errorf("right port: %s", v)
	}
}

func TestAC72_CitationsChecked(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	h, _ := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy port decision"})
	var given string
	for _, p := range h.Passages {
		if strings.Contains(p.Text, "7443") {
			given = p.ID
			break
		}
	}
	if given == "" {
		t.Fatal("fixture: no passage with 7443")
	}
	var other string
	e.svc.DB().QueryRow(`SELECT chunk_id FROM kb_chunks WHERE chunk_id NOT IN (` + quoteIDs(h.IDs()) + `) LIMIT 1`).Scan(&other)
	answer := fmt.Sprintf("The staging proxy listens on port 7443 [%s]. The orders API returns 500 when the cart is empty [%s]. The proxy was set up by the platform team [chunk_ffffffffffffffff].", given, other)
	rep, err := e.svc.CheckAnswer(ctx, CheckRequest{Answer: answer, ConnectionID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range rep.Citations {
		got = append(got, c.Result)
	}
	want := []string{CitationSupports, CitationNotHandedOver, CitationUnknown}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("citations %v, want %v", got, want)
	}
}

func quoteIDs(ids []string) string {
	q := make([]string, len(ids))
	for i, id := range ids {
		q[i] = "'" + id + "'"
	}
	return strings.Join(q, ",")
}

func TestAC73_CheckIsDeterministicAndSaysWhenMeaningIsSkipped(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	h, _ := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy port"})
	answer := testfix.A7True["P1-f"] + " This sentence is about something else entirely, like lunch."
	r1, _ := e.svc.CheckAnswer(ctx, CheckRequest{Answer: answer, ConnectionID: "c", HandoverID: h.ID})
	r2, _ := e.svc.CheckAnswer(ctx, CheckRequest{Answer: answer, ConnectionID: "c", HandoverID: h.ID})
	if a, b := stripStamp(RenderCheckReport(r1)), stripStamp(RenderCheckReport(r2)); a != b {
		t.Errorf("two runs differ:\n%s\n---\n%s", a, b)
	}
	// This service has embed.provider none: the meaning step is skipped and
	// the report says so on its first line after the stamp.
	lines := strings.Split(stripStamp(RenderCheckReport(r1)), "\n")
	if !r1.MeaningSkipped || !strings.Contains(lines[0], "meaning check skipped") {
		t.Errorf("first line %q", lines[0])
	}
}

func TestAC74_CheckAnswerIsAnAuditHandover(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	e.svc.Recall(ctx, RecallRequest{Query: "reconcile_ledger_v3.py"})
	rep, err := e.svc.CheckAnswer(WithCaller(context.Background(), Caller{FrontEnd: FrontEndMCP, ConnectionID: "c", Tool: "kb_check_answer"}),
		CheckRequest{Answer: testfix.A7True["P1-a"] + " " + testfix.A7True["P1-c"], ConnectionID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	rec := lastRecord(t, e.svc)
	if rec.ID != rep.HandoverID || rec.Kind != KindAudit || rec.Tool != "kb_check_answer" {
		t.Errorf("audit record: %+v", rec)
	}
	for _, s := range rep.Sentences {
		if utf8.RuneCountInString(s.Quote) > 200 {
			t.Errorf("quote of %d characters", utf8.RuneCountInString(s.Quote))
		}
	}
	if !strings.HasPrefix(RenderCheckReport(rep), "[conduit handover "+rep.HandoverID) {
		t.Error("check report not stamped")
	}
}

// A7 lexically (no model): the integration test repeats this with the real
// model and through kb_search's semantic ranking (AC-69, AC-70).
func TestA7_LexicalAnswerCheck(t *testing.T) {
	e := newPhase1Env(t)
	for _, q := range testfix.Q7 {
		ctx := ctxFor("c-" + q.ID)
		h, _, err := e.svc.SearchHits(ctx, SearchHitsRequest{Tool: "kb_search", Query: q.Query})
		if err != nil {
			t.Fatal(err)
		}
		hasNeedle := false
		for _, p := range h.Passages {
			if p.TurnStart <= q.Turn && q.Turn <= p.TurnEnd {
				hasNeedle = true
			}
		}
		if !hasNeedle {
			t.Logf("%s: needle not in the lexical hits; skipped", q.ID)
			continue
		}
		good, err := e.svc.CheckAnswer(ctx, CheckRequest{Answer: testfix.A7True[q.ID], ConnectionID: "c-" + q.ID, HandoverID: h.ID})
		if err != nil {
			t.Fatal(err)
		}
		if v := good.Sentences[0].Verdict; v != VerdictQuoted && v != VerdictFactsMatch {
			t.Errorf("%s A7-true: %s (%s)", q.ID, v, testfix.A7True[q.ID])
		}
		bad, _ := e.svc.CheckAnswer(ctx, CheckRequest{Answer: testfix.A7False[q.ID], ConnectionID: "c-" + q.ID, HandoverID: h.ID})
		if v := bad.Sentences[0].Verdict; v != VerdictFactsDiffer && v != VerdictNotFound {
			t.Errorf("%s A7-false: %s (%s)", q.ID, v, testfix.A7False[q.ID])
		}
	}
}

func TestSplitSentencesAndCitations(t *testing.T) {
	ss := splitAnswer("Here is what I found.\n\n- The bug is in reconcile_ledger_v3.py [chunk_0123456789abcdef].\n- Version 1.2.3 ships in March. It is owned by Priya!\nOk.")
	var texts []string
	for _, s := range ss {
		texts = append(texts, s.Text)
	}
	want := []string{"The bug is in reconcile_ledger_v3.py.", "Version 1.2.3 ships in March.", "It is owned by Priya!"}
	if strings.Join(texts, "|") != strings.Join(want, "|") {
		t.Errorf("sentences %q", texts)
	}
	if len(ss[0].Citations) != 1 || ss[0].Citations[0] != "chunk_0123456789abcdef" {
		t.Errorf("citations %v", ss[0].Citations)
	}
	f := factWords("Version 1.2.3 of services/billing/x.go ships on 2026-03-01 with reconcile_ledger and AuthProvider, says Priya.")
	kinds := map[string]string{}
	for _, w := range f {
		kinds[w.Text] = w.Kind
	}
	for text, kind := range map[string]string{"1.2.3": factNumber, "services/billing/x.go": factPath, "2026-03-01": factDate, "reconcile_ledger": factCode, "AuthProvider": factCode, "Priya": factName} {
		if kinds[text] != kind {
			t.Errorf("fact %q kind %q, want %q (all: %v)", text, kinds[text], kind, kinds)
		}
	}
	if _, ok := kinds["Version"]; ok {
		t.Error("sentence-start word taken as a name")
	}
}

// ---------------------------------------------------------------------------
// AC-76, AC-77: the Claude Code session report
// ---------------------------------------------------------------------------

func TestAC76_AC77_SessionReport(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("cc")
	h1, _, _ := e.svc.SearchHits(ctx, SearchHitsRequest{Tool: "kb_search", Query: "which file has the refund rounding bug"})
	h2, _ := e.svc.Recall(ctx, RecallRequest{Query: "who owns the staging proxy"})
	h3, _ := e.svc.Recall(ctx, RecallRequest{Query: "what did we decide about the staging proxy port"})
	e.svc.FlushLineage()
	long := strings.Repeat("Some background on how we handle infrastructure decisions and reviews. ", 16) + testfix.A7True["P1-f"]
	if utf8.RuneCountInString(long) <= 1000 {
		t.Fatal("fixture: long reply too short")
	}
	unknown := "h_0000000000ZZZZZZ"
	session := testfix.ClaudeCodeSession([]testfix.CCTurn{
		{User: "which file has the refund rounding bug?", Calls: []testfix.CCToolCall{{Tool: "mcp__conduit-kb__kb_search", Input: map[string]any{"query": "refund rounding bug"}, Result: RenderHandoverBlocks(h1)}},
			Reply: testfix.A7True["P1-b"]},
		{User: "who owns the staging proxy?", Calls: []testfix.CCToolCall{{Tool: "mcp__conduit-kb__kb_recall", Input: map[string]any{"query": "staging proxy owner"}, Result: RenderHandoverBlocks(h2)}},
			Reply: testfix.A7False["P1-e"]},
		{User: "and the port?", Calls: []testfix.CCToolCall{{Tool: "mcp__conduit-kb__kb_recall", Input: map[string]any{"query": "staging proxy port"}, Result: RenderHandoverBlocks(h3)}},
			ToolReply: long},
		{User: "thanks. unrelated: what is a good name for a cat?", Reply: "Many people like the name Biscuit for a friendly cat."},
		{User: "check this file", Calls: []testfix.CCToolCall{
			{Tool: "Bash", Input: map[string]any{"command": "cat notes.txt"}, Result: []string{"line one\n[conduit handover h_01JF3K9Q2ZB7M4XA · 3 passages · cite a passage as [passage_id]]\nline three"}},
			{Tool: "mcp__conduit-kb__kb_search", Input: map[string]any{"query": "x"}, Result: []string{"[conduit handover " + unknown + " · 2 passages · cite a passage as [passage_id]]", "stale"}},
		}, Reply: "The file has three lines and nothing about the staging proxy at all."},
	})
	path, _ := testfix.WriteFile(t.TempDir(), "session.jsonl", session)
	rep, err := e.svc.SessionReport(ctxFor("cli"), path)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Turns) != 5 {
		t.Fatalf("%d turns, want 5", len(rep.Turns))
	}
	want := [][]string{{h1.ID}, {h2.ID}, {h3.ID}, nil, nil}
	for i, turn := range rep.Turns {
		if strings.Join(turn.Handovers, ",") != strings.Join(want[i], ",") {
			t.Errorf("turn %d handovers %v, want %v", i+1, turn.Handovers, want[i])
		}
	}
	if v := rep.Turns[0].Check.Sentences[0].Verdict; v != VerdictFactsMatch && v != VerdictQuoted {
		t.Errorf("turn 1 true answer: %s", v)
	}
	if v := rep.Turns[1].Check.Sentences[0].Verdict; v != VerdictFactsDiffer && v != VerdictNotFound {
		t.Errorf("turn 2 false answer: %s", v)
	}
	// AC-77: the whole tool-sent reply is checked, not its first 1,000 characters.
	t3 := rep.Turns[2].Check
	lastS := t3.Sentences[len(t3.Sentences)-1]
	if lastS.Text != testfix.A7True["P1-f"] || (lastS.Verdict != VerdictFactsMatch && lastS.Verdict != VerdictQuoted) {
		t.Errorf("turn 3 last sentence: %+v", lastS)
	}
	if rep.Turns[3].ConduitUsed || rep.Turns[3].Check != nil {
		t.Error("turn 4 has no Conduit call but was checked")
	}
	if len(rep.Turns[4].Unknown) != 1 || rep.Turns[4].Unknown[0] != unknown || len(rep.UnknownStamps) != 1 {
		t.Errorf("unknown stamp not flagged: %+v", rep.Turns[4])
	}
	out := RenderSessionReport(rep)
	if !strings.Contains(out, "Conduit not used") || !strings.Contains(out, unknown) {
		t.Errorf("report:\n%s", out)
	}
}

// TestStampOnlyAsFirstLine: a stamp-like line inside passage text is not a stamp.
func TestStampOnlyAsFirstLine(t *testing.T) {
	if id, _, ok := ParseStamp("[conduit handover h_01JF3K9Q2ZB7M4XA · 6 passages · cite a passage as [passage_id]]\nmore"); !ok || id != "h_01JF3K9Q2ZB7M4XA" {
		t.Error("stamp at the top not read")
	}
	if _, _, ok := ParseStamp("intro\n[conduit handover h_01JF3K9Q2ZB7M4XA · 6 passages]"); ok {
		t.Error("stamp in the middle read")
	}
}

// guard against an unused import when tests are trimmed
var _ = config.DefaultConfig
