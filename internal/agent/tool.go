package agent

import (
	"context"
	"encoding/json"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

// agentTool is a tool the agent can call: a built-in one, or one exposed by
// an MCP server. Name is the name the model sees.
type agentTool struct {
	Name        string
	Description string
	Schema      json.RawMessage
	Call        func(ctx context.Context, args json.RawMessage) (llm.ToolResult, error)
}

func textResult(text string) llm.ToolResult {
	return llm.ToolResult{Content: []llm.Part{llm.TextPart(text)}}
}

func errorResult(text string) llm.ToolResult {
	return llm.ToolResult{Content: []llm.Part{llm.TextPart(text)}, IsError: true}
}
