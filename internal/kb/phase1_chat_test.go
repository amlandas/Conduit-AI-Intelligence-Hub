package kb

// Phase 1 acceptance tests at the kb layer: reading chats in (AC-01..AC-07),
// passages keep every detail (AC-08..AC-12), staying fresh (AC-30, AC-31) and
// the knowledge-graph fence (AC-35).
//
// Every test here is hermetic: no embedding model, no network. Where an
// embedder is needed, countingEmbedder stands in for it.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/simpleflo/conduit/internal/testfix"
)

// countingEmbedder embeds deterministically and records every text it was
// asked to embed, so a test can prove which passages were (re-)embedded.
type countingEmbedder struct {
	dim   int
	mu    sync.Mutex
	texts []string
}

func (c *countingEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	return hashVector(c.dim, text), nil
}

func (c *countingEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	c.mu.Lock()
	c.texts = append(c.texts, texts...)
	c.mu.Unlock()
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = hashVector(c.dim, t)
	}
	return out, nil
}

func (c *countingEmbedder) Dimension() int                        { return c.dim }
func (c *countingEmbedder) Model() string                         { return "counting-embedder" }
func (c *countingEmbedder) HealthCheck(ctx context.Context) error { return nil }

func (c *countingEmbedder) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.texts)
}

func (c *countingEmbedder) reset() {
	c.mu.Lock()
	c.texts = nil
	c.mu.Unlock()
}

// hashVector derives a stable unit-ish vector from text.
func hashVector(dim int, text string) []float32 {
	v := make([]float32, dim)
	h := sha256.Sum256([]byte(text))
	for i := 0; i < dim; i++ {
		b := h[(i*4)%32 : (i*4)%32+4]
		v[i] = float32(binary.LittleEndian.Uint32(b)%1000)/1000 + 0.001
	}
	var n float64
	for _, x := range v {
		n += float64(x * x)
	}
	n = math.Sqrt(n)
	for i := range v {
		v[i] = float32(float64(v[i]) / n)
	}
	return v
}

// chatEnv is a database plus a source manager, optionally with vectors.
type chatEnv struct {
	db       *sql.DB
	sm       *SourceManager
	embedder *countingEmbedder
}

func newChatEnv(t *testing.T, withVectors bool) *chatEnv {
	t.Helper()
	db := newTestDB(t)
	env := &chatEnv{db: db, sm: NewSourceManager(db)}
	if withVectors {
		env.embedder = &countingEmbedder{dim: 8}
		vi, err := NewSQLiteVectorIndex(db, VectorIndexConfig{Dimension: 8})
		if err != nil {
			t.Fatalf("vector index: %v", err)
		}
		env.sm.SetSemanticSearcher(NewSemanticSearcherWith(db, env.embedder, vi))
	}
	return env
}

func (e *chatEnv) addSource(t *testing.T, dir, profile string) *Source {
	t.Helper()
	src, err := e.sm.Add(context.Background(), AddSourceRequest{Path: dir, Name: filepath.Base(dir), Profile: profile})
	if err != nil {
		t.Fatalf("add source: %v", err)
	}
	return src
}

func (e *chatEnv) sync(t *testing.T, src *Source) *SyncResult {
	t.Helper()
	res, err := e.sm.Sync(context.Background(), src.SourceID)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	return res
}

func (e *chatEnv) docByPath(t *testing.T, path string) *Document {
	t.Helper()
	doc, err := NewIndexer(e.db).GetDocumentByPath(context.Background(), path)
	if err != nil {
		t.Fatalf("get document %s: %v", path, err)
	}
	return doc
}

func (e *chatEnv) chunks(t *testing.T, docID string) []Chunk {
	t.Helper()
	chunks, err := NewIndexer(e.db).GetChunks(context.Background(), docID)
	if err != nil {
		t.Fatalf("get chunks: %v", err)
	}
	return chunks
}

