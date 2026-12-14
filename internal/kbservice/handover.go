package kbservice

// The handover pipeline (phase 1): the ONE exit path for text handed to an AI
// tool or printed by the CLI.
//
// Every response that carries passage text is assembled as a Handover and
// passed through Deliver exactly once. Deliver runs, in order:
//
//  1. the policy filter  -- a do-nothing hook in phase 1; phase 3 (privacy)
//     plugs redaction and per-source rules in here, BEFORE the size budget,
//     so a redacted passage is measured at its redacted size;
//  2. the size budget    -- whole passages best first, the top 3 never cut,
//     lower hits cut around the matching words with a marker, the rest
//     omitted and listed;
//  3. the handover log   -- a do-nothing hook in phase 1; phase 2 (lineage)
//     records which passages went to which tool, and when.
//
// No MCP handler or CLI command formats passage text itself: they call the
// Render* functions below on a delivered Handover. That is what makes "which
// passages did the AI see?" answerable later, and what lets privacy rules
// apply everywhere at once.

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/simpleflo/conduit/internal/kb"
)

// stampRe matches a stamp line exactly (see StampLine).
var stampRe = regexp.MustCompile(`^\[conduit handover (h_[0-9A-HJKMNP-TV-Z]{16}) · (\d+) passages?(?: · cite a passage as \[passage_id\])?\]$`)

// Budget defaults (design: "The size budget").
const (
	DefaultMaxChars = 12000
	MaxMaxChars     = 40000
	// protectedHits are never cut, whatever the budget.
	protectedHits = 3
	// minCutChars: a cut shorter than this is not worth showing; the hit is
	// omitted and listed instead.
	minCutChars = 200
)

// Passage is one piece of stored text on its way out.
type Passage struct {
	ID         string
	ChunkIDs   []string // for a merged excerpt: every passage in it, in order
	DocumentID string
	Title      string
	Path       string
	Kind       string // document or conversation
	MimeType   string
	Index      int // 0-based position in the document (first passage of an excerpt)
	EndIndex   int // last passage of an excerpt; equals Index for a single passage
	Total      int // passages in the document
	TurnStart  int
	TurnEnd    int
	TurnPart   int
	PartCount  int
	TsStart    time.Time
	TsEnd      time.Time
	Modified   time.Time
	StartChar  int
	EndChar    int
	Score      float64
	Section    string

	// Text is what is handed over. After Deliver it may end in a cut marker.
	Text string
	// CutChars is how many characters the budget removed (0 = whole).
	CutChars int
	// Group numbers the documents of a prompt-ready response (1-based).
	Group int

	// HitRank is the passage's rank among the search hits (1-based), or 0
	// for a passage added around a hit as context. The budget protects the
	// top three HITS, not the first three passages of the list.
	HitRank int
}

// NextPage says where a paged passage read continues.
type NextPage struct {
	DocumentID string
	Start      int
}

// Handover is one response's worth of passages.
type Handover struct {
	Tool     string
	Query    string
	MaxChars int

	// Phase 2 (lineage). ID is set by Deliver when the handover log is on;
	// it is what the stamp line names. Kind is query, read or audit. The
	// caller fields are copied from the request context before the policy
	// filter runs, so phase 3 rules can depend on the client.
	ID            string
	Kind          string
	FrontEnd      string
	ClientName    string
	ClientVersion string
	ConnectionID  string
	// PolicyID names the rule set that ran (phase 3).
	PolicyID string
	// Withheld lists passages a policy blocked (phase 3 fills it).
	Withheld []Passage
	// Graph is a knowledge-graph answer handed over as one block (P2-B2).
	Graph *GraphAnswer
	// sentAt is when the response left the pipeline.
	sentAt time.Time

	Passages []Passage
	// Omitted lists passage IDs dropped because the budget ran out.
	Omitted []string
	// OmittedPassages keeps the dropped passages whole, so the log can name
	// their document, path and rank (P2-B7). Same order as Omitted.
	OmittedPassages []Passage
	// Next is set on a paged read with more to come.
	Next *NextPage
	// Notes are lines shown above the passages (degraded mode, etc.).
	Notes []string
	// NoBudget marks a response whose size is controlled by its producer
	// (paged reads stop before the budget themselves; kb_get_document pages
	// at 20,000 characters).
	NoBudget bool

	// Docs carries per-document headers for prompt-ready responses.
	Docs []ContextDoc
}

