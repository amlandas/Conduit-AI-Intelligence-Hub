// Package store provides SQLite database operations for Conduit.
package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store provides database operations for Conduit.
type Store struct {
	db *sql.DB

	// maxVersion caps migrations; always latestVersion outside upgrade tests.
	maxVersion int
}

// New creates a new Store with the given database path.
func New(dbPath string) (*Store, error) {
	return newWithMaxVersion(dbPath, latestVersion)
}

func newWithMaxVersion(dbPath string, maxVersion int) (*Store, error) {
	// Open database with WAL mode for better concurrency.
	//
	// _txlock=immediate (phase 1): every transaction takes the write lock when
	// it begins rather than at its first write. Indexing reads what is stored
	// and then rewrites it; with deferred transactions two processes could
	// both read the old state and both write, storing a passage twice. With
	// immediate ones the second waits (busy timeout) and then reads the first
	// one's result. Readers are unaffected: plain queries take no write lock.
	db, err := sql.Open("sqlite3", dbPath+"?_journal_mode=WAL&_foreign_keys=ON&_busy_timeout=5000&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// Set connection pool settings
	db.SetMaxOpenConns(1) // SQLite supports single writer
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0) // Connections don't expire

	// Verify connection
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	store := &Store{db: db, maxVersion: maxVersion}

	// Run migrations
	if err := store.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}

	return store, nil
}

// Close closes the database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// DB returns the underlying database connection.
func (s *Store) DB() *sql.DB {
	return s.db
}

// migrate runs all pending database migrations.
func (s *Store) migrate() error {
	// Create migrations table if not exists
	_, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS migrations (
			version INTEGER PRIMARY KEY,
			applied_at TEXT NOT NULL DEFAULT (datetime('now'))
		)
	`)
	if err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}

	// Get current version
	var currentVersion int
	err = s.db.QueryRow("SELECT COALESCE(MAX(version), 0) FROM migrations").Scan(&currentVersion)
	if err != nil {
		return fmt.Errorf("get current version: %w", err)
	}

	// Run the initial schema migration
	if currentVersion < 1 {
		if err := s.runMigration001(); err != nil {
			return fmt.Errorf("run migration 001: %w", err)
		}
	}

	// Run migration 002 for policy user grants
	if currentVersion < 2 {
		if err := s.runMigration002(); err != nil {
			return fmt.Errorf("run migration 002: %w", err)
		}
	}

	// Run migration 003 for enhanced FTS5 schema
	if currentVersion < 3 {
		if err := s.runMigration003(); err != nil {
			return fmt.Errorf("run migration 003: %w", err)
		}
	}

	// Run migration 004 for KAG (Knowledge-Augmented Generation) tables
	if currentVersion < 4 {
		if err := s.runMigration004(); err != nil {
			return fmt.Errorf("run migration 004: %w", err)
		}
	}

	// Run migration 005 for in-database vector storage (WP-2.1)
	if currentVersion < 5 {
		if err := s.runMigration005(); err != nil {
			return fmt.Errorf("run migration 005: %w", err)
		}
	}

	// Run migration 006 for the embedding-model identity stamp (WP-4.3)
	if currentVersion < 6 && s.maxVersion >= 6 {
		if err := s.runMigration006(); err != nil {
			return fmt.Errorf("run migration 006: %w", err)
		}
	}

	// Run migration 007 for phase 1: chats, turns and times
	if currentVersion < 7 && s.maxVersion >= 7 {
		if err := s.runMigration007(); err != nil {
			return fmt.Errorf("run migration 007: %w", err)
		}
	}

	return nil
}

// latestVersion is the schema version this build creates.
const latestVersion = 7

// runMigration007 adds the phase 1 columns: a source profile, document kind,
// origin and time range, and turn ranges and times on passages.
//
// It only ADDS columns, each nullable or with a constant default, so an
// existing knowledge base upgrades in place with no re-index: SQLite fills a
// constant default into existing rows without rewriting them. Old rows read as
// profile "documents" and kind "document", which is exactly what they are.
//
// The rule for every later migration is the same: add, never rename or drop
// (phase 1 design, forward compatibility).
func (s *Store) runMigration007() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmts := []string{
		`ALTER TABLE kb_sources ADD COLUMN profile TEXT DEFAULT 'documents'`,
		`ALTER TABLE kb_documents ADD COLUMN kind TEXT DEFAULT 'document'`,
		`ALTER TABLE kb_documents ADD COLUMN origin TEXT`,
		`ALTER TABLE kb_documents ADD COLUMN started_at TEXT`,
		`ALTER TABLE kb_documents ADD COLUMN ended_at TEXT`,
		`ALTER TABLE kb_documents ADD COLUMN turn_count INTEGER`,
		`ALTER TABLE kb_chunks ADD COLUMN turn_start INTEGER`,
		`ALTER TABLE kb_chunks ADD COLUMN turn_end INTEGER`,
		`ALTER TABLE kb_chunks ADD COLUMN ts_start TEXT`,
		`ALTER TABLE kb_chunks ADD COLUMN ts_end TEXT`,
		`ALTER TABLE kb_chunks ADD COLUMN turn_part INTEGER`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_doc_index ON kb_chunks(document_id, chunk_index)`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_doc_turn ON kb_chunks(document_id, turn_start)`,
		`CREATE INDEX IF NOT EXISTS idx_documents_kind ON kb_documents(kind)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			// A column that already exists means a previous run got this far
			// on a database that was then rolled back by hand; tolerate it so
			// the migration stays idempotent.
			if !strings.Contains(err.Error(), "duplicate column name") {
				return fmt.Errorf("%s: %w", stmt, err)
			}
		}
	}

	if _, err := tx.Exec("INSERT INTO migrations (version) VALUES (7)"); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateLegacyForTest creates a database at dbPath migrated only up to