func writeT600(t *testing.T, dir string) string {
	t.Helper()
	p, err := testfix.WriteFile(dir, "team-thread.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), "Team thread Nov 2026"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// ---------------------------------------------------------------------------
// Reading chats in
// ---------------------------------------------------------------------------

// AC-01: a chat source holding T600 .jsonl becomes one conversation document.
func TestAC01_ClaudeCodeThreadBecomesConversation(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	path := writeT600(t, dir)
	src := env.addSource(t, dir, SourceProfileChat)

	res := env.sync(t, src)
	if res.Added != 1 {
		t.Fatalf("added = %d, want 1 (errors: %v, skipped: %v)", res.Added, res.Errors, res.Skipped)
	}

	doc := env.docByPath(t, path)
	if doc.Kind != DocumentKindConversation {
		t.Errorf("kind = %q, want %q", doc.Kind, DocumentKindConversation)
	}
	if doc.Origin != "claude-code" {
		t.Errorf("origin = %q, want claude-code", doc.Origin)
	}
	if doc.TurnCount != 600 {
		t.Errorf("turn_count = %d, want 600", doc.TurnCount)
	}
	turns := testfix.Thread(600)
	if !doc.StartedAt.Equal(turns[0].Time) {
		t.Errorf("started_at = %v, want %v", doc.StartedAt, turns[0].Time)
	}
	if !doc.EndedAt.Equal(turns[599].Time) {
		t.Errorf("ended_at = %v, want %v", doc.EndedAt, turns[599].Time)
	}
	if doc.Title != "Team thread Nov 2026" {
		t.Errorf("title = %q, want the summary line", doc.Title)
	}
}

// AC-02: a .jsonl file that no reader recognises is reported, not indexed, and
// does not fail the sync.
func TestAC02_UnrecognisedJSONLIsReportedNotIndexed(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	bad, _ := testfix.WriteFile(dir, "metrics.jsonl", `{"cpu":0.5,"mem":120}`+"\n"+`{"cpu":0.7,"mem":125}`+"\n")
	writeT600(t, dir)
	src := env.addSource(t, dir, SourceProfileChat)

	res := env.sync(t, src)
	if res.Added != 1 {
		t.Errorf("added = %d, want 1 (only the real thread)", res.Added)
	}
	if len(res.Errors) != 0 {
		t.Errorf("sync errors = %v, want none: an unrecognised file is a skip, not an error", res.Errors)
	}
	found := false
	for _, s := range res.Skipped {
		if s.Path == bad && s.Message != "" {
			found = true
		}
	}
	if !found {
		t.Errorf("skipped report %v does not list %s with a reason", res.Skipped, bad)
	}
	if _, err := NewIndexer(env.db).GetDocumentByPath(context.Background(), bad); err == nil {
		t.Error("unrecognised file was indexed")
	}
}

// AC-03: broken lines are skipped and counted; the thread still indexes whole.
func TestAC03_BrokenLinesSkippedAndCounted(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	lines := strings.Split(strings.TrimRight(testfix.ClaudeCodeJSONL(testfix.Thread(600), ""), "\n"), "\n")
	var out []string
	for i, l := range lines {
		out = append(out, l)
		if i == 10 || i == 300 || i == 590 {
			out = append(out, `{"type":"user","message":{"content": "unterminated`)
		}
	}
	path, _ := testfix.WriteFile(dir, "t.jsonl", strings.Join(out, "\n")+"\n")
	src := env.addSource(t, dir, SourceProfileChat)

	res := env.sync(t, src)
	if res.SkippedLines != 3 {
		t.Errorf("skipped_lines = %d, want 3", res.SkippedLines)
	}
	if doc := env.docByPath(t, path); doc.TurnCount != 600 {
		t.Errorf("turn_count = %d, want 600", doc.TurnCount)
	}
}

// AC-04: in a chat source, a Markdown transcript becomes a conversation and a
// plain Markdown note stays a normal document.
func TestAC04_MarkdownChatAndPlainNote(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	chat, _ := testfix.WriteFile(dir, "thread.md", testfix.Markdown(testfix.Thread(600), "Team chat thread export (Nov 2026)"))
	note, _ := testfix.WriteFile(dir, "note.md", "# Shopping\n\nMilk, eggs and a new user manual for the router.\n\nThe assistant manager said: call back Monday.\n")
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)

	cd := env.docByPath(t, chat)
	if cd.Kind != DocumentKindConversation || cd.TurnCount != 600 || cd.Origin != "markdown-chat" {
		t.Errorf("chat doc: kind=%q turns=%d origin=%q, want conversation/600/markdown-chat", cd.Kind, cd.TurnCount, cd.Origin)
	}
	nd := env.docByPath(t, note)
	if nd.Kind != DocumentKindDocument {
		t.Errorf("note kind = %q, want document", nd.Kind)
	}
}

// AC-04 (extra): the v2 audit's own Markdown export ("**Turn N - role:**").
func TestAC04_AuditStyleMarkdownLabels(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("# Team chat thread export (Nov 2026)\n\n")
	for _, tr := range testfix.Thread(20) {
		sb.WriteString("**Turn " + itoa(tr.Index) + " - " + tr.Role + ":** " + tr.Text + "\n\n")
	}
	conv, err := ReadChatFile("thread.md", []byte(sb.String()), DefaultChatReadOptions())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(conv.Turns) != 20 {
		t.Fatalf("turns = %d, want 20", len(conv.Turns))
	}
	if conv.Turns[1].Role != "assistant" || conv.Turns[0].Role != "user" {
		t.Errorf("roles = %q, %q", conv.Turns[0].Role, conv.Turns[1].Role)
	}
	if conv.Turns[0].Text != testfix.Thread(1)[0].Text {
		t.Errorf("turn 1 text = %q", conv.Turns[0].Text)
	}
}

// AC-05: a documents source ignores .jsonl, exactly as v2 does.
func TestAC05_DocumentsSourceIgnoresJSONL(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	writeT600(t, dir)
	src := env.addSource(t, dir, "")
	res := env.sync(t, src)
	if res.Added != 0 {
		t.Errorf("added = %d, want 0", res.Added)
	}
	if src.Profile != SourceProfileDocuments {
		t.Errorf("default profile = %q, want %q", src.Profile, SourceProfileDocuments)
	}
}

func toolTurnJSONL(resultLen int) string {
	big := strings.Repeat("0123456789", resultLen/10)
	return strings.Join([]string{
		`{"type":"user","timestamp":"2026-11-03T09:00:00Z","message":{"role":"user","content":"Read the config file please"}}`,
		`{"type":"assistant","timestamp":"2026-11-03T09:00:05Z","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"Reading it now."},{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/work/app/config.yaml"}}]}}`,
		`{"type":"user","timestamp":"2026-11-03T09:00:06Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"` + big + `"}]}}`,
		`{"type":"assistant","timestamp":"2026-11-03T09:00:09Z","message":{"id":"m2","role":"assistant","content":[{"type":"text","text":"The config sets retries to 3."}]}}`,
	}, "\n") + "\n"
}

// AC-06: tool results are trimmed to 500 characters by default and kept whole
// with the "full" setting.
func TestAC06_ToolResultHeadAndFull(t *testing.T) {
	data := []byte(toolTurnJSONL(5000))

	conv, err := ReadChatFile("s.jsonl", data, DefaultChatReadOptions())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var toolTurn *ChatTurn
	for i := range conv.Turns {
		if conv.Turns[i].Role == "tool" {
			toolTurn = &conv.Turns[i]
		}
	}
	if toolTurn == nil {
		t.Fatal("no tool turn")
	}
	if !strings.Contains(toolTurn.Text, strings.Repeat("0123456789", 50)) {
		t.Error("default: first 500 characters missing")
	}
	if strings.Contains(toolTurn.Text, strings.Repeat("0123456789", 51)) {
		t.Error("default: more than 500 characters kept")
	}
	if !strings.Contains(toolTurn.Text, "4500") {
		t.Errorf("default: marker does not name the cut length: %q", toolTurn.Text[len(toolTurn.Text)-80:])
	}
	// The tool call itself is one line naming the tool and its main input.
	found := false
	for _, tr := range conv.Turns {
		if strings.Contains(tr.Text, "Read") && strings.Contains(tr.Text, "/work/app/config.yaml") {
			found = true
		}
	}
	if !found {
		t.Error("tool_use line (tool name + main input) not kept")
	}

	opts := DefaultChatReadOptions()
	opts.ToolResults = ToolResultsFull
	conv, err = ReadChatFile("s.jsonl", data, opts)
	if err != nil {
		t.Fatalf("read full: %v", err)
	}
	full := false
	for _, tr := range conv.Turns {
		if strings.Contains(tr.Text, strings.Repeat("0123456789", 500)) {
			full = true
		}
	}
	if !full {
		t.Error("full: 5,000 characters not stored")
	}

	opts.ToolResults = ToolResultsNone
	conv, _ = ReadChatFile("s.jsonl", data, opts)
	for _, tr := range conv.Turns {
		if strings.Contains(tr.Text, "0123456789") {
			t.Error("none: tool result text kept")
		}
	}
}

// AC-06 at the sync level: the stored passage holds the head and a marker.
func TestAC06_ToolResultStoredWithMarker(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	path, _ := testfix.WriteFile(dir, "s.jsonl", toolTurnJSONL(5000))
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)
	all := JoinPassages(env.chunks(t, env.docByPath(t, path).DocumentID))
	if strings.Contains(all, strings.Repeat("0123456789", 51)) {
		t.Error("stored passages hold more than 500 characters of the tool result")
	}
	if !strings.Contains(all, "4500") {
		t.Error("stored passages lack the cut marker")
	}
}

