package kb

// Phase 1 acceptance tests for "finding the detail" at the kb layer:
// AC-16 (best-first ranking), AC-17 (no hidden cut-offs), AC-18 (details at the
// end of a passage), AC-20 (filters) and AC-22 (excerpt merging).

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/simpleflo/conduit/internal/testfix"
)

// AC-16: the prompt-ready processor orders documents best first, and a
// document's score is its best passage's score (B1, B2).
func TestAC16_ProcessorBestFirst(t *testing.T) {
	hits := []SearchHit{
		{DocumentID: "c", ChunkID: "c1", Score: 0.01, Snippet: "c one"},
		{DocumentID: "a", ChunkID: "a1", Score: 0.03, Snippet: "a one"},
		{DocumentID: "b", ChunkID: "b1", Score: 0.02, Snippet: "b one"},
		{DocumentID: "b", ChunkID: "b2", Score: 0.001, Snippet: "b two", ChunkIndex: 5},
	}
	got := NewResultProcessor().ProcessResults(hits)
	if len(got) != 3 {
		t.Fatalf("got %d documents", len(got))
	}
	order := []string{got[0].DocumentID, got[1].DocumentID, got[2].DocumentID}
	if strings.Join(order, ",") != "a,b,c" {
		t.Errorf("order = %v, want a,b,c", order)
	}
	if got[1].Score != 0.02 {
		t.Errorf("document b score = %v, want its best passage 0.02 (not the average)", got[1].Score)
	}
}

// AC-16 for raw BM25 input (negative, more negative is better): the processor
// must still put the best document first.
func TestAC16_ProcessorBestFirstBM25(t *testing.T) {
	hits := []SearchHit{
		{DocumentID: "c", ChunkID: "c1", Score: -1.0, Snippet: "c"},
		{DocumentID: "a", ChunkID: "a1", Score: -9.0, Snippet: "a"},
		{DocumentID: "b", ChunkID: "b1", Score: -5.0, Snippet: "b"},
	}
	got := NewResultProcessor().ProcessResults(hits)
	if got[0].DocumentID != "a" || got[2].DocumentID != "c" {
		t.Errorf("BM25 order = %s,%s,%s, want a,b,c", got[0].DocumentID, got[1].DocumentID, got[2].DocumentID)
	}
}

// AC-22: neighbouring passages are joined with no repeated text; a distant
// passage is a separate excerpt; each excerpt shows its own position.
func TestAC22_MergeOnlyNeighbours(t *testing.T) {
	p100 := "[100] user · x\nalpha beta gamma"
	p101 := "[101] assistant · x\ndelta epsilon"
	p228 := "[228] user · x\nfar away text"
	hits := []SearchHit{
		{DocumentID: "d", ChunkID: "k228", ChunkIndex: 228, Score: 0.05, Snippet: p228, Kind: DocumentKindConversation},
		{DocumentID: "d", ChunkID: "k100", ChunkIndex: 100, Score: 0.04, Snippet: p100, Kind: DocumentKindConversation},
		{DocumentID: "d", ChunkID: "k101", ChunkIndex: 101, Score: 0.03, Snippet: p101, Kind: DocumentKindConversation},
	}
	got := NewResultProcessor().ProcessResults(hits)
	if len(got) != 1 {
		t.Fatalf("got %d documents", len(got))
	}
	ex := got[0].Excerpts
	if len(ex) != 2 {
		t.Fatalf("excerpts = %d, want 2: %+v", len(ex), ex)
	}
	if ex[0].Start != 100 || ex[0].End != 101 || ex[1].Start != 228 || ex[1].End != 228 {
		t.Errorf("excerpt positions = %d-%d, %d-%d", ex[0].Start, ex[0].End, ex[1].Start, ex[1].End)
	}
	if ex[0].Text != p100+"\n\n"+p101 {
		t.Errorf("merged excerpt = %q", ex[0].Text)
	}
	if strings.Count(got[0].Content, "alpha beta gamma") != 1 {
		t.Error("merged content repeats text")
	}
	if len(ex[0].ChunkIDs) != 2 || ex[0].ChunkIDs[0] != "k100" {
		t.Errorf("excerpt chunk ids = %v", ex[0].ChunkIDs)
	}
}

