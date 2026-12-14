package kb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/simpleflo/conduit/internal/observability"
)

// SourceManager manages KB source folders.
type SourceManager struct {
	db          *sql.DB
	indexer     *Indexer
	chunker     *Chunker
	cleaner     *ContentCleaner
	extractors  *ExtractorRegistry
	logger      zerolog.Logger
	maxFileSize int64 // Maximum file size to index (default 100MB)

	chatOpts ChatReadOptions // what chat readers keep (tool results)
}

// NewSourceManager creates a new source manager.
func NewSourceManager(db *sql.DB) *SourceManager {
	return &SourceManager{
		db:          db,
		indexer:     NewIndexer(db),
		chunker:     NewChunker(),
		cleaner:     NewContentCleaner(),
		extractors:  NewExtractorRegistry(),
		logger:      observability.Logger("kb.source"),
		maxFileSize: 100 * 1024 * 1024, // Default 100MB
		chatOpts:    DefaultChatReadOptions(),
	}
}

// SetChatOptions sets what chat readers keep (kb.chat.tool_results).
func (sm *SourceManager) SetChatOptions(opts ChatReadOptions) {
	sm.chatOpts = opts.normalised()
}

// SetMaxFileSize sets the maximum file size for indexing.
func (sm *SourceManager) SetMaxFileSize(size int64) {
	sm.maxFileSize = size
	sm.logger.Debug().Int64("max_file_size", size).Msg("max file size set")
}

// SetSemanticSearcher enables semantic search for the source manager's indexer.
// This must be called after NewSourceManager to enable vector-based search.
func (sm *SourceManager) SetSemanticSearcher(semantic *SemanticSearcher) {
	sm.indexer.SetSemanticSearcher(semantic)
}

// Indexer returns the source manager's indexer.
func (sm *SourceManager) Indexer() *Indexer {
	return sm.indexer
}

