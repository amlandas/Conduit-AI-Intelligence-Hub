package kbservice

// The read side of lineage (phase 2): list, show and search the handover log,
// and answer "what did you base that on?" (kb_sources_used). Readers never
// write. Anything that prints sent text again (show --text, the answer check)
// goes back through Deliver as an audit read, so phase 3's filter sees it.

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// HandoverRecord is one logged handover.
type HandoverRecord struct {
	ID             string       `json:"handover_id"`
	Seq            int64        `json:"seq"`
	TS             time.Time    `json:"ts"`
	FrontEnd       string       `json:"front_end"`
	Tool           string       `json:"tool"`
	ClientName     string       `json:"client_name"`
	ClientVersion  string       `json:"client_version"`
	ConnectionID   string       `json:"connection_id"`
	ConduitVersion string       `json:"conduit_version"`
	Query          string       `json:"query"`
	Kind           string       `json:"kind"`
	SentCount      int          `json:"sent_count"`
	OmittedCount   int          `json:"omitted_count"`
	WithheldCount  int          `json:"withheld_count"`
	CharsSent      int          `json:"chars_sent"`
	PolicyID       string       `json:"policy_id,omitempty"`
	GapBefore      int          `json:"gap_before"`
	PrevHash       string       `json:"prev_hash"`
	EntryHash      string       `json:"entry_hash"`
	Items          []ItemRecord `json:"items,omitempty"`

	tsRaw string
}

