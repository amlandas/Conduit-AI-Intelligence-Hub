package kb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/simpleflo/conduit/internal/observability"
)

// Indexer manages document indexing in SQLite with FTS5 and optional vector search.
type Indexer struct {
	db               *sql.DB
	semantic         *SemanticSearcher
	entityExtractor  *EntityExtractor
	kagConfig        KAGConfig
	logger           zerolog.Logger
	semanticErrors   int // Counter for semantic indexing failures in current batch
	extractionErrors int // Counter for KAG extraction failures in current batch

	// queue overrides the entity extractor as the extraction sink (tests).
	queue ExtractionQueue

	// modelMismatch holds the embedding-model mismatch, if any, that caused the
	// semantic failures in this batch. It exists so the caller can say "your
	// model changed, rebuild" instead of the generic "embedding failed, retry",
	// which for this cause would send the user round a loop that cannot work.
	modelMismatch error
}

// NewIndexer creates a new indexer.
func NewIndexer(db *sql.DB) *Indexer {
	return &Indexer{
		db:     db,
		logger: observability.Logger("kb.indexer"),
	}
}

// SetSemanticSearcher enables vector-based semantic search.
// When set, documents will be indexed into both FTS5 and the vector store.
func (idx *Indexer) SetSemanticSearcher(semantic *SemanticSearcher) {
	idx.semantic = semantic
	// Debug, not info. This is a wiring detail of one struct, emitted on every
	// command that opens the knowledge base -- twice, as it happens -- and at
	// info level it was the bulk of what a user saw on stderr when they ran
	// `conduit setup`. Nothing acts on it that is not debugging this file.
	idx.logger.Debug().Msg("semantic search enabled for indexer")
}

// HasSemanticSearch returns whether semantic search is enabled.
func (idx *Indexer) HasSemanticSearch() bool {
	return idx.semantic != nil
}

// SetEntityExtractor enables KAG entity extraction during indexing.
// When set, documents will also have entities extracted and stored in the graph.
func (idx *Indexer) SetEntityExtractor(extractor *EntityExtractor, config KAGConfig) {
	idx.entityExtractor = extractor
	idx.kagConfig = config
	idx.logger.Info().Msg("KAG entity extraction enabled for indexer")
}

// HasEntityExtraction returns whether KAG entity extraction is enabled.
func (idx *Indexer) HasEntityExtraction() bool {
	return idx.entityExtractor != nil && idx.kagConfig.Enabled
}

// ResetSemanticErrors resets the semantic error counter.
// Call this before starting a batch operation to track errors for that batch.
func (idx *Indexer) ResetSemanticErrors() {
	idx.semanticErrors = 0
	idx.modelMismatch = nil
}

// GetSemanticErrors returns the number of semantic indexing failures since last reset.
func (idx *Indexer) GetSemanticErrors() int {
	return idx.semanticErrors
}

// GetModelMismatch returns the embedding-model mismatch behind this batch's
// semantic failures, or nil when they had some other cause.
func (idx *Indexer) GetModelMismatch() error {
	return idx.modelMismatch
}

// ResetExtractionErrors resets the KAG extraction error counter.
func (idx *Indexer) ResetExtractionErrors() {
	idx.extractionErrors = 0
}

// GetExtractionErrors returns the number of KAG extraction failures since last reset.
func (idx *Indexer) GetExtractionErrors() int {
	return idx.extractionErrors
}

// ExtractionQueue receives passages for knowledge-graph entity extraction.
// It is the seam the indexer queues through; production wires it to the
// EntityExtractor when the graph is enabled.
type ExtractionQueue interface {
	Enqueue(chunkID, documentID, title, content string) error
}

// SetExtractionQueue routes extraction through q instead of the entity
// extractor. Tests use it to observe exactly what would be queued.
func (idx *Indexer) SetExtractionQueue(q ExtractionQueue) {
	idx.queue = q
}

// Index indexes a document and its chunks, writing only what changed.
func (idx *Indexer) Index(ctx context.Context, doc *Document, chunks []Chunk) error {
	return idx.IndexWith(ctx, doc, chunks, false)
}

