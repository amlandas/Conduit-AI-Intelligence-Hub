package kbservice

// The answer check (phase 2): compare an answer with the passages handed over
// before it, sentence by sentence. Plain, repeatable text rules plus the
// existing local embedding model; no generative model, so the same input
// always gives the same result.
//
// Verdicts, best first: Quoted, Facts match, Facts differ, Similar meaning,
// Not found. Each says what it suggests and nothing more: a match is not
// proof the passage caused the sentence, and "not found" is not proof the
// sentence is wrong.
//
// Tuning recorded in the build report (the design marked these thresholds as
// inferred, to be adjusted after the first run):
//
//   - The clash rule needs 2 shared plain words (the design said 3) and 60%
//     of the sentence's plain words: a short wrong sentence such as "Staging
//     uses port 8443." has only 3 plain words, one of which is new.
//   - A clash can also be found by position: the two plain words before a
//     fact in the answer, followed in the passage by a different fact of the
//     same kind ("listens on port 8443" against "listens on port 7443, not
//     8443"). The design's rule alone cannot see this, because 8443 is in the
//     passage too.
//   - Quoted and Facts match need no clash with the same passage, and Similar
//     meaning needs no conflicting fact of the same kind, so a wrong number or
//     name copied into otherwise matching words is not called a match.

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/simpleflo/conduit/internal/kb"
)

// Verdicts.
const (
	VerdictQuoted      = "quoted"
	VerdictFactsMatch  = "facts match"
	VerdictSimilar     = "similar meaning"
	VerdictFactsDiffer = "facts differ"
	VerdictNotFound    = "not found"
	VerdictTextGone    = "text no longer kept"
)

// Citation results.
const (
	CitationSupports      = "valid, supports"
	CitationNoSupport     = "valid, does not support"
	CitationNotHandedOver = "not handed over"
	CitationUnknown       = "unknown id"
)

// Thresholds (inferred starting values; see the file comment).
const (
	quoteRunWords     = 8
	meaningThreshold  = 0.80
	clashMinShared    = 2
	clashMinShare     = 0.60
	factsMinShared    = 2
	minSentenceWords  = 4
	anchorWords       = 4
	anchorMinShared   = 2
	maxQuoteChars     = 200
	maxAnswerChars    = 20000
	checkScopeDefault = 50
)

// CheckRequest is one answer check.
type CheckRequest struct {
	Answer string
	// ConnectionID scopes the check to one connection (MCP). Ignored with
	// AllClients.
	ConnectionID string
	// HandoverID checks against one handover only.
	HandoverID string
	// HandoverIDs checks against exactly these handovers (session report).
	HandoverIDs []string
	// AllClients (CLI) looks at every client's handovers since Since
	// (default: the last 24 hours).
	AllClients bool
	Since      time.Time
}

// SentenceCheck is the verdict for one sentence.
type SentenceCheck struct {
	Index      int     `json:"index"`
	Text       string  `json:"text"`
	Verdict    string  `json:"verdict"`
	PassageID  string  `json:"passage_id,omitempty"`
	HandoverID string  `json:"handover_id,omitempty"`
	Quote      string  `json:"quote,omitempty"`
	Note       string  `json:"note,omitempty"`
	Score      float64 `json:"meaning_score,omitempty"`

	src ItemRecord // the quoted passage as logged: its document (purge with its source), title, path, position
}

// CitationCheck is the result for one [passage_id] in the answer.
type CitationCheck struct {
	Sentence  int    `json:"sentence"`
	PassageID string `json:"passage_id"`
	Result    string `json:"result"`
}

// CheckReport is an answer check.
type CheckReport struct {
	HandoverID     string          `json:"handover_id,omitempty"`
	MeaningSkipped bool            `json:"meaning_skipped"`
	MeaningNote    string          `json:"meaning_note"`
	Scope          []string        `json:"scope"`
	Passages       int             `json:"passages"`
	Sentences      []SentenceCheck `json:"sentences"`
	Citations      []CitationCheck `json:"citations"`
	Counts         map[string]int  `json:"counts"`
	Unmatched      []string        `json:"unmatched_passages,omitempty"`
	PurgedTexts    int             `json:"purged_texts,omitempty"`

	audit *Handover
}

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

// CheckAnswer checks an answer against handed-over passages. Its quotes leave
// through Deliver as an audit read, so the check is itself logged (and a
// phase 3 filter applies to it). Audit entries are never in scope.
func (s *Service) CheckAnswer(ctx context.Context, req CheckRequest) (*CheckReport, error) {
	if s.lin == nil {
		return nil, ErrLineageOff
	}
	if strings.TrimSpace(req.Answer) == "" {
		return nil, fmt.Errorf("answer is required")
	}
	if utf8.RuneCountInString(req.Answer) > maxAnswerChars {
		return nil, fmt.Errorf("answer is over %d characters; check it in parts", maxAnswerChars)
	}
	s.FlushLineage()
	scope, err := s.checkScope(ctx, req)
	if err != nil {
		return nil, err
	}
	rep, err := s.checkAgainst(ctx, req.Answer, scope)
	if err != nil {
		return nil, err
	}
	if err := s.deliverCheck(ctx, rep, "kb_check_answer"); err != nil {
		return nil, err
	}
	return rep, nil
}