// version max, the shape an older Conduit release left on disk. It exists so
// upgrade tests can start from a real old schema instead of a hand-written
// copy of one. Not for production use.
func CreateLegacyForTest(dbPath string, max int) error {
	st, err := newWithMaxVersion(dbPath, max)
	if err != nil {
		return err
	}
	return st.Close()
}

// runMigration001 creates the initial schema.
func (s *Store) runMigration001() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Connector instances table
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS connector_instances (
			instance_id TEXT PRIMARY KEY,
			package_id TEXT NOT NULL,
			package_version TEXT NOT NULL,
			display_name TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'CREATED',
			container_id TEXT,
			socket_path TEXT,
			image_ref TEXT NOT NULL,
			config TEXT,
			granted_perms TEXT,
			audit_result TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT NOT NULL DEFAULT (datetime('now')),
			started_at TEXT,
			stopped_at TEXT,
			last_health_check TEXT,
			health_status TEXT,
			error_message TEXT
		)
	`)
	if err != nil {
		return err
	}

	// Client bindings table
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS client_bindings (
			binding_id TEXT PRIMARY KEY,
			instance_id TEXT NOT NULL REFERENCES connector_instances(instance_id) ON DELETE CASCADE,
			client_id TEXT NOT NULL,
			scope TEXT NOT NULL DEFAULT 'project',
			config_path TEXT NOT NULL,
			change_set_id TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT NOT NULL DEFAULT (datetime('now')),
			validated_at TEXT,
			UNIQUE(instance_id, client_id, config_path)
		)
	`)
	if err != nil {
		return err
	}

	// Config backups table
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS config_backups (
			backup_id TEXT PRIMARY KEY,
			change_set_id TEXT NOT NULL,
			client_id TEXT NOT NULL,
			original_path TEXT NOT NULL,
			backup_path TEXT NOT NULL,
			file_existed INTEGER NOT NULL DEFAULT 1,
			created_at TEXT NOT NULL DEFAULT (datetime('now'))
		)
	`)
	if err != nil {
		return err
	}

	// Permission grants table
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS permission_grants (
			grant_id TEXT PRIMARY KEY,
			instance_id TEXT NOT NULL REFERENCES connector_instances(instance_id) ON DELETE CASCADE,
			permission_type TEXT NOT NULL,
			permission_value TEXT NOT NULL,
			granted_at TEXT NOT NULL DEFAULT (datetime('now')),
			granted_by TEXT NOT NULL DEFAULT 'user',
			UNIQUE(instance_id, permission_type, permission_value)
		)
	`)
	if err != nil {
		return err
	}

	// Consent ledger table (append-only audit log)
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS consent_ledger (
			entry_id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_type TEXT NOT NULL,
			entity_type TEXT NOT NULL,
			entity_id TEXT NOT NULL,
			action TEXT NOT NULL,
			details TEXT,
			prev_hash TEXT,
			entry_hash TEXT NOT NULL,
			timestamp TEXT NOT NULL DEFAULT (datetime('now'))
		)
	`)
	if err != nil {
		return err
	}

	// KB sources table
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS kb_sources (
			source_id TEXT PRIMARY KEY,
			path TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			type TEXT NOT NULL DEFAULT 'folder',
			patterns TEXT,
			excludes TEXT,
			sync_mode TEXT NOT NULL DEFAULT 'watch',
			status TEXT NOT NULL DEFAULT 'active',
			last_sync TEXT,
			doc_count INTEGER DEFAULT 0,
			chunk_count INTEGER DEFAULT 0,
			size_bytes INTEGER DEFAULT 0,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT NOT NULL DEFAULT (datetime('now')),
			error TEXT
		)
	`)
	if err != nil {
		return err
	}

	// KB documents table
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS kb_documents (
			document_id TEXT PRIMARY KEY,
			source_id TEXT NOT NULL REFERENCES kb_sources(source_id) ON DELETE CASCADE,
			path TEXT NOT NULL UNIQUE,
			title TEXT,
			mime_type TEXT,
			size INTEGER,
			modified_at TEXT,
			indexed_at TEXT NOT NULL,
			hash TEXT,
			metadata TEXT,
			chunk_count INTEGER DEFAULT 0
		)
	`)
	if err != nil {
		return err
	}

	// KB chunks table
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS kb_chunks (
			chunk_id TEXT PRIMARY KEY,
			document_id TEXT NOT NULL REFERENCES kb_documents(document_id) ON DELETE CASCADE,
			chunk_index INTEGER NOT NULL,
			content TEXT NOT NULL,
			start_char INTEGER,
			end_char INTEGER,
			metadata TEXT
		)
	`)
	if err != nil {
		return err
	}

	// FTS5 virtual table for full-text search
	_, err = tx.Exec(`
		CREATE VIRTUAL TABLE IF NOT EXISTS kb_fts USING fts5(
			chunk_id UNINDEXED,
			document_id UNINDEXED,
			content,
			tokenize='porter unicode61'
		)
	`)
	if err != nil {
		return err
	}

	// Create indexes
	_, err = tx.Exec(`
		CREATE INDEX IF NOT EXISTS idx_instances_status ON connector_instances(status);
		CREATE INDEX IF NOT EXISTS idx_instances_package ON connector_instances(package_id);
		CREATE INDEX IF NOT EXISTS idx_bindings_instance ON client_bindings(instance_id);
		CREATE INDEX IF NOT EXISTS idx_bindings_client ON client_bindings(client_id);
		CREATE INDEX IF NOT EXISTS idx_documents_source ON kb_documents(source_id);
		CREATE INDEX IF NOT EXISTS idx_chunks_document ON kb_chunks(document_id);
		CREATE INDEX IF NOT EXISTS idx_ledger_entity ON consent_ledger(entity_type, entity_id);
	`)
	if err != nil {
		return err
	}

	// Record migration
	_, err = tx.Exec("INSERT INTO migrations (version) VALUES (1)")
	if err != nil {
		return err
	}

	return tx.Commit()
}

