// Package mcpserver implements Conduit's Knowledge Base MCP server on top of
// the official Model Context Protocol Go SDK
// (github.com/modelcontextprotocol/go-sdk).
//
// It replaces the previous hand-rolled JSON-RPC implementation that lived in
// internal/kb/mcp_server.go and was pinned to protocol revision 2024-11-05. The
// SDK negotiates the current spec revision (2026-07-28) while remaining
// backwards compatible with the older legacy `initialize` handshake, so
// existing AI clients keep working unchanged.
//
// Transport note: the stdio transport owns os.Stdout. Nothing in this package
// (or anything it calls) may write to stdout -- doing so corrupts the protocol
// frame stream. All diagnostics go to stderr via the zerolog global logger,
// which defaults to os.Stderr.
package mcpserver

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"

	"github.com/simpleflo/conduit/internal/kb"
	"github.com/simpleflo/conduit/internal/kbservice"
	"github.com/simpleflo/conduit/internal/observability"
	"github.com/simpleflo/conduit/internal/querylog"
)

const (
	// ServerName is the MCP server implementation name advertised to clients.
	// It matches the name used by the previous hand-rolled server so that
	// client-side configuration and prompt tuning carry over unchanged.
	ServerName = "conduit-kb"

	// ServerVersion is the version advertised when no build version is known.
	// Phase 2 (P2-B1): the server advertises the Conduit build version
	// (kbservice.BuildVersion) instead, so the lineage log and the handshake
	// agree. This constant remains for callers that referenced it.
	ServerVersion = "1.0.0"
)

// Instructions is the block the server sends in the MCP handshake (phase 2).
// Whether a client shows it to its model is client behaviour.
const Instructions = "Conduit hands you passages from the user's own files and chats. " +
	"Every Conduit response starts with a line like [conduit handover h_... · N passages]. " +
	"When you use a passage in an answer, cite it as [passage_id], using the 'passage_id:' value printed with it. " +
	"Do not cite a passage you did not receive. " +
	"When the user asks what an answer is based on, call kb_sources_used. " +
	"To check a draft answer against what Conduit handed over, call kb_check_answer."

// Server is the Conduit Knowledge Base MCP server.
//
// It owns an *mcp.Server from the official SDK with Conduit's tools, resources
// and prompts registered, plus the knowledge-base collaborators the handlers
// need.
type Server struct {
	mcp *mcp.Server

	db          *sql.DB
	source      *kb.SourceManager
	searcher    *kb.Searcher
	hybrid      *kb.HybridSearcher
	kagSearcher *kb.KAGSearcher
	graph       *kb.GraphStore
	indexer     *kb.Indexer
	queryLog    *querylog.Writer
	logger      zerolog.Logger

	// graphMaxHops is the configured traversal budget for kag_query.
	graphMaxHops int

	// svc is the library every handler answers through (phase 1: the
	// handover pipeline, recall and passage reads live there).
	svc *kbservice.Service

	// autoSync refreshes auto sources on use; nil when sync on use is off.
	autoSync *kbservice.AutoSyncer

	// connID identifies this server's connection in the lineage log. Over
	// stdio a server process serves exactly one client, so one ID per server
	// is one ID per connection. The SDK's session ID is empty over stdio, so
	// Conduit makes its own (phase 2).
	connID string
}