func (s *Service) checkScope(ctx context.Context, req CheckRequest) ([]HandoverRecord, error) {
	notAudit := "h.kind != 'audit'"
	switch {
	case req.HandoverID != "":
		where := "h.handover_id = ? AND " + notAudit
		args := []any{strings.TrimSpace(req.HandoverID)}
		if !req.AllClients {
			where += " AND h.connection_id = ?"
			args = append(args, req.ConnectionID)
		}
		recs, err := s.lineageScan(ctx, where, args, true)
		if err != nil {
			return nil, err
		}
		if len(recs) == 0 || (!req.AllClients && req.ConnectionID == "") {
			if req.AllClients {
				return nil, ErrHandoverNotFound
			}
			return nil, ErrNotInSession
		}
		return recs, nil
	case req.HandoverIDs != nil:
		var out []HandoverRecord
		for _, id := range req.HandoverIDs {
			recs, err := s.lineageScan(ctx, "h.handover_id = ? AND "+notAudit, []any{id}, true)
			if err != nil {
				return nil, err
			}
			out = append(out, recs...)
		}
		return out, nil
	case req.AllClients:
		since := req.Since
		if since.IsZero() {
			since = s.now().Add(-24 * time.Hour)
		}
		return s.LineageList(ctx, LineageFilter{Since: since, Kinds: []string{KindQuery, KindRead}, Limit: checkScopeDefault, WithItems: true})
	default:
		if req.ConnectionID == "" {
			return nil, nil
		}
		return s.LineageList(ctx, LineageFilter{ConnectionID: req.ConnectionID, Kinds: []string{KindQuery, KindRead}, Limit: checkScopeDefault, WithItems: true})
	}
}

// deliverCheck sends the report's quotes through the pipeline as an audit
// read, then puts the delivered text back into the report.
func (s *Service) deliverCheck(ctx context.Context, rep *CheckReport, tool string) error {
	h := &Handover{Tool: tool, Kind: KindAudit, NoBudget: true}
	for i, sc := range rep.Sentences {
		if sc.Quote == "" {
			continue
		}
		// Section tags each quote with its sentence, so quotes come back to
		// the right sentence even if a policy filter (phase 3) drops or
		// reorders passages. A quote that does not come back is cleared.
		h.Passages = append(h.Passages, auditPassage(sc, fmt.Sprint(i)))
		rep.Sentences[i].Quote = ""
	}
	h, err := s.Deliver(ctx, h)
	if err != nil {
		return err
	}
	for _, p := range h.Passages {
		var i int
		if _, err := fmt.Sscan(p.Section, &i); err == nil && i >= 0 && i < len(rep.Sentences) {
			rep.Sentences[i].Quote = p.Text
		}
	}
	rep.HandoverID = h.ID
	rep.audit = h
	return nil
}

// auditPassage is a quote as it leaves again: tagged with section, and
// carrying the quoted passage's document, title, path and position so the
// audit entry reads like the passage it quotes.
func auditPassage(sc SentenceCheck, section string) Passage {
	it := sc.src
	return Passage{ID: sc.PassageID, DocumentID: it.DocumentID, Title: it.Title, Path: it.Path, Index: it.ChunkIndex,
		TurnStart: it.TurnStart, TurnEnd: it.TurnEnd, Text: sc.Quote, Section: section}
}

// ---------------------------------------------------------------------------
// The check itself
// ---------------------------------------------------------------------------

// unit is one block of handed-over text: a passage, or a merged excerpt that
// carries several passage IDs.
type unit struct {
	ids        []string
	src        ItemRecord // the first item, so an audit quote keeps its document (purge), title and position
	handoverID string
	text       string
	gone       bool
	sentences  []analysed
	plain      map[string]bool
	words      map[string]bool // 8-word shingles
	stems      map[string]bool // plain words cut to prefix3(), to rank equal matches
	lower      string
	vec        []float32
	vecDone    bool
}

