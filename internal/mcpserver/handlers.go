package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/simpleflo/conduit/internal/kb"
	"github.com/simpleflo/conduit/internal/kbservice"
	"github.com/simpleflo/conduit/internal/querylog"
)

// textResult builds a CallToolResult from one or more text blocks. The
// previous server emitted `{"content": [{"type":"text","text":...}, ...]}`;
// mcp.TextContent marshals to exactly that shape.
func textResult(texts ...string) *mcp.CallToolResult {
	content := make([]mcp.Content, 0, len(texts))
	for _, t := range texts {
		content = append(content, &mcp.TextContent{Text: t})
	}
	return &mcp.CallToolResult{Content: content}
}

// hybridMode maps the wire `mode` argument onto a kb.HybridSearchMode, exactly
// as the previous server did (including the undocumented "lexical" alias).
func hybridMode(mode string) kb.HybridSearchMode {
	switch mode {
	case "semantic":
		return kb.HybridModeSemantic
	case "fts5", "lexical":
		return kb.HybridModeLexical
	default:
		return kb.HybridModeFusion // hybrid mode
	}
}

// recallMode maps the wire `recall_mode` argument onto a kb.RecallMode.
func recallMode(mode string) kb.RecallMode {
	switch mode {
	case "high":
		return kb.RecallModeHigh
	case "precise":
		return kb.RecallModePrecise
	default:
		return kb.RecallModeBalanced
	}
}

// degradedBanner renders the degraded-mode note for a hybrid result, or "" when
// nothing failed.
//
// The previous server computed a "<mode> (degraded - semantic unavailable)"
// string here and then threw it away -- the value was assigned and never used,
// so the only degraded signal that ever reached a client was result.Note on the
// EMPTY-result path. A client receiving five hits from a half-working engine
// was told nothing at all.
//
// It follows the same convention as graphDisabledNote below: a labelled line
// plus an explanation, prepended to the content the client is already getting,
// rather than a protocol-level error. An AI client can detect it by matching
// "retrieval: degraded".
func degradedBanner(res *kb.HybridSearchResult) string {
	return kbservice.DegradedNote(res)
}

// toolSearch performs a search using the hybrid searcher.
//
// Phase 1: the handler no longer formats passage text. The library runs the
// search, the handover pipeline applies the size budget, and RenderHandover
// prints each hit in the phase 1 format (B3: whole passages, B13: dates).
func (s *Server) toolSearch(ctx context.Context, req *mcp.CallToolRequest, args searchArgs) (*mcp.CallToolResult, any, error) {
	s.touch()
	ctx = s.caller(ctx, toolClient(req), "")

	// Query-shape instrumentation: features only, never the query text.
	// kb_search has no hop argument, so hop depth is recorded as 0 -- which is
	// exactly the baseline the graph's evidence gate is measured against.
	s.queryLog.Log(querylog.Shape(ToolSearch, args.Query, 0, s.graph.Enabled()))

	h, result, err := s.svc.SearchHits(ctx, kbservice.SearchHitsRequest{
		Tool:       ToolSearch,
		Query:      args.Query,
		Limit:      args.Limit,
		SourceID:   args.SourceID,
		Mode:       hybridMode(args.Mode),
		RecallMode: recallMode(args.RecallMode),
	})
	if err != nil {
		return nil, nil, err
	}

	texts := kbservice.RenderHandoverBlocks(h)
	if len(h.Passages) == 0 {
		noteText := "No results found for: " + args.Query
		if result != nil && result.Note != "" {
			noteText += "\n\n" + result.Note
		}
		noteText += s.indexGuidance(ctx)
		texts = append(texts, noteText)
	}
	return textResult(texts...), nil, nil
}

