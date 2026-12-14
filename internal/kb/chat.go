package kb

// Chat readers and the turn packer (phase 1).
//
// A chat log is read into a Conversation: an ordered list of turns, each with a
// speaker, a time and the words exactly as the file holds them. Nothing on the
// way in summarises, rewrites or normalises the text -- summarising is the
// problem phase 1 exists to solve.
//
// The turns are then rendered into one transcript and packed into passages of
// whole turns. Passages are contiguous slices of that transcript, so joining
// them in order gives the transcript back byte for byte (AC-08).

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// ChatTurn is one message in a conversation.
type ChatTurn struct {
	Index int       // 1-based, in file order
	Role  string    // user, assistant, tool or system
	Time  time.Time // zero when the file has no time for it
	Text  string    // the words, exactly as in the file
}

// Conversation is a chat log read into turns.
type Conversation struct {
	Origin       string // reader name: claude-code, jsonl, markdown-chat
	Title        string
	Turns        []ChatTurn
	SkippedLines int               // lines no reader could parse
	Meta         map[string]string // e.g. session_id, cwd
}

// Tool-result storage modes (open question 2; default head).
const (
	ToolResultsHead = "head"
	ToolResultsFull = "full"
	ToolResultsNone = "none"
)

// ChatReadOptions controls what a reader keeps.
type ChatReadOptions struct {
	ToolResults    string // head (default), full or none
	ToolResultHead int    // characters kept in head mode; default 500
}

// DefaultChatReadOptions keeps the first 500 characters of each tool result.
func DefaultChatReadOptions() ChatReadOptions {
	return ChatReadOptions{ToolResults: ToolResultsHead, ToolResultHead: 500}
}

func (o ChatReadOptions) normalised() ChatReadOptions {
	switch o.ToolResults {
	case ToolResultsFull, ToolResultsNone, ToolResultsHead:
	default:
		o.ToolResults = ToolResultsHead
	}
	if o.ToolResultHead <= 0 {
		o.ToolResultHead = 500
	}
	return o
}

// ErrNotAChat means no reader recognised the file as a conversation. For a
// .jsonl file in a chat source that is reported as a skipped file; for a
// Markdown file it simply means the file is an ordinary document.
var ErrNotAChat = errors.New("not a recognised chat log")

// ReadChatFile reads data (the content of path) as a conversation, picking the
// reader by extension and content. It returns ErrNotAChat when none applies.
func ReadChatFile(path string, data []byte, opts ChatReadOptions) (*Conversation, error) {
	opts = opts.normalised()
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jsonl":
		return readJSONLChat(data, opts)
	case ".md", ".markdown":
		return readMarkdownChat(data)
	default:
		return nil, ErrNotAChat
	}
}

// ---------------------------------------------------------------------------
// JSONL: Claude Code sessions and the generic role/content format
// ---------------------------------------------------------------------------

// jsonlLine is the union of the fields the two JSONL readers look at. Unknown
// fields are ignored, so a new field in a future Claude Code release does not
// break the reader.
type jsonlLine struct {
	Type      string          `json:"type"`
	Message   json.RawMessage `json:"message"`
	Timestamp string          `json:"timestamp"`
	SessionID string          `json:"sessionId"`
	Cwd       string          `json:"cwd"`
	Summary   string          `json:"summary"`
	IsMeta    bool            `json:"isMeta"` // Claude Code bookkeeping (command echoes, caveats)

	// IsCompactSummary marks the summary the model wrote when the session was
	// compacted. It is not something either party said, and storing it as a
	// word-for-word user turn would be exactly the summary phase 1 avoids.
	IsCompactSummary bool `json:"isCompactSummary"`

	// Generic JSONL.
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Time      string          `json:"time"`
	CreatedAt string          `json:"created_at"`
}

type ccMessage struct {
	ID      string          `json:"id"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type contentBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"` // tool_result: string or blocks
}