// GraphAnswer is the text of a knowledge-graph answer and the entities it
// was derived from. The whole text is one block; each entity is logged as an
// item with status derived and its source document.
type GraphAnswer struct {
	Text  string
	Items []GraphItem
}

// GraphItem is one entity behind a graph answer.
type GraphItem struct {
	Name       string
	Type       string
	DocumentID string
}

// ContextDoc is one document in a prompt-ready (kb_search_with_context)
// response.
type ContextDoc struct {
	Group      int
	DocumentID string
	Title      string
	Path       string
	File       string
	Page       int
	Section    string
	Score      float64
}

// IDs returns every passage ID the response hands over, in order.
func (h *Handover) IDs() []string {
	if h == nil {
		return nil
	}
	var out []string
	for _, p := range h.Passages {
		if len(p.ChunkIDs) > 0 {
			out = append(out, p.ChunkIDs...)
		} else if p.ID != "" {
			out = append(out, p.ID)
		}
	}
	return out
}

// PolicyFilter is the phase 3 hook: it may redact or remove passages before
// the size budget runs. Phase 1 ships a do-nothing implementation.
type PolicyFilter interface {
	Apply(ctx context.Context, h *Handover) error
}

// HandoverLog is the phase 2 hook: it records what was handed over. Phase 1
// ships a do-nothing implementation. It must never fail the response.
type HandoverLog interface {
	Record(ctx context.Context, h *Handover)
}

type noPolicy struct{}

func (noPolicy) Apply(context.Context, *Handover) error { return nil }

type noLog struct{}

func (noLog) Record(context.Context, *Handover) {}

// pipeline holds the hooks. It lives on the Service.
type pipeline struct {
	mu     sync.RWMutex
	policy PolicyFilter
	log    HandoverLog
	runs   atomic.Int64
}

func newPipeline() *pipeline { return &pipeline{policy: noPolicy{}, log: noLog{}} }

// SetPolicyFilter installs the policy hook (nil restores the do-nothing one).
func (s *Service) SetPolicyFilter(p PolicyFilter) {
	if p == nil {
		p = noPolicy{}
	}
	s.handover.mu.Lock()
	s.handover.policy = p
	s.handover.mu.Unlock()
}

// SetHandoverLog installs the log hook (nil restores the do-nothing one).
func (s *Service) SetHandoverLog(l HandoverLog) {
	if l == nil {
		l = noLog{}
	}
	s.handover.mu.Lock()
	s.handover.log = l
	s.handover.mu.Unlock()
}

// HandoverRuns reports how many times the pipeline has run (diagnostics).
func (s *Service) HandoverRuns() int64 { return s.handover.runs.Load() }

// Deliver runs a response through the pipeline: policy filter, size budget,
// log. Every response that carries passage text goes through here once.
//
// Phase 2: before the filter, the caller on ctx is copied into the handover.
// After the budget, when a handover log is installed, the handover gets an ID
// (the stamp line names it) and a snapshot goes to the log.
func (s *Service) Deliver(ctx context.Context, h *Handover) (*Handover, error) {
	s.handover.mu.RLock()
	policy, log := s.handover.policy, s.handover.log
	s.handover.mu.RUnlock()

	c, ok := CallerFrom(ctx)
	if !ok {
		c = s.defaultCaller
	}
	h.FrontEnd, h.ClientName, h.ClientVersion, h.ConnectionID = c.FrontEnd, c.ClientName, c.ClientVersion, c.ConnectionID
	if c.Tool != "" {
		h.Tool = c.Tool
	}
	if h.Kind == "" {
		h.Kind = KindQuery
	}

	if err := policy.Apply(ctx, h); err != nil {
		return nil, fmt.Errorf("policy filter: %w", err)
	}
	if !h.NoBudget {
		applyBudget(h)
	}
	s.handover.runs.Add(1)
	if _, off := log.(noLog); !off {
		h.sentAt = s.now()
		if h.ID == "" {
			h.ID = handoverIDs.next(h.sentAt)
		}
		log.Record(ctx, h)
	}
	return h, nil
}