// ItemRecord is one passage (or graph entity) of a logged handover.
type ItemRecord struct {
	Seq         int    `json:"seq"`
	ChunkID     string `json:"passage_id"`
	DocumentID  string `json:"document_id"`
	Path        string `json:"path"`
	Title       string `json:"title"`
	ChunkIndex  int    `json:"position"`
	TurnStart   int    `json:"turn_start,omitempty"`
	TurnEnd     int    `json:"turn_end,omitempty"`
	StartChar   int    `json:"start_char,omitempty"`
	EndChar     int    `json:"end_char,omitempty"`
	PassageDate string `json:"date,omitempty"`
	HitRank     int    `json:"hit_rank"`
	Status      string `json:"status"`
	CharsSent   int    `json:"chars_sent"`
	TextHash    string `json:"text_hash,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Block       int    `json:"block"`
}

func (r HandoverRecord) row() handoverRow {
	return handoverRow{ID: r.ID, TS: r.tsRaw, FrontEnd: r.FrontEnd, Tool: r.Tool, ClientName: r.ClientName,
		ClientVersion: r.ClientVersion, ConnectionID: r.ConnectionID, ConduitVersion: r.ConduitVersion, Query: r.Query,
		Kind: r.Kind, PolicyID: r.PolicyID, SentCount: r.SentCount, OmittedCount: r.OmittedCount,
		WithheldCount: r.WithheldCount, CharsSent: r.CharsSent, GapBefore: r.GapBefore, Seq: r.Seq,
		PrevHash: r.PrevHash, EntryHash: r.EntryHash}
}

func (r HandoverRecord) itemRows() []itemRow {
	out := make([]itemRow, len(r.Items))
	for i, it := range r.Items {
		out[i] = itemRow{Seq: it.Seq, ChunkID: it.ChunkID, DocumentID: it.DocumentID, Path: it.Path, Title: it.Title,
			PassageDate: it.PassageDate, Status: it.Status, ChunkIndex: it.ChunkIndex, TurnStart: it.TurnStart,
			TurnEnd: it.TurnEnd, HitRank: it.HitRank, CharsSent: it.CharsSent, Blk: it.Block,
			StartChar: it.StartChar, EndChar: it.EndChar, TextHash: it.TextHash, Reason: it.Reason}
	}
	return out
}

// lineageScan reads handovers matching where (a SQL condition on h.*, with
// its ORDER BY), optionally with their items.
func (s *Service) lineageScan(ctx context.Context, where string, args []any, withItems bool) ([]HandoverRecord, error) {
	if !lineageTablesExist(ctx, s.db) {
		return nil, nil
	}
	return lineageScanOn(ctx, s.db, where, args, withItems)
}

// querier is a *sql.DB or a *sql.Conn: verify reads through one connection
// inside one read transaction, so it sees a single snapshot.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func lineageScanOn(ctx context.Context, db querier, where string, args []any, withItems bool) ([]HandoverRecord, error) {
	q := `SELECT h.handover_id, h.seq, h.ts, h.front_end, h.tool, h.client_name, h.client_version, h.connection_id,
	             h.conduit_version, h.query, h.kind, h.sent_count, h.omitted_count, h.withheld_count, h.chars_sent,
	             h.policy_id, h.gap_before, h.prev_hash, h.entry_hash
	      FROM kb_handovers h WHERE ` + where
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("read the handover log: %w", err)
	}
	var out []HandoverRecord
	for rows.Next() {
		var r HandoverRecord
		if err := rows.Scan(&r.ID, &r.Seq, &r.tsRaw, &r.FrontEnd, &r.Tool, &r.ClientName, &r.ClientVersion, &r.ConnectionID,
			&r.ConduitVersion, &r.Query, &r.Kind, &r.SentCount, &r.OmittedCount, &r.WithheldCount, &r.CharsSent,
			&r.PolicyID, &r.GapBefore, &r.PrevHash, &r.EntryHash); err != nil {
			rows.Close()
			return nil, err
		}
		r.TS, _ = time.Parse(tsLayout, r.tsRaw)
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if withItems {
		for i := range out {
			items, err := lineageItemsOn(ctx, db, out[i].ID)
			if err != nil {
				return nil, err
			}
			out[i].Items = items
		}
	}
	return out, nil
}

func (s *Service) lineageItems(ctx context.Context, id string) ([]ItemRecord, error) {
	return lineageItemsOn(ctx, s.db, id)
}

func lineageItemsOn(ctx context.Context, db querier, id string) ([]ItemRecord, error) {
	rows, err := db.QueryContext(ctx, `SELECT seq, chunk_id, document_id, path, title, chunk_index, turn_start, turn_end,
		start_char, end_char, passage_date, hit_rank, status, chars_sent, text_hash, reason, block
		FROM kb_handover_items WHERE handover_id = ? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ItemRecord
	for rows.Next() {
		var it ItemRecord
		if err := rows.Scan(&it.Seq, &it.ChunkID, &it.DocumentID, &it.Path, &it.Title, &it.ChunkIndex, &it.TurnStart,
			&it.TurnEnd, &it.StartChar, &it.EndChar, &it.PassageDate, &it.HitRank, &it.Status, &it.CharsSent,
			&it.TextHash, &it.Reason, &it.Block); err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

// LineageFilter selects handovers for LineageList.
type LineageFilter struct {
	Since        time.Time
	Client       string
	Tool         string
	ConnectionID string
	Kinds        []string
	BeforeSeq    int64 // paging: only entries older than this
	Limit        int   // default 50
	WithItems    bool
}

// LineageList returns handovers newest first.
func (s *Service) LineageList(ctx context.Context, f LineageFilter) ([]HandoverRecord, error) {
	if s.lin == nil && !lineageTablesExist(ctx, s.db) {
		return nil, ErrLineageOff
	}
	s.FlushLineage()
	conds := []string{"1=1"}
	var args []any
	if !f.Since.IsZero() {
		conds = append(conds, "h.ts >= ?")
		args = append(args, f.Since.UTC().Format(tsLayout))
	}
	if f.Client != "" {
		conds = append(conds, "h.client_name = ?")
		args = append(args, f.Client)
	}
	if f.Tool != "" {
		conds = append(conds, "h.tool = ?")
		args = append(args, f.Tool)
	}
	if f.ConnectionID != "" {
		conds = append(conds, "h.connection_id = ?")
		args = append(args, f.ConnectionID)
	}
	if len(f.Kinds) > 0 {
		conds = append(conds, "h.kind IN ("+strings.TrimSuffix(strings.Repeat("?,", len(f.Kinds)), ",")+")")
		for _, k := range f.Kinds {
			args = append(args, k)
		}
	}
	if f.BeforeSeq > 0 {
		conds = append(conds, "h.seq < ?")
		args = append(args, f.BeforeSeq)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	where := strings.Join(conds, " AND ") + fmt.Sprintf(" ORDER BY h.seq DESC LIMIT %d", limit)
	return s.lineageScan(ctx, where, args, f.WithItems)
}

// LineageGet returns one handover with its items.
func (s *Service) LineageGet(ctx context.Context, id string) (*HandoverRecord, error) {
	if s.lin == nil && !lineageTablesExist(ctx, s.db) {
		return nil, ErrLineageOff
	}
	s.FlushLineage()
	recs, err := s.lineageScan(ctx, "h.handover_id = ?", []any{strings.TrimSpace(id)}, true)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, ErrHandoverNotFound
	}
	return &recs[0], nil
}

// LineageShowResult is one handover and, when asked, the exact text sent.
type LineageShowResult struct {
	Record *HandoverRecord `json:"handover"`
	// Texts maps text_hash to the text as sent, as delivered again through
	// the pipeline as an audit read. Purged marks hashes whose text retention
	// or a removed source has deleted.
	Texts  map[string]string `json:"texts,omitempty"`
	Purged map[string]bool   `json:"purged,omitempty"`
	// AuditID names the audit handover that printed the text ("" without --text).
	AuditID string `json:"audit_id,omitempty"`
	audit   *Handover
}

// LineageShow returns a handover; with withText, the exact text sent, read
// back through the pipeline as an audit read.
func (s *Service) LineageShow(ctx context.Context, id string, withText bool) (*LineageShowResult, error) {
	rec, err := s.LineageGet(ctx, id)
	if err != nil {
		return nil, err
	}
	res := &LineageShowResult{Record: rec, Texts: map[string]string{}, Purged: map[string]bool{}}
	if !withText {
		return res, nil
	}
	h := &Handover{Tool: "cli:lineage show", Kind: KindAudit, NoBudget: true, Query: rec.ID}
	seen := map[string]bool{}
	for _, it := range rec.Items {
		if it.TextHash == "" || seen[it.TextHash] {
			continue
		}
		seen[it.TextHash] = true
		text, ok, err := s.sentText(ctx, it.TextHash)
		if err != nil {
			return nil, err
		}
		if !ok {
			res.Purged[it.TextHash] = true
			continue
		}
		h.Passages = append(h.Passages, Passage{ID: it.ChunkID, DocumentID: it.DocumentID, Title: it.Title, Path: it.Path,
			Index: it.ChunkIndex, TurnStart: it.TurnStart, TurnEnd: it.TurnEnd, Text: text, Section: it.TextHash})
	}
	if len(h.Passages) > 0 {
		h, err = s.Deliver(ctx, h)
		if err != nil {
			return nil, err
		}
		for _, p := range h.Passages {
			res.Texts[p.Section] = p.Text
		}
		res.AuditID = h.ID
		res.audit = h
	}
	return res, nil
}

func (s *Service) sentText(ctx context.Context, hash string) (string, bool, error) {
	var text string
	err := s.db.QueryRowContext(ctx, `SELECT text FROM kb_handover_text WHERE text_hash = ?`, hash).Scan(&text)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return text, true, nil
}

// PassageUse is one handover that carried a passage or document.
type PassageUse struct {
	Handover HandoverRecord `json:"handover"`
	Item     ItemRecord     `json:"item"`
}

// LineagePassage lists every handover that carried a passage (by passage ID)
// or any passage of a document (by document ID), newest first. Kept even
// after the passage or document is gone.
func (s *Service) LineagePassage(ctx context.Context, id string) ([]PassageUse, error) {
	if s.lin == nil && !lineageTablesExist(ctx, s.db) {
		return nil, ErrLineageOff
	}
	s.FlushLineage()
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("give a passage_id or a document_id")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT i.handover_id, i.seq FROM kb_handover_items i JOIN kb_handovers h ON h.handover_id = i.handover_id
		WHERE (i.chunk_id = ? OR i.document_id = ?)
		  -- An audit printed to a terminal (lineage show --text) did not reach an
		  -- AI; an audit through MCP (kb_check_answer quotes) did, so it stays.
		  AND NOT (h.kind = 'audit' AND h.front_end <> 'mcp')
		ORDER BY h.seq DESC, i.seq`, id, id)
	if err != nil {
		return nil, err
	}
	type key struct {
		id  string
		seq int
	}
	var keys []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.id, &k.seq); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	cache := map[string]*HandoverRecord{}
	var out []PassageUse
	for _, k := range keys {
		rec := cache[k.id]
		if rec == nil {
			recs, err := s.lineageScan(ctx, "h.handover_id = ?", []any{k.id}, true)
			if err != nil || len(recs) == 0 {
				continue
			}
			rec = &recs[0]
			cache[k.id] = rec
		}
		for _, it := range rec.Items {
			if it.Seq == k.seq {
				r := *rec
				r.Items = nil
				out = append(out, PassageUse{Handover: r, Item: it})
			}
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// kb_sources_used
// ---------------------------------------------------------------------------

// SourcesUsedRequest is one kb_sources_used call.
type SourcesUsedRequest struct {
	ConnectionID   string
	HandoverID     string
	Last           int
	IncludeOmitted bool
	Page           string // the next-page marker of the previous answer
}

// SourcesUsedResult lists the Conduit queries of one connection.
type SourcesUsedResult struct {
	Handovers      []HandoverRecord `json:"handovers"`
	NextPage       string           `json:"next_page,omitempty"`
	IncludeOmitted bool             `json:"-"`
}

// sourcesPageSize is how many queries one kb_sources_used answer lists.
const sourcesPageSize = 50

// SourcesUsed lists every query and read the AI made through Conduit in this
// connection, newest first. Audit entries are left out. A handover ID from
// another connection gets ErrNotInSession: one AI client cannot list what
// another was given.
func (s *Service) SourcesUsed(ctx context.Context, req SourcesUsedRequest) (*SourcesUsedResult, error) {
	if s.lin == nil {
		return nil, ErrLineageOff
	}
	s.FlushLineage()
	res := &SourcesUsedResult{IncludeOmitted: req.IncludeOmitted}
	if req.HandoverID != "" {
		recs, err := s.lineageScan(ctx, "h.handover_id = ? AND h.connection_id = ? AND h.kind != 'audit'",
			[]any{strings.TrimSpace(req.HandoverID), req.ConnectionID}, true)
		if err != nil {
			return nil, err
		}
		if len(recs) == 0 || req.ConnectionID == "" {
			return nil, ErrNotInSession
		}
		res.Handovers = recs
		return res, nil
	}
	// "last N" counts from the newest and pages 50 at a time like the
	// default; the page marker carries how many of the N are still to come.
	var before int64
	left := req.Last
	if req.Page != "" {
		if strings.Contains(req.Page, "-left-") {
			if _, err := fmt.Sscanf(req.Page, "before-%d-left-%d", &before, &left); err != nil {
				return nil, fmt.Errorf("page must be the marker from the previous answer")
			}
		} else if _, err := fmt.Sscanf(req.Page, "before-%d", &before); err != nil {
			return nil, fmt.Errorf("page must be the marker from the previous answer")
		}
	}
	limit := sourcesPageSize
	if left > 0 && left < limit {
		limit = left
	}
	f := LineageFilter{ConnectionID: req.ConnectionID, Kinds: []string{KindQuery, KindRead}, Limit: limit + 1,
		BeforeSeq: before, WithItems: true}
	if req.ConnectionID == "" {
		return res, nil
	}
	recs, err := s.LineageList(ctx, f)
	if err != nil {
		return nil, err
	}
	more := len(recs) > limit
	if more {
		recs = recs[:limit]
	}
	if left > 0 {
		left -= len(recs)
		if more && left > 0 {
			res.NextPage = fmt.Sprintf("before-%d-left-%d", recs[len(recs)-1].Seq, left)
		}
	} else if more {
		res.NextPage = fmt.Sprintf("before-%d", recs[len(recs)-1].Seq)
	}
	res.Handovers = recs
	return res, nil
}

// RenderSourcesUsed renders a kb_sources_used answer: one group per query,
// passage lines without passage text.
func RenderSourcesUsed(r *SourcesUsedResult) string {
	if r == nil || len(r.Handovers) == 0 {
		return NotUsedMessage
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Conduit queries in this session: %d shown, newest first.\n", len(r.Handovers))
	sb.WriteString("Each passage below was handed to you word for word. Cite one as [passage_id].\n")
	for i, rec := range r.Handovers {
		fmt.Fprintf(&sb, "\n%d. %s · %s · %s\n", i+1, rec.ID, rec.TS.UTC().Format("2006-01-02 15:04:05 UTC"), rec.Tool)
		fmt.Fprintf(&sb, "   %s\n", describeHandover(rec))
		n := 0
		for _, it := range rec.Items {
			if it.Status == StatusOmitted && !r.IncludeOmitted {
				continue
			}
			n++
			sb.WriteString("   - " + itemLine(it) + "\n")
		}
		if n == 0 {
			sb.WriteString("   no passages returned\n")
		}
		if rec.OmittedCount > 0 && !r.IncludeOmitted {
			fmt.Fprintf(&sb, "   (%d more passages were left out by the size budget; include_omitted=true lists them)\n", rec.OmittedCount)
		}
	}
	if r.NextPage != "" {
		fmt.Fprintf(&sb, "\n[more: call kb_sources_used with page=%s]\n", r.NextPage)
	}
	return sb.String()
}

// describeHandover says what a handover was: its query, or what it read.
func describeHandover(rec HandoverRecord) string {
	if rec.Kind == KindRead {
		var title string
		lo, hi, tlo, thi := -1, -1, 0, 0
		for _, it := range rec.Items {
			if it.Status == StatusOmitted {
				continue
			}
			if title == "" {
				title = it.Title
				if title == "" {
					title = it.Path
				}
			}
			if lo < 0 || it.ChunkIndex < lo {
				lo = it.ChunkIndex
			}
			if it.ChunkIndex > hi {
				hi = it.ChunkIndex
			}
			if it.TurnStart > 0 && (tlo == 0 || it.TurnStart < tlo) {
				tlo = it.TurnStart
			}
			if it.TurnEnd > thi {
				thi = it.TurnEnd
			}
		}
		switch {
		case title == "":
			return "read: nothing"
		case tlo > 0:
			return fmt.Sprintf("read: %s, turns %d-%d", title, tlo, thi)
		default:
			return fmt.Sprintf("read: %s, passages %d-%d", title, lo+1, hi+1)
		}
	}
	if rec.Kind == KindAudit {
		// An audit shows logged text again: what it names is a handover or
		// a session file, not a search query.
		if rec.Query == "" {
			return "audit: quotes for an answer check"
		}
		return fmt.Sprintf("audit: %s", rec.Query)
	}
	if rec.Query == "" {
		return "query: (not logged)"
	}
	return fmt.Sprintf("query: %q", rec.Query)
}

// itemLine renders one logged passage: id, title, path, position, date, status.
func itemLine(it ItemRecord) string {
	if it.Status == StatusDerived {
		return fmt.Sprintf("graph item · %s · from %s · derived", it.Reason, nonEmpty(it.DocumentID, "unknown document"))
	}
	pos := fmt.Sprintf("passage %d", it.ChunkIndex+1)
	if it.TurnStart > 0 {
		if it.TurnStart == it.TurnEnd {
			pos += fmt.Sprintf(", turn %d", it.TurnStart)
		} else {
			pos += fmt.Sprintf(", turns %d-%d", it.TurnStart, it.TurnEnd)
		}
	}
	parts := []string{it.ChunkID, nonEmpty(it.Title, "untitled"), nonEmpty(it.Path, "-"), pos}
	if it.PassageDate != "" {
		parts = append(parts, it.PassageDate)
	}
	status := it.Status
	if it.Status == StatusCut {
		status = fmt.Sprintf("cut (%d characters sent)", it.CharsSent)
	}
	parts = append(parts, status)
	return strings.Join(parts, " · ")
}

func nonEmpty(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}

// RenderLineageList renders conduit lineage list.
func RenderLineageList(recs []HandoverRecord) string {
	if len(recs) == 0 {
		return "No handovers logged."
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%-18s  %-19s  %-6s %-24s %-22s %12s  %s\n", "HANDOVER", "TIME (UTC)", "KIND", "TOOL", "CLIENT", "PASSAGES", "WHAT")
	for _, r := range recs {
		client := nonEmpty(r.ClientName, "-")
		if r.ClientVersion != "" {
			client += " " + r.ClientVersion
		}
		fmt.Fprintf(&sb, "%s  %s  %-6s %-24s %-22s %12s  %s\n", r.ID, r.TS.UTC().Format("2006-01-02 15:04:05"),
			r.Kind, r.Tool, client, passages(r.SentCount), describeHandover(r))
	}
	return strings.TrimRight(sb.String(), "\n")
}

// auditFooter is the last line of a terminal view that printed sent text
// again. Those views are logged as audit reads (so phase 3's filter sees
// them), but a second h_ ID at the top confused readers of the log itself, so
// the CLI names it at the bottom instead of stamping the first line.
func auditFooter(h *Handover) string {
	if h == nil || h.ID == "" {
		return ""
	}
	return fmt.Sprintf("\n\n(This view printed sent text again, so it was logged too, as %s.)", h.ID)
}

// RenderLineageShow renders conduit lineage show.
func RenderLineageShow(r *LineageShowResult) string {
	var sb strings.Builder
	rec := r.Record
	fmt.Fprintf(&sb, "handover: %s\n", rec.ID)
	fmt.Fprintf(&sb, "time: %s\n", rec.TS.UTC().Format("2006-01-02 15:04:05 UTC"))
	fmt.Fprintf(&sb, "tool: %s (%s)\n", rec.Tool, rec.Kind)
	fmt.Fprintf(&sb, "client: %s %s via %s, connection %s\n", nonEmpty(rec.ClientName, "-"), rec.ClientVersion, nonEmpty(rec.FrontEnd, "-"), nonEmpty(rec.ConnectionID, "-"))
	fmt.Fprintf(&sb, "conduit version: %s\n", rec.ConduitVersion)
	fmt.Fprintf(&sb, "%s\n", describeHandover(*rec))
	fmt.Fprintf(&sb, "passages: %d sent, %d left out, %d withheld, %d characters\n", rec.SentCount, rec.OmittedCount, rec.WithheldCount, rec.CharsSent)
	if rec.GapBefore > 0 {
		fmt.Fprintf(&sb, "gap: %d entries before this one were not logged\n", rec.GapBefore)
	}
	shown := map[string]bool{}
	for _, it := range rec.Items {
		sb.WriteString("\n- " + itemLine(it) + "\n")
		if it.TextHash == "" || len(r.Texts)+len(r.Purged) == 0 {
			continue
		}
		if shown[it.TextHash] {
			sb.WriteString("  (same text as above)\n")
			continue
		}
		shown[it.TextHash] = true
		if text, ok := r.Texts[it.TextHash]; ok {
			sb.WriteString("\n" + text + "\n")
		} else if r.Purged[it.TextHash] {
			fmt.Fprintf(&sb, "  [text no longer kept; sha256:%s]\n", it.TextHash)
		}
	}
	sb.WriteString(auditFooter(r.audit))
	return strings.TrimRight(sb.String(), "\n")
}

// RenderPassageUses renders conduit lineage passage.
func RenderPassageUses(uses []PassageUse) string {
	if len(uses) == 0 {
		return "This passage or document was never handed over (or its entries were pruned)."
	}
	var sb strings.Builder
	for _, u := range uses {
		h := u.Handover
		fmt.Fprintf(&sb, "%s  %s  to %s via %s (%s)  %s\n", h.TS.UTC().Format("2006-01-02 15:04:05"), h.ID,
			nonEmpty(h.ClientName, "-"), nonEmpty(h.FrontEnd, "-"), h.Tool, itemLine(u.Item))
	}
	return strings.TrimRight(sb.String(), "\n")
}

// RenderVerify renders conduit lineage verify.
func RenderVerify(r *VerifyReport) string {
	var sb strings.Builder
	if r.OK {
		fmt.Fprintf(&sb, "OK: %d entries, the chain is intact.\n", r.Entries)
	} else {
		fmt.Fprintf(&sb, "BROKEN at %s: %s.\n", r.BrokenAt, r.BrokenReason)
	}
	if r.Gaps == 0 {
		sb.WriteString("Gaps: none.\n")
	} else {
		fmt.Fprintf(&sb, "Gaps: %d (%d entries lost).\n", r.Gaps, r.GapEntries)
	}
	if r.LostLogged > 0 {
		fmt.Fprintf(&sb, "lineage-lost.log: %d entries could not be written.\n", r.LostLogged)
	}
	return strings.TrimRight(sb.String(), "\n")
}

var _ = utf8.RuneCountInString
