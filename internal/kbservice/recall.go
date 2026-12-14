package kbservice

// The recall service (phase 1): search past conversations, read the passages
// around a hit, page through a long thread, and the search paths the MCP
// tools share. Every method returns a delivered Handover; front ends only
// render it.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/simpleflo/conduit/internal/kb"
)

// ErrPassageNotFound is the fixed answer to an unknown passage or document ID.
// It does not repeat the input (AC-27): a probing or mistyped ID learns only
// that it did not match.
var ErrPassageNotFound = errors.New("no stored passage or conversation has that id. " +
	"Copy passage_id or document_id exactly from a kb_search, kb_recall or kb_get_passages hit")

// ErrPassagesForm is returned when a passage read names no form or several.
var ErrPassagesForm = errors.New("kb_get_passages needs exactly one form: passage_id (with optional before/after), " +
	"or document_id with from_turn and to_turn, or document_id with start and count")

// ---------------------------------------------------------------------------
// kb_recall
// ---------------------------------------------------------------------------

// RecallRequest is one kb_recall call.
type RecallRequest struct {
	Query      string
	Limit      int    // default 8, max 30
	DocumentID string // search inside one conversation only
	Since      string // ISO date or time; only turns on or after it
	Until      string // ISO date or time; only turns on or before it (a date means the whole day)
	Context    int    // passages before and after each hit; default 0, max 2
	MaxChars   int    // response budget; default 12,000, max 40,000
}

// Recall searches past conversations only. Hits are word-for-word passages
// with speaker, turn numbers and date.
func (s *Service) Recall(ctx context.Context, req RecallRequest) (*Handover, error) {
	if strings.TrimSpace(req.Query) == "" {
		return nil, fmt.Errorf("query is required")
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 8
	}
	if limit > 30 {
		limit = 30
	}
	ctxN := req.Context
	if ctxN < 0 {
		ctxN = 0
	}
	if ctxN > 2 {
		ctxN = 2
	}
	since, err := parseDateArg(req.Since, false)
	if err != nil {
		return nil, fmt.Errorf("since: %w", err)
	}
	until, err := parseDateArg(req.Until, true)
	if err != nil {
		return nil, fmt.Errorf("until: %w", err)
	}

	filter := kb.SearchFilter{Kind: kb.DocumentKindConversation, Since: since, Until: until}
	if req.DocumentID != "" {
		filter.DocumentIDs = []string{strings.TrimSpace(req.DocumentID)}
	}
	res, err := s.hybrid.SearchWithFallback(ctx, req.Query, kb.HybridSearchOptions{
		Limit:      limit,
		Mode:       kb.HybridModeAuto,
		RecallMode: kb.RecallModeBalanced,
		Filter:     filter,
	})
	if err != nil {
		return nil, fmt.Errorf("recall: %w", err)
	}

	h := &Handover{Tool: "kb_recall", Query: req.Query, MaxChars: req.MaxChars}
	if note := DegradedNote(res); note != "" {
		h.Notes = append(h.Notes, note)
	}
	seen := map[string]bool{}
	for rank, hit := range res.Results {
		if seen[hit.ChunkID] {
			// Already shown as context of an earlier hit: it is still a hit,
			// and keeps its rank (and the budget protection that goes with it).
			for i := range h.Passages {
				if h.Passages[i].ID == hit.ChunkID && h.Passages[i].HitRank == 0 {
					h.Passages[i].HitRank = rank + 1
					h.Passages[i].Score = hit.Score
				}
			}
			continue
		}
		if ctxN == 0 {
			seen[hit.ChunkID] = true
			p := passageFromHit(hit)
			p.HitRank = rank + 1
			h.Passages = append(h.Passages, p)
			continue
		}
		around, err := s.readRange(ctx, hit.DocumentID, hit.ChunkIndex-ctxN, hit.ChunkIndex+ctxN)
		if err != nil {
			return nil, err
		}
		for _, p := range around {
			if seen[p.ID] {
				continue
			}
			seen[p.ID] = true
			if p.ID == hit.ChunkID {
				p.Score = hit.Score
				p.HitRank = rank + 1
			}
			h.Passages = append(h.Passages, p)
		}
	}
	if err := s.fillPartCounts(ctx, h.Passages); err != nil {
		return nil, err
	}
	return s.Deliver(ctx, h)
}

