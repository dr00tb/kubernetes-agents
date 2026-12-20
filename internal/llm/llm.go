// Package llm is a provider-neutral interface to chat models, with wire
// adapters for the OpenAI Chat Completions and Anthropic Messages APIs.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Part is one piece of a message: text or an image. Images carry base64 data.
type Part struct {
	Type      string `json:"type"` // "text" or "image"
	Text      string `json:"text,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
}

// TextPart returns a text part.
func TextPart(text string) Part { return Part{Type: "text", Text: text} }

// ImagePart returns an image part with base64-encoded data.
func ImagePart(mediaType, data string) Part {
	return Part{Type: "image", MediaType: mediaType, Data: data}
}

// Text joins all text parts of a message, separated by newlines.
func Text(parts []Part) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Type != "text" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(p.Text)
	}
	return b.String()
}

// ToolCall is one call to a tool by the model. Arguments is a JSON object.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Message is one turn in the conversation. Role is "user", "assistant" or
// "tool". Tool messages answer the ToolCall with ToolCallID.
type Message struct {
	Role       string     `json:"role"`
	Content    []Part     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolName   string     `json:"tool_name,omitempty"`
	IsError    bool       `json:"is_error,omitempty"`
}

// Tool describes a tool the model may call. InputSchema is a JSON Schema object.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// Usage is the token use of one model request.
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// Request is one completion request.
type Request struct {
	System   string
	Messages []Message
	Tools    []Tool
}

// Response is one assistant reply.
type Response struct {
	Content    []Part
	ToolCalls  []ToolCall
	Usage      Usage
	StopReason string
}

// ToolResult is what a tool returns to the model.
type ToolResult struct {
	Content []Part
	IsError bool
}

// Provider is a chat model. Implementations are safe to reuse for one process;
// callers make one per turn or session.
type Provider interface {
	// Name names the provider and model, for logs.
	Name() string
	Complete(ctx context.Context, req Request) (*Response, error)
}

// Config configures a Provider.
type Config struct {
	// Provider selects the wire protocol: "openai" (Chat Completions) or
	// "anthropic" (Messages).
	Provider  string
	BaseURL   string
	APIKey    string
	Model     string
	MaxTokens int
}

// New returns the provider for cfg.
func New(cfg Config) (Provider, error) {
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, fmt.Errorf("a model is required")
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, fmt.Errorf("a base URL is required")
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "openai", "openai-compatible", "chat-completions":
		return newOpenAI(cfg), nil
	case "anthropic", "anthropic-compatible", "messages":
		return newAnthropic(cfg), nil
	case "":
		return nil, fmt.Errorf("a provider is required: openai or anthropic")
	default:
		return nil, fmt.Errorf("unknown provider %q: use openai or anthropic", cfg.Provider)
	}
}