// Health checks database connectivity.
func (s *Store) Health(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return s.db.PingContext(ctx)
}

// runMigration002 adds policy user grants table.
func (s *Store) runMigration002() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// User grants table for policy engine
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS user_grants (
			instance_id TEXT NOT NULL,
			permission_type TEXT NOT NULL,
			grant_data TEXT NOT NULL,
			granted_at TEXT NOT NULL DEFAULT (datetime('now')),
			PRIMARY KEY (instance_id, permission_type)
		)
	`)
	if err != nil {
		return err
	}

	// Create index
	_, err = tx.Exec(`
		CREATE INDEX IF NOT EXISTS idx_user_grants_instance ON user_grants(instance_id)
	`)
	if err != nil {
		return err
	}

	// Record migration
	_, err = tx.Exec("INSERT INTO migrations (version) VALUES (2)")
	if err != nil {
		return err
	}

	return tx.Commit()
}

// runMigration003 updates FTS5 schema with title and path columns.
func (s *Store) runMigration003() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Drop and recreate FTS5 table with enhanced schema
	_, err = tx.Exec(`DROP TABLE IF EXISTS kb_fts`)
	if err != nil {
		return err
	}

	// Recreate FTS5 with title and path columns for better search
	_, err = tx.Exec(`
		CREATE VIRTUAL TABLE IF NOT EXISTS kb_fts USING fts5(
			document_id UNINDEXED,
			chunk_id UNINDEXED,
			content,
			title,
			path,
			tokenize='porter unicode61'
		)
	`)
	if err != nil {
		return err
	}

	// Repopulate FTS from existing chunks
	_, err = tx.Exec(`
		INSERT INTO kb_fts (document_id, chunk_id, content, title, path)
		SELECT c.document_id, c.chunk_id, c.content, d.title, d.path
		FROM kb_chunks c
		JOIN kb_documents d ON c.document_id = d.document_id
	`)
	if err != nil {
		// Ignore error if no data exists yet
	}

	// Record migration
	_, err = tx.Exec("INSERT INTO migrations (version) VALUES (3)")
	if err != nil {
		return err
	}

	return tx.Commit()
}

// runMigration004 adds KAG (Knowledge-Augmented Generation) tables for entity/relation storage.
func (s *Store) runMigration004() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// KAG entities table - stores extracted entities from documents
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS kb_entities (
			entity_id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			type TEXT NOT NULL,
			description TEXT,
			source_chunk_id TEXT REFERENCES kb_chunks(chunk_id) ON DELETE CASCADE,
			source_document_id TEXT REFERENCES kb_documents(document_id) ON DELETE CASCADE,
			confidence REAL NOT NULL DEFAULT 0.0,
			metadata TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT NOT NULL DEFAULT (datetime('now'))
		)
	`)
	if err != nil {
		return err
	}

	// KAG relations table - stores relationships between entities
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS kb_relations (
			relation_id TEXT PRIMARY KEY,
			subject_id TEXT NOT NULL REFERENCES kb_entities(entity_id) ON DELETE CASCADE,
			predicate TEXT NOT NULL,
			object_id TEXT NOT NULL REFERENCES kb_entities(entity_id) ON DELETE CASCADE,
			source_chunk_id TEXT REFERENCES kb_chunks(chunk_id) ON DELETE CASCADE,
			confidence REAL NOT NULL DEFAULT 0.0,
			metadata TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now'))
		)
	`)
	if err != nil {
		return err
	}

	// KAG extraction status table - tracks extraction progress per chunk
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS kb_extraction_status (
			chunk_id TEXT PRIMARY KEY REFERENCES kb_chunks(chunk_id) ON DELETE CASCADE,
			status TEXT NOT NULL DEFAULT 'pending',
			entity_count INTEGER DEFAULT 0,
			relation_count INTEGER DEFAULT 0,
			processing_time_ms INTEGER,
			error_message TEXT,
			extracted_at TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT NOT NULL DEFAULT (datetime('now'))
		)
	`)
	if err != nil {
		return err
	}

	// Create indexes for efficient queries
	_, err = tx.Exec(`
		CREATE INDEX IF NOT EXISTS idx_entities_type ON kb_entities(type);
		CREATE INDEX IF NOT EXISTS idx_entities_document ON kb_entities(source_document_id);
		CREATE INDEX IF NOT EXISTS idx_entities_chunk ON kb_entities(source_chunk_id);
		CREATE INDEX IF NOT EXISTS idx_entities_name ON kb_entities(name);
		CREATE INDEX IF NOT EXISTS idx_entities_confidence ON kb_entities(confidence);

		CREATE INDEX IF NOT EXISTS idx_relations_subject ON kb_relations(subject_id);
		CREATE INDEX IF NOT EXISTS idx_relations_object ON kb_relations(object_id);
		CREATE INDEX IF NOT EXISTS idx_relations_predicate ON kb_relations(predicate);
		CREATE INDEX IF NOT EXISTS idx_relations_chunk ON kb_relations(source_chunk_id);

		CREATE INDEX IF NOT EXISTS idx_extraction_status ON kb_extraction_status(status);
	`)
	if err != nil {
		return err
	}

	// Record migration
	_, err = tx.Exec("INSERT INTO migrations (version) VALUES (4)")
	if err != nil {
		return err
	}

	return tx.Commit()
}