// parseDateArg accepts an ISO date (2026-11-03) or an RFC 3339 time. For an
// end bound, a bare date means the end of that day.
func parseDateArg(v string, end bool) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		if end {
			t = t.Add(24*time.Hour - time.Millisecond)
		}
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("want an ISO date such as 2026-11-03, or a time such as 2026-11-03T14:00:00Z")
}

// ---------------------------------------------------------------------------
// kb_get_passages
// ---------------------------------------------------------------------------

// PassagesRequest is one kb_get_passages call. Give exactly one form:
//
//	around a hit:  PassageID, Before, After (default 2 each, max 10)
//	by turns:      DocumentID, FromTurn, ToTurn
//	by position:   DocumentID, Start, Count (default 20, max 100)
type PassagesRequest struct {
	PassageID string
	Before    int
	After     int

	DocumentID string
	FromTurn   int
	ToTurn     int

	Start int
	Count int

	MaxChars int
}

// Passages reads passages around a hit, by turn range, or by position. Every
// form stops before the size budget; when text remains, Next says where to
// continue.
func (s *Service) Passages(ctx context.Context, req PassagesRequest) (*Handover, error) {
	byTurns := req.FromTurn > 0 || req.ToTurn > 0
	forms := 0
	if req.PassageID != "" {
		forms++
	}
	if req.DocumentID != "" {
		forms++
	}
	if forms != 1 || (req.PassageID != "" && byTurns) {
		return nil, ErrPassagesForm
	}

	var candidates []Passage
	var docID string
	switch {
	case req.PassageID != "":
		before, after := clampNeighbours(req.Before), clampNeighbours(req.After)
		var idx int
		err := s.db.QueryRowContext(ctx, `SELECT document_id, chunk_index FROM kb_chunks WHERE chunk_id = ?`,
			strings.TrimSpace(req.PassageID)).Scan(&docID, &idx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrPassageNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("look up passage: %w", err)
		}
		candidates, err = s.readRange(ctx, docID, idx-before, idx+after)
		if err != nil {
			return nil, err
		}

	case byTurns:
		docID = strings.TrimSpace(req.DocumentID)
		if err := s.requireDocument(ctx, docID); err != nil {
			return nil, err
		}
		from, to := req.FromTurn, req.ToTurn
		if from <= 0 {
			from = 1
		}
		if to <= 0 || to < from {
			to = from
		}
		var err error
		candidates, err = s.readWhere(ctx, docID, `c.turn_end >= ? AND c.turn_start <= ?`, from, to)
		if err != nil {
			return nil, err
		}

	default:
		docID = strings.TrimSpace(req.DocumentID)
		if err := s.requireDocument(ctx, docID); err != nil {
			return nil, err
		}
		start := req.Start
		if start < 0 {
			start = 0
		}
		count := req.Count
		if count <= 0 {
			count = 20
		}
		if count > 100 {
			count = 100
		}
		var err error
		candidates, err = s.readRange(ctx, docID, start, start+count-1)
		if err != nil {
			return nil, err
		}
	}

	h := &Handover{Tool: "kb_get_passages", Kind: KindRead, MaxChars: clampMaxChars(req.MaxChars), NoBudget: true}
	used := 0
	for i, p := range candidates {
		n := utf8.RuneCountInString(p.Text)
		if i > 0 && used+n > h.MaxChars {
			h.Next = &NextPage{DocumentID: docID, Start: p.Index}
			break
		}
		used += n
		h.Passages = append(h.Passages, p)
	}
	// A position read that filled its count may still have passages after it.
	if h.Next == nil && len(h.Passages) > 0 {
		last := h.Passages[len(h.Passages)-1]
		if last.Index+1 < last.Total && req.PassageID == "" && !byTurns {
			h.Next = &NextPage{DocumentID: docID, Start: last.Index + 1}
		}
	}
	if err := s.fillPartCounts(ctx, h.Passages); err != nil {
		return nil, err
	}
	return s.Deliver(ctx, h)
}

func clampNeighbours(n int) int {
	if n <= 0 {
		return 2
	}
	if n > 10 {
		return 10
	}
	return n
}

