package kb

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"github.com/simpleflo/conduit/internal/observability"
)

// Searcher provides full-text search over the knowledge base.
type Searcher struct {
	db     *sql.DB
	logger zerolog.Logger
}

// NewSearcher creates a new searcher.
func NewSearcher(db *sql.DB) *Searcher {
	return &Searcher{
		db:     db,
		logger: observability.Logger("kb.searcher"),
	}
}

// SearchOptions configures search behavior.
type SearchOptions struct {
	Limit     int      // Max results (default 10)
	Offset    int      // Pagination offset
	SourceIDs []string // Filter by source IDs
	MimeTypes []string // Filter by MIME types
	MinScore  float64  // Minimum BM25 score threshold

	// Highlight and ContextLen are kept for API compatibility and do nothing.
	// Phase 1 (B4): a hit's Snippet is always the WHOLE passage. The old
	// snippet kept 150 characters either side of the first matching word, so a
	// detail further along the passage -- the file name at character 838 of
	// 987, in the v2 audit -- never reached the caller. Trimming a response to
	// size is now the handover pipeline's job, which marks every cut.
	Highlight  bool
	ContextLen int

	// Phase 1 filters (kb_recall); see SearchFilter.
	DocumentIDs []string
	Kind        string
	Since       time.Time
	Until       time.Time
}

// filterArgs is the shared filter shape the lexical and vector paths push
// into SQL.
type filterArgs struct {
	SourceIDs   []string
	MimeTypes   []string
	DocumentIDs []string
	Kind        string
	Since       time.Time
	Until       time.Time
}

func (o SearchOptions) filter() filterArgs {
	return filterArgs{o.SourceIDs, o.MimeTypes, o.DocumentIDs, o.Kind, o.Since, o.Until}
}

// conditions renders the filter as SQL conditions over kb_documents d and
// kb_chunks c.
func (f filterArgs) conditions() ([]string, []any) {
	var conds []string
	var args []any
	in := func(col string, vals []string) {
		if len(vals) == 0 {
			return
		}
		conds = append(conds, col+" IN ("+strings.TrimSuffix(strings.Repeat("?,", len(vals)), ",")+")")
		for _, v := range vals {
			args = append(args, v)
		}
	}
	in("d.source_id", f.SourceIDs)
	in("d.mime_type", f.MimeTypes)
	in("d.document_id", f.DocumentIDs)
	if f.Kind != "" {
		conds = append(conds, "COALESCE(d.kind, 'document') = ?")
		args = append(args, f.Kind)
	}
	// Time filters apply to passages that have a time (conversation turns).
	// A passage overlaps [Since, Until] when it ends at or after Since and
	// starts at or before Until.
	if !f.Since.IsZero() {
		conds = append(conds, "c.ts_end >= ?")
		args = append(args, FormatChatTime(f.Since))
	}
	if !f.Until.IsZero() {
		conds = append(conds, "c.ts_start <= ?")
		args = append(args, FormatChatTime(f.Until))
	}
	return conds, args
}

// needsChunkJoin reports whether the filter reads kb_chunks columns.
func (f filterArgs) needsChunkJoin() bool { return !f.Since.IsZero() || !f.Until.IsZero() }

// active reports whether any filter is set.
func (f filterArgs) active() bool {
	return len(f.SourceIDs) > 0 || len(f.MimeTypes) > 0 || len(f.DocumentIDs) > 0 ||
		f.Kind != "" || !f.Since.IsZero() || !f.Until.IsZero()
}

// Search performs a full-text search over user-supplied text.
//
// The query is sanitized into a safe FTS5 expression first; see
// sanitizeFTSQuery. Callers that build FTS5 syntax themselves must use
// SearchExpr instead, or the sanitizer will quote their operators into
// literals.
func (s *Searcher) Search(ctx context.Context, query string, opts SearchOptions) (*SearchResult, error) {
	return s.SearchExpr(ctx, s.prepareFTSQuery(query), query, opts)
}

