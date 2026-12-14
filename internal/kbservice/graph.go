package kbservice

import (
	"context"

	"github.com/simpleflo/conduit/internal/kb"
)

// DeliverGraph hands a knowledge-graph answer over through the pipeline
// (P2-B2). text is exactly what the front end will print or send: the MCP
// server sends the graph's formatted context, the CLI its entity list. The
// whole text is one block; each entity is logged as an item with status
// derived and the document it came from.
//
// Before phase 2 both front ends printed graph text straight from the
// searcher, so it was never logged and phase 3's filter would never see it.
func (s *Service) DeliverGraph(ctx context.Context, tool, query string, res *kb.KAGSearchResult, text string) (*Handover, error) {
	g := &GraphAnswer{Text: text}
	if res != nil {
		for _, e := range res.Entities {
			g.Items = append(g.Items, GraphItem{Name: e.Name, Type: e.Type, DocumentID: e.SourceDocumentID})
		}
	}
	h := &Handover{Tool: tool, Query: query, Graph: g, NoBudget: true}
	return s.Deliver(ctx, h)
}