// AC-07: hidden reasoning blocks never reach a stored passage.
func TestAC07_ThinkingBlocksDropped(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	path := writeT600(t, dir)
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)
	for _, c := range env.chunks(t, env.docByPath(t, path).DocumentID) {
		if strings.Contains(c.Content, "SECRET-REASONING") {
			t.Fatalf("passage %s contains reasoning text", c.ChunkID)
		}
	}
	var n int
	env.db.QueryRow(`SELECT COUNT(*) FROM kb_fts WHERE kb_fts MATCH '"SECRET"'`).Scan(&n)
	if n != 0 {
		t.Errorf("FTS holds %d rows with reasoning text", n)
	}
}

// ---------------------------------------------------------------------------
// Passages keep every detail
// ---------------------------------------------------------------------------

func readT600(t *testing.T) *Conversation {
	t.Helper()
	conv, err := ReadChatFile("t.jsonl", []byte(testfix.ClaudeCodeJSONL(testfix.Thread(600), "")), DefaultChatReadOptions())
	if err != nil {
		t.Fatal(err)
	}
	return conv
}

// AC-08: joining all stored passages in order gives back the transcript.
func TestAC08_PassagesRebuildTranscriptExactly(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	path := writeT600(t, dir)
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)

	chunks := env.chunks(t, env.docByPath(t, path).DocumentID)
	got := JoinPassages(chunks)
	want := RenderTranscript(readT600(t))
	if got != want {
		t.Fatalf("joined passages differ from the transcript (len %d vs %d); first diff at %d",
			len(got), len(want), firstDiff(got, want))
	}
	if len(chunks) < 100 {
		t.Errorf("only %d passages for 600 turns; packing looks wrong", len(chunks))
	}
}