// clampMaxChars applies the default and the ceiling.
func clampMaxChars(n int) int {
	if n <= 0 {
		return DefaultMaxChars
	}
	if n > MaxMaxChars {
		return MaxMaxChars
	}
	return n
}

// applyBudget fits passage text into h.MaxChars. Header lines are not
// counted; passage text is. Hits are taken whole, best first; the top three
// are never cut; a hit that does not fit is cut around the words that match
// the query and ends with a marker naming how much is left and how to get it;
// when even a short cut does not fit, the hit is omitted and listed.
func applyBudget(h *Handover) {
	h.MaxChars = clampMaxChars(h.MaxChars)
	ranked := false
	for _, p := range h.Passages {
		if p.HitRank > 0 {
			ranked = true
			break
		}
	}
	used := 0
	kept := h.Passages[:0]
	for i, p := range h.Passages {
		n := utf8.RuneCountInString(p.Text)
		protected := i < protectedHits
		if ranked {
			protected = p.HitRank > 0 && p.HitRank <= protectedHits
		}
		if protected || used+n <= h.MaxChars {
			used += n
			kept = append(kept, p)
			continue
		}
		room := h.MaxChars - used
		if room < minCutChars {
			if len(p.ChunkIDs) > 1 {
				h.Omitted = append(h.Omitted, p.ChunkIDs...)
			} else {
				h.Omitted = append(h.Omitted, p.ID)
			}
			h.OmittedPassages = append(h.OmittedPassages, p)
			continue
		}
		text, removed := cutAround(p.Text, h.Query, room)
		p.CutChars = removed
		p.Text = text + "\n" + cutMarkerText(removed, p.ID)
		used = h.MaxChars
		kept = append(kept, p)
	}
	h.Passages = kept
}

func cutMarkerText(removed int, id string) string {
	return fmt.Sprintf("[cut: %d more characters. kb_get_passages passage_id=%s]", removed, id)
}

// cutAround keeps a window of `room` characters of text, centred on the first
// query word found in it (or the start, when none is), and returns the window
// and how many characters were left out.
//
// Matching is done rune by rune on a lower-cased copy with exactly one rune
// per original rune: lower-casing a whole string can change its byte length
// (the Kelvin sign shrinks, Ⱥ grows), and a byte offset found in one string
// must never be used to slice the other.
func cutAround(text, query string, room int) (string, int) {
	runes := []rune(text)
	if len(runes) <= room {
		return text, 0
	}
	lower := make([]rune, len(runes))
	for i, r := range runes {
		lower[i] = unicode.ToLower(r)
	}
	pos := -1
	for _, w := range strings.Fields(query) {
		w = strings.Trim(w, `"'.,;:!?()[]{}`)
		wr := []rune(w)
		if len(wr) < 3 {
			continue
		}
		for i := range wr {
			wr[i] = unicode.ToLower(wr[i])
		}
		if i := runeIndex(lower, wr); i >= 0 && (pos < 0 || i < pos) {
			pos = i
		}
	}
	start := 0
	if pos > 0 {
		start = pos - room/3
		if start < 0 {
			start = 0
		}
		if start+room > len(runes) {
			start = len(runes) - room
		}
	}
	if start > 0 {
		// One character of the room goes to the ellipsis that says the
		// window does not start at the beginning.
		start++
		room--
		return "…" + string(runes[start:start+room]), len(runes) - room
	}
	return string(runes[:room]), len(runes) - room
}

// runeIndex finds needle in hay, both rune slices, or -1.
func runeIndex(hay, needle []rune) int {
outer:
	for i := 0; i+len(needle) <= len(hay); i++ {
		for j := range needle {
			if hay[i+j] != needle[j] {
				continue outer
			}
		}
		return i
	}
	return -1
}

