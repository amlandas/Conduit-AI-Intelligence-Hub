package kbservice

// Lineage (phase 2): a local, hash-chained log of every response that hands
// passage text to an AI tool or prints it from the CLI.
//
// It fills phase 1's HandoverLog hook. Deliver gives each handover an ID and
// hands a snapshot to the lineage writer, which stores it in the background in
// four tables of the same SQLite file:
//
//	kb_handovers       one row per response (who, when, which tool, the query)
//	kb_handover_items  one row per passage per response (status, hash, position)
//	kb_handover_text   the exact text sent, stored once per SHA-256 hash
//	kb_lineage_head    one row: the newest hash, the start hash, lost count
//
// Rules that keep the log honest (design: "Rules for the build"):
//
//   - One writer per program, on its OWN database connection. The main
//     connection pool has one connection; a writer waiting for the write lock
//     there would stall every search in the process.
//   - Never fail a response. A full queue or a failing database drops the
//     entry, counts it in lineage-lost.log (outside the database, so it
//     survives the database being the thing that failed) and records the gap
//     on the next entry that is written.
//   - One chain, many programs. An entry is appended in one transaction: read
//     the head, write the rows, move the head. SQLite serialises writers.
//   - Flush on exit. Close drains the queue for at most 2 seconds, so a CLI
//     search is in the log when the command returns.
//   - The chain covers text hashes, not text, so purging sent text for
//     retention keeps the chain valid.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/simpleflo/conduit/internal/config"
)

// Front ends.
const (
	FrontEndMCP = "mcp"
	FrontEndCLI = "cli"
)

// Handover kinds. Audit entries (an answer check, a log read that prints sent
// text again) are logged, but never listed as sources and never checked.
const (
	KindQuery = "query"
	KindRead  = "read"
	KindAudit = "audit"
)

// Item statuses.
const (
	StatusSent     = "sent"
	StatusCut      = "cut"
	StatusOmitted  = "omitted"
	StatusDerived  = "derived"
	StatusWithheld = "withheld"
)

// LineageLostFile counts entries the log could not write, one line per loss:
// time, count and reason. Never text or a query.
const LineageLostFile = "lineage-lost.log"

// Fixed answers.
const (
	LineageOffMessage   = "Lineage is turned off on this Conduit install."
	NotUsedMessage      = "Conduit was not used in this session."
	NotInSessionMessage = "That handover was not found in this session."
)

// ErrLineageOff is returned by the read side when lineage is turned off.
var ErrLineageOff = errors.New(LineageOffMessage)

// ErrNotInSession is returned for a handover ID outside the caller's connection.
var ErrNotInSession = errors.New(NotInSessionMessage)

// ErrHandoverNotFound is returned for an unknown handover ID (CLI).
var ErrHandoverNotFound = errors.New("no handover has that id. Copy it from the stamp line or from conduit lineage list")

// ---------------------------------------------------------------------------
// Build version (P2-B1)
// ---------------------------------------------------------------------------

var buildVersion atomic.Value

// SetBuildVersion records the binary's version, set from -ldflags by main.
func SetBuildVersion(v string) { buildVersion.Store(v) }

// BuildVersion is the version a handover log entry and the MCP handshake
// report. A source build (no -ldflags) says "dev" plus its VCS revision when
// Go recorded one, so a log entry still names the code that answered.
func BuildVersion() string {
	v, _ := buildVersion.Load().(string)
	if v != "" && v != "dev" {
		return v
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		rev, dirty := "", false
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
		if len(rev) > 7 {
			rev = rev[:7]
		}
		if rev != "" {
			if dirty {
				rev += "-dirty"
			}
			return "dev-" + rev
		}
	}
	return "dev"
}

// ---------------------------------------------------------------------------
// Caller identity
// ---------------------------------------------------------------------------

// Caller is who a response goes to. Front ends put it on the request context;
// Deliver copies it into the Handover before the policy filter runs, so a
// phase 3 rule can depend on the client.
type Caller struct {
	FrontEnd      string // mcp or cli
	ClientName    string // what the MCP client says it is; conduit-cli for the CLI
	ClientVersion string
	ConnectionID  string // random per server connection or CLI process
	Tool          string // optional: overrides the producer's tool name (prompt:kb_context, cli:kb recall)
}

type callerKey struct{}

// WithCaller returns ctx carrying c.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// CallerFrom returns the caller on ctx.
func CallerFrom(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(callerKey{}).(Caller)
	return c, ok
}

// SetDefaultCaller sets the caller used when the context names none (the CLI
// opens a service per command and sets itself here).
func (s *Service) SetDefaultCaller(c Caller) { s.defaultCaller = c }