func (s *Service) requireDocument(ctx context.Context, docID string) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM kb_documents WHERE document_id = ?`, docID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) || docID == "" {
		return ErrPassageNotFound
	}
	return err
}

// readRange reads passages from..to (inclusive, by position) of a document.
func (s *Service) readRange(ctx context.Context, docID string, from, to int) ([]Passage, error) {
	if from < 0 {
		from = 0
	}
	return s.readWhere(ctx, docID, `c.chunk_index BETWEEN ? AND ?`, from, to)
}

// readWhere reads a document's passages matching cond, in order.
func (s *Service) readWhere(ctx context.Context, docID, cond string, args ...any) ([]Passage, error) {
	q := `SELECT c.chunk_id, c.chunk_index, c.content, COALESCE(c.start_char, 0), COALESCE(c.end_char, 0),
	             COALESCE(c.turn_start, 0), COALESCE(c.turn_end, 0), COALESCE(c.turn_part, 0),
	             COALESCE(c.ts_start, ''), COALESCE(c.ts_end, ''),
	             d.document_id, COALESCE(d.title, ''), d.path, COALESCE(d.kind, 'document'), COALESCE(d.mime_type, ''),
	             COALESCE(d.chunk_count, 0), COALESCE(d.modified_at, '')
	      FROM kb_chunks c JOIN kb_documents d ON d.document_id = c.document_id
	      WHERE c.document_id = ? AND ` + cond + ` ORDER BY c.chunk_index`
	rows, err := s.db.QueryContext(ctx, q, append([]any{docID}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("read passages: %w", err)
	}
	defer rows.Close()
	var out []Passage
	for rows.Next() {
		var p Passage
		var tsStart, tsEnd, modified string
		if err := rows.Scan(&p.ID, &p.Index, &p.Text, &p.StartChar, &p.EndChar,
			&p.TurnStart, &p.TurnEnd, &p.TurnPart, &tsStart, &tsEnd,
			&p.DocumentID, &p.Title, &p.Path, &p.Kind, &p.MimeType, &p.Total, &modified); err != nil {
			return nil, fmt.Errorf("scan passage: %w", err)
		}
		p.EndIndex = p.Index
		p.TsStart = kb.ParseStoredTime(tsStart)
		p.TsEnd = kb.ParseStoredTime(tsEnd)
		p.Modified = parseStoredModTime(modified)
		out = append(out, p)
	}
	return out, rows.Err()
}

// fillPartCounts sets PartCount on passages that are parts of a split turn,
// so the position line can say "part 2/8".
func (s *Service) fillPartCounts(ctx context.Context, ps []Passage) error {
	cache := map[string]int{}
	for i := range ps {
		if ps[i].TurnPart == 0 {
			continue
		}
		key := ps[i].DocumentID + "#" + itoa(ps[i].TurnStart)
		n, ok := cache[key]
		if !ok {
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_chunks WHERE document_id = ? AND turn_start = ? AND turn_part > 0`,
				ps[i].DocumentID, ps[i].TurnStart).Scan(&n); err != nil {
				return fmt.Errorf("count turn parts: %w", err)
			}
			cache[key] = n
		}
		ps[i].PartCount = n
	}
	return nil
}

// ---------------------------------------------------------------------------
// kb_search, kb_lexical_search and kag_query's fallback
// ---------------------------------------------------------------------------

// SearchHitsRequest is one hit-list search.
type SearchHitsRequest struct {
	Tool       string // the calling tool, recorded on the handover
	Query      string
	Limit      int // default 10, max 50
	SourceID   string
	Mode       kb.HybridSearchMode
	RecallMode kb.RecallMode
	Lexical    bool // raw FTS5/BM25, no fusion (kb_lexical_search)
	MaxChars   int
}

