package mcpserver

import (
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Tool names. Exported so callers and tests can refer to them without string
// literals drifting.
const (
	ToolSearch            = "kb_search"
	ToolLexicalSearch     = "kb_lexical_search"
	ToolSearchWithContext = "kb_search_with_context"
	ToolListSources       = "kb_list_sources"
	ToolGetDocument       = "kb_get_document"
	ToolStats             = "kb_stats"
	ToolKAGQuery          = "kag_query"

	// Phase 1.
	ToolRecall      = "kb_recall"
	ToolGetPassages = "kb_get_passages"

	// Phase 2.
	ToolSourcesUsed = "kb_sources_used"
	ToolCheckAnswer = "kb_check_answer"
)

// ToolNames lists every tool this server registers.
var ToolNames = []string{
	ToolSearch,
	ToolLexicalSearch,
	ToolSearchWithContext,
	ToolListSources,
	ToolGetDocument,
	ToolStats,
	ToolKAGQuery,
	ToolRecall,
	ToolGetPassages,
	ToolSourcesUsed,
	ToolCheckAnswer,
}

// ---------------------------------------------------------------------------
// Tool argument types.
//
// These mirror the anonymous structs the previous hand-rolled server
// unmarshalled tool arguments into, field-for-field and json-tag-for-json-tag,
// so argument names on the wire are unchanged.
// ---------------------------------------------------------------------------

type searchArgs struct {
	Query      string `json:"query"`
	Limit      int    `json:"limit"`
	SourceID   string `json:"source_id"`
	Mode       string `json:"mode"`
	RecallMode string `json:"recall_mode"`
}

type lexicalSearchArgs struct {
	Query    string `json:"query"`
	Limit    int    `json:"limit"`
	SourceID string `json:"source_id"`
}

type searchWithContextArgs struct {
	Query      string `json:"query"`
	SourceID   string `json:"source_id"`
	Limit      int    `json:"limit"`
	Mode       string `json:"mode"`
	RecallMode string `json:"recall_mode"`
}

type listSourcesArgs struct{}

// getDocumentArgs takes two alternative keys, exactly one of which must be set.
// The constraint is enforced in the handler rather than in the schema (#91):
// JSON Schema oneOf/anyOf survives the round trip unevenly across MCP clients,
// and a sentence in an error message teaches the calling model more than a
// validation failure does.
type getDocumentArgs struct {
	DocumentID string `json:"document_id"`
	Path       string `json:"path"`
}

type statsArgs struct {
	SourceID string `json:"source_id"`
}

type kagQueryArgs struct {
	Query            string   `json:"query"`
	Entities         []string `json:"entities"`
	IncludeRelations *bool    `json:"include_relations"`
	MaxHops          int      `json:"max_hops"`
	Limit            int      `json:"limit"`
	SourceID         string   `json:"source_id"`
}

// recallArgs are kb_recall's arguments (phase 1).
type recallArgs struct {
	Query      string `json:"query"`
	Limit      int    `json:"limit"`
	DocumentID string `json:"document_id"`
	Since      string `json:"since"`
	Until      string `json:"until"`
	Context    int    `json:"context"`
	MaxChars   int    `json:"max_chars"`
}

// getPassagesArgs are kb_get_passages' arguments (phase 1). Exactly one form
// is enforced in the library, with a sentence that teaches the flow, for the
// same reason as getDocumentArgs.
type getPassagesArgs struct {
	PassageID  string `json:"passage_id"`
	Before     int    `json:"before"`
	After      int    `json:"after"`
	DocumentID string `json:"document_id"`
	FromTurn   int    `json:"from_turn"`
	ToTurn     int    `json:"to_turn"`
	Start      int    `json:"start"`
	Count      int    `json:"count"`
	MaxChars   int    `json:"max_chars"`
}

// sourcesUsedArgs are kb_sources_used's arguments (phase 2).
type sourcesUsedArgs struct {
	HandoverID     string `json:"handover_id"`
	Last           int    `json:"last"`
	IncludeOmitted bool   `json:"include_omitted"`
	Page           string `json:"page"`
}

// checkAnswerArgs are kb_check_answer's arguments (phase 2).
type checkAnswerArgs struct {
	Answer     string `json:"answer"`
	HandoverID string `json:"handover_id"`
}

// ---------------------------------------------------------------------------
// Schema helpers.
// ---------------------------------------------------------------------------

// object builds an object schema. A nil-vs-empty distinction matters here:
// jsonschema-go marshals a non-nil empty Properties map as `"properties": {}`,
// which is what the previous server emitted for argument-less tools.
func object(props map[string]*jsonschema.Schema, required ...string) *jsonschema.Schema {
	if props == nil {
		props = map[string]*jsonschema.Schema{}
	}
	return &jsonschema.Schema{
		Type:       "object",
		Properties: props,
		Required:   required,
	}
}

func str(description string) *jsonschema.Schema {
	return &jsonschema.Schema{Type: "string", Description: description}
}

func strEnum(description string, values ...string) *jsonschema.Schema {
	enum := make([]any, len(values))
	for i, v := range values {
		enum[i] = v
	}
	return &jsonschema.Schema{Type: "string", Description: description, Enum: enum}
}

func integer(description string) *jsonschema.Schema {
	return &jsonschema.Schema{Type: "integer", Description: description}
}

func boolean(description string) *jsonschema.Schema {
	return &jsonschema.Schema{Type: "boolean", Description: description}
}

func stringArray(description string) *jsonschema.Schema {
	return &jsonschema.Schema{
		Type:        "array",
		Items:       &jsonschema.Schema{Type: "string"},
		Description: description,
	}
}

// recallModeSchema is the shared recall_mode property. Its description is
// identical in kb_search and kb_search_with_context, exactly as before.
func recallModeSchema() *jsonschema.Schema {
	return strEnum(
		"Precision/recall tradeoff: 'high' (disable diversity filtering, get all similar results), 'balanced' (default, moderate filtering), 'precise' (aggressive deduplication)",
		"high", "balanced", "precise",
	)
}

// ---------------------------------------------------------------------------
// Tool registration.
//
// Descriptions below are carried over VERBATIM from the previous hand-rolled
// server (internal/kb/mcp_server.go). They are a deliberate asset: they teach
// AI clients how to query the knowledge base well. Do not "improve" them
// casually -- client prompts are tuned against this wording.
// ---------------------------------------------------------------------------

func (s *Server) registerTools() {
	// The trailing sentence is the #91 addition: the first two sentences are the
	// original wording, unchanged.
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: ToolSearch,
		Description: "Search the knowledge base for relevant documents using hybrid search (FTS5 keyword matching + semantic similarity when available). Use short keyword phrases for best results. " +
			"Every hit prints a 'document_id:' line -- pass that value to kb_get_document to read the whole document.",
		InputSchema: object(map[string]*jsonschema.Schema{
			"query":       str("The search query. Use short keyword phrases (e.g., 'authentication JWT' rather than 'how does authentication work with JWT tokens')."),
			"limit":       integer("Maximum number of results (default: 10, max: 50)"),
			"source_id":   str("Filter results to a specific knowledge base source. Use kb_list_sources to see available source IDs."),
			"mode":        strEnum("Search mode: 'hybrid' (default, best results), 'semantic' (vector similarity only), or 'fts5' (keyword matching only)", "hybrid", "semantic", "fts5"),
			"recall_mode": recallModeSchema(),
		}, "query"),
	}, s.toolSearch)

	// kb_lexical_search is new in the SDK port. It is the only tool that
	// bypasses the hybrid searcher entirely: raw FTS5/BM25, no vectors, no
	// fusion, no diversity filtering. The description is written for agentic
	// iterative keyword refinement -- a grep-style search/read/refine loop.
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: ToolLexicalSearch,
		Description: "Pure keyword search over the knowledge base using SQLite FTS5 with BM25 ranking. " +
			"No embeddings, no semantic expansion, no result fusion, no diversity filtering -- this is the grep of the knowledge base. " +
			"Results are deterministic and every hit is explained by the literal terms you supplied, which makes it the right tool for an iterative refinement loop: search, read the hits, adjust the keywords, search again. " +
			"Use it when you are hunting for a specific identifier, error string, function or symbol name, config key, file name, proper noun, or exact phrase you already know appears in the corpus. " +
			"Use kb_search instead when you need conceptual or paraphrase matching, and kb_search_with_context when you want merged, citation-ready passages rather than raw hits. " +
			"How to drive the loop: start with 2-4 distinctive terms (rare words beat common ones); if you get zero hits, drop the rarest or most misspelled term, or try a synonym or a shorter word stem; if you get too many hits, add another distinctive term or narrow with source_id from kb_list_sources; if hits look right but truncated, follow up with kb_get_document on the document_id. " +
			"Query handling: all terms are ANDed together, the last term gets a prefix match (so 'auth' also matches 'authentication'), and FTS5 operator characters (quotes, parentheses, +, *, ^, :, {}, [], hyphens) are stripped or split into separate terms -- boolean and phrase syntax is not available, so express intent through word choice. " +
			"Scores are raw BM25: they are negative, and more negative means more relevant. Results are returned in BM25 order, best first.",
		InputSchema: object(map[string]*jsonschema.Schema{
			"query":     str("Keyword query. Distinctive literal terms work best (e.g., 'ErrConnectionClosed retry' rather than 'how do I handle a dropped connection'). Terms are ANDed; the last term is prefix-matched."),
			"limit":     integer("Maximum number of hits (default: 10, max: 50)"),
			"source_id": str("Filter results to a specific knowledge base source. Use kb_list_sources to see available source IDs."),
		}, "query"),
	}, s.toolLexicalSearch)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        ToolListSources,
		Description: "List all knowledge base sources with their IDs, paths, document counts, and sync status. Use this to discover available sources before searching or filtering.",
		InputSchema: object(nil),
	}, s.toolListSources)

	// #91: kb_get_document used to require an internal document_id that no
	// search result ever printed, so the retrieval flow dead-ended one step
	// before the document. Both halves of the fix are visible here: the
	// description now states the flow, and path is accepted as an alternative
	// key for a caller that has a location but not an ID.
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: ToolGetDocument,
		Description: "Retrieve the full content of a specific document. Supply exactly one of document_id or path. " +
			"Flow: run kb_search (or kb_lexical_search / kb_search_with_context), copy the 'document_id:' value printed under the hit you want, then pass it here. " +
			"A document over 20,000 characters returns its first 20,000 and a notice naming the kb_get_passages call that continues it.",
		InputSchema: object(map[string]*jsonschema.Schema{
			"document_id": str("The value from the 'document_id:' line of a search hit. Preferred key."),
			"path":        str("Absolute path of the document, exactly as printed on a search hit's 'Path:' line. Alternative to document_id."),
		}),
	}, s.toolGetDocument)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        ToolStats,
		Description: "Get knowledge base statistics including source counts, document counts, chunk counts, and search capability status.",
		InputSchema: object(map[string]*jsonschema.Schema{
			"source_id": str("Get stats for a specific source. If omitted, returns aggregate stats for all sources."),
		}),
	}, s.toolStats)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        ToolSearchWithContext,
		Description: "Search with processed, prompt-ready results. Returns merged chunks from same documents, filters boilerplate, and provides citation-ready source information. Best for RAG use cases.",
		InputSchema: object(map[string]*jsonschema.Schema{
			"query":       str("The search query for finding relevant context"),
			"source_id":   str("Filter results to a specific source ID"),
			"limit":       integer("Maximum documents to return (default: 5)"),
			"mode":        strEnum("Search mode: 'hybrid' (default), 'semantic', or 'fts5'", "hybrid", "semantic", "fts5"),
			"recall_mode": recallModeSchema(),
		}, "query"),
	}, s.toolSearchWithContext)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        ToolKAGQuery,
		Description: "Query the knowledge graph for entities and their relationships. Use for multi-hop reasoning, aggregation queries, or finding connections between concepts. Complements RAG search with structured entity lookups.",
		InputSchema: object(map[string]*jsonschema.Schema{
			"query":             str("Natural language query or entity name to search for"),
			"entities":          stringArray("Optional list of specific entity names to find (more precise than free text)"),
			"include_relations": boolean("Include relationships between found entities (default: true)"),
			"max_hops":          integer("Maximum relationship hops to traverse (default: 2, max: 3)"),
			"limit":             integer("Maximum entities to return (default: 20)"),
			"source_id":         str("Filter to entities from a specific source"),
		}, "query"),
	}, s.toolKagQuery)

	// Phase 1. New descriptions; nothing above this line changed except the
	// last sentence of kb_get_document.
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: ToolRecall,
		Description: "Search past conversations (chat logs indexed from a chat source) for something said earlier -- in this chat or an older one. " +
			"Use it when the user refers back to a decision, a file name, a number, who owns something, or anything discussed before, especially after the conversation was compacted or in a new session. " +
			"Returns word-for-word turns, never a summary: each hit prints the speaker, turn numbers and date, plus 'document_id:' and 'passage_id:' lines. " +
			"Follow up with kb_get_passages (passage_id) to read what came just before and after a hit, or narrow with document_id (one thread) and since/until (ISO dates). " +
			"Only conversations are searched; use kb_search for documents.",
		InputSchema: object(map[string]*jsonschema.Schema{
			"query":       str("What to look for, in the user's own words or as distinctive keywords (a file name, a port, a person)."),
			"limit":       integer("Number of hits (default: 8, max: 30)"),
			"document_id": str("Search inside one conversation only: the 'document_id:' value from a hit."),
			"since":       str("Only turns on or after this ISO date or time (e.g. 2026-11-03)."),
			"until":       str("Only turns on or before this ISO date or time; a date includes the whole day."),
			"context":     integer("Also return this many passages before and after each hit (default: 0, max: 2)."),
			"max_chars":   integer("Response budget in characters of passage text (default: 12000, max: 40000). Lower-ranked hits beyond it are cut with a marker or listed."),
		}, "query"),
	}, s.toolRecall)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: ToolGetPassages,
		Description: "Read stored passages word for word without loading a whole file. Give exactly one form: " +
			"(1) passage_id from a hit, with before/after (default 2 each, max 10), to read around it; " +
			"(2) document_id with from_turn and to_turn, to read a range of turns of a conversation; " +
			"(3) document_id with start and count (default 20), to page through a document or thread by position. " +
			"When more text remains the response ends with the start value to ask for next.",
		InputSchema: object(map[string]*jsonschema.Schema{
			"passage_id":  str("The value from a hit's 'passage_id:' line (form 1)."),
			"before":      integer("Passages to include before passage_id (default: 2, max: 10)."),
			"after":       integer("Passages to include after passage_id (default: 2, max: 10)."),
			"document_id": str("The value from a hit's 'document_id:' line (forms 2 and 3)."),
			"from_turn":   integer("First turn to read (form 2)."),
			"to_turn":     integer("Last turn to read (form 2)."),
			"start":       integer("First passage position, from 0 (form 3)."),
			"count":       integer("Number of passages (form 3; default: 20, max: 100)."),
			"max_chars":   integer("Response budget in characters (default: 12000, max: 40000). Reading stops before it and says where to continue."),
		}),
	}, s.toolGetPassages)

	// Phase 2. New tools; nothing above this line changed.
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: ToolSourcesUsed,
		Description: "List what Conduit handed to you in this session: every Conduit search or read you made, newest first, with the passage_id, title, path, position and date of each passage. " +
			"Call it when the user asks what an answer was based on, or which files or chats you used. " +
			"It does not repeat passage text. Questions you answered without calling Conduit do not appear; if you never called Conduit, it says so.",
		InputSchema: object(map[string]*jsonschema.Schema{
			"handover_id":     str("Only this handover: the h_... value from the first line of a Conduit response in this session."),
			"last":            integer("Only the last N Conduit queries (default: all of them, 50 per page)."),
			"include_omitted": boolean("Also list passages the size budget left out (default: false)."),
			"page":            str("The next-page marker from the previous answer."),
		}),
	}, s.toolSourcesUsed)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: ToolCheckAnswer,
		Description: "Check a draft answer against the passages Conduit handed you in this session, before you give it to the user. " +
			"Each sentence gets a verdict: quoted, facts match, facts differ (close wording but a different number, date, path or name), similar meaning, or not found. " +
			"Every [passage_id] citation in the answer is checked too: was it handed over, and does it support its sentence. " +
			"Uses plain text matching and the local embedding model, never a generative model, so the same answer always gets the same result. " +
			"A 'not found' sentence may still be true; it just did not come from Conduit.",
		InputSchema: object(map[string]*jsonschema.Schema{
			"answer":      str("The answer text to check, up to 20,000 characters. Keep its [passage_id] citations."),
			"handover_id": str("Check only against this handover (default: every Conduit query in this session, newest 50)."),
		}, "answer"),
	}, s.toolCheckAnswer)
}