// indexGuidance returns the #97 note, already prefixed with a blank line, or
// "" when there is nothing to say.
//
// It is appended to RESULT TEXT only. Tool names, descriptions and input
// schemas are frozen -- AI clients are prompt-tuned against them, and
// TestToolDescriptionsCarriedOverVerbatim and TestToolSchemasAreFrozen pin
// them byte for byte. What a tool RETURNS is allowed to be more helpful.
//
// The note matters more here than on the CLI: a human seeing "no results" may
// wonder whether they forgot a step, but an AI client will simply report to the
// user that their documents do not mention the thing they asked about, with no
// hint that nothing was ever indexed.
func (s *Server) indexGuidance(ctx context.Context) string {
	note := s.source.IndexGuidanceNote(ctx)
	if note == "" {
		return ""
	}
	return "\n\nindex: incomplete\n\n" + note
}

// toolLexicalSearch performs a pure FTS5/BM25 keyword search.
//
// This bypasses the hybrid searcher completely: no embeddings, no RRF fusion,
// no MMR/diversity filtering, no fallback ladder. Hits come back in raw BM25
// order (most negative score first) with the same citation fields kb_search
// emits, so an agent can iterate on keywords without the ranking shifting
// underneath it.
func (s *Server) toolLexicalSearch(ctx context.Context, req *mcp.CallToolRequest, args lexicalSearchArgs) (*mcp.CallToolResult, any, error) {
	s.touch()
	ctx = s.caller(ctx, toolClient(req), "")
	h, _, err := s.svc.SearchHits(ctx, kbservice.SearchHitsRequest{
		Tool:     ToolLexicalSearch,
		Query:    args.Query,
		Limit:    args.Limit,
		SourceID: args.SourceID,
		Lexical:  true,
	})
	if err != nil {
		return nil, nil, err
	}
	texts := kbservice.RenderHandoverBlocks(h)
	if len(h.Passages) == 0 {
		texts = append(texts, "No results found for: "+args.Query+s.indexGuidance(ctx))
	}
	return textResult(texts...), nil, nil
}

// toolSearchWithContext performs a search and returns processed, prompt-ready
// results: best documents first (B1, B2), each excerpt whole and with its own
// position (B3, B6), chat text never filtered (B5).
func (s *Server) toolSearchWithContext(ctx context.Context, req *mcp.CallToolRequest, args searchWithContextArgs) (*mcp.CallToolResult, any, error) {
	s.touch()
	ctx = s.caller(ctx, toolClient(req), "")
	h, err := s.svc.ContextSearch(ctx, kbservice.ContextSearchRequest{
		Query:      args.Query,
		SourceID:   args.SourceID,
		Limit:      args.Limit,
		Mode:       hybridMode(args.Mode),
		RecallMode: recallMode(args.RecallMode),
	})
	if err != nil {
		return nil, nil, err
	}
	if len(h.Docs) == 0 {
		text := "No relevant documents found for: " + args.Query
		if len(h.Notes) > 0 {
			text = strings.Join(h.Notes, "\n\n") + "\n\n" + text
		}
		text += s.indexGuidance(ctx)
		return textResult(withStamp(h, text)), nil, nil
	}
	return textResult(kbservice.RenderContext(h)), nil, nil
}

// toolRecall searches past conversations (phase 1).
func (s *Server) toolRecall(ctx context.Context, req *mcp.CallToolRequest, args recallArgs) (*mcp.CallToolResult, any, error) {
	s.touch()
	ctx = s.caller(ctx, toolClient(req), "")
	s.queryLog.Log(querylog.Shape(ToolRecall, args.Query, 0, s.graph.Enabled()))
	h, err := s.svc.Recall(ctx, kbservice.RecallRequest{
		Query:      args.Query,
		Limit:      args.Limit,
		DocumentID: args.DocumentID,
		Since:      args.Since,
		Until:      args.Until,
		Context:    args.Context,
		MaxChars:   args.MaxChars,
	})
	if err != nil {
		return nil, nil, err
	}
	texts := kbservice.RenderHandoverBlocks(h)
	if len(h.Passages) == 0 {
		texts = append(texts, "No past conversation matches: "+args.Query+
			"\n\nkb_recall searches chat sources only. If chats are not indexed yet, add their folder with `conduit kb add <folder> --chat`."+
			s.indexGuidance(ctx))
	}
	return textResult(texts...), nil, nil
}