// B5: chat text is never run through the boilerplate filter.
func TestB5_BoilerplateFilterNeverTouchesChats(t *testing.T) {
	text := "[12] user · x\n8443\n\n42"
	hits := []SearchHit{{DocumentID: "d", ChunkID: "k", ChunkIndex: 3, Score: 0.1, Snippet: text, Kind: DocumentKindConversation}}
	got := NewResultProcessor().ProcessResults(hits)
	if !strings.Contains(got[0].Content, "8443") || !strings.Contains(got[0].Content, "42") {
		t.Errorf("chat text was filtered: %q", got[0].Content)
	}
	// And a non-PDF document keeps a line holding only a number too.
	hits[0].Kind = DocumentKindDocument
	hits[0].MimeType = "text/markdown"
	got = NewResultProcessor().ProcessResults(hits)
	if !strings.Contains(got[0].Content, "8443") {
		t.Errorf("markdown text was filtered: %q", got[0].Content)
	}
}

// chatSearchEnv indexes T600 and the small docs, lexical-only.
func chatSearchEnv(t *testing.T, turns []testfix.Turn) (*chatEnv, string) {
	t.Helper()
	env := newChatEnv(t, false)
	chatDir, docDir := t.TempDir(), t.TempDir()
	path, _ := testfix.WriteFile(chatDir, "team-thread.jsonl", testfix.ClaudeCodeJSONL(turns, "Team thread"))
	for name, body := range testfix.SmallDocs {
		testfix.WriteFile(docDir, name, body)
	}
	env.sync(t, env.addSource(t, chatDir, SourceProfileChat))
	env.sync(t, env.addSource(t, docDir, ""))
	return env, path
}