// Options configures optional server behavior.
//
// The zero value is the default posture: knowledge graph off, no query log.
// This keeps New(db, hybrid) meaningful for callers and tests that do not care.
type Options struct {
	// GraphEnabled turns on SQLite-backed knowledge graph traversal for
	// kag_query. Mirrors kb.kag.enabled. Off by default.
	GraphEnabled bool

	// GraphMaxHops caps traversal depth (clamped to kb.MaxGraphHops).
	GraphMaxHops int

	// QueryLogDir is the directory for the local query-shape log. Empty
	// disables logging.
	QueryLogDir string

	// QueryLogEnabled mirrors telemetry.local_query_log.
	QueryLogEnabled bool

	// Service is the knowledge base the handlers answer through. When nil, a
	// service is attached over db and hybrid (tests).
	Service *kbservice.Service

	// AutoSync turns on sync on use: a check for changed files in sources
	// set to auto when the server starts and when a tool is called, at most
	// once per SyncInterval (0 = every call). A tool call never waits for it.
	AutoSync     bool
	SyncInterval time.Duration

	// NoStartupSync skips the check at start (tests that count syncs).
	NoStartupSync bool

	// Version is advertised in the handshake. Empty means
	// kbservice.BuildVersion() (P2-B1).
	Version string
}

// New creates a KB MCP server with default options.
//
// If hybrid is nil, a HybridSearcher backed by FTS5 only is created, matching
// the behavior of the previous kb.NewMCPServer.
func New(db *sql.DB, hybrid *kb.HybridSearcher) *Server {
	return NewWithOptions(db, hybrid, Options{})
}

// NewWithOptions creates a KB MCP server with explicit options.
func NewWithOptions(db *sql.DB, hybrid *kb.HybridSearcher, opts Options) *Server {
	searcher := kb.NewSearcher(db)

	// If no hybrid searcher provided, create one with just FTS5.
	if hybrid == nil {
		hybrid = kb.NewHybridSearcher(searcher, nil)
	}

	// The graph store is inert unless explicitly enabled. WP-2.3 replaced the
	// FalkorDB container with edge tables in this same SQLite file; when the
	// feature is off, those tables are never created and kag_query degrades to
	// hybrid retrieval rather than failing.
	graph := kb.NewGraphStore(db, opts.GraphEnabled)

	s := &Server{
		db:     db,
		source: kb.NewSourceManager(db),
		// searcher backs kb_lexical_search: a direct, un-fused BM25 path.
		searcher: searcher,
		hybrid:   hybrid,
		kagSearcher: kb.NewKAGSearcherWithConfig(kb.KAGSearcherConfig{
			DB:         db,
			GraphStore: graph,
		}),
		graph:    graph,
		indexer:  kb.NewIndexer(db),
		queryLog: querylog.New(opts.QueryLogDir, opts.QueryLogEnabled),
		logger:   observability.Logger("kb.mcp"),
		connID:   kbservice.NewConnectionID(),
	}

	s.svc = opts.Service
	if s.svc == nil {
		s.svc = kbservice.Attach(db, hybrid)
	}
	if opts.AutoSync {
		s.autoSync = s.svc.NewAutoSyncer(opts.SyncInterval)
		if !opts.NoStartupSync {
			s.autoSync.Touch()
		}
	}

	s.graphMaxHops = opts.GraphMaxHops
	if s.graphMaxHops <= 0 || s.graphMaxHops > kb.MaxGraphHops {
		s.graphMaxHops = kb.MaxGraphHops
	}

	// Creating the edge tables is what "enabling the graph" means. A server that
	// never enables it leaves no trace in the database.
	if graph.Enabled() {
		if err := graph.EnsureSchema(context.Background()); err != nil {
			s.logger.Warn().Err(err).Msg("knowledge graph schema unavailable; kag_query will degrade to retrieval")
		}
	}

	version := opts.Version
	if version == "" {
		version = kbservice.BuildVersion()
	}
	s.mcp = mcp.NewServer(
		&mcp.Implementation{Name: ServerName, Version: version},
		&mcp.ServerOptions{
			Instructions: Instructions,
			// Start from empty capabilities so the SDK's historical default of
			// advertising "logging" is not inherited: the previous server never
			// advertised or implemented logging, and the logging feature is
			// deprecated as of spec revision 2026-07-28. The tools, resources
			// and prompts capabilities are still inferred from the features
			// registered below.
			Capabilities: &mcp.ServerCapabilities{},
			// Logger is deliberately nil. A non-nil slog logger would make the
			// SDK emit its own diagnostics; we keep all logging on the zerolog
			// stderr logger to guarantee stdout stays protocol-pure.
			Logger: nil,
		},
	)

	s.registerTools()
	s.registerResources()
	s.registerPrompts()

	return s
}