// toolGetPassages reads passages around a hit, by turns, or by position.
func (s *Server) toolGetPassages(ctx context.Context, req *mcp.CallToolRequest, args getPassagesArgs) (*mcp.CallToolResult, any, error) {
	s.touch()
	ctx = s.caller(ctx, toolClient(req), "")
	h, err := s.svc.Passages(ctx, kbservice.PassagesRequest{
		PassageID:  args.PassageID,
		Before:     args.Before,
		After:      args.After,
		DocumentID: args.DocumentID,
		FromTurn:   args.FromTurn,
		ToTurn:     args.ToTurn,
		Start:      args.Start,
		Count:      args.Count,
		MaxChars:   args.MaxChars,
	})
	if err != nil {
		// Both errors are fixed sentences that never repeat the input.
		if errors.Is(err, kbservice.ErrPassageNotFound) || errors.Is(err, kbservice.ErrPassagesForm) {
			return nil, nil, err
		}
		return nil, nil, errors.New("kb_get_passages failed to read the index")
	}
	texts := kbservice.RenderHandoverBlocks(h)
	if len(h.Passages) == 0 {
		texts = append(texts, "No passages in that range.")
	}
	return textResult(texts...), nil, nil
}

// toolListSources lists all sources.
func (s *Server) toolListSources(ctx context.Context, _ *mcp.CallToolRequest, _ listSourcesArgs) (*mcp.CallToolResult, any, error) {
	s.touch()
	sources, err := s.source.List(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list sources: %w", err)
	}

	var lines []string
	for _, src := range sources {
		lines = append(lines, fmt.Sprintf("- **%s** (%s)\n  Path: %s\n  Documents: %d | Chunks: %d | Status: %s",
			src.Name, src.SourceID, src.Path, src.DocCount, src.ChunkCount, src.Status))
	}

	text := "# Knowledge Base Sources\n\n"
	if len(lines) == 0 {
		text += "No sources configured. Use `conduit kb add` to add a source."
	} else {
		text += strings.Join(lines, "\n\n")
	}

	return textResult(text), nil, nil
}

// getDocumentKeyError is the message for a call that supplies neither key or
// both. It names the flow rather than just the constraint, because the client
// that hits it is usually one that never learned where document_id comes from.
const getDocumentKeyError = "kb_get_document needs exactly one of document_id or path. " +
	"Run kb_search first, then copy the value from the 'document_id:' line of the hit you want."

// getDocumentPathMiss is the answer to a path that is not in the index.
//
// It is a fixed string: it does not echo the requested path and says nothing
// about what the corpus does contain, so a wrong or probing path learns only
// that it did not match.
const getDocumentPathMiss = "No indexed document has that path. " +
	"path must be the absolute path exactly as printed on a search hit's 'Path:' line. " +
	"Run kb_search and use the 'document_id:' value from a hit instead."