// SearchHits runs a search and delivers the hits. The second result is the
// hybrid search result (nil for a lexical search), for callers that report
// degraded mode or the empty-result note.
func (s *Service) SearchHits(ctx context.Context, req SearchHitsRequest) (*Handover, *kb.HybridSearchResult, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	h := &Handover{Tool: req.Tool, Query: req.Query, MaxChars: req.MaxChars}

	if req.Lexical {
		opts := kb.SearchOptions{Limit: limit, Highlight: true}
		if req.SourceID != "" {
			opts.SourceIDs = []string{req.SourceID}
		}
		res, err := s.searcher.Search(ctx, req.Query, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("lexical search: %w", err)
		}
		for _, hit := range res.Results {
			h.Passages = append(h.Passages, passageFromHit(hit))
		}
		if err := s.fillPartCounts(ctx, h.Passages); err != nil {
			return nil, nil, err
		}
		out, err := s.Deliver(ctx, h)
		return out, nil, err
	}

	opts := kb.HybridSearchOptions{Limit: limit, Mode: req.Mode, RecallMode: req.RecallMode}
	if opts.Mode == "" {
		opts.Mode = kb.HybridModeFusion
	}
	if opts.RecallMode == "" {
		opts.RecallMode = kb.RecallModeBalanced
	}
	if req.SourceID != "" {
		opts.Filter.SourceIDs = []string{req.SourceID}
	}
	res, err := s.hybrid.SearchWithFallback(ctx, req.Query, opts)
	if err != nil {
		return nil, res, fmt.Errorf("search: %w", err)
	}
	if note := DegradedNote(res); note != "" {
		h.Notes = append(h.Notes, note)
	}
	for _, hit := range res.Results {
		h.Passages = append(h.Passages, passageFromHit(hit))
	}
	if err := s.fillPartCounts(ctx, h.Passages); err != nil {
		return nil, res, err
	}
	out, err := s.Deliver(ctx, h)
	return out, res, err
}

// DegradedNote renders the degraded-mode banner for a hybrid result, or ""
// when nothing failed. An AI client can detect it by matching
// "retrieval: degraded".
func DegradedNote(res *kb.HybridSearchResult) string {
	if res == nil || !res.DegradedMode {
		return ""
	}
	reason := res.Note
	if reason == "" {
		reason = "A retrieval strategy was unavailable for this query."
	}
	return "retrieval: degraded\n\n" + reason + "\n\n" +
		"The results below come from the remaining strategies and may be less complete than usual."
}

// ---------------------------------------------------------------------------
// kb_search_with_context
// ---------------------------------------------------------------------------

// ContextSearchRequest is one prompt-ready search.
type ContextSearchRequest struct {
	Query      string
	SourceID   string
	Limit      int // documents; default 5
	Mode       kb.HybridSearchMode
	RecallMode kb.RecallMode
	MaxChars   int
}

// ContextSearch returns prompt-ready results: best documents first, each with
// its excerpts. Neighbouring passages are merged; each excerpt keeps its own
// position and passage IDs.
func (s *Service) ContextSearch(ctx context.Context, req ContextSearchRequest) (*Handover, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 5
	}
	opts := kb.HybridSearchOptions{Limit: limit * 3, Mode: req.Mode, RecallMode: req.RecallMode}
	if opts.Mode == "" {
		opts.Mode = kb.HybridModeFusion
	}
	if opts.RecallMode == "" {
		opts.RecallMode = kb.RecallModeBalanced
	}
	if req.SourceID != "" {
		opts.Filter.SourceIDs = []string{req.SourceID}
	}
	res, err := s.hybrid.SearchWithFallback(ctx, req.Query, opts)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}

	totals := map[string]int{}
	modified := map[string]time.Time{}
	mimes := map[string]string{}
	for _, hit := range res.Results {
		totals[hit.DocumentID] = hit.ChunkTotal
		modified[hit.DocumentID] = hit.ModifiedAt
		mimes[hit.DocumentID] = hit.MimeType
	}
	processed := kb.NewResultProcessor().ProcessResults(res.Results)
	if len(processed) > limit {
		processed = processed[:limit]
	}

	h := &Handover{Tool: "kb_search_with_context", Query: req.Query, MaxChars: req.MaxChars}
	if note := DegradedNote(res); note != "" {
		h.Notes = append(h.Notes, note)
	}
	for i, pr := range processed {
		group := i + 1
		h.Docs = append(h.Docs, ContextDoc{
			Group: group, DocumentID: pr.DocumentID, Title: pr.Title, Path: pr.Path,
			File: pr.Source.File, Page: pr.Source.Page, Section: pr.Source.Section, Score: pr.Score,
		})
		for _, ex := range pr.Excerpts {
			h.Passages = append(h.Passages, Passage{
				ID:         ex.ChunkIDs[0],
				ChunkIDs:   ex.ChunkIDs,
				DocumentID: pr.DocumentID,
				Title:      pr.Title,
				Path:       pr.Path,
				Kind:       pr.Kind,
				MimeType:   mimes[pr.DocumentID],
				Index:      ex.Start,
				EndIndex:   ex.End,
				Total:      totals[pr.DocumentID],
				TurnStart:  ex.TurnStart,
				TurnEnd:    ex.TurnEnd,
				TsStart:    ex.TsStart,
				TsEnd:      ex.TsEnd,
				Modified:   modified[pr.DocumentID],
				Score:      pr.Score,
				Text:       ex.Text,
				Group:      group,
				HitRank:    excerptRank(pr, ex, group),
			})
		}
	}
	out, err := s.Deliver(ctx, h)
	if err != nil {
		return nil, err
	}
	// The budget may have dropped every excerpt of a document; drop its
	// header too so the response never shows an empty section.
	keep := map[int]bool{}
	for _, p := range out.Passages {
		keep[p.Group] = true
	}
	docs := out.Docs[:0]
	for _, d := range out.Docs {
		if keep[d.Group] {
			docs = append(docs, d)
		}
	}
	out.Docs = docs
	return out, nil
}