// NewConnectionID returns a random connection ID.
func NewConnectionID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "conn_" + hex.EncodeToString(b[:])
}

// ---------------------------------------------------------------------------
// Handover IDs and the stamp line
// ---------------------------------------------------------------------------

// crockford is Crockford's base32 alphabet: digits and capitals, no I, L, O, U.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// idGen makes time-sortable handover IDs: h_ + 10 characters of milliseconds +
// 6 random characters. Within one millisecond the random part counts up, so
// IDs made by one program always sort in the order they were made.
type idGen struct {
	mu      sync.Mutex
	lastMs  int64
	lastRnd uint32
}

func newIDGen() *idGen { return &idGen{} }

var handoverIDs = newIDGen()

func (g *idGen) next(now time.Time) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	ms := now.UnixMilli()
	var rnd uint32
	if ms <= g.lastMs {
		ms = g.lastMs
		rnd = g.lastRnd + 1
		if rnd >= 1<<30 {
			ms++
			rnd = 0
		}
	} else {
		var b [4]byte
		_, _ = rand.Read(b[:])
		rnd = (uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])) & (1<<29 - 1)
	}
	g.lastMs, g.lastRnd = ms, rnd
	var out [16]byte
	t := uint64(ms)
	for i := 9; i >= 0; i-- {
		out[i] = crockford[t&31]
		t >>= 5
	}
	r := rnd
	for i := 15; i >= 10; i-- {
		out[i] = crockford[r&31]
		r >>= 5
	}
	return "h_" + string(out[:])
}

// StampLine is the first line of every response that hands out passage text:
//
//	[conduit handover h_01JF3K9Q2ZB7M4XA · 6 passages · cite a passage as [passage_id]]
//	[conduit handover h_01JF3K9Q2ZB7M4XA · 0 passages]
//
// It is "" when the handover has no ID (lineage off).
func StampLine(h *Handover) string {
	if h == nil || h.ID == "" {
		return ""
	}
	n := h.SentCount()
	if n == 0 || len(h.IDs()) == 0 {
		// No passage IDs to cite: an empty answer, or a graph answer
		// (entities, not passages).
		return StampLineShort(h)
	}
	return fmt.Sprintf("[conduit handover %s · %s · cite a passage as [passage_id]]", h.ID, passages(n))
}

// StampLineShort is the stamp without the request to cite, for output that
// prints no passage IDs (CLI kb search, graph answers).
func StampLineShort(h *Handover) string {
	if h == nil || h.ID == "" {
		return ""
	}
	return fmt.Sprintf("[conduit handover %s · %s]", h.ID, passages(h.SentCount()))
}

func passages(n int) string {
	if n == 1 {
		return "1 passage"
	}
	return fmt.Sprintf("%d passages", n)
}

// ParseStamp reads a stamp from the FIRST line of text only. A stamp-like
// line anywhere else (inside indexed chat text, a pasted file) is ignored.
func ParseStamp(text string) (id string, n int, ok bool) {
	first := text
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		first = text[:i]
	}
	m := stampRe.FindStringSubmatch(strings.TrimRight(first, "\r"))
	if m == nil {
		return "", 0, false
	}
	fmt.Sscan(m[2], &n)
	return m[1], n, true
}

// SentCount is how many passage IDs (or graph items) the response hands over.
func (h *Handover) SentCount() int {
	if h == nil {
		return 0
	}
	n := len(h.IDs())
	if h.Graph != nil {
		n += len(h.Graph.Items)
	}
	return n
}

// ---------------------------------------------------------------------------
// The writer
// ---------------------------------------------------------------------------

type lineage struct {
	cfg     config.LineageConfig
	dataDir string
	db      *sql.DB // the writer's own connection
	now     func() time.Time

	q       chan *logEntry
	done    chan struct{}
	closing sync.Once
	closed  atomic.Bool
	// sendMu guards sends on q against close(q): a send on a closed channel
	// panics even inside a select with a default branch. Senders hold it for
	// reading; close holds it for writing.
	sendMu sync.RWMutex
	// abandoned is set when close gave up waiting: the writer then drops what
	// is left without writing, because those entries were already counted
	// as lost.
	abandoned atomic.Bool
	dropped   atomic.Int64 // drops not yet attached to an enqueued entry
	written   atomic.Int64
	lost      atomic.Int64
	maxRec    atomic.Int64 // nanoseconds, slowest Record call
	carry     int          // writer goroutine only: entries lost at write time
	lostMu    sync.Mutex
	testHold  chan struct{} // tests: the writer waits on it before each write
}

// LineageStats reports the writer's counters (tests, doctor).
type LineageStats struct {
	Written   int64
	Lost      int64
	MaxRecord time.Duration
}