// AC-09: no passage over 1,000 characters; only the long turn is split, and its
// parts are numbered 1..n.
func TestAC09_LongTurnSplitIntoLabelledParts(t *testing.T) {
	turns := testfix.Thread(600)
	var sb strings.Builder
	for sb.Len() < 8000 {
		sb.WriteString("This paragraph explains the migration plan in detail. ")
		sb.WriteString("It has several sentences so the splitter can find sentence ends.\n\n")
	}
	turns[299].Text = sb.String()[:8000]
	env := newChatEnv(t, false)
	dir := t.TempDir()
	path, _ := testfix.WriteFile(dir, "t.jsonl", testfix.ClaudeCodeJSONL(turns, ""))
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)

	chunks := env.chunks(t, env.docByPath(t, path).DocumentID)
	var parts []Chunk
	for _, c := range chunks {
		if n := utf8.RuneCountInString(c.Content); n > 1000 {
			t.Errorf("passage %d is %d characters", c.Index, n)
		}
		if c.TurnPart > 0 {
			parts = append(parts, c)
			if c.TurnStart != 300 || c.TurnEnd != 300 {
				t.Errorf("split part covers turns %d-%d, want only 300", c.TurnStart, c.TurnEnd)
			}
		}
	}
	if len(parts) < 8 {
		t.Fatalf("long turn split into %d parts, want >= 8", len(parts))
	}
	for i, p := range parts {
		if p.TurnPart != i+1 {
			t.Errorf("part %d labelled %d", i+1, p.TurnPart)
		}
	}
	if JoinPassages(chunks) != RenderTranscript(mustRead(t, testfix.ClaudeCodeJSONL(turns, ""))) {
		t.Error("split thread no longer rebuilds the transcript")
	}
}