// ---------------------------------------------------------------------------
// Rendering. One format for every front end.
// ---------------------------------------------------------------------------

// RenderHit renders one passage in the hit format. The first three lines are
// v2's format, unchanged (AC-19); passage_id, position and date follow.
//
//	**Title** (score: 0.0328)
//	Path: /abs/path
//	document_id: doc_...
//	passage_id: chunk_...
//	position: passage 156 of 301, turns 309-311
//	date: 2026-11-03 19:16 to 19:20 UTC
//
//	<text>
func RenderHit(p Passage) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "**%s** (score: %.4f)\nPath: %s\ndocument_id: %s\n", p.Title, p.Score, p.Path, p.DocumentID)
	if len(p.ChunkIDs) > 1 {
		fmt.Fprintf(&sb, "passage_ids: %s\n", strings.Join(p.ChunkIDs, ", "))
	} else {
		fmt.Fprintf(&sb, "passage_id: %s\n", p.ID)
	}
	fmt.Fprintf(&sb, "position: %s\n", positionText(p))
	fmt.Fprintf(&sb, "date: %s\n\n", dateText(p))
	sb.WriteString(p.Text)
	return sb.String()
}

func positionText(p Passage) string {
	var pos string
	if p.EndIndex > p.Index {
		pos = fmt.Sprintf("passages %d-%d of %d", p.Index+1, p.EndIndex+1, p.Total)
	} else {
		pos = fmt.Sprintf("passage %d of %d", p.Index+1, p.Total)
	}
	if p.Kind == kb.DocumentKindConversation && p.TurnStart > 0 {
		if p.TurnStart == p.TurnEnd {
			pos += fmt.Sprintf(", turn %d", p.TurnStart)
			if p.TurnPart > 0 {
				if p.PartCount > 0 {
					pos += fmt.Sprintf(" part %d/%d", p.TurnPart, p.PartCount)
				} else {
					pos += fmt.Sprintf(" part %d", p.TurnPart)
				}
			}
		} else {
			pos += fmt.Sprintf(", turns %d-%d", p.TurnStart, p.TurnEnd)
		}
	}
	return pos
}

func dateText(p Passage) string {
	if p.Kind == kb.DocumentKindConversation && !p.TsStart.IsZero() {
		a := p.TsStart.UTC()
		b := p.TsEnd.UTC()
		switch {
		case b.IsZero() || a.Format("2006-01-02 15:04") == b.Format("2006-01-02 15:04"):
			return a.Format("2006-01-02 15:04") + " UTC"
		case a.Format("2006-01-02") == b.Format("2006-01-02"):
			return a.Format("2006-01-02 15:04") + " to " + b.Format("15:04") + " UTC"
		default:
			return a.Format("2006-01-02 15:04") + " to " + b.Format("2006-01-02 15:04") + " UTC"
		}
	}
	if !p.Modified.IsZero() {
		return p.Modified.Local().Format("2006-01-02") + " (file modified)"
	}
	return "unknown"
}

// RenderHandover renders a list of hits (kb_search, kb_lexical_search,
// kb_recall, kb_get_passages) as one text: notes, the hits separated by blank
// lines, then any omitted or continuation notice.
func RenderHandover(h *Handover) string {
	if h == nil {
		return ""
	}
	return strings.Join(RenderHandoverBlocks(h), "\n\n")
}

// RenderHandoverBlocks is RenderHandover split into content blocks: one per
// note, one per hit, one for the trailer. The MCP server sends one text block
// per hit, as v2 did.
func RenderHandoverBlocks(h *Handover) []string {
	if h == nil {
		return nil
	}
	var blocks []string
	if st := StampLine(h); st != "" {
		blocks = append(blocks, st)
	}
	blocks = append(blocks, h.Notes...)
	for _, p := range h.Passages {
		blocks = append(blocks, RenderHit(p))
	}
	if t := trailer(h); t != "" {
		blocks = append(blocks, t)
	}
	return blocks
}