// SearchExpr runs an FTS5 MATCH expression the caller has already built.
//
// displayQuery is the human-readable query used for snippet highlighting and
// echoed back in the result; it may differ from ftsQuery.
//
// An empty expression matches nothing. It is reported as zero results rather
// than an error: `MATCH ”` is an FTS5 syntax error, and a query that sanitizes
// away to nothing is a user typing punctuation, not a fault.
func (s *Searcher) SearchExpr(ctx context.Context, ftsQuery, displayQuery string, opts SearchOptions) (*SearchResult, error) {
	start := time.Now()

	if opts.Limit <= 0 {
		opts.Limit = 10
	}
	if opts.ContextLen <= 0 {
		opts.ContextLen = 150
	}

	if strings.TrimSpace(ftsQuery) == "" {
		return &SearchResult{
			Results:    nil,
			TotalHits:  0,
			Query:      displayQuery,
			SearchTime: float64(time.Since(start).Milliseconds()),
		}, nil
	}

	// Build the search SQL
	sql, args := s.buildSearchSQL(ftsQuery, opts)

	rows, err := s.db.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("search query: %w", err)
	}
	defer rows.Close()

	var hits []SearchHit
	for rows.Next() {
		var hit SearchHit
		var score float64
		var metadata string

		var pos passageColumns
		if err := rows.Scan(append([]any{
			&hit.DocumentID, &hit.ChunkID, &hit.Path, &hit.Title,
			&hit.Snippet, &score, &metadata,
		}, pos.targets()...)...); err != nil {
			s.logger.Warn().Err(err).Msg("scan search result")
			continue
		}

		hit.Score = score
		json.Unmarshal([]byte(metadata), &hit.Metadata)
		pos.apply(&hit)

		hits = append(hits, hit)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate results: %w", err)
	}

	// Get total count
	totalHits := s.countResults(ctx, ftsQuery, opts)

	result := &SearchResult{
		Results:    hits,
		TotalHits:  totalHits,
		Query:      displayQuery,
		SearchTime: float64(time.Since(start).Milliseconds()),
	}

	s.logger.Debug().
		Str("query", displayQuery).
		Int("hits", len(hits)).
		Int("total", totalHits).
		Float64("time_ms", result.SearchTime).
		Msg("search completed")

	return result, nil
}

// ---------------------------------------------------------------------------
// FTS5 query construction
//
// Issues #70 and #75. The old approach was to DELETE every character FTS5 might
// treat as syntax and hope the remainder parsed. It did not:
//
//   - '.' was documented as dangerous and never actually stripped, so any query
//     containing a filename ("main.go"), a version ("v1.2.3") or a decimal
//     ("3.14") reached FTS5 as a bareword and failed with a syntax error. The
//     hybrid layer then swallowed the error and reported "no results".
//   - AND / OR / NOT / NEAR survived untouched, so a user searching for
//     "people NOT nation" silently got a boolean query instead of three words,
//     and a query of exactly "AND" was a syntax error.
//   - Apostrophes were replaced with spaces, splitting "summer's" into two
//     terms, one of which was the single letter "s".
//   - Hyphens were replaced with spaces, so "ASL-3" stopped being one thing.
//
// The fix is to quote instead of delete. Every token becomes an FTS5 string
// literal, which is exactly as expressive as a bareword for ordinary words (the
// unicode61 tokenizer splits the contents identically) but cannot be
// reinterpreted as syntax. Terms the user explicitly double-quoted stay
// phrases; everything else is just text.
// ---------------------------------------------------------------------------

// ftsToken is one unit of a user query.
type ftsToken struct {
	text string
	// phrase records that the user delimited this with double quotes and so
	// asked for a literal phrase match. Such a token never gets a wildcard.
	phrase bool
}

// splitFTSQuery splits raw user text into tokens.
//
// Text inside a balanced pair of double quotes becomes one phrase token.
// Everything else splits on whitespace. An unbalanced quote is not a phrase
// delimiter and is treated as an ordinary character -- which is the other half
// of issue #70: only a real, closed pair signals exact-phrase intent.
func splitFTSQuery(query string) []ftsToken {
	var toks []ftsToken
	rest := query

	for {
		open := strings.IndexByte(rest, '"')
		if open < 0 {
			return append(toks, bareFTSTokens(rest)...)
		}
		closeAt := strings.IndexByte(rest[open+1:], '"')
		if closeAt < 0 {
			// Unbalanced: no phrase here, just a stray character.
			return append(toks, bareFTSTokens(strings.ReplaceAll(rest, `"`, " "))...)
		}

		toks = append(toks, bareFTSTokens(rest[:open])...)
		if inner := strings.TrimSpace(rest[open+1 : open+1+closeAt]); inner != "" {
			toks = append(toks, ftsToken{text: inner, phrase: true})
		}
		rest = rest[open+1+closeAt+1:]
	}
}