func mustRead(t *testing.T, s string) *Conversation {
	t.Helper()
	c, err := ReadChatFile("x.jsonl", []byte(s), DefaultChatReadOptions())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// AC-10: every passage has a turn range and times; ranges are in order with
// no gaps and no overlaps.
func TestAC10_TurnRangesContiguous(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	path := writeT600(t, dir)
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)

	chunks := env.chunks(t, env.docByPath(t, path).DocumentID)
	next := 1
	for i, c := range chunks {
		if c.TurnStart != next {
			t.Fatalf("passage %d starts at turn %d, want %d", i, c.TurnStart, next)
		}
		if c.TurnEnd < c.TurnStart {
			t.Fatalf("passage %d has turn_end %d < turn_start %d", i, c.TurnEnd, c.TurnStart)
		}
		if c.TsStart.IsZero() || c.TsEnd.IsZero() || c.TsEnd.Before(c.TsStart) {
			t.Fatalf("passage %d times %v..%v", i, c.TsStart, c.TsEnd)
		}
		next = c.TurnEnd + 1
	}
	if next != 601 {
		t.Errorf("ranges end at %d, want 600", next-1)
	}
}

// AC-11: indentation and tabs survive indexing byte for byte.
func TestAC11_WhitespacePreserved(t *testing.T) {
	code := "Here is the fix:\n\n```go\nfunc main() {\n\tif x {\n\t\t    fmt.Println(\"a  b\")\n\t}\n}\n```\n  trailing two spaces  \n"
	turns := []testfix.Turn{
		{Index: 1, Role: "user", Time: testfix.ThreadStart, Text: "show me the code"},
		{Index: 2, Role: "assistant", Time: testfix.ThreadStart.Add(time.Minute), Text: code},
	}
	env := newChatEnv(t, false)
	dir := t.TempDir()
	path, _ := testfix.WriteFile(dir, "c.jsonl", testfix.ClaudeCodeJSONL(turns, ""))
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)
	joined := JoinPassages(env.chunks(t, env.docByPath(t, path).DocumentID))
	if !strings.Contains(joined, code) {
		t.Errorf("code block changed on the way in:\n%q", joined)
	}
}

// AC-11 (B11): code files skip the content cleaner too.
func TestB11_CodeFileWhitespacePreserved(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	src := "package main\n\nfunc main() {\n\tx := 1\n\t\ty := 2   // aligned\n}\n"
	path, _ := testfix.WriteFile(dir, "main.go", src)
	s := env.addSource(t, dir, "")
	env.sync(t, s)
	chunks := env.chunks(t, env.docByPath(t, path).DocumentID)
	if len(chunks) == 0 || !strings.Contains(chunks[0].Content, "\t\ty := 2   // aligned") {
		t.Errorf("code indentation lost: %+v", chunks)
	}
}