// runMigration005 adds in-database vector storage (WP-2.1).
//
// Vectors live in the same SQLite file as FTS5 and the chunk metadata so that a
// single transaction can write chunk text, its embedding, and its metadata
// atomically. Embeddings are stored as little-endian float32 BLOBs alongside a
// precomputed L2 norm, which turns cosine similarity into a dot product divided
// by two scalars at query time.
//
// The foreign keys carry ON DELETE CASCADE, so deleting a chunk or an entity
// reclaims its vector automatically -- the deletion path does not need to know
// that vectors exist.
func (s *Store) runMigration005() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Chunk embeddings, one row per chunk.
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS kb_vectors (
			chunk_id    TEXT PRIMARY KEY REFERENCES kb_chunks(chunk_id) ON DELETE CASCADE,
			document_id TEXT NOT NULL,
			source_id   TEXT NOT NULL DEFAULT '',
			dim         INTEGER NOT NULL,
			norm        REAL NOT NULL,
			embedding   BLOB NOT NULL,
			created_at  TEXT NOT NULL DEFAULT (datetime('now'))
		)
	`)
	if err != nil {
		return err
	}

	// Entity embeddings for KAG semantic entity search.
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS kb_entity_vectors (
			entity_id   TEXT PRIMARY KEY REFERENCES kb_entities(entity_id) ON DELETE CASCADE,
			name        TEXT NOT NULL DEFAULT '',
			entity_type TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			source_ids  TEXT NOT NULL DEFAULT '',
			confidence  REAL NOT NULL DEFAULT 0.0,
			dim         INTEGER NOT NULL,
			norm        REAL NOT NULL,
			embedding   BLOB NOT NULL,
			created_at  TEXT NOT NULL DEFAULT (datetime('now'))
		)
	`)
	if err != nil {
		return err
	}

	// Indexes for the filtered-scan and delete-by-* paths.
	_, err = tx.Exec(`
		CREATE INDEX IF NOT EXISTS idx_vectors_document ON kb_vectors(document_id);
		CREATE INDEX IF NOT EXISTS idx_vectors_source ON kb_vectors(source_id);
		CREATE INDEX IF NOT EXISTS idx_entity_vectors_type ON kb_entity_vectors(entity_type);
	`)
	if err != nil {
		return err
	}

	// Record migration
	_, err = tx.Exec("INSERT INTO migrations (version) VALUES (5)")
	if err != nil {
		return err
	}

	return tx.Commit()
}