// bareFTSTokens splits unquoted text on whitespace.
func bareFTSTokens(s string) []ftsToken {
	fields := strings.Fields(s)
	out := make([]ftsToken, 0, len(fields))
	for _, f := range fields {
		out = append(out, ftsToken{text: f})
	}
	return out
}

// quoteFTSToken renders one token as an FTS5 string literal.
//
// Every token is quoted, not just the ones containing obvious metacharacters.
// Quoting unconditionally is what makes the result total: there is no input for
// which this produces a syntax error, and no input for which a search term is
// reinterpreted as an operator. FTS5 escapes an embedded double quote by
// doubling it.
func quoteFTSToken(text string) string {
	return `"` + strings.ReplaceAll(text, `"`, `""`) + `"`
}

// ---------------------------------------------------------------------------
// Query scaffolding (issue #96)
//
// FTS5 joins juxtaposed terms with an implicit AND, so every token in a query
// is a hard conjunct: the chunk must contain all of them. That is the right
// rule for content words and the wrong rule for the words a human uses to
// SHAPE a question.
//
// "how do tokens expire" became `"how" "do" "tokens" "expire"*` and returned
// nothing, while "tokens expire" returned the document -- from the same
// knowledge base, about the same subject. The index cannot help here: kb_fts is
// created with tokenize='porter unicode61', which has no stopword list, so
// "how" and "do" are indexed and matched like any other word.
//
// Dropping these tokens from the conjunction is monotonically recall-widening:
// removing a conjunct can only ever return a superset of what the unfiltered
// query returned, so no query that worked before can start failing. BM25 then
// ranks on the content words that remain, which is what the user meant.
//
// This applies to the LEXICAL leg only. The semantic leg embeds the raw query
// text, where "how do" is real signal about the shape of the answer wanted, and
// it must keep seeing the sentence the user typed.
// ---------------------------------------------------------------------------

// queryScaffoldWords are the words dropped from a lexical conjunction when at
// least one other token survives.
//
// The list is deliberately restricted to interrogatives, the be/do/have
// auxiliaries, articles, high-frequency prepositions and determiners, and
// personal pronouns -- the closed-class function words that give a question its
// grammar. It contains no nouns, verbs or adjectives, because in a technical
// knowledge base almost any open-class word can be the subject of a document.
//
// Deliberately ABSENT:
//
//   - and / or / not / near: #75 pins these as literal search terms rather than
//     FTS5 operators, and a user who types them means them.
//   - the RFC-2119 modals may / must / should / shall: they are load-bearing
//     vocabulary in exactly the specification documents Conduit indexes.
//   - it / its: "IT" is a topic.
//
// A user who genuinely wants one of the words below as a search term can quote
// it; phrase tokens are never dropped.
var queryScaffoldWords = map[string]bool{
	// Interrogatives.
	"how": true, "what": true, "why": true, "when": true, "where": true,
	"which": true, "who": true, "whom": true, "whose": true,
	// Auxiliaries and copulas.
	"do": true, "does": true, "did": true, "is": true, "are": true, "was": true,
	"were": true, "be": true, "been": true, "being": true, "am": true,
	"has": true, "have": true, "had": true,
	// Articles and determiners.
	"a": true, "an": true, "the": true, "this": true, "that": true,
	"these": true, "those": true,
	// High-frequency prepositions and conjunctions of question form.
	"of": true, "to": true, "in": true, "on": true, "for": true, "with": true,
	"from": true, "at": true, "by": true, "about": true, "into": true,
	"than": true, "then": true, "there": true, "here": true, "if": true,
	// Personal pronouns.
	"i": true, "me": true, "my": true, "we": true, "our": true, "us": true,
	"you": true, "your": true, "they": true, "them": true, "their": true,
	"he": true, "him": true, "his": true, "she": true, "her": true,
}