func readJSONLChat(data []byte, opts ChatReadOptions) (*Conversation, error) {
	var lines []jsonlLine
	skipped := 0
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var l jsonlLine
		if err := json.Unmarshal(raw, &l); err != nil {
			skipped++
			continue
		}
		lines = append(lines, l)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read chat log: %w", err)
	}

	ccLines, genericLines := 0, 0
	for i := range lines {
		l := &lines[i]
		if (l.Type == "user" || l.Type == "assistant") && len(l.Message) > 0 {
			ccLines++
			continue
		}
		// Generic logs put role and content at the top level, or nest them
		// in a "message" object ({"role": ..., "message": {"content": ...}}).
		if len(l.Message) > 0 && (l.Role == "" || len(l.Content) == 0) {
			var m ccMessage
			if json.Unmarshal(l.Message, &m) == nil {
				if l.Role == "" {
					l.Role = m.Role
				}
				if len(l.Content) == 0 {
					l.Content = m.Content
				}
			}
		}
		if l.Role != "" && len(l.Content) > 0 {
			genericLines++
		}
	}
	var conv *Conversation
	switch {
	case ccLines > 0 && ccLines >= genericLines:
		conv = readClaudeCode(lines, opts)
	case genericLines > 0:
		conv = readGenericJSONL(lines, opts)
	default:
		return nil, fmt.Errorf("%w: no line has a Claude Code message or a role and content", ErrNotAChat)
	}
	conv.SkippedLines = skipped
	if len(conv.Turns) == 0 {
		return nil, fmt.Errorf("%w: no turns found", ErrNotAChat)
	}
	return conv, nil
}

func readClaudeCode(lines []jsonlLine, opts ChatReadOptions) *Conversation {
	conv := &Conversation{Origin: "claude-code", Meta: map[string]string{}}
	lastAssistantID := ""
	for _, l := range lines {
		if l.Type == "summary" && l.Summary != "" && conv.Title == "" {
			conv.Title = l.Summary
			continue
		}
		if l.Type != "user" && l.Type != "assistant" {
			continue // system, file-history and other bookkeeping lines
		}
		if l.IsMeta || l.IsCompactSummary {
			continue // injected by the client, not said by either party
		}
		if conv.Meta["session_id"] == "" && l.SessionID != "" {
			conv.Meta["session_id"] = l.SessionID
		}
		if conv.Meta["cwd"] == "" && l.Cwd != "" {
			conv.Meta["cwd"] = l.Cwd
		}
		var m ccMessage
		if err := json.Unmarshal(l.Message, &m); err != nil {
			continue
		}
		role, text := renderContent(l.Type, m.Content, opts)
		if strings.TrimSpace(text) == "" {
			continue // e.g. an assistant line holding only a reasoning block
		}
		ts := parseChatTime(l.Timestamp)

		// Claude Code writes one line per content block of an assistant
		// message, all sharing message.id. They are one turn.
		if role == "assistant" && m.ID != "" && m.ID == lastAssistantID && len(conv.Turns) > 0 {
			prev := &conv.Turns[len(conv.Turns)-1]
			prev.Text += "\n" + text
			continue
		}
		lastAssistantID = ""
		if role == "assistant" {
			lastAssistantID = m.ID
		}
		conv.Turns = append(conv.Turns, ChatTurn{Index: len(conv.Turns) + 1, Role: role, Time: ts, Text: text})
	}
	if conv.Title == "" {
		conv.Title = firstUserLine(conv)
	}
	// A first message that is markup (a slash-command echo, an injected
	// <tag>) makes a poor title; name the session by folder and date instead.
	if conv.Title == "" || strings.HasPrefix(conv.Title, "<") {
		title := "Claude Code session"
		if cwd := conv.Meta["cwd"]; cwd != "" {
			title += " in " + filepath.Base(cwd)
		}
		if t := firstTime(conv.Turns); !t.IsZero() {
			title += ", " + t.UTC().Format("2006-01-02")
		}
		conv.Title = title
	}
	return conv
}

func readGenericJSONL(lines []jsonlLine, opts ChatReadOptions) *Conversation {
	conv := &Conversation{Origin: "jsonl", Meta: map[string]string{}}
	for _, l := range lines {
		if l.Role == "" || len(l.Content) == 0 {
			continue
		}
		role, text := renderContent(l.Role, l.Content, opts)
		if strings.TrimSpace(text) == "" {
			continue
		}
		ts := l.Timestamp
		if ts == "" {
			ts = l.Time
		}
		if ts == "" {
			ts = l.CreatedAt
		}
		conv.Turns = append(conv.Turns, ChatTurn{Index: len(conv.Turns) + 1, Role: role, Time: parseChatTime(ts), Text: text})
	}
	conv.Title = firstUserLine(conv)
	return conv
}