// logEntry is a snapshot of one handover, ready to write.
type logEntry struct {
	row   handoverRow
	items []itemRow
	texts []textRow
	flush chan struct{} // a flush marker, not an entry
}

type handoverRow struct {
	ID, TS, FrontEnd, Tool, ClientName, ClientVersion, ConnectionID, ConduitVersion, Query, Kind, PolicyID string
	SentCount, OmittedCount, WithheldCount, CharsSent, GapBefore                                           int
	Seq                                                                                                    int64
	PrevHash, EntryHash                                                                                    string
}

type itemRow struct {
	Seq                                                     int
	ChunkID, DocumentID, Path, Title, PassageDate, Status   string
	ChunkIndex, TurnStart, TurnEnd, HitRank, CharsSent, Blk int
	StartChar, EndChar                                      int
	TextHash, Reason                                        string
}

type textRow struct {
	Hash, Text, DocumentID string
}

const lineageSchema = `
CREATE TABLE IF NOT EXISTS kb_handovers (
	handover_id     TEXT PRIMARY KEY,
	seq             INTEGER NOT NULL UNIQUE,
	ts              TEXT NOT NULL,
	front_end       TEXT NOT NULL DEFAULT '',
	tool            TEXT NOT NULL DEFAULT '',
	client_name     TEXT NOT NULL DEFAULT '',
	client_version  TEXT NOT NULL DEFAULT '',
	connection_id   TEXT NOT NULL DEFAULT '',
	conduit_version TEXT NOT NULL DEFAULT '',
	query           TEXT NOT NULL DEFAULT '',
	kind            TEXT NOT NULL DEFAULT 'query',
	sent_count      INTEGER NOT NULL DEFAULT 0,
	omitted_count   INTEGER NOT NULL DEFAULT 0,
	withheld_count  INTEGER NOT NULL DEFAULT 0,
	chars_sent      INTEGER NOT NULL DEFAULT 0,
	policy_id       TEXT NOT NULL DEFAULT '',
	gap_before      INTEGER NOT NULL DEFAULT 0,
	prev_hash       TEXT NOT NULL DEFAULT '',
	entry_hash      TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS kb_handover_items (
	handover_id  TEXT NOT NULL,
	seq          INTEGER NOT NULL,
	chunk_id     TEXT NOT NULL DEFAULT '',
	document_id  TEXT NOT NULL DEFAULT '',
	path         TEXT NOT NULL DEFAULT '',
	title        TEXT NOT NULL DEFAULT '',
	chunk_index  INTEGER NOT NULL DEFAULT 0,
	turn_start   INTEGER NOT NULL DEFAULT 0,
	turn_end     INTEGER NOT NULL DEFAULT 0,
	start_char   INTEGER NOT NULL DEFAULT 0,
	end_char     INTEGER NOT NULL DEFAULT 0,
	passage_date TEXT NOT NULL DEFAULT '',
	hit_rank     INTEGER NOT NULL DEFAULT 0,
	status       TEXT NOT NULL,
	chars_sent   INTEGER NOT NULL DEFAULT 0,
	text_hash    TEXT NOT NULL DEFAULT '',
	reason       TEXT NOT NULL DEFAULT '',
	block        INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (handover_id, seq)
);
CREATE TABLE IF NOT EXISTS kb_handover_text (
	text_hash  TEXT PRIMARY KEY,
	text       TEXT NOT NULL,
	first_sent TEXT NOT NULL,
	last_sent  TEXT NOT NULL,
	source_id  TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS kb_lineage_head (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	head_hash  TEXT NOT NULL DEFAULT '',
	start_hash TEXT NOT NULL DEFAULT '',
	lost_count INTEGER NOT NULL DEFAULT 0,
	last_prune TEXT NOT NULL DEFAULT '',
	-- last_seq keeps seq growing after a prune removes every entry, so an old
	-- page marker ("before-N") never points into newer entries.
	last_seq   INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO kb_lineage_head (id) VALUES (1);
CREATE INDEX IF NOT EXISTS idx_handover_items_chunk ON kb_handover_items(chunk_id);
CREATE INDEX IF NOT EXISTS idx_handover_items_doc ON kb_handover_items(document_id);
CREATE INDEX IF NOT EXISTS idx_handovers_ts ON kb_handovers(ts);
CREATE INDEX IF NOT EXISTS idx_handovers_conn ON kb_handovers(connection_id);
CREATE INDEX IF NOT EXISTS idx_handover_text_source ON kb_handover_text(source_id);
`

// lineageTables are dropped by RemoveLineage, children first.
var lineageTables = []string{"kb_handover_items", "kb_handover_text", "kb_handovers", "kb_lineage_head"}

