package kb

// Regression tests for the findings of the phase 1 iteration-1 review.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/simpleflo/conduit/internal/store"
)

type blockingEmbedder struct {
	countingEmbedder
	gate    chan struct{}
	entered chan struct{}
	once    bool
}

func (b *blockingEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if !b.once {
		b.once = true
		close(b.entered)
		<-b.gate
	}
	return b.countingEmbedder.EmbedBatch(ctx, texts)
}

func reviewTurns(n int, tag string) *Conversation {
	conv := &Conversation{}
	for i := 1; i <= n; i++ {
		text := strings.Repeat("t", 600) + itoa(i)
		if i == n {
			text += tag
		}
		conv.Turns = append(conv.Turns, ChatTurn{Index: i, Role: []string{"user", "assistant"}[i%2], Text: text})
	}
	return conv
}

// Finding 1: two indexers on one document at once never store a passage
// twice (an MCP sync on use next to a CLI sync).
func TestReview_ConcurrentIndexersNoDuplicates(t *testing.T) {
	env := newChatEnv(t, false)
	src := env.addSource(t, t.TempDir(), SourceProfileChat)
	ctx := context.Background()
	be := &blockingEmbedder{countingEmbedder: countingEmbedder{dim: 8}, gate: make(chan struct{}), entered: make(chan struct{})}
	vi, err := NewSQLiteVectorIndex(env.db, VectorIndexConfig{Dimension: 8})
	if err != nil {
		t.Fatal(err)
	}
	a := NewIndexer(env.db)
	a.SetSemanticSearcher(NewSemanticSearcherWith(env.db, be, vi))
	b := NewIndexer(env.db)
	doc := func() *Document {
		return &Document{DocumentID: "doc_c", SourceID: src.SourceID, Path: "/c.jsonl", Title: "c", Kind: DocumentKindConversation, ModifiedAt: time.Now()}
	}
	if err := b.IndexWith(ctx, doc(), PackTurns("doc_c", reviewTurns(2, ""), 1000), false); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	v3 := PackTurns("doc_c", reviewTurns(3, "partial"), 1000)
	go func() { done <- a.IndexWith(ctx, doc(), v3, false) }()
	<-be.entered
	if err := b.IndexWith(ctx, doc(), PackTurns("doc_c", reviewTurns(5, ""), 1000), false); err != nil {
		t.Fatal(err)
	}
	close(be.gate)
	if err := <-done; err != nil {
		t.Fatalf("second indexer failed: %v", err)
	}
	var n, distinct, cc int
	env.db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT chunk_index) FROM kb_chunks WHERE document_id='doc_c'`).Scan(&n, &distinct)
	env.db.QueryRow(`SELECT chunk_count FROM kb_documents WHERE document_id='doc_c'`).Scan(&cc)
	if n != distinct || n != cc {
		t.Errorf("rows=%d distinct positions=%d chunk_count=%d: a passage was stored twice", n, distinct, cc)
	}
	// The last writer wins, whole: the stored passages are exactly v3.
	stored, _ := NewIndexer(env.db).GetChunks(ctx, "doc_c")
	if JoinPassages(stored) != RenderTranscript(reviewTurns(3, "partial")) {
		t.Error("stored passages are a mix of two versions")
	}
	var fts int
	env.db.QueryRow(`SELECT COUNT(*) FROM kb_fts WHERE document_id='doc_c'`).Scan(&fts)
	if fts != n {
		t.Errorf("fts rows = %d, passages = %d", fts, n)
	}
}

// Finding 2: changing what is kept of tool results re-indexes chats.
func TestReview_ToolResultsChangeReindexes(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	p := filepath.Join(dir, "s.jsonl")
	os.WriteFile(p, []byte(toolTurnJSONL(5000)), 0o644)
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)
	opts := DefaultChatReadOptions()
	opts.ToolResults = ToolResultsFull
	env.sm.SetChatOptions(opts)
	res := env.sync(t, src)
	all := JoinPassages(env.chunks(t, env.docByPath(t, p).DocumentID))
	if res.Updated != 1 || !strings.Contains(all, strings.Repeat("0123456789", 500)) {
		t.Errorf("after switching to full: updated=%d, full text stored=%v", res.Updated, strings.Contains(all, strings.Repeat("0123456789", 500)))
	}
	// And unchanged settings skip the read again.
	if res := env.sync(t, src); res.FilesRead != 0 {
		t.Errorf("unchanged sync read %d files", res.FilesRead)
	}
}

// Finding 3: Markdown in a chat source never loses text.
func TestReview_MarkdownNeverLosesText(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	chat := filepath.Join(dir, "c.md")
	os.WriteFile(chat, []byte("# Notes\n\nPreamble with detail ZEBRA42 here.\n\nUser: hello there\n\nAssistant: hi back\n\nUser: more\n\nAssistant: ok\n"), 0o644)
	note := filepath.Join(dir, "n.md")
	os.WriteFile(note, []byte("# Prompting tips\n\nAn example exchange KANGAROO7:\n\nUser: summarise this\n\nAssistant: here is a summary\n\nThat is all.\n"), 0o644)
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)
	for _, tc := range []struct{ path, token string }{{chat, "ZEBRA42"}, {note, "KANGAROO7"}} {
		doc := env.docByPath(t, tc.path)
		var all string
		for _, c := range env.chunks(t, doc.DocumentID) {
			all += c.Content
		}
		if !strings.Contains(all, tc.token) {
			t.Errorf("%s (kind %s) lost %s", filepath.Base(tc.path), doc.Kind, tc.token)
		}
	}
	if env.docByPath(t, note).Kind != DocumentKindDocument {
		t.Error("a note quoting one example exchange became a conversation")
	}
}

// Finding 5: editing an early turn keeps every stored offset right.
func TestReview_EditEarlyTurnKeepsOffsets(t *testing.T) {
	env := newChatEnv(t, false)
	src := env.addSource(t, t.TempDir(), SourceProfileChat)
	idx := NewIndexer(env.db)
	ctx := context.Background()
	for _, first := range []string{"hi there, a longer first turn", "hi there, a longer first turn!!"} {
		conv := &Conversation{Turns: []ChatTurn{
			{Index: 1, Role: "user", Text: first},
			{Index: 2, Role: "assistant", Text: strings.Repeat("word ", 700)},
		}}
		want := PackTurns("doc_x", conv, 1000)
		doc := &Document{DocumentID: "doc_x", SourceID: src.SourceID, Path: "/x.md", Title: "x", Kind: DocumentKindConversation, ModifiedAt: time.Now()}
		if err := idx.IndexWith(ctx, doc, want, false); err != nil {
			t.Fatal(err)
		}
		stored, _ := idx.GetChunks(ctx, "doc_x")
		for i, c := range stored {
			if c.StartChar != want[i].StartChar || c.EndChar != want[i].EndChar {
				t.Errorf("passage %d offsets %d-%d, want %d-%d", i, c.StartChar, c.EndChar, want[i].StartChar, want[i].EndChar)
			}
		}
		if JoinPassages(stored) != RenderTranscript(conv) {
			t.Error("stored passages no longer rebuild the transcript")
		}
	}
}

// A long multi-byte turn splits and rebuilds exactly.
func TestReview_MultiByteSplit(t *testing.T) {
	conv := &Conversation{Turns: []ChatTurn{{Index: 1, Role: "user", Text: strings.Repeat("ä", 1500) + " " + strings.Repeat("日本", 900)}}}
	ch := PackTurns("d", conv, 1000)
	if JoinPassages(ch) != RenderTranscript(conv) {
		t.Error("multi-byte split does not rebuild")
	}
	for _, c := range ch {
		if len([]rune(c.Content)) > 1000 {
			t.Errorf("part of %d characters", len([]rune(c.Content)))
		}
	}
}

// Claude Code: the model-written compaction summary is not a user turn.
func TestReview_CompactSummaryNotATurn(t *testing.T) {
	lines := `{"type":"user","isCompactSummary":true,"timestamp":"2026-11-03T09:00:00Z","message":{"role":"user","content":"This session is being continued from a previous conversation. Summary: ..."}}` + "\n" +
		`{"type":"user","timestamp":"2026-11-03T09:00:01Z","message":{"role":"user","content":"carry on"}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-11-03T09:00:05Z","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"On it."}]}}` + "\n"
	conv, err := ReadChatFile("s.jsonl", []byte(lines), DefaultChatReadOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(conv.Turns) != 2 || strings.Contains(RenderTranscript(conv), "being continued") {
		t.Errorf("compaction summary stored as a turn: %+v", conv.Turns)
	}
}

// A file that used to read as a chat and no longer does is removed.
func TestReview_ChatThatStopsBeingAChatIsRemoved(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	p := writeT600(t, dir)
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)
	os.WriteFile(p, []byte(`{"cpu":1}`+"\n"), 0o644)
	future := time.Now().Add(3 * time.Second)
	os.Chtimes(p, future, future)
	res := env.sync(t, src)
	if res.Deleted != 1 {
		t.Errorf("deleted = %d, want 1", res.Deleted)
	}
	if _, err := NewIndexer(env.db).GetDocumentByPath(context.Background(), p); err == nil {
		t.Error("stale conversation kept")
	}
}

// Two connections (two processes) index one document at once, 40 times each,
// with vectors. Removing _txlock=immediate from the store makes this fail.
func TestReview_CrossConnectionIndexing(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "x.db")
	st1, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st1.Close()
	st2, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	src, err := NewSourceManager(st1.DB()).Add(context.Background(), AddSourceRequest{Path: t.TempDir(), Name: "s", Profile: SourceProfileChat})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for w, db := range []*sql.DB{st1.DB(), st2.DB()} {
		wg.Add(1)
		go func(w int, db *sql.DB) {
			defer wg.Done()
			vi, _ := NewSQLiteVectorIndex(db, VectorIndexConfig{Dimension: 8})
			idx := NewIndexer(db)
			idx.SetSemanticSearcher(NewSemanticSearcherWith(db, &countingEmbedder{dim: 8}, vi))
			for i := 0; i < 40; i++ {
				n := 2 + (i*3+w)%9
				doc := &Document{DocumentID: "doc_c", SourceID: src.SourceID, Path: "/c.jsonl", Title: "c", Kind: DocumentKindConversation, ModifiedAt: time.Now()}
				if err := idx.IndexWith(ctx, doc, PackTurns("doc_c", reviewTurns(n, fmt.Sprint(w)), 1000), false); err != nil {
					errs <- err
				}
			}
		}(w, db)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Errorf("index error: %v", e)
	}
	var n, distinct, cc, fts, vec int
	st1.DB().QueryRow(`SELECT COUNT(*), COUNT(DISTINCT chunk_index) FROM kb_chunks WHERE document_id='doc_c'`).Scan(&n, &distinct)
	st1.DB().QueryRow(`SELECT chunk_count FROM kb_documents WHERE document_id='doc_c'`).Scan(&cc)
	st1.DB().QueryRow(`SELECT COUNT(*) FROM kb_fts WHERE document_id='doc_c'`).Scan(&fts)
	st1.DB().QueryRow(`SELECT COUNT(*) FROM kb_vectors WHERE document_id='doc_c'`).Scan(&vec)
	if n != distinct || n != cc || fts != n || vec != n {
		t.Errorf("rows=%d distinct=%d chunk_count=%d fts=%d vectors=%d", n, distinct, cc, fts, vec)
	}
}

// A guide that quotes a transcript inside a code fence is a document.
func TestReview_FencedExampleIsNotAChat(t *testing.T) {
	md := "# How to prompt\n\nExample:\n\n```\nUser: a\nAssistant: b\nUser: c\nAssistant: d\n```\n\nThat is all.\n"
	if _, err := ReadChatFile("g.md", []byte(md), DefaultChatReadOptions()); err == nil {
		t.Error("a fenced example transcript was read as a conversation")
	}
}