// renderContent turns message content (a string or a list of blocks) into the
// turn's role and text. Text blocks are kept whole; a tool call becomes one
// line; a tool result follows the tool-result setting; reasoning is dropped.
func renderContent(role string, raw json.RawMessage, opts ChatReadOptions) (string, string) {
	role = normaliseRole(role)
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return role, s
	}
	var blocks []contentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return role, ""
	}
	var parts []string
	onlyToolResults := len(blocks) > 0
	for _, b := range blocks {
		if b.Type != "tool_result" {
			onlyToolResults = false
		}
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "tool_use":
			parts = append(parts, toolUseLine(b))
		case "tool_result":
			if t := toolResultText(b.Content, opts); t != "" {
				parts = append(parts, t)
			}
		case "image", "document":
			// The bytes are not text; keep a marker so the turn shows that
			// something was attached.
			parts = append(parts, "["+b.Type+" attached]")
		case "thinking", "redacted_thinking":
			// Hidden reasoning is not part of what was said (AC-07).
		}
	}
	if onlyToolResults && role == "user" {
		role = "tool"
	}
	return role, strings.Join(parts, "\n")
}

func normaliseRole(r string) string {
	switch strings.ToLower(r) {
	case "user", "human":
		return "user"
	case "assistant", "ai", "model", "claude", "bot":
		return "assistant"
	case "tool", "function":
		return "tool"
	case "system", "developer":
		return "system"
	default:
		return strings.ToLower(r)
	}
}

// toolUseLine renders a tool call as one line: the tool name and its main
// input. File names and commands are exactly the details people ask about.
func toolUseLine(b contentBlock) string {
	var in map[string]any
	_ = json.Unmarshal(b.Input, &in)
	main := ""
	// "text" and "message" cover messaging tools (posting a reply), where the
	// words sent ARE the detail a later question asks about.
	for _, k := range []string{"file_path", "path", "command", "pattern", "url", "query", "notebook_path", "text", "message", "description", "prompt"} {
		if v, ok := in[k].(string); ok && v != "" {
			// Capped so one huge pasted script does not swamp the turn; the
			// cap is generous because file names and flags hide in long
			// commands.
			if utf8.RuneCountInString(v) > 1000 {
				v = string([]rune(v)[:1000]) + "…"
			}
			main = k + "=" + v
			break
		}
	}
	if main == "" && len(b.Input) > 0 && string(b.Input) != "null" {
		main = string(b.Input)
		if utf8.RuneCountInString(main) > 200 {
			main = string([]rune(main)[:200]) + "…"
		}
	}
	main = strings.ReplaceAll(main, "\n", " ")
	return strings.TrimSpace("→ tool " + b.Name + " " + main)
}

func toolResultText(raw json.RawMessage, opts ChatReadOptions) string {
	if opts.ToolResults == ToolResultsNone || len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		var blocks []contentBlock
		if err := json.Unmarshal(raw, &blocks); err == nil {
			var parts []string
			for _, b := range blocks {
				if b.Type == "text" {
					parts = append(parts, b.Text)
				}
			}
			text = strings.Join(parts, "\n")
		}
	}
	if text == "" {
		return ""
	}
	if opts.ToolResults == ToolResultsFull {
		return "← result\n" + text
	}
	n := utf8.RuneCountInString(text)
	if n <= opts.ToolResultHead {
		return "← result\n" + text
	}
	head := string([]rune(text)[:opts.ToolResultHead])
	return fmt.Sprintf("← result\n%s\n[tool result cut: %d more characters not stored]", head, n-opts.ToolResultHead)
}

var chatTimeLayouts = []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05"}

func parseChatTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, l := range chatTimeLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func firstUserLine(c *Conversation) string {
	for _, t := range c.Turns {
		if t.Role == "user" {
			line := strings.TrimSpace(strings.SplitN(t.Text, "\n", 2)[0])
			if utf8.RuneCountInString(line) > 80 {
				line = string([]rune(line)[:80]) + "…"
			}
			return line
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Markdown transcripts
// ---------------------------------------------------------------------------

// speakerLabel matches a line that starts a turn: "User: ...",
// "**Assistant:** ...", "**Turn 12 - user:** ...", "Human: ...".
var speakerLabel = regexp.MustCompile(`(?i)^[ \t]*(?:\*\*)?(?:turn[ \t]+\d+[ \t]*[-–—:][ \t]*)?(user|human|you|assistant|claude|ai|chatgpt|system)[ \t]*(?:\*\*)?[ \t]*:[ \t]*(?:\*\*)?[ \t]?`)

func readMarkdownChat(data []byte) (*Conversation, error) {
	text := string(data)
	lines := strings.SplitAfter(text, "\n")
	type start struct {
		line int
		role string
		rest string
	}
	var starts []start
	users, assistants := 0, 0
	inFence := false
	for i, l := range lines {
		// Speaker labels inside a ``` or ~~~ fence are quoted examples, not
		// turns of this conversation.
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		m := speakerLabel.FindStringSubmatchIndex(l)
		if m == nil {
			continue
		}
		role := normaliseRole(l[m[2]:m[3]])
		switch strings.ToLower(l[m[2]:m[3]]) {
		case "you":
			role = "user"
		case "chatgpt":
			role = "assistant"
		}
		if role == "user" {
			users++
		} else if role == "assistant" {
			assistants++
		}
		starts = append(starts, start{line: i, role: role, rest: l[m[1]:]})
	}
	// A transcript has both speakers, at least two exchanges, and they take
	// turns. A note that quotes one example exchange is an ordinary document
	// (AC-04).
	if users < 2 || assistants < 2 || len(starts) < 4 || !alternates(starts, func(s start) string { return s.role }) {
		return nil, ErrNotAChat
	}

	conv := &Conversation{Origin: "markdown-chat", Meta: map[string]string{}}
	// Text before the first speaker label is never dropped. A leading "# "
	// line is the title; anything else becomes a first turn of role "note".
	var preamble []string
	for _, l := range lines[:starts[0].line] {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "# ") && conv.Title == "" && len(strings.TrimSpace(strings.Join(preamble, ""))) == 0 {
			conv.Title = strings.TrimSpace(strings.TrimPrefix(t, "# "))
			continue
		}
		preamble = append(preamble, l)
	}
	if note := strings.Trim(strings.Join(preamble, ""), "\n"); strings.TrimSpace(note) != "" {
		conv.Turns = append(conv.Turns, ChatTurn{Index: 1, Role: "note", Text: note})
	}
	for i, s := range starts {
		end := len(lines)
		if i+1 < len(starts) {
			end = starts[i+1].line
		}
		body := s.rest + strings.Join(lines[s.line+1:end], "")
		body = strings.TrimRight(body, "\n")
		body = strings.TrimSuffix(body, "\r")
		conv.Turns = append(conv.Turns, ChatTurn{Index: len(conv.Turns) + 1, Role: s.role, Text: body})
	}
	if conv.Title == "" {
		conv.Title = firstUserLine(conv)
	}
	return conv, nil
}

// alternates reports whether speakers mostly take turns: at least half of the
// changes between consecutive labels switch speaker. Strict alternation is too
// strict for real exports, where a user sometimes sends two messages.
func alternates[T any](items []T, role func(T) string) bool {
	if len(items) < 2 {
		return false
	}
	switches := 0
	for i := 1; i < len(items); i++ {
		if role(items[i]) != role(items[i-1]) {
			switches++
		}
	}
	return switches*2 >= len(items)-1
}

// ---------------------------------------------------------------------------
// Transcript and packing
// ---------------------------------------------------------------------------

// TurnSeparator sits between two turns in a transcript, and therefore between
// two passages that end and start on a turn boundary.
const TurnSeparator = "\n\n"

// ChatTimeLayout is how passage and conversation times are stored: fixed
// width, UTC, so string comparison in SQL orders them correctly.
const ChatTimeLayout = "2006-01-02T15:04:05.000Z"

// TurnHeader is the first line of a rendered turn. It is part of the stored
// text so keyword search can match a turn number or a speaker.
func TurnHeader(t ChatTurn) string {
	h := fmt.Sprintf("[%d] %s", t.Index, t.Role)
	if !t.Time.IsZero() {
		h += " · " + t.Time.UTC().Format("2006-01-02 15:04:05") + " UTC"
	}
	return h
}

func renderTurn(t ChatTurn) string { return TurnHeader(t) + "\n" + t.Text }

// RenderTranscript is the conversation as one text: each turn is its header
// line and its words, and turns are separated by a blank line.
func RenderTranscript(c *Conversation) string {
	parts := make([]string, len(c.Turns))
	for i, t := range c.Turns {
		parts[i] = renderTurn(t)
	}
	return strings.Join(parts, TurnSeparator)
}

// PackTurns packs a conversation into passages of whole turns of at most
// maxChars characters each, with no overlap. A turn too long to fit alone is
// split at paragraph, line, sentence or word ends into parts numbered 1..n.
//
// Every passage is the slice transcript[StartChar:EndChar] of
// RenderTranscript(c). Whole-turn passages are separated in the transcript by
// TurnSeparator; parts of one turn are contiguous. JoinPassages relies on
// exactly that.
func PackTurns(documentID string, c *Conversation, maxChars int) []Chunk {
	if maxChars <= 0 {
		maxChars = 1000
	}
	var chunks []Chunk
	offset := 0 // byte offset of the current turn in the transcript

	var cur []ChatTurn
	curStart := 0
	curLen := 0 // runes
	flush := func() {
		if len(cur) == 0 {
			return
		}
		var sb strings.Builder
		for i, t := range cur {
			if i > 0 {
				sb.WriteString(TurnSeparator)
			}
			sb.WriteString(renderTurn(t))
		}
		text := sb.String()
		chunks = append(chunks, Chunk{
			Content:   text,
			StartChar: curStart,
			EndChar:   curStart + len(text),
			TurnStart: cur[0].Index,
			TurnEnd:   cur[len(cur)-1].Index,
			TsStart:   firstTime(cur),
			TsEnd:     lastTime(cur),
		})
		cur, curLen = nil, 0
	}

	for i, t := range c.Turns {
		if i > 0 {
			offset += len(TurnSeparator)
		}
		rendered := renderTurn(t)
		n := utf8.RuneCountInString(rendered)
		switch {
		case n > maxChars:
			flush()
			for p, part := range splitLong(rendered, maxChars) {
				chunks = append(chunks, Chunk{
					Content:   part.text,
					StartChar: offset + part.start,
					EndChar:   offset + part.start + len(part.text),
					TurnStart: t.Index,
					TurnEnd:   t.Index,
					TurnPart:  p + 1,
					TsStart:   t.Time,
					TsEnd:     t.Time,
				})
			}
		case len(cur) > 0 && curLen+utf8.RuneCountInString(TurnSeparator)+n > maxChars:
			flush()
			fallthrough
		default:
			if len(cur) == 0 {
				curStart = offset
				curLen = n
			} else {
				curLen += utf8.RuneCountInString(TurnSeparator) + n
			}
			cur = append(cur, t)
		}
		offset += len(rendered)
	}
	flush()

	for i := range chunks {
		chunks[i].Index = i
		chunks[i].ChunkID = ChunkID(documentID, i, chunks[i].Content)
	}
	return chunks
}

type textPart struct {
	start int
	text  string
}

// splitLong cuts s into contiguous parts of at most max runes, preferring the
// last paragraph end, then line end, then sentence end, then space inside each
// window. No character is dropped: part n+1 starts where part n ended.
func splitLong(s string, max int) []textPart {
	var parts []textPart
	pos := 0
	for pos < len(s) {
		rest := s[pos:]
		if utf8.RuneCountInString(rest) <= max {
			parts = append(parts, textPart{pos, rest})
			break
		}
		// Byte index of the max-th rune boundary.
		limit := 0
		for i := 0; i < max; i++ {
			_, sz := utf8.DecodeRuneInString(rest[limit:])
			limit += sz
		}
		window := rest[:limit]
		cut := -1
		for _, sep := range []string{"\n\n", "\n", ". ", "? ", "! ", " "} {
			if idx := strings.LastIndex(window, sep); idx > len(window)/4 {
				cut = idx + len(sep)
				break
			}
		}
		if cut <= 0 {
			cut = limit
		}
		parts = append(parts, textPart{pos, rest[:cut]})
		pos += cut
	}
	return parts
}

func firstTime(ts []ChatTurn) time.Time {
	for _, t := range ts {
		if !t.Time.IsZero() {
			return t.Time
		}
	}
	return time.Time{}
}

func lastTime(ts []ChatTurn) time.Time {
	for i := len(ts) - 1; i >= 0; i-- {
		if !ts[i].Time.IsZero() {
			return ts[i].Time
		}
	}
	return time.Time{}
}

// JoinPassages rebuilds the text that a run of consecutive passages came from.
//
// For conversations (passages carrying StartChar/EndChar into the transcript)
// two passages that touch are concatenated and two separated by a turn
// boundary get TurnSeparator between them, which gives the transcript back
// byte for byte. Passages without offsets are joined with TurnSeparator.
func JoinPassages(chunks []Chunk) string {
	var sb strings.Builder
	for i, c := range chunks {
		if i > 0 {
			prev := chunks[i-1]
			if !(c.StartChar == prev.EndChar && c.StartChar != 0) {
				sb.WriteString(TurnSeparator)
			}
		}
		sb.WriteString(c.Content)
	}
	return sb.String()
}

// FormatChatTime renders t for storage (ChatTimeLayout), or "" for zero.
func FormatChatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(ChatTimeLayout)
}

// ParseStoredTime parses a stored passage or conversation time.
func ParseStoredTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(ChatTimeLayout, s); err == nil {
		return t
	}
	return parseChatTime(s)
}