// tsLayout is how lineage stores times: UTC, fixed width, so text order is time order.
const tsLayout = "2006-01-02T15:04:05.000Z"

func openLineage(cfg *config.Config, now func() time.Time, queue int) (*lineage, error) {
	db, err := sql.Open("sqlite3", cfg.DatabasePath()+"?_journal_mode=WAL&_foreign_keys=ON&_busy_timeout=5000&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec(lineageSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("lineage tables: %w", err)
	}
	if queue <= 0 {
		queue = 1024
	}
	l := &lineage{cfg: cfg.Lineage, dataDir: cfg.DataDir, db: db, now: now,
		q: make(chan *logEntry, queue), done: make(chan struct{})}
	l.cfg = retention(l.cfg)
	go l.run()
	return l, nil
}

// Record implements HandoverLog. It snapshots the handover and queues it; it
// never blocks and never fails the response.
func (l *lineage) Record(ctx context.Context, h *Handover) {
	start := time.Now()
	defer func() {
		d := int64(time.Since(start))
		for {
			cur := l.maxRec.Load()
			if d <= cur || l.maxRec.CompareAndSwap(cur, d) {
				break
			}
		}
	}()
	e := l.snapshot(h)
	l.sendMu.RLock()
	defer l.sendMu.RUnlock()
	if l.closed.Load() {
		l.loseEntries(1, "program closing")
		return
	}
	e.row.GapBefore = int(l.dropped.Swap(0))
	select {
	case l.q <- e:
	default:
		l.dropped.Add(int64(1 + e.row.GapBefore))
		l.loseEntries(1, "queue full")
	}
}

func (l *lineage) snapshot(h *Handover) *logEntry {
	e := &logEntry{}
	r := &e.row
	r.ID, r.TS = h.ID, h.sentAt.UTC().Format(tsLayout)
	r.FrontEnd, r.Tool, r.ClientName, r.ClientVersion, r.ConnectionID = h.FrontEnd, h.Tool, h.ClientName, h.ClientVersion, h.ConnectionID
	r.ConduitVersion, r.Kind, r.PolicyID = BuildVersion(), h.Kind, h.PolicyID
	if l.cfg.LogQuery {
		r.Query = h.Query
	}
	seenText := map[string]bool{}
	addText := func(text, docID string) string {
		sum := sha256.Sum256([]byte(text))
		hash := hex.EncodeToString(sum[:])
		if !seenText[hash] {
			seenText[hash] = true
			e.texts = append(e.texts, textRow{Hash: hash, Text: text, DocumentID: docID})
		}
		return hash
	}
	seq := 0
	item := func(p Passage, id string) itemRow {
		it := itemRow{Seq: seq, ChunkID: id, DocumentID: p.DocumentID, Path: p.Path, Title: p.Title,
			ChunkIndex: p.Index, TurnStart: p.TurnStart, TurnEnd: p.TurnEnd, StartChar: p.StartChar, EndChar: p.EndChar,
			HitRank: p.HitRank}
		if d := dateText(p); d != "unknown" {
			it.PassageDate = d
		}
		seq++
		return it
	}
	for b, p := range h.Passages {
		hash := addText(p.Text, p.DocumentID)
		n := utf8.RuneCountInString(p.Text)
		status := StatusSent
		if p.CutChars > 0 {
			status = StatusCut
		}
		idsOf := p.ChunkIDs
		if len(idsOf) == 0 {
			idsOf = []string{p.ID}
		}
		for i, id := range idsOf {
			it := item(p, id)
			if len(idsOf) > 1 {
				it.ChunkIndex = p.Index + i
			}
			it.Status, it.CharsSent, it.TextHash, it.Blk = status, n, hash, b+1
			if status == StatusCut {
				it.Reason = fmt.Sprintf("cut: %d characters left out", p.CutChars)
			}
			e.items = append(e.items, it)
			r.SentCount++
		}
		r.CharsSent += n
	}
	if g := h.Graph; g != nil {
		b := len(h.Passages) + 1
		docID := ""
		for _, gi := range g.Items {
			if ds := graphDocIDs(gi.DocumentID); len(ds) > 0 {
				docID = ds[0]
				break
			}
		}
		hash := addText(g.Text, docID)
		n := utf8.RuneCountInString(g.Text)
		for _, gi := range g.Items {
			// An entity merged from several files names them all in one
			// comma list. Log one item per document, so removing any of
			// those sources finds this text and purges it.
			ds := graphDocIDs(gi.DocumentID)
			if len(ds) == 0 {
				ds = []string{""}
			}
			for _, d := range ds {
				it := item(Passage{DocumentID: d, Title: gi.Name}, "")
				it.Status, it.CharsSent, it.TextHash, it.Blk = StatusDerived, n, hash, b
				it.Reason = "graph entity " + gi.Name
				if gi.Type != "" {
					it.Reason += " (" + gi.Type + ")"
				}
				e.items = append(e.items, it)
			}
			r.SentCount++ // one per entity, as the stamp counts them
		}
		r.CharsSent += n
	}
	omitted := h.OmittedPassages
	if len(omitted) == 0 {
		for _, id := range h.Omitted {
			omitted = append(omitted, Passage{ID: id})
		}
	}
	for _, p := range omitted {
		idsOf := p.ChunkIDs
		if len(idsOf) == 0 {
			idsOf = []string{p.ID}
		}
		for _, id := range idsOf {
			it := item(p, id)
			it.Status = StatusOmitted
			it.Reason = fmt.Sprintf("over the size budget of %d characters", h.MaxChars)
			e.items = append(e.items, it)
			r.OmittedCount++
		}
	}
	for _, p := range h.Withheld {
		it := item(p, p.ID)
		it.Status, it.Reason = StatusWithheld, "withheld by policy"
		e.items = append(e.items, it)
		r.WithheldCount++
	}
	return e
}