// AC-12: appending turns re-embeds only the new and changed passages.
func TestAC12_AppendReembedsOnlyNewPassages(t *testing.T) {
	env := newChatEnv(t, true)
	dir := t.TempDir()
	path := writeT600(t, dir)
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)

	doc := env.docByPath(t, path)
	before := env.chunks(t, doc.DocumentID)
	firstEmbeds := env.embedder.count()
	if firstEmbeds != len(before) {
		t.Fatalf("first sync embedded %d texts for %d passages", firstEmbeds, len(before))
	}

	// Append 10 turns.
	more := testfix.ThreadFrom(99, 601, 610, testfix.ThreadStart.Add(1200*time.Minute))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range more {
		f.WriteString(testfix.ClaudeCodeLine(tr) + "\n")
	}
	f.Close()
	future := time.Now().Add(2 * time.Second)
	os.Chtimes(path, future, future)

	env.embedder.reset()
	res := env.sync(t, src)
	if res.Updated != 1 {
		t.Fatalf("updated = %d, want 1", res.Updated)
	}
	after := env.chunks(t, doc.DocumentID)

	afterIDs := map[string]bool{}
	for _, c := range after {
		afterIDs[c.ChunkID] = true
	}
	for i, c := range before[:len(before)-1] {
		if !afterIDs[c.ChunkID] {
			t.Errorf("old passage %d (%s) changed id", i, c.ChunkID)
		}
	}
	beforeIDs := map[string]bool{}
	for _, c := range before {
		beforeIDs[c.ChunkID] = true
	}
	newCount := 0
	for _, c := range after {
		if !beforeIDs[c.ChunkID] {
			newCount++
		}
	}
	if got := env.embedder.count(); got != newCount {
		t.Errorf("append sync embedded %d texts, want %d (only new or changed passages)", got, newCount)
	}
	if newCount == 0 || newCount > 8 {
		t.Errorf("%d passages changed for a 10-turn append", newCount)
	}

	// Every passage still has exactly one vector.
	var vecs, orphans int
	env.db.QueryRow(`SELECT COUNT(*) FROM kb_vectors WHERE document_id = ?`, doc.DocumentID).Scan(&vecs)
	env.db.QueryRow(`SELECT COUNT(*) FROM kb_vectors v LEFT JOIN kb_chunks c ON c.chunk_id = v.chunk_id WHERE c.chunk_id IS NULL`).Scan(&orphans)
	if vecs != len(after) || orphans != 0 {
		t.Errorf("vectors = %d for %d passages, orphans = %d", vecs, len(after), orphans)
	}
	// And the FTS index matches the passages exactly.
	var fts int
	env.db.QueryRow(`SELECT COUNT(*) FROM kb_fts WHERE document_id = ?`, doc.DocumentID).Scan(&fts)
	if fts != len(after) {
		t.Errorf("fts rows = %d, passages = %d", fts, len(after))
	}
}

// B10 for documents: editing one paragraph of a document re-embeds fewer
// passages than the whole document.
func TestB10_DocumentEditDoesNotReembedEverything(t *testing.T) {
	env := newChatEnv(t, true)
	dir := t.TempDir()
	var sb strings.Builder
	sb.WriteString("# Big doc\n\n")
	for i := 0; i < 40; i++ {
		sb.WriteString("## Section " + itoa(i) + "\n\nThis section talks about topic number " + itoa(i) + " at some length so it fills a passage of its own. ")
		sb.WriteString(strings.Repeat("More words about the topic. ", 20) + "\n\n")
	}
	path, _ := testfix.WriteFile(dir, "big.md", sb.String())
	src := env.addSource(t, dir, "")
	env.sync(t, src)
	total := env.embedder.count()

	edited := strings.Replace(sb.String(), "topic number 39", "topic number 39 (edited)", 1)
	os.WriteFile(path, []byte(edited), 0o644)
	future := time.Now().Add(2 * time.Second)
	os.Chtimes(path, future, future)
	env.embedder.reset()
	env.sync(t, src)
	if got := env.embedder.count(); got >= total || got == 0 {
		t.Errorf("edit re-embedded %d of %d passages", got, total)
	}
}

// ---------------------------------------------------------------------------
// Staying fresh
// ---------------------------------------------------------------------------