// toolGetDocument gets a document by ID, or by path (#91).
//
// Two keys, exactly one of them: document_id is the primary key search results
// now carry, and path is the alternative for a caller holding only the location
// (kb_documents.path is UNIQUE, so it identifies a document just as precisely).
func (s *Server) toolGetDocument(ctx context.Context, req *mcp.CallToolRequest, args getDocumentArgs) (*mcp.CallToolResult, any, error) {
	s.touch()
	ctx = s.caller(ctx, toolClient(req), "")
	documentID := strings.TrimSpace(args.DocumentID)
	path := strings.TrimSpace(args.Path)

	if (documentID == "") == (path == "") {
		return nil, nil, errors.New(getDocumentKeyError)
	}

	page, err := s.svc.DocumentText(ctx, documentID, path)
	if err != nil {
		if path != "" && errors.Is(err, kb.ErrDocumentNotFound) {
			// Deliberately not wrapped: a relative path, a typo and a path
			// belonging to another machine all get the same answer.
			return nil, nil, errors.New(getDocumentPathMiss)
		}
		return nil, nil, fmt.Errorf("get document: %w", err)
	}

	// Phase 2: the stamp line first, and one line naming the passages the
	// page holds, so an AI that read a whole document can cite one (P2-B4).
	text := fmt.Sprintf("# %s\n\nPath: %s\nType: %s\nSize: %d bytes\n",
		page.Doc.Title, page.Doc.Path, page.Doc.MimeType, page.Doc.Size)
	if line := page.PassageLine(); line != "" {
		text += line + "\n"
	}
	text += "\n---\n\n" + page.Body
	if page.Notice != "" {
		text += "\n\n" + page.Notice
	}
	return textResult(withStamp(page.Handover, text)), nil, nil
}

// toolStats returns KB statistics.
func (s *Server) toolStats(ctx context.Context, _ *mcp.CallToolRequest, args statsArgs) (*mcp.CallToolResult, any, error) {
	s.touch()
	var text string

	if args.SourceID != "" {
		// Get stats for a specific source
		source, err := s.source.Get(ctx, args.SourceID)
		if err != nil {
			return nil, nil, fmt.Errorf("get source: %w", err)
		}

		text = fmt.Sprintf(`# Knowledge Base Statistics: %s

- **Source ID**: %s
- **Path**: %s
- **Documents**: %d
- **Chunks**: %d
- **Status**: %s
`,
			source.Name,
			source.SourceID,
			source.Path,
			source.DocCount,
			source.ChunkCount,
			source.Status,
		)
	} else {
		// Get aggregate stats
		stats, err := s.indexer.GetStats(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("get stats: %w", err)
		}

		text = fmt.Sprintf(`# Knowledge Base Statistics

- **Sources**: %d
- **Documents**: %d
- **Chunks**: %d
- **Total Size**: %.2f MB
`,
			stats.TotalSources,
			stats.TotalDocuments,
			stats.TotalChunks,
			float64(stats.TotalBytes)/(1024*1024),
		)
	}

	return textResult(text), nil, nil
}

// graphDisabledNote is the degraded-mode banner kag_query emits when the
// knowledge graph is turned off.
//
// It follows the existing degraded-mode convention (kb.SearchResult.Note): a
// short human-readable line, appended to the content the client is already
// getting, rather than a protocol-level error. An AI client can detect the
// disabled state by matching "graph: disabled"; a human reading the transcript
// gets an explanation and a next step.
const graphDisabledNote = "graph: disabled\n\n" +
	"The knowledge graph is not enabled on this Conduit install, so there are no " +
	"entities or relationships to traverse. Enable it with `kb.kag.enabled: true` " +
	"in ~/.conduit/conduit.yaml, then run `conduit kb kag-sync` to populate it.\n\n" +
	"Answering from hybrid retrieval over the same query instead -- the passages " +
	"below are real indexed content, not graph results."

// graphEmptyNote covers the enabled-but-unpopulated case: the feature is on, but
// nothing has been extracted yet, so the honest answer is still "no graph data".
const graphEmptyNote = "graph: enabled, empty\n\n" +
	"The knowledge graph is enabled but contains no entities matching this query. " +
	"Run `conduit kb kag-sync` to extract entities from indexed documents.\n\n" +
	"Answering from hybrid retrieval over the same query instead."