// excerptRank gives the excerpt holding a document's best passage the
// document's rank, so the budget protects the top three DOCUMENTS of a
// prompt-ready response rather than the first three excerpts (which can all
// come from one document).
func excerptRank(pr kb.ProcessedResult, ex kb.Excerpt, group int) int {
	best := pr.Excerpts[0]
	for _, e := range pr.Excerpts {
		if len(e.ChunkIDs) > len(best.ChunkIDs) {
			best = e
		}
	}
	if ex.Start == best.Start {
		return group
	}
	return 0
}

// ---------------------------------------------------------------------------
// kb_get_document
// ---------------------------------------------------------------------------

// DocumentPageChars is how much of a document kb_get_document returns at once.
const DocumentPageChars = 20000

// DocumentPage is a kb_get_document answer.
type DocumentPage struct {
	Doc        *kb.Document
	Body       string
	TotalChars int
	Truncated  bool
	Notice     string

	// Phase 2 (P2-B4): which passages the page shows, so an AI that reads a
	// whole document can still cite one. The last may be only partly shown.
	FirstPassageID string
	LastPassageID  string
	PassagesShown  int
	PassagesTotal  int
	// HandoverID names the logged handover ("" with lineage off).
	HandoverID string
	// Handover is the delivered handover (for the stamp line).
	Handover *Handover
}

// PassageLine is the line kb_get_document prints under its header (P2-B4).
func (p *DocumentPage) PassageLine() string {
	if p.PassagesShown == 0 {
		return "Passages: none"
	}
	if p.PassagesShown == 1 {
		return fmt.Sprintf("Passages: 1 of %d (%s)", p.PassagesTotal, p.FirstPassageID)
	}
	return fmt.Sprintf("Passages: %d of %d (%s to %s)", p.PassagesShown, p.PassagesTotal, p.FirstPassageID, p.LastPassageID)
}