// touch starts a sync-on-use check if one is due. Every tool handler calls it
// first; it never blocks the call.
func (s *Server) touch() {
	if s.autoSync != nil {
		s.autoSync.Touch()
	}
}

// WaitSync waits for a running sync-on-use check to finish (tests, shutdown).
func (s *Server) WaitSync() {
	if s.autoSync != nil {
		s.autoSync.Wait()
	}
}

// SyncRuns is how many sync-on-use checks this server ran.
func (s *Server) SyncRuns() int {
	if s.autoSync == nil {
		return 0
	}
	return s.autoSync.Runs()
}

// ConnectionID is this server's connection ID in the lineage log.
func (s *Server) ConnectionID() string { return s.connID }

// caller puts the calling client on ctx, so the handover pipeline logs who
// received the text (P2-B3). A context the prompt handler already marked keeps
// its caller: the prompt runs the kb_search_with_context handler and must be
// logged as prompt:kb_context (P2-B5).
func (s *Server) caller(ctx context.Context, info *mcp.Implementation, tool string) context.Context {
	if prev, ok := kbservice.CallerFrom(ctx); ok && prev.FrontEnd == kbservice.FrontEndMCP {
		return ctx
	}
	c := kbservice.Caller{FrontEnd: kbservice.FrontEndMCP, ConnectionID: s.connID, Tool: tool}
	if info != nil {
		c.ClientName, c.ClientVersion = info.Name, info.Version
	}
	return kbservice.WithCaller(ctx, c)
}

// toolClient reads the client from a tool call. req is nil when a handler is
// called directly (the prompt handler before phase 2, tests).
func toolClient(req *mcp.CallToolRequest) *mcp.Implementation {
	if req == nil {
		return nil
	}
	return req.ClientInfo()
}

// MCPServer exposes the underlying SDK server. It is primarily useful for
// tests and for callers that need to attach a non-stdio transport.
func (s *Server) MCPServer() *mcp.Server {
	return s.mcp
}

// Connect connects the server to a single transport and returns the resulting
// session. Used by tests (in-process pipes) and by embedders.
func (s *Server) Connect(ctx context.Context, t mcp.Transport) (*mcp.ServerSession, error) {
	return s.mcp.Connect(ctx, t, nil)
}

// Run serves the MCP protocol over stdin/stdout until the client disconnects
// or ctx is cancelled.
//
// A client hanging up (stdin EOF, closed connection) and a cancelled context
// are normal shutdowns and return nil, matching the previous server, which
// returned nil on io.EOF. Returning an error there would make `conduit mcp kb`
// exit non-zero and print a spurious error every time an AI client detaches.
//
// Everything this method logs goes to stderr; stdout carries protocol frames
// only.
func (s *Server) Run(ctx context.Context) error {
	s.logger.Info().Msg("KB MCP server starting")
	defer func() { _ = s.queryLog.Close() }()
	defer func() {
		if s.autoSync != nil {
			s.autoSync.Stop()
		}
	}()

	err := s.mcp.Run(ctx, &mcp.StdioTransport{})
	if isCleanShutdown(ctx, err) {
		s.logger.Info().Msg("KB MCP server stopped")
		return nil
	}
	return err
}

// isCleanShutdown reports whether err represents an ordinary end of session
// rather than a failure.
func isCleanShutdown(ctx context.Context, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, io.EOF):
		return true
	case errors.Is(err, mcp.ErrConnectionClosed):
		return true
	case errors.Is(err, context.Canceled) && ctx.Err() != nil:
		return true
	default:
		return false
	}
}