// AC-17: a search hit equals the stored passage exactly (B3, B4).
func TestAC17_HitsAreWholePassages(t *testing.T) {
	env, _ := chatSearchEnv(t, testfix.Thread(600))
	s := NewSearcher(env.db)
	h := NewHybridSearcher(s, nil)
	ctx := context.Background()
	for _, q := range []string{"staging proxy", "refund rounding", "Priya", "partition events"} {
		lex, err := s.Search(ctx, q, SearchOptions{Limit: 10, Highlight: true})
		if err != nil {
			t.Fatal(err)
		}
		hy, err := h.SearchWithFallback(ctx, q, HybridSearchOptions{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, hit := range append(lex.Results, hy.Results...) {
			var stored string
			env.db.QueryRow(`SELECT content FROM kb_chunks WHERE chunk_id = ?`, hit.ChunkID).Scan(&stored)
			if hit.Snippet != stored {
				t.Errorf("query %q: hit %s snippet differs from stored passage (%d vs %d chars)", q, hit.ChunkID, len(hit.Snippet), len(stored))
			}
		}
	}
}

// AC-18: 50 unique tokens planted in T600, 10 in the last 100 characters of a
// passage, are all returned by lexical search.
func TestAC18_PlantedTokensAllFound(t *testing.T) {
	turns := testfix.Thread(600)
	r := rand.New(rand.NewSource(42))
	tokens := make([]string, 50)
	for i := range tokens {
		tokens[i] = fmt.Sprintf("zqx%02dtoken%c%c", i, 'a'+r.Intn(26), 'a'+r.Intn(26))
		ti := 1 + r.Intn(598)
		if ti == testfix.FileTurn-1 || ti == testfix.DecisionTurn-1 {
			ti++
		}
		if i < 10 {
			// End of the turn text = end of a passage for the last turn of
			// that passage; planted at the very end it is in the last 100
			// characters whichever passage the turn lands in.
			turns[ti].Text = turns[ti].Text + " " + tokens[i]
		} else {
			words := strings.Fields(turns[ti].Text)
			pos := r.Intn(len(words))
			words = append(words[:pos], append([]string{tokens[i]}, words[pos:]...)...)
			turns[ti].Text = strings.Join(words, " ")
		}
	}
	env, path := chatSearchEnv(t, turns)
	doc := env.docByPath(t, path)

	// At least 10 tokens really are in the last 100 characters of a passage.
	tail := 0
	for _, c := range env.chunks(t, doc.DocumentID) {
		end := c.Content
		if len(end) > 100 {
			end = end[len(end)-100:]
		}
		for _, tok := range tokens {
			if strings.Contains(end, tok) {
				tail++
			}
		}
	}
	if tail < 10 {
		t.Fatalf("only %d tokens sit in a passage tail; fixture is wrong", tail)
	}

	s := NewSearcher(env.db)
	found := 0
	for _, tok := range tokens {
		res, err := s.Search(context.Background(), tok, SearchOptions{Limit: 5, Highlight: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range res.Results {
			if strings.Contains(h.Snippet, tok) {
				found++
				break
			}
		}
	}
	if found != 50 {
		t.Errorf("found %d of 50 planted tokens in returned text", found)
	}
}

// AC-20: filters by conversation, by thread and by date range.
func TestAC20_ConversationFilters(t *testing.T) {
	env := newChatEnv(t, false)
	dirA, dirDocs := t.TempDir(), t.TempDir()
	t600 := testfix.Thread(600)
	pathA, _ := testfix.WriteFile(dirA, "a.jsonl", testfix.ClaudeCodeJSONL(t600, ""))
	second := testfix.ThreadFrom(5, 1, 80, time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	pathB, _ := testfix.WriteFile(dirA, "b.jsonl", testfix.ClaudeCodeJSONL(second, ""))
	for name, body := range testfix.SmallDocs {
		testfix.WriteFile(dirDocs, name, body)
	}
	env.sync(t, env.addSource(t, dirA, SourceProfileChat))
	env.sync(t, env.addSource(t, dirDocs, ""))
	docA, docB := env.docByPath(t, pathA), env.docByPath(t, pathB)

	h := NewHybridSearcher(NewSearcher(env.db), nil)
	ctx := context.Background()

	// Kind filter: no normal documents.
	res, _ := h.SearchWithFallback(ctx, "staging proxy", HybridSearchOptions{Limit: 30, Filter: SearchFilter{Kind: DocumentKindConversation}})
	if len(res.Results) == 0 {
		t.Fatal("no conversation hits")
	}
	for _, hit := range res.Results {
		if hit.DocumentID != docA.DocumentID && hit.DocumentID != docB.DocumentID {
			t.Errorf("kind filter let through %s", hit.Path)
		}
	}

	// Thread filter.
	res, _ = h.SearchWithFallback(ctx, "frontend", HybridSearchOptions{Limit: 30, Filter: SearchFilter{Kind: DocumentKindConversation, DocumentIDs: []string{docB.DocumentID}}})
	if len(res.Results) == 0 {
		t.Fatal("no hits in thread B")
	}
	for _, hit := range res.Results {
		if hit.DocumentID != docB.DocumentID {
			t.Errorf("thread filter let through %s", hit.DocumentID)
		}
	}

	// Date filter: only thread B is in December.
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	res, _ = h.SearchWithFallback(ctx, "frontend", HybridSearchOptions{Limit: 30, Filter: SearchFilter{Kind: DocumentKindConversation, Since: since}})
	if len(res.Results) == 0 {
		t.Fatal("no hits since December")
	}
	for _, hit := range res.Results {
		if hit.DocumentID != docB.DocumentID {
			t.Errorf("date filter let through %s (%v..%v)", hit.DocumentID, hit.TsStart, hit.TsEnd)
		}
	}
	until := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC) // first 30 turns of T600
	res, _ = h.SearchWithFallback(ctx, "frontend", HybridSearchOptions{Limit: 30, Filter: SearchFilter{Kind: DocumentKindConversation, Until: until}})
	for _, hit := range res.Results {
		if hit.DocumentID != docA.DocumentID || hit.TurnStart > 31 {
			t.Errorf("until filter let through %s turns %d-%d", hit.DocumentID, hit.TurnStart, hit.TurnEnd)
		}
	}
}

// Hits carry their position and time (the inputs to AC-19's format).
func TestHitsCarryPosition(t *testing.T) {
	env, path := chatSearchEnv(t, testfix.Thread(600))
	doc := env.docByPath(t, path)
	res, err := NewSearcher(env.db).Search(context.Background(), "reconcile_ledger_v3.py", SearchOptions{Limit: 3, Highlight: true})
	if err != nil || len(res.Results) == 0 {
		t.Fatalf("search: %v", err)
	}
	hit := res.Results[0]
	if hit.DocumentID != doc.DocumentID {
		t.Fatalf("top hit is %s", hit.Path)
	}
	if hit.TurnStart > testfix.FileTurn || hit.TurnEnd < testfix.FileTurn {
		t.Errorf("hit turns %d-%d do not include %d", hit.TurnStart, hit.TurnEnd, testfix.FileTurn)
	}
	if hit.Kind != DocumentKindConversation || hit.TsStart.IsZero() || hit.ChunkTotal != doc.ChunkCount {
		t.Errorf("hit metadata: kind=%q ts=%v total=%d", hit.Kind, hit.TsStart, hit.ChunkTotal)
	}
}