// Add adds a new source folder.
func (sm *SourceManager) Add(ctx context.Context, req AddSourceRequest) (*Source, error) {
	// Validate path exists
	info, err := os.Stat(req.Path)
	if err != nil {
		return nil, fmt.Errorf("path not accessible: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("path is not a directory: %s", req.Path)
	}

	// Normalize path
	absPath, err := filepath.Abs(req.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}

	profile := req.Profile
	switch profile {
	case "", SourceProfileDocuments:
		profile = SourceProfileDocuments
	case SourceProfileChat:
	default:
		return nil, fmt.Errorf("unknown source profile %q (want %q or %q)", profile, SourceProfileDocuments, SourceProfileChat)
	}

	// Set defaults
	patterns := req.Patterns
	if len(patterns) == 0 {
		patterns = DefaultPatterns
		if profile == SourceProfileChat {
			patterns = DefaultChatPatterns
		}
	}
	excludes := req.Excludes
	if len(excludes) == 0 {
		excludes = DefaultExcludes
	}
	syncMode := req.SyncMode
	if syncMode == "" {
		syncMode = "manual"
	}
	name := req.Name
	if name == "" {
		name = filepath.Base(absPath)
	}

	source := &Source{
		SourceID:  uuid.New().String(),
		Path:      absPath,
		Name:      name,
		Type:      "folder",
		Patterns:  patterns,
		Excludes:  excludes,
		SyncMode:  syncMode,
		Status:    "active",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Profile:   profile,
	}

	patternsJSON, _ := json.Marshal(source.Patterns)
	excludesJSON, _ := json.Marshal(source.Excludes)

	_, err = sm.db.ExecContext(ctx, `
		INSERT INTO kb_sources
		(source_id, path, name, type, patterns, excludes, sync_mode, status, created_at, updated_at, profile)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'), ?)
	`, source.SourceID, source.Path, source.Name, source.Type,
		string(patternsJSON), string(excludesJSON), source.SyncMode, source.Status, source.Profile)

	if err != nil {
		return nil, fmt.Errorf("insert source: %w", err)
	}

	sm.logger.Info().
		Str("source_id", source.SourceID).
		Str("path", source.Path).
		Str("name", source.Name).
		Msg("added source")

	return source, nil
}

// RemoveResult contains information about a source removal operation.
type RemoveResult struct {
	DocumentsDeleted int // Number of documents deleted from SQLite
	VectorsDeleted   int // Number of vectors deleted from the vector index
}

// Remove removes a source and its indexed documents, including vectors.
func (sm *SourceManager) Remove(ctx context.Context, sourceID string) (*RemoveResult, error) {
	result := &RemoveResult{}

	// Count documents before deletion for reporting
	var docCount int
	if err := sm.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM kb_documents WHERE source_id = ?`, sourceID,
	).Scan(&docCount); err == nil {
		result.DocumentsDeleted = docCount
	}

	// Delete vectors FIRST (while we still have the source_id reference)
	// This is done before SQLite deletion so the source_id filter still works
	vectorsDeleted, err := sm.indexer.DeleteBySource(ctx, sourceID)
	if err != nil {
		// Log warning but continue - SQLite deletion should still proceed
		sm.logger.Warn().
			Err(err).
			Str("source_id", sourceID).
			Msg("failed to delete vectors, continuing with SQLite cleanup")
	} else {
		result.VectorsDeleted = vectorsDeleted
	}

	// Delete from FTS first (due to foreign key constraints)
	_, err = sm.db.ExecContext(ctx, `
		DELETE FROM kb_fts WHERE document_id IN (
			SELECT document_id FROM kb_documents WHERE source_id = ?
		)
	`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("delete fts: %w", err)
	}

	// Delete chunks
	_, err = sm.db.ExecContext(ctx, `
		DELETE FROM kb_chunks WHERE document_id IN (
			SELECT document_id FROM kb_documents WHERE source_id = ?
		)
	`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("delete chunks: %w", err)
	}

	// Delete documents
	_, err = sm.db.ExecContext(ctx, `
		DELETE FROM kb_documents WHERE source_id = ?
	`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("delete documents: %w", err)
	}

	// Delete source
	deleteResult, err := sm.db.ExecContext(ctx, `DELETE FROM kb_sources WHERE source_id = ?`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("delete source: %w", err)
	}

	rows, _ := deleteResult.RowsAffected()
	if rows == 0 {
		return nil, fmt.Errorf("source not found: %s", sourceID)
	}

	sm.logger.Info().
		Str("source_id", sourceID).
		Int("documents", result.DocumentsDeleted).
		Int("vectors", result.VectorsDeleted).
		Msg("removed source")

	return result, nil
}

// List returns all sources.
func (sm *SourceManager) List(ctx context.Context) ([]*Source, error) {
	rows, err := sm.db.QueryContext(ctx, `
		SELECT source_id, path, name, type, patterns, excludes, sync_mode, status,
		       last_sync, doc_count, chunk_count, size_bytes, created_at, updated_at, error,
		       COALESCE(profile, 'documents')
		FROM kb_sources
		ORDER BY name
	`)
	if err != nil {
		return nil, fmt.Errorf("query sources: %w", err)
	}
	defer rows.Close()

	var sources []*Source
	for rows.Next() {
		var src Source
		var patterns, excludes string
		var lastSync, createdAt, updatedAt sql.NullString
		var errorMsg sql.NullString

		err := rows.Scan(
			&src.SourceID, &src.Path, &src.Name, &src.Type,
			&patterns, &excludes, &src.SyncMode, &src.Status,
			&lastSync, &src.DocCount, &src.ChunkCount, &src.SizeBytes,
			&createdAt, &updatedAt, &errorMsg, &src.Profile,
		)
		if err != nil {
			continue
		}

		json.Unmarshal([]byte(patterns), &src.Patterns)
		json.Unmarshal([]byte(excludes), &src.Excludes)

		// Normalize patterns to ensure they have * prefix (fixes corrupted data)
		src.Patterns = normalizePatterns(src.Patterns)

		if lastSync.Valid {
			src.LastSync, _ = time.Parse("2006-01-02 15:04:05", lastSync.String)
		}
		if createdAt.Valid {
			src.CreatedAt, _ = time.Parse("2006-01-02 15:04:05", createdAt.String)
		}
		if updatedAt.Valid {
			src.UpdatedAt, _ = time.Parse("2006-01-02 15:04:05", updatedAt.String)
		}
		if errorMsg.Valid {
			src.Error = errorMsg.String
		}

		sources = append(sources, &src)
	}

	return sources, rows.Err()
}

// Get returns a source by ID.
func (sm *SourceManager) Get(ctx context.Context, sourceID string) (*Source, error) {
	row := sm.db.QueryRowContext(ctx, `
		SELECT source_id, path, name, type, patterns, excludes, sync_mode, status,
		       last_sync, doc_count, chunk_count, size_bytes, created_at, updated_at, error,
		       COALESCE(profile, 'documents')
		FROM kb_sources
		WHERE source_id = ?
	`, sourceID)

	var src Source
	var patterns, excludes string
	var lastSync, createdAt, updatedAt sql.NullString
	var errorMsg sql.NullString

	err := row.Scan(
		&src.SourceID, &src.Path, &src.Name, &src.Type,
		&patterns, &excludes, &src.SyncMode, &src.Status,
		&lastSync, &src.DocCount, &src.ChunkCount, &src.SizeBytes,
		&createdAt, &updatedAt, &errorMsg, &src.Profile,
	)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("source not found: %s", sourceID)
	}
	if err != nil {
		return nil, fmt.Errorf("scan source: %w", err)
	}

	json.Unmarshal([]byte(patterns), &src.Patterns)
	json.Unmarshal([]byte(excludes), &src.Excludes)

	// Normalize patterns to ensure they have * prefix (fixes corrupted data)
	src.Patterns = normalizePatterns(src.Patterns)

	if lastSync.Valid {
		src.LastSync, _ = time.Parse("2006-01-02 15:04:05", lastSync.String)
	}
	if createdAt.Valid {
		src.CreatedAt, _ = time.Parse("2006-01-02 15:04:05", createdAt.String)
	}
	if updatedAt.Valid {
		src.UpdatedAt, _ = time.Parse("2006-01-02 15:04:05", updatedAt.String)
	}
	if errorMsg.Valid {
		src.Error = errorMsg.String
	}

	return &src, nil
}

// Sync synchronizes a source folder with default options.
func (sm *SourceManager) Sync(ctx context.Context, sourceID string) (*SyncResult, error) {
	return sm.SyncWithOptions(ctx, sourceID, nil)
}

// SyncWithOptions synchronizes a source folder with configurable options.
func (sm *SourceManager) SyncWithOptions(ctx context.Context, sourceID string, opts *SyncOptions) (*SyncResult, error) {
	start := time.Now()

	// Handle nil options
	if opts == nil {
		opts = &SyncOptions{}
	}

	source, err := sm.Get(ctx, sourceID)
	if err != nil {
		return nil, err
	}

	// Track semantic search status for this sync
	semanticEnabled := sm.indexer.HasSemanticSearch()
	sm.indexer.ResetSemanticErrors()

	result := &SyncResult{
		SemanticEnabled: semanticEnabled,
	}

	// Log if rebuild vectors is requested
	if opts.RebuildVectors {
		sm.logger.Info().
			Str("source_id", sourceID).
			Msg("rebuild vectors requested - will re-index all documents")
	}

	// Get existing documents for this source. Size and modified time let an
	// unchanged file be skipped without reading it at all (AC-30); the hash
	// catches a file that was touched but not changed.
	type existingDoc struct {
		hash     string
		size     int64
		modified string
		meta     string
	}
	existingDocs := make(map[string]existingDoc)
	rows, err := sm.db.QueryContext(ctx, `
		SELECT path, COALESCE(hash, ''), COALESCE(size, 0), COALESCE(modified_at, ''), COALESCE(metadata, '')
		FROM kb_documents WHERE source_id = ?
	`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("query existing docs: %w", err)
	}
	for rows.Next() {
		var path string
		var ed existingDoc
		rows.Scan(&path, &ed.hash, &ed.size, &ed.modified, &ed.meta)
		existingDocs[path] = ed
	}
	rows.Close()

	// Track processed files
	processedFiles := make(map[string]bool)
	isChat := source.Profile == SourceProfileChat

	// Walk the source directory
	err = filepath.WalkDir(source.Path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			result.Errors = append(result.Errors, SyncError{Path: path, Message: err.Error()})
			return nil
		}

		// Skip excluded directories
		if d.IsDir() {
			for _, exclude := range source.Excludes {
				if matched, _ := filepath.Match(exclude, d.Name()); matched {
					return filepath.SkipDir
				}
			}
			return nil
		}

		// Check if file matches patterns
		if !sm.matchesPatterns(d.Name(), source.Patterns) {
			return nil
		}

		processedFiles[path] = true
		existing, exists := existingDocs[path]

		// Unchanged size and modified time: nothing to read. A chat log read
		// with different tool-result settings is re-read, since what it
		// stores changes.
		settingsChanged := isChat && strings.EqualFold(filepath.Ext(path), ".jsonl") && exists &&
			storedToolResults(existing.meta) != sm.chatOpts.ToolResults
		if exists && !opts.RebuildVectors && !settingsChanged {
			if info, ierr := d.Info(); ierr == nil &&
				info.Size() == existing.size && FormatModTime(info.ModTime()) == existing.modified {
				return nil
			}
		}

		// A chat source reads .jsonl and Markdown files as conversations
		// first. A .jsonl file that no reader recognises is reported and
		// skipped; a Markdown file that is not a transcript is indexed as an
		// ordinary document, below.
		if isChat && isChatCandidate(path) {
			handled, cerr := sm.syncChatFile(ctx, source, path, existing.hash, exists, opts, result)
			if cerr != nil {
				result.Errors = append(result.Errors, SyncError{Path: path, Message: cerr.Error()})
				return nil
			}
			if handled {
				return nil
			}
		}

		sm.logger.Debug().Str("path", path).Msg("file matched pattern")

		// Read file content
		content, metadata, err := sm.readFile(path)
		if err != nil {
			sm.logger.Error().Err(err).Str("path", path).Msg("failed to read file")
			result.Errors = append(result.Errors, SyncError{Path: path, Message: err.Error()})
			return nil
		}
		result.FilesRead++

		// Clean content BEFORE chunking and embedding. Code files skip the
		// cleaner: it trims every line and collapses spaces, which destroys
		// indentation (B11). Chats never reach this path.
		contentType := DetectContentType(path)
		originalLen := len(content)
		if contentType != ContentTypeCode {
			content = sm.cleaner.Clean(content, contentType)
		}

		// For PDFs, also detect and remove repeated headers/footers
		if contentType == ContentTypePDF {
			content = sm.cleaner.DetectRepeatedHeaders(content)
		}

		if len(content) != originalLen {
			sm.logger.Debug().
				Str("path", path).
				Int("original_len", originalLen).
				Int("cleaned_len", len(content)).
				Msg("content cleaned")
		}

		// Calculate hash of CLEANED content
		// This ensures boilerplate changes don't trigger re-indexing
		hash := sm.hashContent(content)

		// Same content, new modified time: record the new time so the next
		// sync can skip the read, and index nothing.
		if exists && existing.hash == hash && !opts.RebuildVectors {
			sm.indexer.touchDocument(ctx, sm.documentID(path), metadata.Size, metadata.ModifiedAt)
			return nil
		}
		// Create document
		doc := &Document{
			DocumentID: sm.documentID(path),
			SourceID:   sourceID,
			Path:       path,
			Title:      metadata.Title,
			MimeType:   metadata.MimeType,
			Size:       metadata.Size,
			ModifiedAt: metadata.ModifiedAt,
			Hash:       hash,
			Metadata:   metadata.Extra,
			Kind:       DocumentKindDocument,
		}

		// Chunk content using smart chunking based on file type
		chunks := sm.chunker.ChunkSmart(content, path, ChunkOptions{
			MaxSize: 1000,
			Overlap: 100,
		})

		// Index document
		if err := sm.indexer.IndexWith(ctx, doc, chunks, opts.RebuildVectors); err != nil {
			sm.logger.Error().Err(err).Str("path", path).Msg("failed to index document")
			result.Errors = append(result.Errors, SyncError{Path: path, Message: err.Error()})
			return nil
		}

		if exists {
			result.Updated++
		} else {
			result.Added++
		}

		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("walk directory: %w", err)
	}

	// Delete documents that no longer exist
	for path := range existingDocs {
		if !processedFiles[path] {
			docID := sm.documentID(path)
			if err := sm.indexer.Delete(ctx, docID); err != nil {
				result.Errors = append(result.Errors, SyncError{Path: path, Message: err.Error()})
			} else {
				result.Deleted++
			}
		}
	}

	result.Duration = time.Since(start)
	result.SemanticErrors = sm.indexer.GetSemanticErrors()
	if mismatch := sm.indexer.GetModelMismatch(); mismatch != nil {
		var mm *ModelMismatchError
		if errors.As(mismatch, &mm) {
			result.ModelMismatch = mm.Note()
		} else {
			result.ModelMismatch = mismatch.Error()
		}
	}

	// Update source stats
	sm.updateSourceStats(ctx, sourceID)

	sm.logger.Info().
		Str("source_id", sourceID).
		Int("added", result.Added).
		Int("updated", result.Updated).
		Int("deleted", result.Deleted).
		Bool("semantic_enabled", result.SemanticEnabled).
		Int("semantic_errors", result.SemanticErrors).
		Dur("duration", result.Duration).
		Msg("sync completed")

	return result, nil
}

// isChatCandidate reports whether a chat source should try to read path as a
// conversation.
func isChatCandidate(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jsonl", ".md", ".markdown":
		return true
	}
	return false
}

// syncChatFile reads one file of a chat source as a conversation and indexes
// it. It returns handled=false when the file is Markdown but not a transcript,
// so the caller indexes it as an ordinary document.
func (sm *SourceManager) syncChatFile(ctx context.Context, source *Source, path, oldHash string, exists bool, opts *SyncOptions, result *SyncResult) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return true, err
	}
	if info.Size() > sm.maxFileSize {
		return true, fmt.Errorf("file too large: %d bytes (max %d)", info.Size(), sm.maxFileSize)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return true, err
	}
	result.FilesRead++

	conv, err := ReadChatFile(path, data, sm.chatOpts)
	if errors.Is(err, ErrNotAChat) {
		if strings.EqualFold(filepath.Ext(path), ".jsonl") {
			result.Skipped = append(result.Skipped, SyncError{Path: path, Message: err.Error()})
			// It was indexed as a conversation before and no longer reads as
			// one: remove the stale copy rather than keep serving it.
			if exists {
				if derr := sm.indexer.Delete(ctx, sm.documentID(path)); derr == nil {
					result.Deleted++
				}
			}
			return true, nil
		}
		// Markdown that is not a transcript: an ordinary document. The caller
		// reads it through the extractor and counts that read; count this
		// file once.
		result.FilesRead--
		return false, nil
	}
	if err != nil {
		return true, err
	}
	result.SkippedLines += conv.SkippedLines

	// The hash covers the bytes and the reader settings, so changing what is
	// kept of tool results re-indexes the thread.
	hash := sm.hashContent(string(data) + "\x00tool_results=" + sm.chatOpts.ToolResults)
	if exists && oldHash == hash && !opts.RebuildVectors {
		sm.indexer.touchDocument(ctx, sm.documentID(path), info.Size(), info.ModTime())
		return true, nil
	}

	docID := sm.documentID(path)
	title := conv.Title
	if title == "" {
		title = filepath.Base(path)
	}
	meta := map[string]string{}
	for k, v := range conv.Meta {
		meta[k] = v
	}
	if strings.EqualFold(filepath.Ext(path), ".jsonl") {
		meta["chat_tool_results"] = sm.chatOpts.ToolResults
	}
	doc := &Document{
		DocumentID: docID,
		SourceID:   source.SourceID,
		Path:       path,
		Title:      title,
		MimeType:   sm.detectMimeType(path),
		Size:       info.Size(),
		ModifiedAt: info.ModTime(),
		Hash:       hash,
		Metadata:   meta,
		Kind:       DocumentKindConversation,
		Origin:     conv.Origin,
		TurnCount:  len(conv.Turns),
	}
	if len(conv.Turns) > 0 {
		doc.StartedAt = firstTime(conv.Turns)
		doc.EndedAt = lastTime(conv.Turns)
	}
	chunks := PackTurns(docID, conv, 1000)
	if err := sm.indexer.IndexWith(ctx, doc, chunks, opts.RebuildVectors); err != nil {
		return true, err
	}
	if exists {
		result.Updated++
	} else {
		result.Added++
	}
	return true, nil
}

// AutoSyncReport summarises one sync-on-use pass.
type AutoSyncReport struct {
	SourcesSynced int
	Added         int
	Updated       int
	Deleted       int
	Errors        int
}

// AutoSync syncs every active source whose sync mode is auto (or the legacy
// watch). Manual sources are never touched (AC-31). Unchanged files cost a
// stat each and are not read.
func (sm *SourceManager) AutoSync(ctx context.Context) (*AutoSyncReport, error) {
	sources, err := sm.List(ctx)
	if err != nil {
		return nil, err
	}
	report := &AutoSyncReport{}
	for _, src := range sources {
		if src.Status != "active" || !IsAutoSyncMode(src.SyncMode) {
			continue
		}
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		res, err := sm.Sync(ctx, src.SourceID)
		if err != nil {
			report.Errors++
			sm.logger.Debug().Err(err).Str("source_id", src.SourceID).Msg("sync on use failed")
			continue
		}
		report.SourcesSynced++
		report.Added += res.Added
		report.Updated += res.Updated
		report.Deleted += res.Deleted
		report.Errors += len(res.Errors)
	}
	return report, nil
}

// SetSyncMode changes how a source is kept fresh: auto (synced on use) or
// manual (only by an explicit sync).
func (sm *SourceManager) SetSyncMode(ctx context.Context, sourceID, mode string) error {
	switch mode {
	case SyncModeAuto, SyncModeManual:
	default:
		return fmt.Errorf("unknown sync mode %q (want %q or %q)", mode, SyncModeAuto, SyncModeManual)
	}
	res, err := sm.db.ExecContext(ctx, `UPDATE kb_sources SET sync_mode = ?, updated_at = datetime('now') WHERE source_id = ?`, mode, sourceID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("source not found: %s", sourceID)
	}
	return nil
}

// storedToolResults reads the tool-result setting a chat was indexed with
// from its metadata. A chat indexed before the key existed used the default.
func storedToolResults(meta string) string {
	for _, mode := range []string{ToolResultsHead, ToolResultsFull, ToolResultsNone} {
		if strings.Contains(meta, `"chat_tool_results":"`+mode+`"`) {
			return mode
		}
	}
	return ToolResultsHead
}

// FormatModTime is how a file's modified time is stored and compared. It keeps
// nanoseconds, so an edit within the same second still changes it.
func FormatModTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000000")
}

// SyncAll synchronizes all active sources.
func (sm *SourceManager) SyncAll(ctx context.Context) error {
	sources, err := sm.List(ctx)
	if err != nil {
		return err
	}

	for _, src := range sources {
		if src.Status != "active" {
			continue
		}
		if _, err := sm.Sync(ctx, src.SourceID); err != nil {
			sm.logger.Error().Err(err).Str("source_id", src.SourceID).Msg("sync failed")
		}
	}

	return nil
}

// matchesPatterns checks if a filename matches any pattern.
func (sm *SourceManager) matchesPatterns(filename string, patterns []string) bool {
	for _, pattern := range patterns {
		if matched, _ := filepath.Match(pattern, filename); matched {
			return true
		}
	}
	return false
}

// readFile reads a file and extracts text content.
func (sm *SourceManager) readFile(path string) (string, *FileMetadata, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, err
	}

	// Skip files exceeding max size limit
	if info.Size() > sm.maxFileSize {
		return "", nil, fmt.Errorf("file too large: %d bytes (max %d)", info.Size(), sm.maxFileSize)
	}

	// Warn for large files that may take a while to process
	const largeFileThreshold = 50 * 1024 * 1024 // 50MB
	if info.Size() > largeFileThreshold {
		sm.logger.Warn().
			Str("path", path).
			Int64("size_bytes", info.Size()).
			Str("size_human", formatBytes(info.Size())).
			Msg("processing large file - this may take a while")
	}

	// Use extractors to get text content
	content, err := sm.extractors.Extract(path)
	if err != nil {
		return "", nil, fmt.Errorf("extract content: %w", err)
	}

	metadata := &FileMetadata{
		Title:      filepath.Base(path),
		MimeType:   sm.detectMimeType(path),
		Size:       info.Size(),
		ModifiedAt: info.ModTime(),
		Extra:      make(map[string]string),
	}

	// Extract title from markdown
	if strings.HasSuffix(path, ".md") {
		if title := extractMarkdownTitle(content); title != "" {
			metadata.Title = title
		}
	}

	// Extract title from PDF (first non-empty line often)
	if strings.HasSuffix(strings.ToLower(path), ".pdf") {
		if title := extractFirstLine(content); title != "" {
			metadata.Title = title
		}
	}

	return content, metadata, nil
}

// detectMimeType returns the MIME type based on extension.
func (sm *SourceManager) detectMimeType(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	mimeTypes := map[string]string{
		// Text/Documentation
		".md":  "text/markdown",
		".txt": "text/plain",
		".rst": "text/x-rst",
		// Code
		".go":    "text/x-go",
		".py":    "text/x-python",
		".js":    "text/javascript",
		".ts":    "text/typescript",
		".java":  "text/x-java",
		".rs":    "text/x-rust",
		".rb":    "text/x-ruby",
		".c":     "text/x-c",
		".cpp":   "text/x-c++",
		".h":     "text/x-c",
		".hpp":   "text/x-c++",
		".cs":    "text/x-csharp",
		".swift": "text/x-swift",
		".kt":    "text/x-kotlin",
		".sh":    "text/x-shellscript",
		".bash":  "text/x-shellscript",
		".zsh":   "text/x-shellscript",
		".fish":  "text/x-shellscript",
		".ps1":   "text/x-powershell",
		".bat":   "text/x-batch",
		".cmd":   "text/x-batch",
		// Config
		".json":   "application/json",
		".jsonld": "application/ld+json",
		".yaml":   "text/x-yaml",
		".yml":    "text/x-yaml",
		".xml":    "application/xml",
		".toml":   "text/x-toml",
		".ini":    "text/x-ini",
		".cfg":    "text/x-ini",
		// Data
		".csv": "text/csv",
		".tsv": "text/tab-separated-values",
		// Documents
		".pdf":  "application/pdf",
		".doc":  "application/msword",
		".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		".odt":  "application/vnd.oasis.opendocument.text",
		".rtf":  "application/rtf",
	}

	if mimeType, ok := mimeTypes[ext]; ok {
		return mimeType
	}
	return "text/plain"
}

// hashContent returns a SHA256 hash of content.
func (sm *SourceManager) hashContent(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:])
}

// documentID generates a consistent document ID from path.
func (sm *SourceManager) documentID(path string) string {
	h := sha256.Sum256([]byte(path))
	return "doc_" + hex.EncodeToString(h[:8])
}

// updateSourceStats updates the source statistics.
func (sm *SourceManager) updateSourceStats(ctx context.Context, sourceID string) {
	sm.db.ExecContext(ctx, `
		UPDATE kb_sources SET
			doc_count = (SELECT COUNT(*) FROM kb_documents WHERE source_id = ?),
			chunk_count = (SELECT COUNT(*) FROM kb_chunks c
			               JOIN kb_documents d ON c.document_id = d.document_id
			               WHERE d.source_id = ?),
			size_bytes = (SELECT COALESCE(SUM(size), 0) FROM kb_documents WHERE source_id = ?),
			last_sync = datetime('now'),
			updated_at = datetime('now')
		WHERE source_id = ?
	`, sourceID, sourceID, sourceID, sourceID)
}

// extractMarkdownTitle extracts the first H1 heading from markdown.
func extractMarkdownTitle(content string) string {
	lines := strings.Split(content, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "# ") {
			return strings.TrimPrefix(line, "# ")
		}
	}
	return ""
}

// extractFirstLine extracts the first non-empty line from content.
func extractFirstLine(content string) string {
	lines := strings.Split(content, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" && len(line) > 3 && len(line) < 200 {
			return line
		}
	}
	return ""
}

// normalizePatterns fixes patterns that are missing the * prefix.
// This handles corrupted database data where patterns like "*.pdf" were
// stored as ".pdf" (likely due to JSON serialization issues).
func normalizePatterns(patterns []string) []string {
	normalized := make([]string, len(patterns))
	for i, p := range patterns {
		// If pattern starts with . but not *, add the * prefix
		// e.g., ".pdf" -> "*.pdf", ".md" -> "*.md"
		if strings.HasPrefix(p, ".") && !strings.HasPrefix(p, "*") {
			normalized[i] = "*" + p
		} else {
			normalized[i] = p
		}
	}
	return normalized
}

// formatBytes formats bytes as human-readable string.
func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}