// toolKagQuery performs a knowledge graph query.
//
// Two behaviors, both non-failing:
//
//   - Graph disabled (the default): return a labelled note plus hybrid search
//     results for the same query, so the client still receives grounded,
//     citable content instead of an error it has to recover from.
//   - Graph enabled: search entities and traverse the SQLite edge tables, in
//     the same response shape as before.
func (s *Server) toolKagQuery(ctx context.Context, req *mcp.CallToolRequest, args kagQueryArgs) (*mcp.CallToolResult, any, error) {
	s.touch()
	ctx = s.caller(ctx, toolClient(req), "")
	graphEnabled := s.graph.Enabled()

	// Query-shape instrumentation. Records features of the query, never the
	// query itself -- see internal/querylog.
	s.queryLog.Log(querylog.Shape(ToolKAGQuery, args.Query, args.MaxHops, graphEnabled))

	if !graphEnabled {
		return s.kagFallback(ctx, args, graphDisabledNote)
	}

	// Set defaults
	includeRelations := true
	if args.IncludeRelations != nil {
		includeRelations = *args.IncludeRelations
	}

	maxHops := args.MaxHops
	if maxHops <= 0 || maxHops > s.graphMaxHops {
		maxHops = s.graphMaxHops
	}

	// Build search request
	kreq := &kb.KAGSearchRequest{
		Query:            args.Query,
		EntityHints:      args.Entities,
		MaxHops:          maxHops,
		Limit:            args.Limit,
		IncludeRelations: includeRelations,
		SourceFilter:     args.SourceID,
	}

	// Perform search
	result, err := s.kagSearcher.Search(ctx, kreq)
	if err != nil {
		return nil, nil, fmt.Errorf("kag search: %w", err)
	}

	// An enabled graph with no matching entities is still a dead end for the
	// caller. Degrade the same way rather than returning "no entities found".
	if len(result.Entities) == 0 {
		return s.kagFallback(ctx, args, graphEmptyNote)
	}

	// P2-B2: the graph answer goes through the pipeline, so it is logged with
	// a stamp and phase 3's filter sees it. The formatted context is the one
	// block of handed-over text; the entity count line is not content.
	h, err := s.svc.DeliverGraph(ctx, ToolKAGQuery, args.Query, result, result.Context)
	if err != nil {
		return nil, nil, err
	}
	var texts []string
	if st := kbservice.StampLine(h); st != "" {
		texts = append(texts, st)
	}
	texts = append(texts, h.Graph.Text)

	// Add entity details if present
	entityDetails := fmt.Sprintf("\n---\nFound %d entities", len(result.Entities))
	if len(result.Relations) > 0 {
		entityDetails += fmt.Sprintf(" with %d relationships", len(result.Relations))
	}
	texts = append(texts, entityDetails)

	return textResult(texts...), nil, nil
}

// kagFallback answers a kag_query from hybrid retrieval, prefixed with a note
// explaining why no graph results are present.
//
// The fallback deliberately reuses the kb_search formatting (kbservice.RenderHandoverBlocks) so the
// hits carry the same title/score/path/snippet citation fields the client
// already knows how to read.
func (s *Server) kagFallback(ctx context.Context, args kagQueryArgs, note string) (*mcp.CallToolResult, any, error) {
	limit := args.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	opts := kb.HybridSearchOptions{
		Limit:      limit,
		Mode:       kb.HybridModeFusion,
		RecallMode: kb.RecallModeBalanced,
	}
	if args.SourceID != "" {
		opts.Filter.SourceIDs = []string{args.SourceID}
	}

	// Entity hints are query terms too; folding them in keeps the fallback
	// faithful to what the caller asked for.
	query := args.Query
	if len(args.Entities) > 0 {
		query = strings.TrimSpace(query + " " + strings.Join(args.Entities, " "))
	}

	texts := []string{note}

	h, result, err := s.svc.SearchHits(ctx, kbservice.SearchHitsRequest{
		Tool:       ToolKAGQuery,
		Query:      query,
		Limit:      opts.Limit,
		SourceID:   args.SourceID,
		Mode:       opts.Mode,
		RecallMode: opts.RecallMode,
	})
	if err != nil {
		// Retrieval failing too is worth saying plainly, but it is still not a
		// protocol error: the client asked a question and gets an answer about
		// why there is no content.
		s.logger.Warn().Err(err).Msg("kag_query fallback retrieval failed")
		texts = append(texts, "Retrieval fallback also failed: "+err.Error())
		return textResult(texts...), nil, nil
	}
	// The stamp stays the first line of the response; the "graph: ..." note
	// follows it (AC-42).
	blocks := kbservice.RenderHandoverBlocks(h)
	if st := kbservice.StampLine(h); st != "" && len(blocks) > 0 && blocks[0] == st {
		texts = append([]string{st}, texts...)
		blocks = blocks[1:]
	}
	texts = append(texts, blocks...)

	if len(h.Passages) == 0 {
		noteText := "No results found for: " + query
		if result != nil && result.Note != "" {
			noteText += "\n\n" + result.Note
		}
		noteText += s.indexGuidance(ctx)
		texts = append(texts, noteText)
	}

	return textResult(texts...), nil, nil
}