// runMigration006 adds the embedding-model identity stamp (WP-4.3, issue #107).
//
// kb_vectors records how WIDE a vector is but not what produced it, so swapping
// one 768-dimension embedding model for another was accepted silently and left
// queries scoring against a vector space they did not come from. The stamp is
// the missing fact: one row naming the model, its width, its instruction-prefix
// scheme and the provider that served it, written in the same transaction as the
// first vectors it describes.
//
// The statement below is duplicated verbatim in internal/kb (embeddingStampDDL),
// which creates the same table lazily for databases that reach the vector index
// before this migration has run. The duplication is deliberate -- internal/store
// cannot import internal/kb without a cycle -- and it is held honest by
// TestSchemaParityMigrationVsEnsureSchema, which builds a database each way and
// compares what SQLite actually stored. WP-2.3 found these two paths had already
// drifted once for kb_entity_vectors.
func (s *Store) runMigration006() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS kb_embedding_stamp (
	id              INTEGER PRIMARY KEY CHECK (id = 1),
	canonical_model TEXT NOT NULL,
	observed_model  TEXT NOT NULL,
	resolved        INTEGER NOT NULL DEFAULT 0,
	dimensions      INTEGER NOT NULL,
	prefix_scheme   TEXT NOT NULL DEFAULT '',
	provider        TEXT NOT NULL DEFAULT '',
	adopted         INTEGER NOT NULL DEFAULT 0,
	created_at      TEXT NOT NULL DEFAULT (datetime('now')),
	updated_at      TEXT NOT NULL DEFAULT (datetime('now'))
)`)
	if err != nil {
		return err
	}

	// Record migration
	_, err = tx.Exec("INSERT INTO migrations (version) VALUES (6)")
	if err != nil {
		return err
	}

	return tx.Commit()
}