func (s *Service) checkAgainst(ctx context.Context, answer string, scope []HandoverRecord) (*CheckReport, error) {
	rep := &CheckReport{Counts: map[string]int{}, Citations: []CitationCheck{}, Sentences: []SentenceCheck{}, Scope: []string{}}
	byHash := map[string]*unit{}
	var units []*unit
	for _, rec := range scope {
		rep.Scope = append(rep.Scope, rec.ID)
		for _, it := range rec.Items {
			if it.Status != StatusSent && it.Status != StatusCut && it.Status != StatusDerived {
				continue
			}
			key := rec.ID + "/" + it.TextHash + fmt.Sprint(it.Block)
			u := byHash[key]
			if u == nil {
				text, ok, err := s.sentText(ctx, it.TextHash)
				if err != nil {
					return nil, err
				}
				u = &unit{handoverID: rec.ID, text: text, gone: !ok}
				if !ok {
					rep.PurgedTexts++
				}
				byHash[key] = u
				units = append(units, u)
			}
			id := it.ChunkID
			if id == "" {
				id = "graph:" + it.DocumentID
			}
			u.ids = append(u.ids, id)
			if len(u.ids) == 1 {
				u.src = it
			}
		}
	}
	for _, u := range units {
		if !u.gone {
			u.prepare()
		}
	}
	// One passage handed over twice (a search, then a read) is two units but
	// one passage: count distinct passage IDs.
	distinct := map[string]bool{}
	for _, u := range units {
		for _, id := range u.ids {
			distinct[id] = true
		}
	}
	rep.Passages = len(distinct)

	meaningOK := s.embedder != nil
	if !meaningOK {
		rep.MeaningSkipped = true
		rep.MeaningNote = "meaning check skipped: no embedding model is configured (embed.provider none), so only quotes and facts are compared"
	} else {
		rep.MeaningNote = fmt.Sprintf("meaning check on: local embedding model, threshold %.2f", meaningThreshold)
	}

	matched := map[*unit]bool{}
	sentences := splitAnswer(answer)
	for i, sent := range sentences {
		a := analyse(sent.Text, true)
		sc := SentenceCheck{Index: i + 1, Text: sent.Text, Verdict: VerdictNotFound}
		var quoted, facts, differ *unit
		var differNote *unit
		factsBest, factsStems := 0, 0
		for _, u := range units {
			if u.gone {
				continue
			}
			clash := u.clashes(a)
			if !clash && quoted == nil && u.quotes(a) {
				quoted = u
			}
			// Several passages can hold every fact (a decision and a later
			// restatement of it). Name the one that shares the most words
			// with the sentence; on a tie keep the higher-ranked one. The
			// first match alone made the answer depend on search ranking.
			if !clash && u.factsMatch(a) {
				n, st := u.sharedPlain(a), u.sharedStems(a)
				if facts == nil || n > factsBest || n == factsBest && st > factsStems {
					facts, factsBest, factsStems = u, n, st
				}
			}
			if clash && differ == nil {
				differ = u
			}
		}
		switch {
		case quoted != nil:
			sc.Verdict, sc.PassageID, sc.HandoverID, sc.Quote, sc.src = VerdictQuoted, quoted.ids[0], quoted.handoverID, quoted.quoteAround(a), quoted.src
			matched[quoted] = true
			differNote = differ
		case facts != nil:
			sc.Verdict, sc.PassageID, sc.HandoverID, sc.Quote, sc.src = VerdictFactsMatch, facts.ids[0], facts.handoverID, facts.quoteAround(a), facts.src
			matched[facts] = true
			differNote = differ
		case differ != nil:
			sc.Verdict, sc.PassageID, sc.HandoverID, sc.Quote, sc.src = VerdictFactsDiffer, differ.ids[0], differ.handoverID, differ.clashQuote(a), differ.src
		case meaningOK && len(units) > 0:
			best, score := s.bestMeaning(ctx, sent.Text, a, units)
			if best != nil && score >= meaningThreshold {
				sc.Verdict, sc.PassageID, sc.HandoverID, sc.Quote, sc.Score, sc.src = VerdictSimilar, best.ids[0], best.handoverID, clip(best.text, maxQuoteChars), round2(score), best.src
				matched[best] = true
			} else if best != nil {
				sc.Score = round2(score)
			}
		}
		if differNote != nil {
			sc.Note = "facts differ from passage " + differNote.ids[0] + " (" + differNote.handoverID + "): a stale or newer source?"
		}
		if sc.Verdict == VerdictNotFound && rep.PurgedTexts > 0 {
			if len(units) == rep.PurgedTexts {
				sc.Verdict = VerdictTextGone
			} else if sc.Note == "" {
				sc.Note = fmt.Sprintf("%d handed-over texts are no longer kept; this sentence may have come from one of them", rep.PurgedTexts)
			}
		}
		rep.Counts[sc.Verdict]++
		rep.Sentences = append(rep.Sentences, sc)

		for _, id := range sent.Citations {
			rep.Citations = append(rep.Citations, CitationCheck{Sentence: i + 1, PassageID: id,
				Result: s.citationResult(ctx, id, a, units, meaningOK)})
		}
	}
	// A passage counts as matched if any unit carrying it matched.
	seenUnmatched := map[string]bool{}
	for u := range matched {
		if matched[u] {
			for _, id := range u.ids {
				seenUnmatched[id] = true
			}
		}
	}
	for _, u := range units {
		if !matched[u] && !u.gone && !seenUnmatched[u.ids[0]] {
			seenUnmatched[u.ids[0]] = true
			rep.Unmatched = append(rep.Unmatched, u.ids[0])
		}
	}
	return rep, nil
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

func (s *Service) citationResult(ctx context.Context, id string, a analysed, units []*unit, meaningOK bool) string {
	for _, u := range units {
		for _, uid := range u.ids {
			if uid != id {
				continue
			}
			if u.gone {
				return CitationNoSupport + " (its text is no longer kept)"
			}
			if !u.clashes(a) && (u.quotes(a) || u.factsMatch(a)) {
				return CitationSupports
			}
			if meaningOK && !u.clashes(a) && !u.factConflict(a) {
				if sc := s.meaning(ctx, a.text, u); sc >= meaningThreshold {
					return CitationSupports
				}
			}
			return CitationNoSupport
		}
	}
	// Only the index is consulted here, never the log: the log would tell
	// one connection what another was handed.
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_chunks WHERE chunk_id = ?`, id).Scan(&n)
	if n > 0 {
		return CitationNotHandedOver
	}
	return CitationUnknown
}

// bestMeaning returns the unit closest in meaning to a sentence, among units
// with no conflicting fact.
func (s *Service) bestMeaning(ctx context.Context, text string, a analysed, units []*unit) (*unit, float64) {
	var best *unit
	bestScore := -1.0
	for _, u := range units {
		if u.gone || u.factConflict(a) || u.clashes(a) {
			continue
		}
		if sc := s.meaning(ctx, text, u); sc > bestScore {
			best, bestScore = u, sc
		}
	}
	return best, bestScore
}

// meaning is the cosine similarity of a sentence and a unit, using the
// passage's stored vector when the passage still exists unchanged.
func (s *Service) meaning(ctx context.Context, sentence string, u *unit) float64 {
	if s.embedder == nil {
		return 0
	}
	if !u.vecDone {
		u.vecDone = true
		if len(u.ids) == 1 {
			var content string
			var blob []byte
			err := s.db.QueryRowContext(ctx, `SELECT c.content, v.embedding FROM kb_chunks c JOIN kb_vectors v ON v.chunk_id = c.chunk_id WHERE c.chunk_id = ?`, u.ids[0]).Scan(&content, &blob)
			if err == nil && content == u.text {
				u.vec = kb.DecodeVector(blob)
			}
		}
		if u.vec == nil {
			if vs, err := s.embedder.EmbedBatch(ctx, []string{u.text}); err == nil && len(vs) == 1 {
				u.vec = vs[0]
			}
		}
	}
	if u.vec == nil {
		return 0
	}
	sv, ok := s.sentenceVec(ctx, sentence)
	if !ok {
		return 0
	}
	return cosine(sv, u.vec)
}

func (s *Service) sentenceVec(ctx context.Context, sentence string) ([]float32, bool) {
	s.vecMu.Lock()
	defer s.vecMu.Unlock()
	if s.vecCache == nil {
		s.vecCache = map[string][]float32{}
	}
	if v, ok := s.vecCache[sentence]; ok {
		return v, v != nil
	}
	// The model call runs without the lock, so one slow embedding does not
	// hold up checks from other connections.
	s.vecMu.Unlock()
	v, err := s.embedder.Embed(ctx, sentence)
	s.vecMu.Lock()
	if err != nil {
		// Not cached: a model that was briefly down must not leave this
		// sentence without a meaning score for the rest of the process.
		return nil, false
	}
	if s.vecCache == nil || len(s.vecCache) > 1000 {
		s.vecCache = map[string][]float32{}
	}
	s.vecCache[sentence] = v
	return v, v != nil
}

func cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// ---------------------------------------------------------------------------
// Splitting an answer
// ---------------------------------------------------------------------------

type answerSentence struct {
	Text      string
	Citations []string
}

var (
	citationRe   = regexp.MustCompile(`\s*\[(chunk_[0-9a-zA-Z]+)\]`)
	listMarkerRe = regexp.MustCompile(`^\s*(?:[-*•+]|\d+[.)])\s+`)
	// A sentence ends at . ! or ? followed by space, unless the dot ends a
	// common abbreviation or sits inside a number or file name.
	sentenceEndRe = regexp.MustCompile(`([.!?])\s+`)
)

var abbreviations = map[string]bool{"e.g": true, "i.e": true, "etc": true, "vs": true, "mr": true, "ms": true, "dr": true, "no": true}

// splitAnswer breaks an answer into sentences and list items, pulls out
// [passage_id] citations, and skips pieces under 4 words. A citation in a
// skipped piece is attached to the sentence before it.
func splitAnswer(answer string) []answerSentence {
	var out []answerSentence
	for _, line := range strings.Split(answer, "\n") {
		line = strings.TrimSpace(listMarkerRe.ReplaceAllString(line, ""))
		line = strings.TrimLeft(line, "#> ")
		if line == "" {
			continue
		}
		for _, piece := range splitSentences(line) {
			var cites []string
			for _, m := range citationRe.FindAllStringSubmatch(piece, -1) {
				cites = append(cites, m[1])
			}
			text := strings.TrimSpace(citationRe.ReplaceAllString(piece, ""))
			// "word [id]." leaves "word ." -- tidy the space before the stop.
			text = spaceStop.ReplaceAllString(text, "$1")
			if len(strings.Fields(text)) < minSentenceWords || filler(text) {
				if len(out) > 0 {
					out[len(out)-1].Citations = append(out[len(out)-1].Citations, cites...)
				}
				continue
			}
			out = append(out, answerSentence{Text: text, Citations: cites})
		}
	}
	return out
}

// filler: a piece with no fact word and under 2 plain words, such as "Here is
// what I found." The design names that example under its "under 4 words" rule,
// but it has 5 words; this rule is what skips it.
func filler(text string) bool {
	a := analyse(text, true)
	return len(a.facts) == 0 && len(a.plain) < 2
}

func splitSentences(line string) []string {
	var parts []string
	start := 0
	for _, m := range sentenceEndRe.FindAllStringSubmatchIndex(line, -1) {
		end := m[3] // after the punctuation
		before := line[start:m[2]]
		words := strings.Fields(before)
		if len(words) > 0 {
			last := strings.ToLower(strings.Trim(words[len(words)-1], "([\"'"))
			if line[m[2]] == '.' && abbreviations[last] {
				continue
			}
		}
		// The next character must start a sentence: a capital, digit, quote,
		// bracket or list-like symbol.
		if m[1] < len(line) {
			r, _ := utf8.DecodeRuneInString(line[m[1]:])
			if unicode.IsLower(r) {
				continue
			}
		}
		parts = append(parts, strings.TrimSpace(line[start:end]))
		start = m[1]
	}
	if rest := strings.TrimSpace(line[start:]); rest != "" {
		parts = append(parts, rest)
	}
	return parts
}

// splitPassageSentences splits passage text into sentences, one line at a time.
func splitPassageSentences(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(listMarkerRe.ReplaceAllString(line, ""))
		if line == "" {
			continue
		}
		out = append(out, splitSentences(line)...)
	}
	return out
}

// ---------------------------------------------------------------------------
// Words and facts
// ---------------------------------------------------------------------------

// Fact kinds. File names count as paths, so a wrong file name clashes with a
// right path.
const (
	factNumber = "number"
	factDate   = "date"
	factPath   = "path"
	factCode   = "code"
	factName   = "name"
	// An all-capitals word (VPN, API) is its own kind: a person's name in the
	// answer must not "clash" with an acronym in the passage.
	factAcronym = "acronym"
)

type fact struct {
	Text string
	Norm string
	Kind string
	Pos  int // token position in the sentence
	// Unit is the plain word right after a number ("30 days" -> "day"), so
	// "30 days" does not match a passage that says "30 minutes".
	Unit string
}

type token struct {
	text  string
	plain string // stemmed plain word, "" for facts and common words
	fact  *fact
}

type analysed struct {
	text   string
	tokens []token
	facts  []fact
	plain  map[string]bool
	quote  []string // lower-case words, for 8-word runs
	lower  string
}

var (
	compoundRe = regexp.MustCompile(`[\p{L}\p{N}_$]+(?:[./:,-][\p{L}\p{N}_]+)*`)
	wordRe     = regexp.MustCompile(`[\p{L}\p{N}]+`)
	quoteRe    = regexp.MustCompile(`[\p{L}\p{N}_]+`)
	numberRe   = regexp.MustCompile(`^\$?v?\d+(?:[.,:]\d+)*%?$`)
	dateRe     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(?:T[\d:]+Z?)?$`)
	fileRe     = regexp.MustCompile(`^[\p{L}\p{N}_-]+\.[A-Za-z][A-Za-z0-9]{0,7}$`)
	camelRe    = regexp.MustCompile(`^[A-Za-z]*[a-z][A-Z][A-Za-z0-9]*$|^[A-Z][a-z0-9]+[A-Z][A-Za-z0-9]*$`)
	nameRe     = regexp.MustCompile(`^(?:[A-Z][a-z]+|[A-Z]{2,}[a-z]?)$`)
	letterRe   = regexp.MustCompile(`[\p{L}]`)
	digitsRe   = regexp.MustCompile(`^\d+$`)
	spaceStop  = regexp.MustCompile(`\s+([.!?,;:])`)
)