// contentFTSTokens drops query-scaffolding words from a lexical token stream.
//
// Two invariants make this safe:
//
//   - A token the user double-quoted is never dropped. Quoting is how the
//     existing design (#70, #75) says "I mean this literally", and it is the
//     escape hatch for anyone searching for the word "how" itself.
//   - If filtering would leave nothing, the original tokens are returned
//     unchanged. A search for "the" is a search for "the", not a search for
//     everything.
func contentFTSTokens(toks []ftsToken) []ftsToken {
	kept := make([]ftsToken, 0, len(toks))
	for _, tk := range toks {
		if !tk.phrase && queryScaffoldWords[strings.ToLower(tk.text)] {
			continue
		}
		kept = append(kept, tk)
	}
	if len(kept) == 0 {
		return toks
	}
	return kept
}

// sanitizeFTSQuery turns user text into a safe FTS5 MATCH expression.
//
// Tokens are joined with a space, which FTS5 reads as an implicit AND -- the
// same semantics the old sanitizer produced. The result is either a valid
// expression or the empty string, never something FTS5 will reject.
//
// Query scaffolding is dropped first: see contentFTSTokens and #96.
func sanitizeFTSQuery(query string) string {
	toks := contentFTSTokens(splitFTSQuery(query))
	parts := make([]string, 0, len(toks))
	for _, tk := range toks {
		parts = append(parts, quoteFTSToken(tk.text))
	}
	return strings.Join(parts, " ")
}

// prepareFTSQuery sanitizes user text and adds a prefix wildcard to the final
// token, so that a partially typed last word still matches.
//
// A token the user quoted is left exact: they asked for that literal text.
//
// Query scaffolding is dropped first (#96), so the wildcard lands on the last
// CONTENT word rather than on a trailing "the".
func (s *Searcher) prepareFTSQuery(query string) string {
	toks := contentFTSTokens(splitFTSQuery(query))
	if len(toks) == 0 {
		return ""
	}

	parts := make([]string, 0, len(toks))
	for i, tk := range toks {
		q := quoteFTSToken(tk.text)
		if i == len(toks)-1 && !tk.phrase && ftsPrefixable(tk.text) {
			q += "*"
		}
		parts = append(parts, q)
	}
	return strings.Join(parts, " ")
}