func (l *lineage) run() {
	defer close(l.done)
	for e := range l.q {
		if e.flush != nil {
			close(e.flush)
			continue
		}
		if l.testHold != nil {
			<-l.testHold
		}
		if l.abandoned.Load() {
			continue // already counted as lost by close
		}
		gap := e.row.GapBefore + l.carry
		e.row.GapBefore = gap
		if err := l.write(e); err != nil {
			l.carry = gap + 1
			l.loseEntries(1, "database: "+firstLine(err.Error()))
			continue
		}
		l.carry = 0
		l.written.Add(1)
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// write appends one entry to the chain in one transaction.
func (l *lineage) write(e *logEntry) error {
	ctx := context.Background()
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var head string
	var lastSeq int64
	if err := tx.QueryRow(`SELECT head_hash, last_seq FROM kb_lineage_head WHERE id = 1`).Scan(&head, &lastSeq); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT MAX(COALESCE(MAX(seq), 0), ?) + 1 FROM kb_handovers`, lastSeq).Scan(&e.row.Seq); err != nil {
		return err
	}
	e.row.PrevHash = head
	e.row.EntryHash = entryHash(e.row, e.items)
	r := e.row
	if _, err := tx.Exec(`INSERT INTO kb_handovers (handover_id, seq, ts, front_end, tool, client_name, client_version,
		connection_id, conduit_version, query, kind, sent_count, omitted_count, withheld_count, chars_sent, policy_id,
		gap_before, prev_hash, entry_hash) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.Seq, r.TS, r.FrontEnd, r.Tool, r.ClientName, r.ClientVersion, r.ConnectionID, r.ConduitVersion, r.Query,
		r.Kind, r.SentCount, r.OmittedCount, r.WithheldCount, r.CharsSent, r.PolicyID, r.GapBefore, r.PrevHash, r.EntryHash); err != nil {
		return err
	}
	for _, it := range e.items {
		if _, err := tx.Exec(`INSERT INTO kb_handover_items (handover_id, seq, chunk_id, document_id, path, title, chunk_index,
			turn_start, turn_end, start_char, end_char, passage_date, hit_rank, status, chars_sent, text_hash, reason, block)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.ID, it.Seq, it.ChunkID, it.DocumentID, it.Path, it.Title, it.ChunkIndex, it.TurnStart, it.TurnEnd,
			it.StartChar, it.EndChar, it.PassageDate, it.HitRank, it.Status, it.CharsSent, it.TextHash, it.Reason, it.Blk); err != nil {
			return err
		}
	}
	for _, t := range e.texts {
		var source string
		if t.DocumentID != "" {
			if err := tx.QueryRow(`SELECT source_id FROM kb_documents WHERE document_id = ?`, t.DocumentID).Scan(&source); err == sql.ErrNoRows {
				// The document was removed (its source too, or the file was
				// deleted) while this entry waited in a queue. Keep the hash
				// in the chain but not the text: a removed source's text
				// must not come back through a late write.
				continue
			}
		}
		// Showing logged text in a terminal (a CLI audit) did not send it to
		// an AI again, so it must not restart that text's retention clock.
		bump := r.Kind != KindAudit || r.FrontEnd == "mcp"
		if _, err := tx.Exec(`INSERT INTO kb_handover_text (text_hash, text, first_sent, last_sent, source_id) VALUES (?,?,?,?,?)
			ON CONFLICT(text_hash) DO UPDATE SET last_sent = CASE WHEN ? THEN excluded.last_sent ELSE kb_handover_text.last_sent END,
			source_id = CASE WHEN kb_handover_text.source_id = '' THEN excluded.source_id ELSE kb_handover_text.source_id END`,
			t.Hash, t.Text, r.TS, r.TS, source, bump); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE kb_lineage_head SET head_hash = ?, lost_count = lost_count + ?, last_seq = ? WHERE id = 1`, r.EntryHash, r.GapBefore, r.Seq); err != nil {
		return err
	}
	return tx.Commit()
}

// entryHash is SHA-256 of the previous hash and a fixed form of the row and
// its items. Editing or deleting any entry breaks every hash after it.
func entryHash(r handoverRow, items []itemRow) string {
	h := sha256.New()
	f := func(v any) { fmt.Fprintf(h, "%q\x1f", fmt.Sprint(v)) }
	for _, v := range []any{r.PrevHash, r.ID, r.Seq, r.TS, r.FrontEnd, r.Tool, r.ClientName, r.ClientVersion,
		r.ConnectionID, r.ConduitVersion, r.Query, r.Kind, r.SentCount, r.OmittedCount, r.WithheldCount,
		r.CharsSent, r.PolicyID, r.GapBefore} {
		f(v)
	}
	for _, it := range items {
		h.Write([]byte{'\x1e'})
		for _, v := range []any{it.Seq, it.ChunkID, it.DocumentID, it.Path, it.Title, it.ChunkIndex, it.TurnStart,
			it.TurnEnd, it.StartChar, it.EndChar, it.PassageDate, it.HitRank, it.Status, it.CharsSent, it.TextHash,
			it.Reason, it.Blk} {
			f(v)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// loseEntries appends one line to lineage-lost.log. It never fails.
func (l *lineage) loseEntries(n int, reason string) {
	l.lost.Add(int64(n))
	l.lostMu.Lock()
	defer l.lostMu.Unlock()
	f, err := os.OpenFile(filepath.Join(l.dataDir, LineageLostFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	reason = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' {
			return ' '
		}
		return r
	}, reason)
	fmt.Fprintf(f, "%s\t%d\t%s\n", time.Now().UTC().Format(time.RFC3339), n, reason)
}

// flush waits until every entry queued before the call is written.
func (l *lineage) flush(timeout time.Duration) {
	done := make(chan struct{})
	l.sendMu.RLock()
	if l.closed.Load() {
		l.sendMu.RUnlock()
		return
	}
	select {
	case l.q <- &logEntry{flush: done}:
	case <-time.After(timeout):
		l.sendMu.RUnlock()
		return
	}
	l.sendMu.RUnlock()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// close drains the queue for at most 2 seconds, then closes the connection.
func (l *lineage) close() {
	l.closing.Do(func() {
		l.sendMu.Lock()
		l.closed.Store(true)
		close(l.q)
		l.sendMu.Unlock()
		select {
		case <-l.done:
		case <-time.After(2 * time.Second):
			l.abandoned.Store(true)
			if n := len(l.q); n > 0 {
				l.loseEntries(n, "program exited before the log was written")
			}
		}
		l.db.Close()
	})
}

// ---------------------------------------------------------------------------
// Service methods: the switch, flushing, counters
// ---------------------------------------------------------------------------

// LineageEnabled reports whether lineage is on for this service.
func (s *Service) LineageEnabled() bool { return s.lin != nil }

// FlushLineage waits until every handover delivered so far is in the log.
func (s *Service) FlushLineage() {
	if s.lin != nil {
		s.lin.flush(10 * time.Second)
	}
}

// LineageStats reports the writer's counters.
func (s *Service) LineageStats() LineageStats {
	if s.lin == nil {
		return LineageStats{}
	}
	return LineageStats{Written: s.lin.written.Load(), Lost: s.lin.lost.Load(), MaxRecord: time.Duration(s.lin.maxRec.Load())}
}

// LineageLostCount is the total of lineage-lost.log: entries any Conduit
// program failed to write.
func (s *Service) LineageLostCount() int { return LostCount(s.cfg.DataDir) }

// LostCount sums lineage-lost.log in dataDir.
func LostCount(dataDir string) int {
	b, err := os.ReadFile(filepath.Join(dataDir, LineageLostFile))
	if err != nil {
		return 0
	}
	total := 0
	for _, line := range strings.Split(string(b), "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) >= 2 {
			var n int
			fmt.Sscan(parts[1], &n)
			total += n
		}
	}
	return total
}

func (s *Service) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// lineageTablesExist reports whether the log tables are in the database
// (they may be, with lineage now turned off).
// graphDocIDs splits a graph entity's source_document_id, which is a comma
// list when the entity was merged from several documents.
func graphDocIDs(v string) []string {
	var out []string
	for _, d := range strings.Split(v, ",") {
		if d = strings.TrimSpace(d); d != "" {
			out = append(out, d)
		}
	}
	return out
}

func lineageTablesExist(ctx context.Context, db *sql.DB) bool {
	var n int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='kb_handovers'`).Scan(&n)
	return n > 0
}

// ---------------------------------------------------------------------------
// Retention
// ---------------------------------------------------------------------------

// PruneReport says what a prune removed.
type PruneReport struct {
	EntriesRemoved int `json:"entries_removed"`
	TextsPurged    int `json:"texts_purged"`
}

// pruneAtStart applies retention when a program starts, at most once a day.
func (l *lineage) pruneAtStart(now time.Time) {
	pruneAtStartOn(l.db, l.cfg, now)
}

// pruneAtStartOn applies retention on db at most once a day. It also runs
// when lineage is turned off but the tables exist, so an old log still ages
// out instead of being kept for ever.
func pruneAtStartOn(db *sql.DB, cfg config.LineageConfig, now time.Time) {
	var last string
	if err := db.QueryRow(`SELECT last_prune FROM kb_lineage_head WHERE id = 1`).Scan(&last); err != nil {
		return
	}
	if last == now.UTC().Format("2006-01-02") {
		return
	}
	cfg = retention(cfg)
	_, _ = pruneOn(db, now, now.AddDate(0, 0, -cfg.KeepDays), now.AddDate(0, 0, -cfg.KeepTextDays))
}

// retention fills the default keep periods.
func retention(cfg config.LineageConfig) config.LineageConfig {
	if cfg.KeepDays <= 0 {
		cfg.KeepDays = 90
	}
	if cfg.KeepTextDays <= 0 {
		cfg.KeepTextDays = 30
	}
	return cfg
}

// prune removes whole entries older than entryCutoff from the start of the
// chain, records the new start hash, and purges sent text last sent before
// textCutoff. One transaction.
func (l *lineage) prune(now, entryCutoff, textCutoff time.Time) (*PruneReport, error) {
	return pruneOn(l.db, now, entryCutoff, textCutoff)
}

func pruneOn(db *sql.DB, now, entryCutoff, textCutoff time.Time) (*PruneReport, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rep := &PruneReport{}
	rows, err := tx.Query(`SELECT handover_id, ts, entry_hash FROM kb_handovers ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	var drop []string
	var newStart string
	cut := entryCutoff.UTC().Format(tsLayout)
	for rows.Next() {
		var id, ts, hash string
		if err := rows.Scan(&id, &ts, &hash); err != nil {
			rows.Close()
			return nil, err
		}
		if ts >= cut {
			break
		}
		drop = append(drop, id)
		newStart = hash
	}
	rows.Close()
	for _, id := range drop {
		if _, err := tx.Exec(`DELETE FROM kb_handover_items WHERE handover_id = ?`, id); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM kb_handovers WHERE handover_id = ?`, id); err != nil {
			return nil, err
		}
	}
	rep.EntriesRemoved = len(drop)
	if newStart != "" {
		if _, err := tx.Exec(`UPDATE kb_lineage_head SET start_hash = ? WHERE id = 1`, newStart); err != nil {
			return nil, err
		}
	}
	res, err := tx.Exec(`DELETE FROM kb_handover_text WHERE last_sent < ?`, textCutoff.UTC().Format(tsLayout))
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	rep.TextsPurged = int(n)
	if _, err := tx.Exec(`UPDATE kb_lineage_head SET last_prune = ? WHERE id = 1`, now.UTC().Format("2006-01-02")); err != nil {
		return nil, err
	}
	return rep, tx.Commit()
}

// LineagePrune applies retention now. A non-zero before also removes every
// entry, and every sent text, older than it: each cut-off is the later of
// the retention cut-off and before. It works with lineage turned off too, as
// long as an old log exists, so that log can still be cleared.
func (s *Service) LineagePrune(ctx context.Context, before time.Time) (*PruneReport, error) {
	now := s.now()
	db := s.db
	cfg := retention(s.cfg.Lineage)
	if s.lin != nil {
		s.FlushLineage()
		db, cfg = s.lin.db, s.lin.cfg
	} else if !lineageTablesExist(ctx, s.db) {
		return nil, ErrLineageOff
	}
	entryCut, textCut := now.AddDate(0, 0, -cfg.KeepDays), now.AddDate(0, 0, -cfg.KeepTextDays)
	if !before.IsZero() {
		if before.After(entryCut) {
			entryCut = before
		}
		if before.After(textCut) {
			textCut = before
		}
	}
	return pruneOn(db, now, entryCut, textCut)
}

// purgeSourceText removes the sent text of a removed source at once. Its
// handover rows stay until they age out; the chain stays valid because it
// covers hashes, not text.
func (s *Service) purgeSourceText(ctx context.Context, sourceID string, docIDs []string) {
	db := s.db
	if s.lin != nil {
		s.FlushLineage()
		db = s.lin.db
	}
	if !lineageTablesExist(ctx, db) {
		return
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM kb_handover_text WHERE source_id = ?`, sourceID); err != nil {
		s.logger.Warn().Err(err).Msg("could not purge the sent text of a removed source")
	}
	// Text stored under another source ID, or none, but logged against one of
	// this source's documents: answer-check quotes, graph answers. Delete it
	// by the items that name those documents.
	for start := 0; start < len(docIDs); start += 500 {
		chunk := docIDs[start:min(start+500, len(docIDs))]
		args := make([]any, len(chunk))
		for i, d := range chunk {
			args[i] = d
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		if _, err := db.ExecContext(ctx, `DELETE FROM kb_handover_text WHERE text_hash IN
			(SELECT text_hash FROM kb_handover_items WHERE text_hash != '' AND document_id IN (`+marks+`))`, args...); err != nil {
			s.logger.Warn().Err(err).Msg("could not purge the sent text of a removed source")
		}
	}
}

// ---------------------------------------------------------------------------
// Verify
// ---------------------------------------------------------------------------

// VerifyReport is the result of checking the hash chain.
type VerifyReport struct {
	OK           bool   `json:"ok"`
	Entries      int    `json:"entries"`
	BrokenAt     string `json:"broken_at,omitempty"`
	BrokenReason string `json:"broken_reason,omitempty"`
	Gaps         int    `json:"gaps"`
	GapEntries   int    `json:"gap_entries"`
	LostLogged   int    `json:"lost_logged"`
}

// LineageVerify recomputes every entry's hash and checks each points back to
// the one before it, from the start hash pruning left to the head.
func (s *Service) LineageVerify(ctx context.Context) (*VerifyReport, error) {
	if s.lin == nil && !lineageTablesExist(ctx, s.db) {
		return nil, ErrLineageOff
	}
	s.FlushLineage()
	rep := &VerifyReport{OK: true, LostLogged: s.LineageLostCount()}
	// Another process may append or prune while this one reads, so the head
	// and the entries are read on one connection inside one read
	// transaction: one snapshot of the file (WAL). The main pool has a
	// single connection, which this holds until it is done.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN`); err != nil {
		return nil, err
	}
	defer conn.ExecContext(context.Background(), `ROLLBACK`)
	var head, start string
	if err := conn.QueryRowContext(ctx, `SELECT head_hash, start_hash FROM kb_lineage_head WHERE id = 1`).Scan(&head, &start); err != nil {
		return nil, fmt.Errorf("read the chain head: %w", err)
	}
	recs, err := lineageScanOn(ctx, conn, `1=1 ORDER BY h.seq`, nil, true)
	if err != nil {
		return nil, err
	}
	prev := start
	for _, rec := range recs {
		rep.Entries++
		if rec.GapBefore > 0 {
			rep.Gaps++
			rep.GapEntries += rec.GapBefore
		}
		if !rep.OK {
			continue
		}
		if rec.PrevHash != prev {
			rep.OK, rep.BrokenAt, rep.BrokenReason = false, rec.ID, "does not point back to the entry before it (an entry was removed or changed)"
			continue
		}
		if entryHash(rec.row(), rec.itemRows()) != rec.EntryHash {
			rep.OK, rep.BrokenAt, rep.BrokenReason = false, rec.ID, "its content no longer matches its hash (it was edited)"
			continue
		}
		prev = rec.EntryHash
	}
	if rep.OK && prev != head {
		rep.OK, rep.BrokenAt, rep.BrokenReason = false, "(end of log)", "the newest entry is missing"
	}
	return rep, nil
}

// ---------------------------------------------------------------------------
// Uninstall
// ---------------------------------------------------------------------------

// RemoveLineage drops the four lineage tables and lineage-lost.log. It is
// what `conduit uninstall` does even with --keep-data: lineage is history,
// not knowledge base data. Sources, documents and passages are untouched.
func RemoveLineage(cfg *config.Config) error {
	_ = os.Remove(filepath.Join(cfg.DataDir, LineageLostFile))
	if _, err := os.Stat(cfg.DatabasePath()); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite3", cfg.DatabasePath()+"?_busy_timeout=5000")
	if err != nil {
		return err
	}
	defer db.Close()
	for _, t := range lineageTables {
		if _, err := db.Exec(`DROP TABLE IF EXISTS ` + t); err != nil {
			return fmt.Errorf("drop %s: %w", t, err)
		}
	}
	return nil
}
