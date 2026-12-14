package mcpserver

// Phase 2 tests through the MCP protocol: the stamp line, one logged handover
// per call, the caller read from the request, the prompt and graph paths
// (P2-B2, P2-B5), kb_get_document's passage line (P2-B4) and the two new
// tools.

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/simpleflo/conduit/internal/kb"
	"github.com/simpleflo/conduit/internal/kbservice"
)

// stripStamp checks that out starts with a stamp line and returns the rest.
func stripStamp(t *testing.T, out string) string {
	t.Helper()
	if _, _, ok := kbservice.ParseStamp(out); !ok {
		t.Fatalf("response does not start with a stamp line:\n%.300s", out)
	}
	i := strings.IndexByte(out, '\n')
	return strings.TrimLeft(out[i+1:], "\n")
}

// connectAs connects a client that names itself, like a real AI client.
func connectAs(t *testing.T, s *Server, name, version string) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := s.Connect(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: name, Version: version}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Wait() })
	return cs
}

func callAs(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res := callText(t, cs, name, args)
	out := resultText(t, res)
	if res.IsError {
		t.Fatalf("%s errored: %s", name, out)
	}
	return out
}

func handoverCount(t *testing.T, svc *kbservice.Service) int {
	t.Helper()
	svc.FlushLineage()
	var n int
	if err := svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handovers`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func newestRecord(t *testing.T, svc *kbservice.Service) kbservice.HandoverRecord {
	t.Helper()
	svc.FlushLineage()
	recs, err := svc.LineageList(context.Background(), kbservice.LineageFilter{Limit: 1, WithItems: true})
	if err != nil || len(recs) == 0 {
		t.Fatalf("no handover logged: %v", err)
	}
	return recs[0]
}

// printedPassageIDs lists passage IDs in printed order: "passage_id:" lines and
// the "Passages: N of M (first to last)" line are not both used by one tool.
func printedPassageIDs(out string) []string {
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "passage_id: ") {
			ids = append(ids, strings.TrimSpace(strings.TrimPrefix(line, "passage_id: ")))
		}
	}
	return ids
}

// AC-41, AC-42: one handover per call, stamp first with the logged ID, item
// rows naming the printed passage IDs in order.
func TestAC41_AC42_EveryPassageToolStampsAndLogs(t *testing.T) {
	e := newP1(t, Options{})
	cs := connectAs(t, e.srv, "test-client", "9.9")
	calls := []struct {
		tool string
		args map[string]any
	}{
		{ToolSearch, map[string]any{"query": "staging proxy"}},
		{ToolLexicalSearch, map[string]any{"query": "staging proxy"}},
		{ToolSearchWithContext, map[string]any{"query": "staging proxy"}},
		{ToolRecall, map[string]any{"query": "reconcile_ledger_v3.py"}},
		{ToolGetPassages, map[string]any{"document_id": e.docID, "from_turn": 300, "to_turn": 310}},
		{ToolGetDocument, map[string]any{"document_id": e.docID}},
		{ToolKAGQuery, map[string]any{"query": "staging proxy"}},
	}
	for _, c := range calls {
		before := handoverCount(t, e.svc)
		out := callAs(t, cs, c.tool, c.args)
		if got := handoverCount(t, e.svc); got != before+1 {
			t.Errorf("%s: %d handovers logged, want 1", c.tool, got-before)
			continue
		}
		id, _, ok := kbservice.ParseStamp(out)
		if !ok {
			t.Errorf("%s: no stamp first:\n%.200s", c.tool, out)
			continue
		}
		if nl := strings.IndexByte(out, '\n'); nl > 500 {
			t.Errorf("%s: stamp line ends at %d, past 500", c.tool, nl)
		}
		rec := newestRecord(t, e.svc)
		if rec.ID != id {
			t.Errorf("%s: stamp %s, logged %s", c.tool, id, rec.ID)
		}
		if rec.Tool != c.tool || rec.FrontEnd != kbservice.FrontEndMCP || rec.ClientName != "test-client" || rec.ClientVersion != "9.9" {
			t.Errorf("%s: caller logged as %s/%s/%s %s", c.tool, rec.Tool, rec.FrontEnd, rec.ClientName, rec.ClientVersion)
		}
		if rec.ConnectionID != e.srv.ConnectionID() {
			t.Errorf("%s: connection %q, want %q", c.tool, rec.ConnectionID, e.srv.ConnectionID())
		}
		printed := printedPassageIDs(out)
		var logged []string
		for _, it := range rec.Items {
			if it.Status == kbservice.StatusSent || it.Status == kbservice.StatusCut {
				logged = append(logged, it.ChunkID)
			}
		}
		if c.tool == ToolGetDocument || c.tool == ToolSearchWithContext {
			// Neither prints passage_id lines per passage: kb_get_document
			// names first and last (TestP2B4_GetDocumentNamesPassages);
			// kb_search_with_context prints merged excerpts, whose item rows
			// are checked in the library (TestAC80).
			continue
		}
		if strings.Join(printed, ",") != strings.Join(logged, ",") {
			t.Errorf("%s: printed %v, logged %v", c.tool, printed, logged)
		}
	}
}

// AC-42: an empty search is stamped "0 passages" and logged.
func TestAC42_EmptySearchStampedAndLogged(t *testing.T) {
	e := newP1(t, Options{})
	for _, tool := range []string{ToolSearch, ToolLexicalSearch, ToolSearchWithContext, ToolRecall} {
		before := handoverCount(t, e.svc)
		out := callAs(t, e.cs, tool, map[string]any{"query": "zzqqxxnothingmatches"})
		id, n, ok := kbservice.ParseStamp(out)
		if !ok || n != 0 || !strings.HasPrefix(out, "[conduit handover "+id+" · 0 passages]") {
			t.Errorf("%s: empty answer not stamped 0 passages:\n%.200s", tool, out)
		}
		if handoverCount(t, e.svc) != before+1 {
			t.Errorf("%s: empty search not logged", tool)
		}
		if rec := newestRecord(t, e.svc); rec.Query != "zzqqxxnothingmatches" {
			t.Errorf("%s: query logged as %q", tool, rec.Query)
		}
	}
}

// AC-47 (P2-B5): the prompt is stamped, keeps the context, and is logged as
// prompt:kb_context with the real client.
func TestAC47_PromptStampedAndLogged(t *testing.T) {
	e := newP1(t, Options{})
	cs := connectAs(t, e.srv, "test-client", "9.9")
	before := handoverCount(t, e.svc)
	res, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: PromptContext, Arguments: map[string]string{"topic": "staging proxy"}})
	if err != nil {
		t.Fatal(err)
	}
	text := res.Messages[0].Content.(*mcp.TextContent).Text
	id, _, ok := kbservice.ParseStamp(text)
	if !ok {
		t.Fatalf("prompt text does not start with the stamp:\n%.300s", text)
	}
	if !strings.Contains(text, "staging proxy") || !strings.Contains(text, "Team thread") {
		t.Errorf("prompt lost the context:\n%.500s", text)
	}
	if handoverCount(t, e.svc) != before+1 {
		t.Fatal("prompt not logged once")
	}
	rec := newestRecord(t, e.svc)
	if rec.ID != id || rec.Tool != "prompt:kb_context" || rec.ClientName != "test-client" {
		t.Errorf("prompt logged as %s tool %s client %s", rec.ID, rec.Tool, rec.ClientName)
	}
}

// AC-48 (P2-B2): kag_query is stamped and logged with the graph on and off.
func TestAC48_KagQueryLoggedGraphOnAndOff(t *testing.T) {
	off := newP1(t, Options{})
	out := callAs(t, off.cs, ToolKAGQuery, map[string]any{"query": "staging proxy"})
	rest := stripStamp(t, out)
	if !strings.HasPrefix(rest, "graph: disabled") {
		t.Errorf("graph note does not follow the stamp:\n%.300s", out)
	}

	on := newP1(t, Options{GraphEnabled: true})
	// seedGraph's "doc-auth" fails the foreign key on a real knowledge base;
	// seed entities that point at the indexed thread instead.
	g := kb.NewGraphStore(on.svc.DB(), true)
	if err := g.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"BearerToken", "IdentityProvider"} {
		if err := g.UpsertEntity(context.Background(), &kb.Entity{ID: "ent-" + name, Name: name, Type: kb.EntityTypeConcept,
			Description: name + " appears in the thread", SourceDocumentID: on.docID, Confidence: 0.9}); err != nil {
			t.Fatal(err)
		}
	}
	before := handoverCount(t, on.svc)
	out = callAs(t, on.cs, ToolKAGQuery, map[string]any{"query": "BearerToken", "include_relations": true})
	id, n, ok := kbservice.ParseStamp(out)
	if !ok || n == 0 {
		t.Fatalf("graph answer not stamped:\n%.300s", out)
	}
	if !strings.Contains(out, "Knowledge Graph Results") {
		t.Errorf("graph answer lost:\n%.300s", out)
	}
	if handoverCount(t, on.svc) != before+1 {
		t.Fatal("graph answer not logged once")
	}
	rec := newestRecord(t, on.svc)
	if rec.ID != id {
		t.Errorf("stamp %s, logged %s", id, rec.ID)
	}
	derived := 0
	for _, it := range rec.Items {
		if it.Status == kbservice.StatusDerived {
			derived++
			if it.DocumentID != on.docID {
				t.Errorf("derived item lacks its source document: %+v", it)
			}
		}
	}
	if derived == 0 || derived != n {
		t.Errorf("%d derived items, stamp says %d", derived, n)
	}
	show, err := on.svc.LineageShow(context.Background(), id, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := show.Texts[rec.Items[0].TextHash]; !strings.Contains(got, "Knowledge Graph Results") {
		t.Errorf("logged graph text: %.200q", got)
	}
}

// AC-52: tools that hand out no passage text are not logged.
func TestAC52_ListSourcesAndStatsNotLogged(t *testing.T) {
	e := newP1(t, Options{})
	before := handoverCount(t, e.svc)
	callAs(t, e.cs, ToolListSources, map[string]any{})
	callAs(t, e.cs, ToolStats, map[string]any{})
	callAs(t, e.cs, ToolSourcesUsed, map[string]any{})
	if got := handoverCount(t, e.svc); got != before {
		t.Errorf("%d handovers written by tools that hand out no text", got-before)
	}
}

// P2-B4: kb_get_document names its passages, first to last, with the count.
func TestP2B4_GetDocumentNamesPassages(t *testing.T) {
	e := newP1(t, Options{})
	out := callAs(t, e.cs, ToolGetDocument, map[string]any{"document_id": e.docID})
	rest := stripStamp(t, out)
	head := rest[:strings.Index(rest, "---")]
	if !strings.Contains(head, "Passages: ") || !strings.Contains(head, " to chunk_") {
		t.Errorf("no passage line in the header:\n%s", head)
	}
	rec := newestRecord(t, e.svc)
	first, last := rec.Items[0].ChunkID, rec.Items[len(rec.Items)-1].ChunkID
	if !strings.Contains(head, "("+first+" to "+last+")") {
		t.Errorf("passage line does not match the log (%s .. %s):\n%s", first, last, head)
	}
}

// AC-65, AC-81: one connection cannot see another's handovers.
func TestAC65_AC81_SourcesUsedIsPerConnection(t *testing.T) {
	e := newP1(t, Options{})
	other := NewWithOptions(e.svc.DB(), e.svc.Hybrid(), Options{Service: e.svc})
	a := connectAs(t, e.srv, "client-a", "1")
	b := connectAs(t, other, "client-b", "1")

	outA := callAs(t, a, ToolRecall, map[string]any{"query": "reconcile_ledger_v3.py"})
	outB := callAs(t, b, ToolRecall, map[string]any{"query": "staging proxy"})
	idA, _, _ := kbservice.ParseStamp(outA)
	idB, _, _ := kbservice.ParseStamp(outB)

	used := callAs(t, a, ToolSourcesUsed, map[string]any{})
	if !strings.Contains(used, idA) || strings.Contains(used, idB) || strings.Contains(used, "staging proxy") {
		t.Errorf("A's sources used shows B's query or misses its own:\n%s", used)
	}
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{ToolSourcesUsed, map[string]any{"handover_id": idB}},
		{ToolCheckAnswer, map[string]any{"answer": "The staging proxy listens on port 7443.", "handover_id": idB}},
	} {
		out := callAs(t, a, c.tool, c.args)
		if !strings.Contains(out, kbservice.NotInSessionMessage) || strings.Contains(out, "7443") && c.tool == ToolSourcesUsed {
			t.Errorf("%s with B's handover: %s", c.tool, out)
		}
		if strings.Contains(out, "chunk_") {
			t.Errorf("%s leaked B's passages: %s", c.tool, out)
		}
	}

	fresh := connectAs(t, NewWithOptions(e.svc.DB(), e.svc.Hybrid(), Options{Service: e.svc}), "client-c", "1")
	if out := callAs(t, fresh, ToolSourcesUsed, map[string]any{}); !strings.Contains(out, kbservice.NotUsedMessage) {
		t.Errorf("unused connection: %s", out)
	}
}

// kb_check_answer through MCP: verdicts, a stamp, and its quotes logged as an
// audit read that later checks ignore.
func TestCheckAnswerThroughMCP(t *testing.T) {
	e := newP1(t, Options{})
	out := callAs(t, e.cs, ToolRecall, map[string]any{"query": "staging proxy port"})
	id, _, _ := kbservice.ParseStamp(out)
	answer := "We decided the staging proxy listens on port 7443, not 8443."
	first := callAs(t, e.cs, ToolCheckAnswer, map[string]any{"answer": answer})
	rest := stripStamp(t, first)
	if !strings.Contains(rest, "[quoted]") && !strings.Contains(rest, "[facts match]") {
		t.Errorf("true answer not matched:\n%s", first)
	}
	rec := newestRecord(t, e.svc)
	if rec.Kind != kbservice.KindAudit || rec.Tool != ToolCheckAnswer {
		t.Errorf("check logged as %s %s", rec.Kind, rec.Tool)
	}
	second := callAs(t, e.cs, ToolCheckAnswer, map[string]any{"answer": answer})
	if stripStamp(t, second) != rest {
		t.Errorf("second check differs from the first:\n%s\n---\n%s", rest, stripStamp(t, second))
	}
	used := callAs(t, e.cs, ToolSourcesUsed, map[string]any{})
	if !strings.Contains(used, id) || strings.Contains(used, ToolCheckAnswer) {
		t.Errorf("sources used should list the recall and not the checks:\n%s", used)
	}
}

// The handshake carries the instructions.
func TestServerInstructionsSent(t *testing.T) {
	e := newP1(t, Options{})
	init := e.cs.InitializeResult()
	if init == nil || !strings.Contains(init.Instructions, "[passage_id]") || !strings.Contains(init.Instructions, ToolSourcesUsed) {
		t.Errorf("instructions: %+v", init)
	}
}
