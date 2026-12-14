package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// PromptContext is the name of the KB context prompt.
const PromptContext = "kb_context"

// registerPrompts registers the kb_context prompt.
//
// The prompts/list shape (name, description, argument) is carried over
// unchanged from the previous server. That server, however, never implemented
// prompts/get -- a client that listed the prompt and then fetched it got an
// "unknown method: prompts/get" error. The handler below fixes that by
// returning the same prompt-ready context kb_search_with_context produces.
func (s *Server) registerPrompts() {
	s.mcp.AddPrompt(&mcp.Prompt{
		Name:        PromptContext,
		Description: "Get relevant context from knowledge base for a topic",
		Arguments: []*mcp.PromptArgument{
			{
				Name:        "topic",
				Description: "The topic to get context for",
				Required:    true,
			},
		},
	}, s.getContextPrompt)
}

// getContextPrompt handles prompts/get for kb_context.
func (s *Server) getContextPrompt(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	topic := req.Params.Arguments["topic"]
	if topic == "" {
		return nil, fmt.Errorf("missing required argument: topic")
	}

	// Reuse the kb_search_with_context handler so the prompt body and the tool
	// output can never drift apart. P2-B5: the prompt marks the context with
	// its own caller first, so the real client is logged with tool
	// prompt:kb_context, and the handler is called with no tool request.
	ctx = s.caller(ctx, req.ClientInfo(), "prompt:"+PromptContext)
	res, _, err := s.toolSearchWithContext(ctx, nil, searchWithContextArgs{Query: topic})
	if err != nil {
		return nil, err
	}

	// Join every text block: the first one may be only the stamp line, and
	// taking it alone would drop the context.
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	text := strings.Join(parts, "\n\n")

	return &mcp.GetPromptResult{
		Description: "Relevant knowledge base context for: " + topic,
		Messages: []*mcp.PromptMessage{
			{
				Role:    "user",
				Content: &mcp.TextContent{Text: text},
			},
		},
	}, nil
}