// IndexWith indexes a document and its chunks.
//
// Phase 1 (B10): a re-index writes only the passages whose ID changed. A
// passage ID is a hash of document, position and text, so an unchanged passage
// keeps its ID, its FTS row and its vector, and is not sent to the embedding
// model again. For a chat log that only grows at the end, that means one
// changed passage and the new ones -- not the whole thread -- per new turn.
//
// forceReembed restores the old behaviour (delete everything, embed
// everything). `kb sync --rebuild-vectors` uses it.
//
// When semantic search is enabled the chunk text, its embedding and its
// metadata are written in a SINGLE transaction, so a crash can never leave the
// FTS index and the vector index disagreeing about what is indexed.
//
// Embeddings are generated BEFORE the transaction opens. They are a call to
// the embedding sidecar, and SQLite allows one writer at a time: holding the
// write lock across that call would stall every other writer. If embedding
// fails, ingestion proceeds without vectors -- lexical search still works, and
// the failure is counted for reporting.
func (idx *Indexer) IndexWith(ctx context.Context, doc *Document, chunks []Chunk, forceReembed bool) error {
	if doc.Kind == "" {
		doc.Kind = DocumentKindDocument
	}

	// Chunk IDs must be known before embedding so the vector rows can be keyed
	// by them inside the transaction.
	//
	// The id is recomputed rather than trusted: a caller may have chunked
	// without setting ChunkOptions.DocumentID, and the document identity has to
	// be in the hash. ChunkID is the same function Chunker uses (issue #72).
	chunksWithIDs := make([]Chunk, len(chunks))
	for i, chunk := range chunks {
		chunksWithIDs[i] = chunk
		chunksWithIDs[i].ChunkID = ChunkID(doc.DocumentID, i, chunk.Content)
	}

	// What is already stored, and which of it already has a vector.
	existing, withVector, err := idx.storedChunkIDs(ctx, doc.DocumentID)
	if err != nil {
		return err
	}
	if forceReembed {
		existing, withVector = map[string]bool{}, map[string]bool{}
	}

	newIDs := make(map[string]bool, len(chunksWithIDs))
	var toEmbed []Chunk
	for _, c := range chunksWithIDs {
		newIDs[c.ChunkID] = true
		if !existing[c.ChunkID] {
			toEmbed = append(toEmbed, c)
		} else if !withVector[c.ChunkID] {
			// Kept passage with no vector yet (an earlier embedding failure, or
			// a vector space that was reset): fill it in now.
			toEmbed = append(toEmbed, c)
		}
	}

	var embeddings [][]float32
	if idx.semantic != nil && len(toEmbed) > 0 {
		var embErr error
		embeddings, embErr = idx.semantic.EmbedChunks(ctx, toEmbed)
		if embErr != nil {
			// Info, not Warn (#98): see the aggregate report in `kb sync`.
			idx.logger.Info().
				Err(embErr).
				Str("document_id", doc.DocumentID).
				Msg("embedding failed, indexing lexical content only")
			idx.semanticErrors++
			embeddings = nil
		}
	}

	// The store opens transactions IMMEDIATE (see internal/store), so this
	// takes the write lock now. What is stored is read again UNDER the lock:
	// the read above was only to decide what to embed, and another process
	// (a CLI sync next to an MCP sync on use) may have indexed this document
	// while the embedding call ran. Deciding inserts and deletes from the
	// stale read is how a passage got stored twice.
	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	var oldTitle, oldPath sql.NullString
	docExisted := tx.QueryRowContext(ctx, `SELECT title, path FROM kb_documents WHERE document_id = ?`, doc.DocumentID).
		Scan(&oldTitle, &oldPath) == nil

	var stale []string
	var toInsert []Chunk
	var kept []Chunk
	var txVec map[string]bool
	if forceReembed {
		stale, err = idx.allChunkIDsTx(ctx, tx, doc.DocumentID)
		if err != nil {
			return err
		}
		toInsert = chunksWithIDs
		txVec = map[string]bool{}
	} else {
		var txExisting map[string]bool
		txExisting, txVec, err = idx.storedChunkIDsTx(ctx, tx, doc.DocumentID)
		if err != nil {
			return err
		}
		for id := range txExisting {
			if !newIDs[id] {
				stale = append(stale, id)
			}
		}
		for _, c := range chunksWithIDs {
			if txExisting[c.ChunkID] {
				kept = append(kept, c)
			} else {
				toInsert = append(toInsert, c)
			}
		}
	}
	if err := idx.deleteChunksInTx(ctx, tx, doc.DocumentID, stale); err != nil {
		return fmt.Errorf("delete stale passages: %w", err)
	}

	if err := idx.upsertDocumentTx(ctx, tx, doc, len(chunks)); err != nil {
		return err
	}

	// A kept passage has the same text and position index, but where it sits
	// in the file can move when an earlier part was edited. Positions and
	// turn metadata are refreshed so a rebuilt transcript stays exact.
	for _, c := range kept {
		metaJSON, _ := json.Marshal(c.Metadata)
		if _, err := tx.ExecContext(ctx, `
			UPDATE kb_chunks SET start_char = ?, end_char = ?, metadata = ?,
			       turn_start = ?, turn_end = ?, ts_start = ?, ts_end = ?, turn_part = ?
			WHERE chunk_id = ?`,
			c.StartChar, c.EndChar, string(metaJSON),
			nullInt(c.TurnStart), nullInt(c.TurnEnd),
			nullStr(FormatChatTime(c.TsStart)), nullStr(FormatChatTime(c.TsEnd)),
			nullIntIf(c.TurnPart, c.TurnStart > 0), c.ChunkID); err != nil {
			return fmt.Errorf("refresh passage %d: %w", c.Index, err)
		}
	}

	for _, chunk := range toInsert {
		chunkMetaJSON, _ := json.Marshal(chunk.Metadata)
		_, err = tx.ExecContext(ctx, `
			INSERT INTO kb_chunks
			(chunk_id, document_id, chunk_index, content, start_char, end_char, metadata,
			 turn_start, turn_end, ts_start, ts_end, turn_part)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, chunk.ChunkID, doc.DocumentID, chunk.Index, chunk.Content,
			chunk.StartChar, chunk.EndChar, string(chunkMetaJSON),
			nullInt(chunk.TurnStart), nullInt(chunk.TurnEnd),
			nullStr(FormatChatTime(chunk.TsStart)), nullStr(FormatChatTime(chunk.TsEnd)),
			nullIntIf(chunk.TurnPart, chunk.TurnStart > 0))
		if err != nil {
			return fmt.Errorf("insert chunk %d: %w", chunk.Index, err)
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO kb_fts (rowid, document_id, chunk_id, content, title, path)
			VALUES ((SELECT rowid FROM kb_chunks WHERE chunk_id = ?), ?, ?, ?, ?, ?)
		`, chunk.ChunkID, doc.DocumentID, chunk.ChunkID, chunk.Content, doc.Title, doc.Path)
		if err != nil {
			_, err = tx.ExecContext(ctx, `
				INSERT INTO kb_fts (document_id, chunk_id, content, title, path)
				VALUES (?, ?, ?, ?, ?)
			`, doc.DocumentID, chunk.ChunkID, chunk.Content, doc.Title, doc.Path)
			if err != nil {
				return fmt.Errorf("insert FTS %d: %w", chunk.Index, err)
			}
		}
	}

	// A renamed title or path must reach the FTS rows of kept passages too,
	// since title and path are searchable columns there. Only when it changed:
	// the update scans the FTS table.
	if docExisted && len(kept) > 0 && (oldTitle.String != doc.Title || oldPath.String != doc.Path) {
		if _, err := tx.ExecContext(ctx, `UPDATE kb_fts SET title = ?, path = ? WHERE document_id = ?`,
			doc.Title, doc.Path, doc.DocumentID); err != nil {
			return fmt.Errorf("refresh FTS titles: %w", err)
		}
	}

	// Vectors: only for passages that exist now and still have none. A
	// passage another process stored meanwhile without our embedding gets
	// its vector the next time this document is indexed, or from
	// `conduit kb migrate`, which fills in missing vectors.
	var vecChunks []Chunk
	var vecs [][]float32
	if embeddings != nil {
		for i, c := range toEmbed {
			if !txVec[c.ChunkID] && newIDs[c.ChunkID] {
				vecChunks = append(vecChunks, c)
				vecs = append(vecs, embeddings[i])
			}
		}
	}

	// Write vectors in the SAME transaction as the chunk text and metadata.
	if idx.semantic != nil && len(vecChunks) > 0 {
		if err := idx.semantic.IndexVectorsTx(ctx, tx, doc, vecChunks, vecs); err != nil {
			// A model mismatch means the vector was REFUSED before any row was
			// touched, so the lexical half of this document is still good
			// (#107).
			if errors.Is(err, ErrEmbeddingModelMismatch) {
				idx.logger.Info().
					Err(err).
					Str("document_id", doc.DocumentID).
					Msg("embedding model changed, indexing lexical content only")
				idx.semanticErrors++
				idx.modelMismatch = err
			} else {
				return fmt.Errorf("index vectors: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	idx.queueForExtraction(ctx, doc, toInsert)

	idx.logger.Debug().
		Str("document_id", doc.DocumentID).
		Str("path", doc.Path).
		Int("chunks", len(chunks)).
		Int("written", len(toInsert)).
		Int("removed", len(stale)).
		Int("embedded", len(toEmbed)).
		Bool("semantic", idx.semantic != nil).
		Msg("indexed document")

	return nil
}

// queueForExtraction hands newly written passages to knowledge-graph entity
// extraction when the graph is on.
//
// Conversations are never queued (B14, AC-35). Chat text is the most private
// thing Conduit holds, and extraction can be configured to use a cloud model;
// phase 3 owns any decision to change that.
func (idx *Indexer) queueForExtraction(ctx context.Context, doc *Document, chunks []Chunk) {
	if doc.Kind == DocumentKindConversation || len(chunks) == 0 {
		return
	}
	if idx.queue != nil {
		for _, c := range chunks {
			if err := idx.queue.Enqueue(c.ChunkID, doc.DocumentID, doc.Title, c.Content); err != nil {
				idx.extractionErrors++
			}
		}
		return
	}
	if !idx.HasEntityExtraction() {
		return
	}
	for _, chunk := range chunks {
		if idx.kagConfig.Extraction.EnableBackground {
			if err := idx.entityExtractor.QueueChunk(chunk.ChunkID, doc.DocumentID, doc.Title, chunk.Content); err != nil {
				idx.logger.Debug().Err(err).Str("chunk_id", chunk.ChunkID).Msg("failed to queue chunk for extraction, queue may be full")
				idx.extractionErrors++
			}
		} else if _, err := idx.entityExtractor.ExtractFromChunk(ctx, chunk.ChunkID, doc.DocumentID, doc.Title, chunk.Content); err != nil {
			idx.logger.Debug().Err(err).Str("chunk_id", chunk.ChunkID).Msg("entity extraction failed for chunk")
			idx.extractionErrors++
		}
	}
}

// storedChunkIDs returns the stored passage IDs of a document and the subset
// that has a vector.
func (idx *Indexer) storedChunkIDs(ctx context.Context, documentID string) (map[string]bool, map[string]bool, error) {
	return idx.storedChunkIDsQ(ctx, idx.db, documentID)
}

// storedChunkIDsTx is storedChunkIDs inside a transaction.
func (idx *Indexer) storedChunkIDsTx(ctx context.Context, tx *sql.Tx, documentID string) (map[string]bool, map[string]bool, error) {
	return idx.storedChunkIDsQ(ctx, tx, documentID)
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (idx *Indexer) storedChunkIDsQ(ctx context.Context, q queryer, documentID string) (map[string]bool, map[string]bool, error) {
	all := map[string]bool{}
	vec := map[string]bool{}
	rows, err := q.QueryContext(ctx, `SELECT chunk_id FROM kb_chunks WHERE document_id = ?`, documentID)
	if err != nil {
		return nil, nil, fmt.Errorf("read stored passages: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			all[id] = true
		}
	}
	rows.Close()
	if len(all) == 0 || idx.semantic == nil {
		return all, vec, nil
	}
	vrows, err := q.QueryContext(ctx, `SELECT chunk_id FROM kb_vectors WHERE document_id = ?`, documentID)
	if err != nil {
		if isMissingTableErr(err) {
			return all, vec, nil
		}
		return nil, nil, fmt.Errorf("read stored vectors: %w", err)
	}
	for vrows.Next() {
		var id string
		if err := vrows.Scan(&id); err == nil {
			vec[id] = true
		}
	}
	vrows.Close()
	return all, vec, nil
}

func (idx *Indexer) allChunkIDsTx(ctx context.Context, tx *sql.Tx, documentID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT chunk_id FROM kb_chunks WHERE document_id = ?`, documentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// deleteChunksInTx is the ONE place passages are removed from the index:
// their FTS rows, their vectors and the passages themselves.
//
// Phase 2 (lineage) may need to keep passages that were already handed to an
// AI tool; having a single delete path keeps that a small change.
func (idx *Indexer) deleteChunksInTx(ctx context.Context, tx *sql.Tx, documentID string, chunkIDs []string) error {
	if len(chunkIDs) == 0 {
		return nil
	}
	const batch = 400
	for start := 0; start < len(chunkIDs); start += batch {
		end := start + batch
		if end > len(chunkIDs) {
			end = len(chunkIDs)
		}
		ids := chunkIDs[start:end]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		args := make([]any, 0, len(ids)+1)
		args = append(args, documentID)
		for _, id := range ids {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM kb_fts WHERE document_id = ? AND chunk_id IN (`+ph+`)`, args...); err != nil {
			return fmt.Errorf("delete fts: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM kb_vectors WHERE document_id = ? AND chunk_id IN (`+ph+`)`, args...); err != nil && !isMissingTableErr(err) {
			return fmt.Errorf("delete vectors: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM kb_chunks WHERE document_id = ? AND chunk_id IN (`+ph+`)`, args...); err != nil {
			return fmt.Errorf("delete chunks: %w", err)
		}
	}
	return nil
}

// upsertDocumentTx writes the document row without deleting it first:
// deleting would cascade to the passages that are being kept.
func (idx *Indexer) upsertDocumentTx(ctx context.Context, tx *sql.Tx, doc *Document, chunkCount int) error {
	metadataJSON, _ := json.Marshal(doc.Metadata)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO kb_documents
		(document_id, source_id, path, title, mime_type, size, modified_at, indexed_at, hash, metadata, chunk_count,
		 kind, origin, started_at, ended_at, turn_count)
		VALUES (?, ?, ?, ?, ?, ?, ?, datetime('now'), ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(document_id) DO UPDATE SET
			source_id = excluded.source_id, path = excluded.path, title = excluded.title,
			mime_type = excluded.mime_type, size = excluded.size, modified_at = excluded.modified_at,
			indexed_at = excluded.indexed_at, hash = excluded.hash, metadata = excluded.metadata,
			chunk_count = excluded.chunk_count, kind = excluded.kind, origin = excluded.origin,
			started_at = excluded.started_at, ended_at = excluded.ended_at, turn_count = excluded.turn_count
	`, doc.DocumentID, doc.SourceID, doc.Path, doc.Title, doc.MimeType,
		doc.Size, FormatModTime(doc.ModifiedAt), doc.Hash, string(metadataJSON), chunkCount,
		doc.Kind, nullStr(doc.Origin), nullStr(FormatChatTime(doc.StartedAt)), nullStr(FormatChatTime(doc.EndedAt)),
		nullIntIf(doc.TurnCount, doc.Kind == DocumentKindConversation))
	if err != nil {
		return fmt.Errorf("insert document: %w", err)
	}
	return nil
}

// touchDocument records a new size and modified time for a document whose
// content did not change, so the next sync can skip reading it.
func (idx *Indexer) touchDocument(ctx context.Context, documentID string, size int64, modified time.Time) {
	_, _ = idx.db.ExecContext(ctx, `UPDATE kb_documents SET size = ?, modified_at = ? WHERE document_id = ?`,
		size, FormatModTime(modified), documentID)
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt(i int) any {
	if i == 0 {
		return nil
	}
	return i
}

func nullIntIf(i int, ok bool) any {
	if !ok {
		return nil
	}
	return i
}

// Delete removes a document and its chunks from the index.
// If semantic search is enabled, it also removes vector embeddings.
func (idx *Indexer) Delete(ctx context.Context, documentID string) error {
	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	if err := idx.deleteInTx(ctx, tx, documentID); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	// Delete vectors if semantic search is enabled
	if idx.semantic != nil {
		if err := idx.semantic.DeleteDocument(ctx, documentID); err != nil {
			idx.logger.Warn().
				Err(err).
				Str("document_id", documentID).
				Msg("failed to delete document vectors")
		}
	}

	return nil
}

// DeleteBySource removes all vectors for a source (KB) from the vector store.
// This is called when removing a KB to clean up all associated vectors.
// Returns the number of vectors deleted, or 0 if semantic search is not enabled.
func (idx *Indexer) DeleteBySource(ctx context.Context, sourceID string) (int, error) {
	if idx.semantic == nil {
		// Semantic search not enabled, no vectors to delete
		return 0, nil
	}

	deleted, err := idx.semantic.DeleteBySource(ctx, sourceID)
	if err != nil {
		idx.logger.Warn().
			Err(err).
			Str("source_id", sourceID).
			Msg("failed to delete source vectors")
		return 0, err
	}

	idx.logger.Info().
		Str("source_id", sourceID).
		Int("deleted", deleted).
		Msg("deleted source vectors")

	return deleted, nil
}

// deleteInTx deletes a document within a transaction: its passages through
// the single passage-delete path, then the document row.
func (idx *Indexer) deleteInTx(ctx context.Context, tx *sql.Tx, documentID string) error {
	ids, err := idx.allChunkIDsTx(ctx, tx, documentID)
	if err != nil {
		return fmt.Errorf("list passages: %w", err)
	}
	if err := idx.deleteChunksInTx(ctx, tx, documentID, ids); err != nil {
		return err
	}
	// FTS rows written by very old builds may lack a matching passage; sweep
	// them by document so a delete never leaves searchable ghosts.
	if _, err := tx.ExecContext(ctx, `DELETE FROM kb_fts WHERE document_id = ?`, documentID); err != nil {
		return fmt.Errorf("delete fts: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM kb_documents WHERE document_id = ?`, documentID); err != nil {
		return fmt.Errorf("delete document: %w", err)
	}
	return nil
}

// isMissingTableErr reports whether err is SQLite complaining that a table does
// not exist, which is the expected shape on a database that predates the
// migration introducing it.
func isMissingTableErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table")
}

// ErrDocumentNotFound reports that no indexed document matched a lookup.
//
// It carries no detail about the lookup key or the corpus, so a caller can
// decide for itself how much to say. Issue #91: the MCP server answers a path
// miss with a fixed message rather than reflecting anything back to the client.
var ErrDocumentNotFound = errors.New("document not found")

// GetDocument retrieves a document by ID.
func (idx *Indexer) GetDocument(ctx context.Context, documentID string) (*Document, error) {
	doc, err := idx.getDocumentBy(ctx, "document_id", documentID)
	if errors.Is(err, ErrDocumentNotFound) {
		// Message text is unchanged from before this became a shared helper:
		// "document not found: <id>".
		return nil, fmt.Errorf("%w: %s", ErrDocumentNotFound, documentID)
	}
	return doc, err
}

// GetDocumentByPath retrieves a document by its indexed path (#91).
//
// kb_documents.path is UNIQUE, so at most one row can match. Paths are stored
// absolute and matched exactly: no filesystem resolution, no cleaning, no
// relative-path guessing happens here, because a lookup key must not be able to
// reach outside what is already indexed. A miss returns ErrDocumentNotFound.
func (idx *Indexer) GetDocumentByPath(ctx context.Context, path string) (*Document, error) {
	return idx.getDocumentBy(ctx, "path", path)
}

// getDocumentBy loads one document row by a unique column.
//
// column is never caller-supplied: it comes from the fixed set of literals used
// by GetDocument and GetDocumentByPath, both of which name a UNIQUE column. The
// value is always bound as a parameter.
func (idx *Indexer) getDocumentBy(ctx context.Context, column, value string) (*Document, error) {
	row := idx.db.QueryRowContext(ctx, `
		SELECT document_id, source_id, path, title, mime_type, size,
		       modified_at, indexed_at, hash, metadata, chunk_count,
		       COALESCE(kind, 'document'), COALESCE(origin, ''), COALESCE(started_at, ''),
		       COALESCE(ended_at, ''), COALESCE(turn_count, 0)
		FROM kb_documents
		WHERE `+column+` = ?
	`, value)

	var doc Document
	var modifiedAt, indexedAt sql.NullString
	var metadata string
	var startedAt, endedAt string

	err := row.Scan(
		&doc.DocumentID, &doc.SourceID, &doc.Path, &doc.Title, &doc.MimeType,
		&doc.Size, &modifiedAt, &indexedAt, &doc.Hash, &metadata, &doc.ChunkCount,
		&doc.Kind, &doc.Origin, &startedAt, &endedAt, &doc.TurnCount,
	)
	doc.StartedAt = ParseStoredTime(startedAt)
	doc.EndedAt = ParseStoredTime(endedAt)
	if err == sql.ErrNoRows {
		return nil, ErrDocumentNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scan document: %w", err)
	}

	if modifiedAt.Valid {
		doc.ModifiedAt = parseModTime(modifiedAt.String)
	}
	if indexedAt.Valid {
		doc.IndexedAt, _ = time.Parse("2006-01-02 15:04:05", indexedAt.String)
	}
	json.Unmarshal([]byte(metadata), &doc.Metadata)

	return &doc, nil
}

// GetChunks retrieves chunks for a document.
func (idx *Indexer) GetChunks(ctx context.Context, documentID string) ([]Chunk, error) {
	rows, err := idx.db.QueryContext(ctx, `
		SELECT chunk_id, chunk_index, content, start_char, end_char, metadata,
		       COALESCE(turn_start, 0), COALESCE(turn_end, 0), COALESCE(turn_part, 0),
		       COALESCE(ts_start, ''), COALESCE(ts_end, '')
		FROM kb_chunks
		WHERE document_id = ?
		ORDER BY chunk_index
	`, documentID)
	if err != nil {
		return nil, fmt.Errorf("query chunks: %w", err)
	}
	defer rows.Close()

	var chunks []Chunk
	for rows.Next() {
		var chunk Chunk
		var metadata string
		var tsStart, tsEnd string

		if err := rows.Scan(
			&chunk.ChunkID, &chunk.Index, &chunk.Content,
			&chunk.StartChar, &chunk.EndChar, &metadata,
			&chunk.TurnStart, &chunk.TurnEnd, &chunk.TurnPart, &tsStart, &tsEnd,
		); err != nil {
			continue
		}
		chunk.TsStart = ParseStoredTime(tsStart)
		chunk.TsEnd = ParseStoredTime(tsEnd)

		json.Unmarshal([]byte(metadata), &chunk.Metadata)
		chunks = append(chunks, chunk)
	}

	return chunks, rows.Err()
}

// GetStats returns indexing statistics.
func (idx *Indexer) GetStats(ctx context.Context) (*IndexStats, error) {
	stats := &IndexStats{}

	row := idx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_documents`)
	row.Scan(&stats.TotalDocuments)

	row = idx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_chunks`)
	row.Scan(&stats.TotalChunks)

	row = idx.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM kb_documents`)
	row.Scan(&stats.TotalBytes)

	row = idx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_sources`)
	row.Scan(&stats.TotalSources)

	// KAG statistics
	stats.KAGEnabled = idx.HasEntityExtraction()
	if stats.KAGEnabled {
		row = idx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_entities`)
		row.Scan(&stats.TotalEntities)

		row = idx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_relations`)
		row.Scan(&stats.TotalRelations)
	}

	return stats, nil
}

// IndexStats contains indexing statistics.
type IndexStats struct {
	TotalSources   int   `json:"total_sources"`
	TotalDocuments int   `json:"total_documents"`
	TotalChunks    int   `json:"total_chunks"`
	TotalBytes     int64 `json:"total_bytes"`
	// KAG statistics
	TotalEntities  int  `json:"total_entities,omitempty"`
	TotalRelations int  `json:"total_relations,omitempty"`
	KAGEnabled     bool `json:"kag_enabled"`
}

// Optimize runs VACUUM and other optimizations on the database.
func (idx *Indexer) Optimize(ctx context.Context) error {
	// Optimize FTS index
	_, err := idx.db.ExecContext(ctx, `INSERT INTO kb_fts(kb_fts) VALUES('optimize')`)
	if err != nil {
		idx.logger.Warn().Err(err).Msg("FTS optimize failed")
	}

	// Analyze tables
	_, err = idx.db.ExecContext(ctx, `ANALYZE kb_documents`)
	if err != nil {
		return fmt.Errorf("analyze documents: %w", err)
	}

	_, err = idx.db.ExecContext(ctx, `ANALYZE kb_chunks`)
	if err != nil {
		return fmt.Errorf("analyze chunks: %w", err)
	}

	idx.logger.Info().Msg("index optimized")
	return nil
}

// Rebuild rebuilds the FTS index from chunks.
func (idx *Indexer) Rebuild(ctx context.Context) error {
	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Clear FTS
	_, err = tx.ExecContext(ctx, `DELETE FROM kb_fts`)
	if err != nil {
		return fmt.Errorf("clear fts: %w", err)
	}

	// Rebuild from chunks
	_, err = tx.ExecContext(ctx, `
		INSERT INTO kb_fts (document_id, chunk_id, content, title, path)
		SELECT c.document_id, c.chunk_id, c.content, d.title, d.path
		FROM kb_chunks c
		JOIN kb_documents d ON c.document_id = d.document_id
	`)
	if err != nil {
		return fmt.Errorf("rebuild fts: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	idx.logger.Info().Msg("FTS index rebuilt")
	return nil
}

// WP-3.4 deleted Indexer.generateUniqueChunkID. It was the second of the two
// chunk-id functions tracked as issue #72; the surviving one is kb.ChunkID in
// chunker.go, which hashes the identical "documentID:index:content" payload.

// parseModTime reads a stored modified_at: the phase 1 UTC form with
// nanoseconds, or v2's local-time form without.
func parseModTime(s string) time.Time {
	if t, err := time.Parse("2006-01-02 15:04:05.000000000", s); err == nil {
		return t
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.Local); err == nil {
		return t
	}
	return time.Time{}
}

// Knowledge-graph chunk selection. kag-sync builds its queries from these so
// that chat passages can never be selected for entity extraction (B14).
const (
	// KAGExcludeConversations is the condition every kag-sync selection adds.
	// It needs kb_documents joined as d.
	KAGExcludeConversations = `COALESCE(d.kind, 'document') <> 'conversation'`

	// KAGPendingChunksSQL selects passages not yet extracted (or failed).
	KAGPendingChunksSQL = `SELECT c.chunk_id, c.document_id, c.content, COALESCE(d.title, '') AS title
		FROM kb_chunks c
		LEFT JOIN kb_extraction_status s ON c.chunk_id = s.chunk_id
		LEFT JOIN kb_documents d ON c.document_id = d.document_id
		WHERE (s.status IS NULL OR s.status = 'error') AND ` + KAGExcludeConversations

	// KAGAllChunksSQL selects every eligible passage (kag-sync --force).
	KAGAllChunksSQL = `SELECT c.chunk_id, c.document_id, c.content, COALESCE(d.title, '') AS title
		FROM kb_chunks c
		LEFT JOIN kb_documents d ON c.document_id = d.document_id
		WHERE ` + KAGExcludeConversations
)