func trailer(h *Handover) string {
	var lines []string
	if len(h.Omitted) > 0 {
		// Only kb_recall and kb_get_passages take max_chars; telling a
		// client of the other tools to raise it would send it to an
		// argument that does not exist.
		how := "Read one with kb_get_passages passage_id=<id>, or ask a narrower question."
		if h.Tool == "kb_recall" || h.Tool == "kb_get_passages" {
			how = "Ask again with a larger max_chars, or read one with kb_get_passages passage_id=<id>."
		}
		lines = append(lines, fmt.Sprintf("[omitted: %d more hits over the size budget of %d characters: %s. %s]",
			len(h.Omitted), h.MaxChars, strings.Join(h.Omitted, ", "), how))
	}
	if h.Next != nil {
		lines = append(lines, fmt.Sprintf("[more: continue with kb_get_passages document_id=%s start=%d]", h.Next.DocumentID, h.Next.Start))
	}
	return strings.Join(lines, "\n")
}

// RenderContext renders a prompt-ready (kb_search_with_context) response:
// one section per document, best first, with each excerpt under its own
// position line.
func RenderContext(h *Handover) string {
	if h == nil {
		return ""
	}
	var sb strings.Builder
	if st := StampLine(h); st != "" {
		sb.WriteString(st)
		sb.WriteString("\n\n")
	}
	for _, n := range h.Notes {
		sb.WriteString(n)
		sb.WriteString("\n\n")
	}
	sb.WriteString("## Relevant Context\n\n")
	fmt.Fprintf(&sb, "*Found %d documents for: \"%s\"*\n\n", len(h.Docs), h.Query)
	for i, d := range h.Docs {
		fmt.Fprintf(&sb, "### %d. %s\n", i+1, d.Title)
		fmt.Fprintf(&sb, "*Source: %s", d.File)
		if d.Page > 0 {
			fmt.Fprintf(&sb, " (page %d)", d.Page)
		}
		if d.Section != "" {
			fmt.Fprintf(&sb, " - %s", d.Section)
		}
		sb.WriteString("*\n")
		fmt.Fprintf(&sb, "document_id: %s\n", d.DocumentID)
		for _, p := range h.Passages {
			if p.Group != d.Group {
				continue
			}
			sb.WriteString("\n")
			if len(p.ChunkIDs) > 1 {
				fmt.Fprintf(&sb, "passage_ids: %s\n", strings.Join(p.ChunkIDs, ", "))
			} else {
				fmt.Fprintf(&sb, "passage_id: %s\n", p.ID)
			}
			fmt.Fprintf(&sb, "position: %s\n", positionText(p))
			fmt.Fprintf(&sb, "date: %s\n\n", dateText(p))
			sb.WriteString(p.Text)
			sb.WriteString("\n")
		}
		if i < len(h.Docs)-1 {
			sb.WriteString("\n---\n\n")
		}
	}
	if t := trailer(h); t != "" {
		sb.WriteString("\n")
		sb.WriteString(t)
		sb.WriteString("\n")
	}
	return sb.String()
}

// PassageFromHit converts a search hit.
func PassageFromHit(hit kb.SearchHit) Passage { return passageFromHit(hit) }

func passageFromHit(hit kb.SearchHit) Passage {
	return Passage{
		ID:         hit.ChunkID,
		DocumentID: hit.DocumentID,
		Title:      hit.Title,
		Path:       hit.Path,
		Kind:       hit.Kind,
		MimeType:   hit.MimeType,
		Index:      hit.ChunkIndex,
		EndIndex:   hit.ChunkIndex,
		Total:      hit.ChunkTotal,
		TurnStart:  hit.TurnStart,
		TurnEnd:    hit.TurnEnd,
		TurnPart:   hit.TurnPart,
		TsStart:    hit.TsStart,
		TsEnd:      hit.TsEnd,
		Modified:   hit.ModifiedAt,
		StartChar:  hit.StartChar,
		EndChar:    hit.EndChar,
		Score:      hit.Score,
		Text:       hit.Snippet,
	}
}