var months = map[string]bool{"january": true, "february": true, "march": true, "april": true, "may": true, "june": true,
	"july": true, "august": true, "september": true, "october": true, "november": true, "december": true}

var stopwords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a an the is are was were be been being am in on at to of for and or but not no nor
		with by as it its it's this that these those we you i he she they them our your his her their my me us from into
		onto after before so than then there here has have had do does did done will would should can could may might
		must shall also just about which what who whom whose when where why how all any each if because up out over under
		again more most some such only very too until while both between both either neither one ones per via within without
		let lets like s t re ve ll d m yes ok okay`) {
		stopwords[w] = true
	}
}

func stem(w string) string {
	switch {
	case len(w) > 5 && strings.HasSuffix(w, "ing"):
		return w[:len(w)-3]
	case len(w) > 4 && strings.HasSuffix(w, "ed"):
		return w[:len(w)-2]
	case len(w) > 4 && strings.HasSuffix(w, "es") && !strings.HasSuffix(w, "ses"):
		return w[:len(w)-2]
	case len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		return w[:len(w)-1]
	}
	return w
}

// classify returns the fact kind of a compound token, or "".
func classify(tok string, sentenceStart bool) string {
	t := strings.Trim(tok, ".,:;")
	switch {
	case t == "":
		return ""
	case dateRe.MatchString(t):
		return factDate
	case numberRe.MatchString(t):
		return factNumber
	case strings.Contains(t, "/") && letterRe.MatchString(t):
		return factPath
	case fileRe.MatchString(t) && letterRe.MatchString(strings.SplitN(t, ".", 2)[0]):
		return factPath
	case strings.Contains(t, "_") && letterRe.MatchString(t):
		return factCode
	case camelRe.MatchString(t):
		return factCode
	case months[strings.ToLower(t)] && unicode.IsUpper([]rune(t)[0]):
		return factDate
	case len(t) >= 2 && strings.ToUpper(t) == t && unicode.IsUpper([]rune(t)[0]) && letterRe.MatchString(t):
		return factAcronym
	case !sentenceStart && nameRe.MatchString(t) && t != "I":
		return factName
	}
	return ""
}

// analyse tokenises a sentence into facts, plain words and quote words.
func analyse(text string, isSentence bool) analysed {
	a := analysed{text: text, plain: map[string]bool{}}
	first := true
	for _, m := range compoundRe.FindAllString(text, -1) {
		raw := strings.Trim(m, ".,:;-")
		if raw == "" {
			continue
		}
		start := first
		first = false
		if kind := classify(raw, start); kind != "" {
			f := fact{Text: raw, Norm: strings.ToLower(raw), Kind: kind, Pos: len(a.tokens)}
			a.facts = append(a.facts, f)
			ff := f
			a.tokens = append(a.tokens, token{text: raw, fact: &ff})
			continue
		}
		for _, w := range wordRe.FindAllString(raw, -1) {
			lw := strings.ToLower(w)
			tk := token{text: lw}
			if !stopwords[lw] && !digitsRe.MatchString(lw) {
				tk.plain = stem(lw)
				a.plain[tk.plain] = true
			}
			a.tokens = append(a.tokens, tk)
		}
	}
	for i := range a.facts {
		f := &a.facts[i]
		if f.Kind == factNumber && f.Pos+1 < len(a.tokens) && a.tokens[f.Pos+1].fact == nil {
			f.Unit = a.tokens[f.Pos+1].plain
			a.tokens[f.Pos].fact.Unit = f.Unit
		}
	}
	a.lower = strings.ToLower(text)
	for _, w := range quoteRe.FindAllString(a.lower, -1) {
		a.quote = append(a.quote, w)
	}
	return a
}

// factWords lists a sentence's fact words (tests).
func factWords(sentence string) []fact { return analyse(sentence, true).facts }

func (u *unit) prepare() {
	u.lower = strings.ToLower(u.text)
	u.plain = map[string]bool{}
	for _, s := range splitPassageSentences(u.text) {
		a := analyse(s, true)
		u.sentences = append(u.sentences, a)
		for p := range a.plain {
			u.plain[p] = true
		}
	}
	u.stems = map[string]bool{}
	for p := range u.plain {
		u.stems[prefix3(p)] = true
	}
	words := quoteRe.FindAllString(u.lower, -1)
	u.words = map[string]bool{}
	for i := 0; i+quoteRunWords <= len(words); i++ {
		u.words[strings.Join(words[i:i+quoteRunWords], " ")] = true
	}
}

// quotes: 8 or more words in a row match.
func (u *unit) quotes(a analysed) bool {
	for i := 0; i+quoteRunWords <= len(a.quote); i++ {
		if u.words[strings.Join(a.quote[i:i+quoteRunWords], " ")] {
			return true
		}
	}
	return false
}

// hasFact: the fact word appears in the passage as a whole word.
func (u *unit) hasFact(f fact) bool { return containsWord(u.lower, f.Norm) }

// containsWord reports whether needle occurs in hay with no letter, digit or
// underscore on either side. Both are lower-case.
func containsWord(hay, needle string) bool {
	if needle == "" {
		return false
	}
	isWord := func(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }
	for from := 0; from < len(hay); {
		i := strings.Index(hay[from:], needle)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(needle)
		before, _ := utf8.DecodeLastRuneInString(hay[:i])
		after, _ := utf8.DecodeRuneInString(hay[end:])
		if (i == 0 || !isWord(before)) && (end == len(hay) || !isWord(after)) {
			return true
		}
		_, size := utf8.DecodeRuneInString(hay[i:])
		from = i + size
	}
	return false
}

// factsMatch: at least one fact word, every fact word in the passage (a
// number with the same unit word after it, so "30 days" does not match "30
// minutes"), and at least 2 plain words shared with the passage. The words may
// come from different passage sentences: an answer often joins two sentences
// of one chat turn.
func (u *unit) factsMatch(a analysed) bool {
	if len(a.facts) == 0 {
		return false
	}
	for _, f := range a.facts {
		if !u.hasFact(f) {
			return false
		}
		if f.Unit != "" {
			ok := false
			for _, ps := range u.sentences {
				if numberWithUnit(ps, f) {
					ok = true
					break
				}
			}
			if !ok {
				return false
			}
		}
	}
	return u.sharedPlain(a) >= factsMinShared
}

// sharedStems counts the sentence's plain words whose stem the passage
// holds ("owned" and "owner"). Only a tie-break between passages that
// already match on facts and exact words; never a reason to match.
func (u *unit) sharedStems(a analysed) int {
	n := 0
	for p := range a.plain {
		if u.stems[prefix3(p)] {
			n++
		}
	}
	return n
}

// prefix3 cuts a plain word to its first 3 letters when it has 3 or more,
// so "own" (owned) and "owner" meet. Only used to break ties.
func prefix3(w string) string {
	r := []rune(w)
	if len(r) >= 3 {
		return string(r[:3])
	}
	return w
}

// sharedPlain counts the sentence's plain words that the passage holds.
func (u *unit) sharedPlain(a analysed) int {
	shared := 0
	for p := range a.plain {
		if u.plain[p] {
			shared++
		}
	}
	return shared
}

// numberWithUnit: the passage sentence has the number followed by the same
// unit word, or the number with no word after it (a bare "7443").
func numberWithUnit(ps analysed, f fact) bool {
	for i, t := range ps.tokens {
		if t.fact == nil || t.fact.Norm != f.Norm {
			continue
		}
		if i+1 >= len(ps.tokens) || ps.tokens[i+1].fact != nil || ps.tokens[i+1].plain == "" || ps.tokens[i+1].plain == f.Unit {
			return true
		}
	}
	return false
}

// factConflict: the sentence has a fact of some kind the passage lacks, while
// the passage has a fact of that same kind.
func (u *unit) factConflict(a analysed) bool {
	for _, f := range a.facts {
		if u.hasFact(f) {
			continue
		}
		for _, ps := range u.sentences {
			for _, g := range ps.facts {
				if g.Kind == f.Kind {
					return true
				}
			}
		}
	}
	return false
}

// clashes: close wording with one passage sentence, and a different fact of
// the same kind (see the file comment for the two ways it is found).
func (u *unit) clashes(a analysed) bool {
	_, ok := u.clashSentence(a)
	return ok
}

func (u *unit) clashSentence(a analysed) (analysed, bool) {
	if len(a.facts) == 0 || len(a.plain) == 0 {
		return analysed{}, false
	}
	for _, ps := range u.sentences {
		shared := 0
		for p := range a.plain {
			if ps.plain[p] {
				shared++
			}
		}
		if shared < clashMinShared {
			continue
		}
		// The 60% wording rule guards the loose different-fact test. The
		// anchored test carries its own wording evidence (2 shared words
		// right before each fact), so it does not need the 60%.
		close := float64(shared) >= clashMinShare*float64(len(a.plain))
		if (close && differentFact(a, ps)) || anchoredDifference(a, ps) {
			return ps, true
		}
	}
	return analysed{}, false
}

// differentFact: the sentence has a fact the passage sentence lacks, and the
// passage sentence has a fact of the same kind the sentence lacks.
func differentFact(a, ps analysed) bool {
	pset, aset := map[string]bool{}, map[string]bool{}
	for _, g := range ps.facts {
		pset[g.Norm] = true
	}
	for _, f := range a.facts {
		aset[f.Norm] = true
	}
	for _, f := range a.facts {
		if pset[f.Norm] {
			continue
		}
		for _, g := range ps.facts {
			if g.Kind == f.Kind && !aset[g.Norm] {
				return true
			}
		}
	}
	return false
}

// anchoredDifference: a fact in the sentence and a different fact of the same
// kind in the passage sentence are introduced by the same words. "listens on
// port 8443" against "staging proxy = 7443" shares no exact phrase, so the rule
// compares the up to 4 plain words before each fact (stopping at another fact)
// and needs at least 2 in common. Passage facts the sentence also names are
// skipped: "7443, not 8443" in a passage does not clash with "port 7443".
func anchoredDifference(a, ps analysed) bool {
	aset := map[string]bool{}
	for _, f := range a.facts {
		aset[f.Norm] = true
	}
	for _, f := range a.facts {
		before := plainBefore(a, f.Pos)
		if len(before) < anchorMinShared {
			continue
		}
		for _, g := range ps.facts {
			if g.Kind != f.Kind || g.Norm == f.Norm || aset[g.Norm] {
				continue
			}
			shared := 0
			for w := range plainBefore(ps, g.Pos) {
				if before[w] {
					shared++
				}
			}
			if shared >= anchorMinShared {
				return true
			}
		}
	}
	return false
}

// plainBefore returns the up to 4 plain words before token pos, stopping at
// another fact.
func plainBefore(a analysed, pos int) map[string]bool {
	out := map[string]bool{}
	for i := pos - 1; i >= 0 && len(out) < anchorWords; i-- {
		if a.tokens[i].fact != nil {
			break
		}
		if a.tokens[i].plain != "" {
			out[a.tokens[i].plain] = true
		}
	}
	return out
}

// quoteAround returns up to 200 characters of the passage around the first
// fact or matching word of the sentence.
func (u *unit) quoteAround(a analysed) string {
	pos := -1
	for _, f := range a.facts {
		if i := strings.Index(u.lower, f.Norm); i >= 0 {
			pos = i
			break
		}
	}
	if pos < 0 {
		for _, w := range a.quote {
			if len(w) > 3 {
				if i := strings.Index(u.lower, w); i >= 0 {
					pos = i
					break
				}
			}
		}
	}
	return window(u.text, u.lower, pos)
}

func (u *unit) clashQuote(a analysed) string {
	if ps, ok := u.clashSentence(a); ok {
		return clip(ps.text, maxQuoteChars)
	}
	return clip(u.text, maxQuoteChars)
}

// window returns at most 200 characters of text around byte offset pos of
// lower, the lower-cased copy of text. Lower-casing maps rune to rune but can
// change byte lengths (Ⱥ is 2 bytes, ⱥ is 3), so the offset is turned into a
// rune index in lower and applied to text's runes.
func window(text, lower string, pos int) string {
	if pos < 0 || pos > len(lower) {
		return clip(text, maxQuoteChars)
	}
	runes := []rune(text)
	rpos := utf8.RuneCountInString(lower[:pos])
	if rpos > len(runes) {
		rpos = len(runes)
	}
	start := rpos - maxQuoteChars/3
	if start < 0 {
		start = 0
	}
	end := start + maxQuoteChars
	if end > len(runes) {
		end = len(runes)
		start = max(0, end-maxQuoteChars)
	}
	out := string(runes[start:end])
	if start > 0 {
		out = "…" + string([]rune(out)[1:])
	}
	if end < len(runes) {
		r := []rune(out)
		out = string(r[:len(r)-1]) + "…"
	}
	return out
}

func clip(text string, n int) string {
	r := []rune(text)
	if len(r) <= n {
		return text
	}
	return string(r[:n-1]) + "…"
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

// RenderCheckReport renders an answer check: the stamp, the meaning-check
// line, counts, one line per sentence, citations, and unmatched passages.
func RenderCheckReport(r *CheckReport) string {
	var sb strings.Builder
	if st := StampLine(r.audit); st != "" {
		sb.WriteString(st + "\n\n")
	}
	sb.WriteString(renderCheckBody(r, ""))
	return strings.TrimRight(sb.String(), "\n")
}

func renderCheckBody(r *CheckReport, indent string) string {
	var sb strings.Builder
	sb.WriteString(indent + r.MeaningNote + "\n")
	fmt.Fprintf(&sb, "%sChecked %s against %s from %s.\n", indent, plural(len(r.Sentences), "sentence"), plural(r.Passages, "handed-over passage"), plural(len(r.Scope), "Conduit query"))
	if r.Passages == 0 {
		sb.WriteString(indent + "Nothing was handed over in this scope, so no sentence can match.\n")
	}
	var counts []string
	for _, v := range []string{VerdictQuoted, VerdictFactsMatch, VerdictSimilar, VerdictFactsDiffer, VerdictNotFound, VerdictTextGone} {
		if n := r.Counts[v]; n > 0 || v != VerdictTextGone {
			counts = append(counts, fmt.Sprintf("%s %d", v, n))
		}
	}
	sb.WriteString(indent + strings.Join(counts, " · ") + "\n")
	if r.PurgedTexts > 0 {
		fmt.Fprintf(&sb, "%s%d handed-over texts are no longer kept (retention or a removed source); they cannot be compared.\n", indent, r.PurgedTexts)
	}
	for _, s := range r.Sentences {
		fmt.Fprintf(&sb, "\n%s%d. [%s] %s\n", indent, s.Index, s.Verdict, s.Text)
		if s.PassageID != "" {
			fmt.Fprintf(&sb, "%s   passage %s (%s)", indent, s.PassageID, s.HandoverID)
			if s.Score > 0 && s.Verdict == VerdictSimilar {
				fmt.Fprintf(&sb, ", meaning %.2f", s.Score)
			}
			sb.WriteString("\n")
		}
		if s.Quote != "" {
			fmt.Fprintf(&sb, "%s   \"%s\"\n", indent, strings.Join(strings.Fields(s.Quote), " "))
		}
		if s.Note != "" {
			fmt.Fprintf(&sb, "%s   note: %s\n", indent, s.Note)
		}
	}
	if len(r.Citations) > 0 {
		sb.WriteString("\n" + indent + "Citations:\n")
		for _, c := range r.Citations {
			fmt.Fprintf(&sb, "%s- [%s] in sentence %d: %s\n", indent, c.PassageID, c.Sentence, c.Result)
		}
	}
	if len(r.Unmatched) > 0 {
		um := append([]string(nil), r.Unmatched...)
		sort.Strings(um)
		fmt.Fprintf(&sb, "\n%sHanded over but matched by no sentence: %s\n", indent, strings.Join(um, ", "))
	}
	return sb.String()
}

// plural writes "1 sentence" or "3 sentences" ("query" becomes "queries").
func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	if strings.HasSuffix(word, "y") {
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(word, "y"))
	}
	return fmt.Sprintf("%d %ss", n, word)
}