// ftsPrefixable reports whether a trailing wildcard is worth adding. A
// single-character term would match almost everything, and a term with no
// alphanumeric content has nothing to prefix.
func ftsPrefixable(term string) bool {
	if utf8.RuneCountInString(term) < 2 {
		return false
	}
	for _, r := range term {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// passageColumnsSQL selects where a passage sits and when it is from. Every
// search path reads the same columns so every hit carries the same fields.
// It needs kb_chunks as c and kb_documents as d.
const passageColumnsSQL = `
			c.chunk_index,
			COALESCE(d.chunk_count, 0),
			COALESCE(d.kind, 'document'),
			COALESCE(d.mime_type, ''),
			COALESCE(c.turn_start, 0),
			COALESCE(c.turn_end, 0),
			COALESCE(c.turn_part, 0),
			COALESCE(c.ts_start, ''),
			COALESCE(c.ts_end, ''),
			COALESCE(d.modified_at, ''),
			COALESCE(c.start_char, 0),
			COALESCE(c.end_char, 0)`

// passageColumns receives passageColumnsSQL.
type passageColumns struct {
	index, total                 int
	kind, mime                   string
	turnStart, turnEnd, turnPart int
	tsStart, tsEnd, modified     string
	startChar, endChar           int
}

func (p *passageColumns) targets() []any {
	return []any{&p.index, &p.total, &p.kind, &p.mime, &p.turnStart, &p.turnEnd, &p.turnPart,
		&p.tsStart, &p.tsEnd, &p.modified, &p.startChar, &p.endChar}
}

func (p *passageColumns) apply(h *SearchHit) {
	h.ChunkIndex = p.index
	h.ChunkTotal = p.total
	h.Kind = p.kind
	h.MimeType = p.mime
	h.TurnStart, h.TurnEnd, h.TurnPart = p.turnStart, p.turnEnd, p.turnPart
	h.TsStart = ParseStoredTime(p.tsStart)
	h.TsEnd = ParseStoredTime(p.tsEnd)
	h.ModifiedAt = parseModTime(p.modified)
	h.StartChar, h.EndChar = p.startChar, p.endChar
}

// buildSearchSQL constructs the search query with filters.
func (s *Searcher) buildSearchSQL(ftsQuery string, opts SearchOptions) (string, []interface{}) {
	var args []interface{}
	args = append(args, ftsQuery)

	sql := `
		SELECT
			f.document_id,
			f.chunk_id,
			f.path,
			f.title,
			c.content as snippet,
			bm25(kb_fts, 1.0, 0.75, 0.5) as score,
			COALESCE(c.metadata, '{}') as metadata,` + passageColumnsSQL + `
		FROM kb_fts f
		JOIN kb_chunks c ON f.chunk_id = c.chunk_id
		JOIN kb_documents d ON f.document_id = d.document_id
		WHERE kb_fts MATCH ?
	`

	conds, fargs := opts.filter().conditions()
	for _, c := range conds {
		sql += " AND " + c
	}
	args = append(args, fargs...)

	// Add score threshold
	if opts.MinScore > 0 {
		sql += " AND bm25(kb_fts, 1.0, 0.75, 0.5) < ?"
		args = append(args, -opts.MinScore) // BM25 returns negative scores
	}

	// Order by relevance (BM25 returns negative, so ASC for highest relevance)
	sql += " ORDER BY score ASC"

	// Add pagination
	sql += " LIMIT ? OFFSET ?"
	args = append(args, opts.Limit, opts.Offset)

	return sql, args
}

// countResults returns the total number of matching results.
func (s *Searcher) countResults(ctx context.Context, ftsQuery string, opts SearchOptions) int {
	var args []interface{}
	args = append(args, ftsQuery)

	f := opts.filter()
	sql := `
		SELECT COUNT(*)
		FROM kb_fts f
		JOIN kb_documents d ON f.document_id = d.document_id`
	if f.needsChunkJoin() {
		sql += `
		JOIN kb_chunks c ON f.chunk_id = c.chunk_id`
	}
	sql += `
		WHERE kb_fts MATCH ?
	`
	conds, fargs := f.conditions()
	for _, c := range conds {
		sql += " AND " + c
	}
	args = append(args, fargs...)

	var count int
	s.db.QueryRowContext(ctx, sql, args...).Scan(&count)
	return count
}

// SearchByPath searches for documents by path prefix.
func (s *Searcher) SearchByPath(ctx context.Context, pathPrefix string, limit int) ([]Document, error) {
	if limit <= 0 {
		limit = 20
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT document_id, source_id, path, title, mime_type, size,
		       modified_at, indexed_at, hash, metadata, chunk_count
		FROM kb_documents
		WHERE path LIKE ?
		ORDER BY path
		LIMIT ?
	`, pathPrefix+"%", limit)
	if err != nil {
		return nil, fmt.Errorf("query by path: %w", err)
	}
	defer rows.Close()

	var docs []Document
	for rows.Next() {
		var doc Document
		var modifiedAt, indexedAt sql.NullString
		var metadata string

		if err := rows.Scan(
			&doc.DocumentID, &doc.SourceID, &doc.Path, &doc.Title, &doc.MimeType,
			&doc.Size, &modifiedAt, &indexedAt, &doc.Hash, &metadata, &doc.ChunkCount,
		); err != nil {
			continue
		}

		if modifiedAt.Valid {
			doc.ModifiedAt, _ = time.Parse("2006-01-02 15:04:05", modifiedAt.String)
		}
		if indexedAt.Valid {
			doc.IndexedAt, _ = time.Parse("2006-01-02 15:04:05", indexedAt.String)
		}
		json.Unmarshal([]byte(metadata), &doc.Metadata)

		docs = append(docs, doc)
	}

	return docs, rows.Err()
}

// Suggest provides search suggestions based on indexed content.
func (s *Searcher) Suggest(ctx context.Context, prefix string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 5
	}

	// Quote the prefix before appending the wildcard. This path used to
	// concatenate raw user input with '*' and hand it straight to FTS5, so
	// "lant(ern" was a syntax error rather than a miss (issue #75).
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return nil, nil
	}
	ftsQuery := quoteFTSToken(prefix)
	if ftsPrefixable(prefix) {
		ftsQuery += "*"
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT title
		FROM kb_fts
		WHERE kb_fts MATCH ?
		LIMIT ?
	`, ftsQuery, limit)
	if err != nil {
		return nil, fmt.Errorf("suggest query: %w", err)
	}
	defer rows.Close()

	var suggestions []string
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err == nil {
			suggestions = append(suggestions, title)
		}
	}

	return suggestions, rows.Err()
}