// DocumentText returns a document's text: whole up to 20,000 characters,
// exactly as v2 returned it; beyond that the first 20,000 characters and a
// notice with the total size and the kb_get_passages call that continues
// (B8). Exactly one of documentID and path must be given. A path that is not
// indexed returns kb.ErrDocumentNotFound.
//
// P2-B6: the passage the page ends inside is trimmed to what the page shows
// BEFORE the handover is delivered, because the log records inside Deliver.
// So the logged texts, joined, are exactly the body shown, and that last
// passage is logged as cut.
func (s *Service) DocumentText(ctx context.Context, documentID, path string) (*DocumentPage, error) {
	var doc *kb.Document
	var err error
	if documentID != "" {
		doc, err = s.indexer.GetDocument(ctx, documentID)
	} else {
		doc, err = s.indexer.GetDocumentByPath(ctx, path)
	}
	if err != nil {
		return nil, err
	}
	chunks, err := s.indexer.GetChunks(ctx, doc.DocumentID)
	if err != nil {
		return nil, fmt.Errorf("get chunks: %w", err)
	}
	conversation := doc.Kind == kb.DocumentKindConversation
	join := func(cs []kb.Chunk) string {
		if conversation {
			return kb.JoinPassages(cs)
		}
		parts := make([]string, len(cs))
		for i, c := range cs {
			parts[i] = c.Content
		}
		return joinDocumentChunks(parts)
	}

	// Decide what the page shows: every passage when the whole document fits;
	// otherwise the passages up to the one the 20,000th character falls in,
	// with that one trimmed so the join is exactly the first 20,000 characters.
	full := join(chunks)
	total := utf8.RuneCountInString(full)
	shown := chunks
	cutChars := 0
	if total > DocumentPageChars {
		k := 0
		for k < len(chunks) && utf8.RuneCountInString(join(chunks[:k+1])) < DocumentPageChars {
			k++
		}
		if k >= len(chunks) {
			k = len(chunks) - 1
		}
		shown = append([]kb.Chunk(nil), chunks[:k+1]...)
		last := []rune(shown[k].Content)
		lo, hi := 0, len(last)
		for lo < hi { // smallest prefix whose join reaches the page size
			mid := (lo + hi) / 2
			shown[k].Content = string(last[:mid])
			if utf8.RuneCountInString(join(shown)) >= DocumentPageChars {
				hi = mid
			} else {
				lo = mid + 1
			}
		}
		shown[k].Content = string(last[:lo])
		cutChars = len(last) - lo
		if lo == 0 {
			shown = shown[:k]
			cutChars = 0
		}
	}

	h := &Handover{Tool: "kb_get_document", Kind: KindRead, NoBudget: true}
	for i, c := range shown {
		p := Passage{ID: c.ChunkID, DocumentID: doc.DocumentID, Title: doc.Title, Path: doc.Path, Index: c.Index,
			EndIndex: c.Index, Total: len(chunks), Kind: doc.Kind, MimeType: doc.MimeType,
			StartChar: c.StartChar, EndChar: c.EndChar, TurnStart: c.TurnStart, TurnEnd: c.TurnEnd, TurnPart: c.TurnPart,
			TsStart: c.TsStart, TsEnd: c.TsEnd, Modified: doc.ModifiedAt, Text: c.Content}
		if i == len(shown)-1 && cutChars > 0 {
			p.CutChars = cutChars
		}
		h.Passages = append(h.Passages, p)
	}
	h, err = s.Deliver(ctx, h)
	if err != nil {
		return nil, err
	}

	delivered := make([]kb.Chunk, len(h.Passages))
	for i, p := range h.Passages {
		delivered[i] = kb.Chunk{Content: p.Text, StartChar: p.StartChar, EndChar: p.EndChar, Index: p.Index}
	}
	body := join(delivered)
	page := &DocumentPage{Doc: doc, TotalChars: total, HandoverID: h.ID, Handover: h,
		PassagesShown: len(h.Passages), PassagesTotal: len(chunks)}
	if len(h.Passages) > 0 {
		page.FirstPassageID = h.Passages[0].ID
		page.LastPassageID = h.Passages[len(h.Passages)-1].ID
	}
	if total <= DocumentPageChars {
		page.Body = body
		return page, nil
	}
	page.Truncated = true
	// A policy filter (phase 3) may lengthen text; the page never grows past its size.
	if utf8.RuneCountInString(body) > DocumentPageChars {
		body = string([]rune(body)[:DocumentPageChars])
	}
	page.Body = body
	// Continue at the first passage not wholly shown.
	next := len(chunks)
	if n := len(h.Passages); n > 0 {
		last := h.Passages[n-1]
		next = last.Index + 1
		if last.CutChars > 0 {
			next = last.Index
		}
	}
	page.Notice = fmt.Sprintf("[This document is %d characters long; this is the first %d. "+
		"Continue with kb_get_passages document_id=%s start=%d, or search inside it with kb_recall document_id=%s.]",
		page.TotalChars, DocumentPageChars, doc.DocumentID, next, doc.DocumentID)
	return page, nil
}

// joinDocumentChunks rebuilds a document from its overlapping passages
// exactly as v2's kb_get_document did, so small documents are byte-for-byte
// unchanged (AC-26).
func joinDocumentChunks(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 {
		return parts[0]
	}
	result := parts[0]
	for i := 1; i < len(parts); i++ {
		overlapLen := 0
		maxOverlap := min(len(result), len(parts[i]), 200)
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

func parseStoredModTime(s string) time.Time {
	if t, err := time.Parse("2006-01-02 15:04:05.000000000", s); err == nil {
		return t
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.Local); err == nil {
		return t
	}
	return time.Time{}
}

func itoa(i int) string { return fmt.Sprintf("%d", i) }