// lineageAnswer turns the read side's fixed refusals into plain text answers:
// an AI asking about another connection's handover, or about a Conduit with
// lineage off, gets a sentence, not a protocol error.
func lineageAnswer(err error) (*mcp.CallToolResult, bool) {
	switch {
	case errors.Is(err, kbservice.ErrNotInSession), errors.Is(err, kbservice.ErrLineageOff):
		return textResult(err.Error()), true
	}
	return nil, false
}

// toolSourcesUsed lists this connection's handovers (phase 2). It hands out
// no passage text, so it is not itself logged.
func (s *Server) toolSourcesUsed(ctx context.Context, _ *mcp.CallToolRequest, args sourcesUsedArgs) (*mcp.CallToolResult, any, error) {
	s.touch()
	res, err := s.svc.SourcesUsed(ctx, kbservice.SourcesUsedRequest{
		ConnectionID:   s.connID,
		HandoverID:     args.HandoverID,
		Last:           args.Last,
		IncludeOmitted: args.IncludeOmitted,
		Page:           args.Page,
	})
	if err != nil {
		if r, ok := lineageAnswer(err); ok {
			return r, nil, nil
		}
		return nil, nil, err
	}
	return textResult(kbservice.RenderSourcesUsed(res)), nil, nil
}

// toolCheckAnswer checks an answer against this connection's handovers
// (phase 2). Its quotes go through the pipeline as an audit read.
func (s *Server) toolCheckAnswer(ctx context.Context, req *mcp.CallToolRequest, args checkAnswerArgs) (*mcp.CallToolResult, any, error) {
	s.touch()
	ctx = s.caller(ctx, toolClient(req), "")
	rep, err := s.svc.CheckAnswer(ctx, kbservice.CheckRequest{
		Answer:       args.Answer,
		ConnectionID: s.connID,
		HandoverID:   args.HandoverID,
	})
	if err != nil {
		if r, ok := lineageAnswer(err); ok {
			return r, nil, nil
		}
		return nil, nil, err
	}
	return textResult(kbservice.RenderCheckReport(rep)), nil, nil
}

// withStamp puts the stamp line first in a one-text response. It returns text
// unchanged when lineage is off (no stamp).
func withStamp(h *kbservice.Handover, text string) string {
	if st := kbservice.StampLine(h); st != "" {
		return st + "\n\n" + text
	}
	return text
}

// removeOverlaps removes overlapping content from chunks.
func removeOverlaps(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 {
		return parts[0]
	}

	result := parts[0]
	for i := 1; i < len(parts); i++ {
		// Find overlap between end of result and start of next part
		overlapLen := 0
		maxOverlap := min(len(result), len(parts[i]), 200) // Check up to 200 chars

		for j := 1; j <= maxOverlap; j++ {
			if strings.HasSuffix(result, parts[i][:j]) {
				overlapLen = j
			}
		}

		if overlapLen > 0 {
			result += parts[i][overlapLen:]
		} else {
			result += parts[i]
		}
	}

	return result
}
