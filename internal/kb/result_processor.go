package kb

import (
	"regexp"
	"sort"
	"strings"
	"time"
)

// ResultProcessor post-processes search results for cleaner output.
type ResultProcessor struct {
	boilerplatePatterns []*regexp.Regexp
}

// NewResultProcessor creates a new result processor.
func NewResultProcessor() *ResultProcessor {
	return &ResultProcessor{
		boilerplatePatterns: compileBoilerplatePatterns(),
	}
}

// ProcessedResult contains a processed search result with merged chunks.
type ProcessedResult struct {
	DocumentID string            `json:"document_id"`
	Path       string            `json:"path"`
	Title      string            `json:"title"`
	Content    string            `json:"content"`
	Score      float64           `json:"score"`
	ChunkCount int               `json:"chunk_count"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	Source     SourceInfo        `json:"source"`

	// Excerpts are the separate pieces Content is made of, in document order.
	// Only true neighbours are merged into one excerpt (B6), and each keeps
	// its own position and passage IDs. Additive JSON field.
	Excerpts []Excerpt `json:"excerpts,omitempty"`

	// Kind is "document" or "conversation".
	Kind string `json:"kind,omitempty"`
}

// Excerpt is a run of consecutive passages from one document.
type Excerpt struct {
	Start     int       `json:"start"` // first passage index
	End       int       `json:"end"`   // last passage index
	ChunkIDs  []string  `json:"chunk_ids"`
	Text      string    `json:"text"`
	TurnStart int       `json:"turn_start,omitempty"`
	TurnEnd   int       `json:"turn_end,omitempty"`
	TsStart   time.Time `json:"ts_start,omitempty"`
	TsEnd     time.Time `json:"ts_end,omitempty"`
}

// SourceInfo provides citation-ready source information.
type SourceInfo struct {
	File    string `json:"file"`
	Page    int    `json:"page,omitempty"`
	Section string `json:"section,omitempty"`
}

// ProcessResults groups raw hits by document, merges neighbouring passages and
// orders documents best first.
//
// Phase 1 fixed three defects here:
//
//   - B1: documents were sorted ascending, with a comment left over from BM25,
//     on hybrid scores where higher is better -- so the tool kept the WORST
//     documents and truncated away the best. In the v2 audit it lost 4 of 7
//     answers that plain search found.
//   - B2: a document's score was the average of its passages, which punished a
//     document with one strong passage and several weak ones. It is now the
//     best passage's score.
//   - B6: merging relied on a position value hits did not carry, so every
//     passage of a document was glued together whatever the distance between
//     them. Hits now carry ChunkIndex; only consecutive passages merge.
//
// The score scale is detected, not assumed: hybrid scores are positive and
// higher is better, raw BM25 scores are negative and lower is better.
func (p *ResultProcessor) ProcessResults(hits []SearchHit) []ProcessedResult {
	if len(hits) == 0 {
		return nil
	}

	lowerIsBetter := true
	for _, h := range hits {
		if h.Score > 0 {
			lowerIsBetter = false
			break
		}
	}
	better := func(a, b float64) bool {
		if lowerIsBetter {
			return a < b
		}
		return a > b
	}

	byDoc := make(map[string][]SearchHit)
	docOrder := make([]string, 0)
	for _, hit := range hits {
		if _, exists := byDoc[hit.DocumentID]; !exists {
			docOrder = append(docOrder, hit.DocumentID)
		}
		byDoc[hit.DocumentID] = append(byDoc[hit.DocumentID], hit)
	}

	results := make([]ProcessedResult, 0, len(docOrder))
	for _, docID := range docOrder {
		docHits := byDoc[docID]
		best := docHits[0].Score
		for _, h := range docHits[1:] {
			if better(h.Score, best) {
				best = h.Score
			}
		}

		excerpts := p.buildExcerpts(docHits)
		texts := make([]string, len(excerpts))
		for i, e := range excerpts {
			texts[i] = e.Text
		}

		result := ProcessedResult{
			DocumentID: docID,
			Path:       docHits[0].Path,
			Title:      docHits[0].Title,
			Content:    strings.Join(texts, "\n\n"),
			Score:      best,
			ChunkCount: len(docHits),
			Metadata:   docHits[0].Metadata,
			Source: SourceInfo{
				File: extractFilename(docHits[0].Path),
			},
			Excerpts: excerpts,
			Kind:     docHits[0].Kind,
		}
		if page, ok := docHits[0].Metadata["page"]; ok {
			if pg, err := parseInt(page); err == nil {
				result.Source.Page = pg
			}
		}
		if section, ok := docHits[0].Metadata["section"]; ok {
			result.Source.Section = section
		}
		results = append(results, result)
	}

	// Best first. Stable, so equal scores keep the searcher's order.
	sort.SliceStable(results, func(i, j int) bool {
		return better(results[i].Score, results[j].Score)
	})

	return results
}

// buildExcerpts sorts one document's hits by position and merges runs of
// consecutive passages. Repeated hits for the same passage are kept once.
func (p *ResultProcessor) buildExcerpts(hits []SearchHit) []Excerpt {
	sorted := make([]SearchHit, 0, len(hits))
	seen := map[string]bool{}
	for _, h := range hits {
		if seen[h.ChunkID] && h.ChunkID != "" {
			continue
		}
		seen[h.ChunkID] = true
		sorted = append(sorted, h)
	}
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].ChunkIndex < sorted[j].ChunkIndex })

	var out []Excerpt
	var run []SearchHit
	flush := func() {
		if len(run) == 0 {
			return
		}
		e := Excerpt{Start: run[0].ChunkIndex, End: run[len(run)-1].ChunkIndex}
		parts := make([]string, len(run))
		for i, h := range run {
			e.ChunkIDs = append(e.ChunkIDs, h.ChunkID)
			parts[i] = p.cleanPassage(h)
		}
		e.TurnStart, e.TurnEnd = run[0].TurnStart, run[len(run)-1].TurnEnd
		e.TsStart, e.TsEnd = run[0].TsStart, run[len(run)-1].TsEnd
		if run[0].Kind == DocumentKindConversation {
			// Conversation passages do not overlap: neighbours are joined
			// exactly as the transcript joins them.
			chunks := make([]Chunk, len(run))
			for i, h := range run {
				chunks[i] = Chunk{Content: parts[i], StartChar: h.StartChar, EndChar: h.EndChar}
			}
			e.Text = JoinPassages(chunks)
		} else {
			// Document passages overlap by up to 100 characters.
			e.Text = removeOverlaps(parts)
		}
		out = append(out, e)
		run = nil
	}
	for _, h := range sorted {
		if len(run) > 0 && h.ChunkIndex != run[len(run)-1].ChunkIndex+1 {
			flush()
		}
		run = append(run, h)
	}
	flush()
	return out
}

// cleanPassage applies the boilerplate filter only where it belongs (B5):
// PDF text, which really does carry page numbers and download banners. It
// never touches a conversation -- a turn whose only content is "8443" is the
// answer, not a page number -- or any other document type.
func (p *ResultProcessor) cleanPassage(h SearchHit) string {
	if h.Kind == DocumentKindConversation {
		return h.Snippet
	}
	if h.MimeType == "application/pdf" || strings.HasSuffix(strings.ToLower(h.Path), ".pdf") {
		return p.filterBoilerplate(h.Snippet)
	}
	return h.Snippet
}

// mergeChunks combines the passages of one document into a single text. Kept
// for callers outside the package that relied on it; it now merges only true
// neighbours (see buildExcerpts).
func (p *ResultProcessor) mergeChunks(hits []SearchHit) string {
	ex := p.buildExcerpts(hits)
	parts := make([]string, len(ex))
	for i, e := range ex {
		parts[i] = e.Text
	}
	return strings.Join(parts, "\n\n")
}

// removeOverlaps merges text parts by detecting and removing overlapping content.
func removeOverlaps(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 {
		return parts[0]
	}

	result := strings.TrimSpace(parts[0])
	for i := 1; i < len(parts); i++ {
		next := strings.TrimSpace(parts[i])
		if next == "" {
			continue
		}

		// Find overlap between end of result and start of next part
		overlapLen := 0
		maxOverlap := min(len(result), len(next), 150) // Check up to 150 chars

		for j := 10; j <= maxOverlap; j++ { // Start at 10 chars to avoid false positives
			if strings.HasSuffix(result, next[:j]) {
				overlapLen = j
			}
		}

		if overlapLen > 0 {
			result += " " + next[overlapLen:]
		} else {
			// No overlap detected, add separator
			result += "\n\n" + next
		}
	}

	return result
}

// filterBoilerplate removes common boilerplate patterns from content.
func (p *ResultProcessor) filterBoilerplate(content string) string {
	result := content

	for _, pattern := range p.boilerplatePatterns {
		result = pattern.ReplaceAllString(result, " ")
	}

	// Clean up excessive whitespace
	result = cleanWhitespace(result)

	return result
}

// compileBoilerplatePatterns returns compiled regex patterns for boilerplate detection.
func compileBoilerplatePatterns() []*regexp.Regexp {
	patterns := []string{
		// Page numbers and navigation
		`(?i)^\s*page\s+\d+\s*(of\s+\d+)?\s*$`,
		`(?m)^\s*\d+\s*$`, // Standalone page numbers
		`(?i)^\s*table of contents\s*$`,

		// PDF artifacts
		`(?i)this content downloaded from[\s\S]*?terms and conditions`,
		`(?i)all rights reserved`,
		`(?i)copyright\s*©?\s*\d{4}`,
		`(?i)^\s*\[?\d+\]?\s*$`, // Footnote numbers

		// JSTOR/Academic boilerplate
		`(?i)all use subject to.*?terms`,
		`(?i)jstor.*?conditions`,

		// Headers/footers patterns
		`(?m)^[-_=]{10,}\s*$`, // Separator lines

		// Hyphenation artifacts from PDF
		`(\w)-\s*\n\s*(\w)`, // Rejoin hyphenated words
	}

	var compiled []*regexp.Regexp
	for _, p := range patterns {
		if re, err := regexp.Compile(p); err == nil {
			compiled = append(compiled, re)
		}
	}
	return compiled
}

// cleanWhitespace normalizes whitespace in content.
func cleanWhitespace(s string) string {
	// Replace multiple spaces with single space
	spaceRe := regexp.MustCompile(`[ \t]+`)
	s = spaceRe.ReplaceAllString(s, " ")

	// Replace multiple newlines with double newline
	nlRe := regexp.MustCompile(`\n{3,}`)
	s = nlRe.ReplaceAllString(s, "\n\n")

	return strings.TrimSpace(s)
}

// getChunkPosition extracts chunk index from metadata.
func getChunkPosition(hit SearchHit) int {
	if hit.Metadata == nil {
		return 0
	}
	if idx, ok := hit.Metadata["chunk_index"]; ok {
		if pos, err := parseInt(idx); err == nil {
			return pos
		}
	}
	return 0
}

// extractFilename extracts just the filename from a path.
func extractFilename(path string) string {
	parts := strings.Split(path, "/")
	if len(parts) > 0 {
		return parts[len(parts)-1]
	}
	return path
}

// parseInt is a helper to parse int from string.
func parseInt(s string) (int, error) {
	var i int
	_, err := strings.NewReader(s).Read([]byte{byte(i)})
	if err != nil {
		return 0, err
	}
	// Simple parsing
	var result int
	for _, c := range s {
		if c >= '0' && c <= '9' {
			result = result*10 + int(c-'0')
		} else {
			break
		}
	}
	return result, nil
}

// FormatForPrompt formats processed results in a prompt-ready format.
func (p *ResultProcessor) FormatForPrompt(results []ProcessedResult) string {
	if len(results) == 0 {
		return "No relevant documents found."
	}

	var sb strings.Builder
	sb.WriteString("## Relevant Context\n\n")

	for i, r := range results {
		sb.WriteString("### ")
		sb.WriteString(r.Title)
		sb.WriteString("\n")
		sb.WriteString("*Source: ")
		sb.WriteString(r.Source.File)
		if r.Source.Page > 0 {
			sb.WriteString(" (page ")
			sb.WriteString(strings.Trim(strings.Replace(strings.Trim(strings.Replace(strings.Trim(strings.Replace(string(rune(r.Source.Page+'0')), "\n", "", -1), " "), "\t", "", -1), " "), "\r", "", -1), " "))
			sb.WriteString(")")
		}
		sb.WriteString("*\n\n")
		sb.WriteString(r.Content)
		sb.WriteString("\n")

		if i < len(results)-1 {
			sb.WriteString("\n---\n\n")
		}
	}

	return sb.String()
}