// AC-30: a second sync with no file changes reads no file content.
func TestAC30_UnchangedSyncReadsNothing(t *testing.T) {
	env := newChatEnv(t, false)
	dir := t.TempDir()
	writeT600(t, dir)
	testfix.WriteFile(dir, "note.md", "# Note\n\nhello\n")
	src := env.addSource(t, dir, SourceProfileChat)
	first := env.sync(t, src)
	if first.FilesRead != 2 {
		t.Fatalf("first sync read %d files, want 2", first.FilesRead)
	}
	second := env.sync(t, src)
	if second.FilesRead != 0 {
		t.Errorf("unchanged sync read %d files, want 0", second.FilesRead)
	}
	if second.Added+second.Updated+second.Deleted != 0 {
		t.Errorf("unchanged sync changed things: %+v", second)
	}
}

// AC-31: auto sync never touches a manual source.
func TestAC31_ManualSourceNeverAutoSynced(t *testing.T) {
	env := newChatEnv(t, false)
	manualDir, autoDir := t.TempDir(), t.TempDir()
	testfix.WriteFile(manualDir, "a.md", "# A\n\nmanual source text\n")
	testfix.WriteFile(autoDir, "b.md", "# B\n\nauto source text\n")
	ctx := context.Background()
	if _, err := env.sm.Add(ctx, AddSourceRequest{Path: manualDir, SyncMode: SyncModeManual}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.sm.Add(ctx, AddSourceRequest{Path: autoDir, SyncMode: SyncModeAuto}); err != nil {
		t.Fatal(err)
	}
	report, err := env.sm.AutoSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.SourcesSynced != 1 {
		t.Errorf("auto sync synced %d sources, want 1", report.SourcesSynced)
	}
	var n int
	env.db.QueryRow(`SELECT COUNT(*) FROM kb_documents WHERE path LIKE ?`, manualDir+"%").Scan(&n)
	if n != 0 {
		t.Error("manual source was synced")
	}
	env.db.QueryRow(`SELECT COUNT(*) FROM kb_documents WHERE path LIKE ?`, autoDir+"%").Scan(&n)
	if n != 1 {
		t.Error("auto source was not synced")
	}
}

// ---------------------------------------------------------------------------
// Staying private
// ---------------------------------------------------------------------------

// AC-35: with the graph on, no chat passage is queued for entity extraction.
func TestAC35_ChatPassagesNeverQueuedForExtraction(t *testing.T) {
	env := newChatEnv(t, false)
	rec := &recordingQueue{}
	env.sm.Indexer().SetExtractionQueue(rec)

	dir := t.TempDir()
	writeT600(t, dir)
	testfix.WriteFile(dir, "note.md", "# Note\n\nAn ordinary document about the staging proxy.\n")
	src := env.addSource(t, dir, SourceProfileChat)
	env.sync(t, src)

	if rec.conversationQueued(env.db) != 0 {
		t.Errorf("%d chat passages queued for extraction", rec.conversationQueued(env.db))
	}
	if len(rec.chunks) == 0 {
		t.Error("the ordinary document was not queued: the fence is too wide or the queue is not wired")
	}
	// kag-sync's chunk selection must exclude conversations too.
	var leak int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM (` + KAGPendingChunksSQL + `) p JOIN kb_documents d ON d.document_id = p.document_id WHERE d.kind = 'conversation'`).Scan(&leak); err != nil {
		t.Fatalf("pending chunk query: %v", err)
	}
	if leak != 0 {
		t.Errorf("kag-sync would process %d chat passages", leak)
	}
}

type recordingQueue struct {
	mu     sync.Mutex
	chunks []string
}

func (r *recordingQueue) Enqueue(chunkID, documentID, title, content string) error {
	r.mu.Lock()
	r.chunks = append(r.chunks, chunkID)
	r.mu.Unlock()
	return nil
}

func (r *recordingQueue) conversationQueued(db *sql.DB) int {
	n := 0
	for _, id := range r.chunks {
		var kind string
		db.QueryRow(`SELECT d.kind FROM kb_chunks c JOIN kb_documents d ON d.document_id = c.document_id WHERE c.chunk_id = ?`, id).Scan(&kind)
		if kind == DocumentKindConversation {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func firstDiff(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

func itoa(i int) string { return strconv.Itoa(i) }

// Generic JSONL variants: role and content at the top level, or the content
// nested in a "message" object (the v2 audit's own export format).
func TestGenericJSONLVariants(t *testing.T) {
	flat := testfix.GenericJSONL(testfix.Thread(30))
	conv, err := ReadChatFile("a.jsonl", []byte(flat), DefaultChatReadOptions())
	if err != nil || len(conv.Turns) != 30 || conv.Origin != "jsonl" {
		t.Fatalf("flat generic: err=%v", err)
	}
	if conv.Turns[0].Time.IsZero() {
		t.Error("flat generic: timestamp not read")
	}
	var nested strings.Builder
	for _, tr := range testfix.Thread(30) {
		nested.WriteString(`{"turn": ` + itoa(tr.Index) + `, "role": "` + tr.Role + `", "message": {"content": ` + strconv.Quote(tr.Text) + `}}` + "\n")
	}
	conv, err = ReadChatFile("b.jsonl", []byte(nested.String()), DefaultChatReadOptions())
	if err != nil {
		t.Fatalf("nested generic: %v", err)
	}
	if len(conv.Turns) != 30 || conv.Turns[29].Text != testfix.Thread(30)[29].Text {
		t.Errorf("nested generic: %d turns", len(conv.Turns))
	}
}

// Claude Code bookkeeping lines are not turns: meta messages the client
// injects, and line types other than user and assistant.
func TestClaudeCodeBookkeepingLinesAreNotTurns(t *testing.T) {
	lines := strings.Join([]string{
		`{"type":"file-history-snapshot","messageId":"x","snapshot":{}}`,
		`{"type":"user","isMeta":true,"timestamp":"2026-11-03T09:00:00Z","message":{"role":"user","content":"Caveat: the messages below were generated by local commands."}}`,
		`{"type":"user","timestamp":"2026-11-03T09:00:01Z","message":{"role":"user","content":[{"type":"text","text":"look at this screenshot"},{"type":"image","source":{"type":"base64","data":"AAAA"}}]}}`,
		`{"type":"system","subtype":"compact_boundary","content":"Conversation compacted"}`,
		`{"type":"assistant","timestamp":"2026-11-03T09:00:05Z","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"I see a login form."}]}}`,
		`{"type":"assistant","timestamp":"2026-11-03T09:00:06Z","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls -la"}}]}}`,
	}, "\n")
	conv, err := ReadChatFile("s.jsonl", []byte(lines), DefaultChatReadOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(conv.Turns) != 2 {
		t.Fatalf("turns = %d, want 2 (one user, one assistant split over two lines): %+v", len(conv.Turns), conv.Turns)
	}
	if !strings.Contains(conv.Turns[0].Text, "[image attached]") || strings.Contains(conv.Turns[0].Text, "AAAA") {
		t.Errorf("image turn = %q", conv.Turns[0].Text)
	}
	if !strings.Contains(conv.Turns[1].Text, "I see a login form.") || !strings.Contains(conv.Turns[1].Text, "command=ls -la") {
		t.Errorf("assistant turn = %q", conv.Turns[1].Text)
	}
}

// A session whose first message is markup gets a readable title.
func TestClaudeCodeTitleFallback(t *testing.T) {
	lines := `{"type":"user","cwd":"/work/acme-app","timestamp":"2026-11-03T09:00:00Z","message":{"role":"user","content":"<command-name>/clear</command-name>"}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-11-03T09:00:05Z","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"Cleared."}]}}` + "\n"
	conv, err := ReadChatFile("s.jsonl", []byte(lines), DefaultChatReadOptions())
	if err != nil {
		t.Fatal(err)
	}
	if conv.Title != "Claude Code session in acme-app, 2026-11-03" {
		t.Errorf("title = %q", conv.Title)
	}
}
