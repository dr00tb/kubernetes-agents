package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

const (
	anthropicVersion          = "2023-06-01"
	anthropicDefaultMaxTokens = 8192
)

type anthropicProvider struct {
	endpoint  string
	apiKey    string
	model     string
	maxTokens int
	client    *http.Client
}

// newAnthropic returns a Provider for Anthropic Messages-compatible APIs.
func newAnthropic(cfg Config) Provider {
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = anthropicDefaultMaxTokens
	}
	return &anthropicProvider{
		endpoint:  anthropicEndpoint(cfg.BaseURL),
		apiKey:    strings.TrimSpace(cfg.APIKey),
		model:     strings.TrimSpace(cfg.Model),
		maxTokens: maxTokens,
		client:    defaultHTTPClient,
	}
}

func (p *anthropicProvider) Name() string { return "anthropic:" + p.model }

type anthropicRequest struct {
	Model     string             `json:"model"`
	MaxTokens int                `json:"max_tokens"`
	System    string             `json:"system,omitempty"`
	Messages  []anthropicMessage `json:"messages"`
	Tools     []anthropicTool    `json:"tools,omitempty"`
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthropicImageBlock struct {
	Type   string               `json:"type"`
	Source anthropicImageSource `json:"source"`
}

type anthropicToolUseBlock struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type anthropicToolResultBlock struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
	Content   []any  `json:"content"`
	IsError   bool   `json:"is_error,omitempty"`
}

// Complete sends one Request to the Anthropic Messages endpoint and converts
// the reply to the neutral Response.
func (p *anthropicProvider) Complete(ctx context.Context, req Request) (*Response, error) {
	payload, err := p.buildRequest(req)
	if err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	headers := map[string]string{
		"Content-Type":      "application/json",
		"anthropic-version": anthropicVersion,
	}
	if p.apiKey != "" {
		headers["x-api-key"] = p.apiKey
	}
	body, err := postJSON(ctx, p.client, p.endpoint, headers, payload)
	if err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	resp, err := parseAnthropicResponse(body)
	if err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	return resp, nil
}

func (p *anthropicProvider) buildRequest(req Request) ([]byte, error) {
	messages, system, err := anthropicMessages(req)
	if err != nil {
		return nil, err
	}
	wire := anthropicRequest{
		Model:     p.model,
		MaxTokens: p.maxTokens,
		System:    system,
		Messages:  messages,
		Tools:     anthropicTools(req.Tools),
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", err)
	}
	return body, nil
}

func anthropicMessages(req Request) ([]anthropicMessage, string, error) {
	system := req.System
	var converted []anthropicMessage
	for i, m := range req.Messages {
		switch m.Role {
		case "system":
			// Anthropic carries system prompts at the top level, never as a
			// message. Hoist any system-role history there rather than
			// duplicating it in messages.
			if text := Text(m.Content); text != "" {
				if system == "" {
					system = text
				} else {
					system += "\n\n" + text
				}
			}
		case "user":
			if blocks := anthropicContentBlocks(m.Content); len(blocks) > 0 {
				converted = append(converted, anthropicMessage{Role: "user", Content: blocks})
			}
		case "assistant":
			if blocks := anthropicAssistantBlocks(m.Content, m.ToolCalls); len(blocks) > 0 {
				converted = append(converted, anthropicMessage{Role: "assistant", Content: blocks})
			}
		case "tool":
			converted = append(converted, anthropicMessage{
				Role: "user",
				Content: []any{anthropicToolResultBlock{
					Type:      "tool_result",
					ToolUseID: m.ToolCallID,
					Content:   anthropicToolResultContent(m.Content, m.IsError),
					IsError:   m.IsError,
				}},
			})
		default:
			return nil, "", fmt.Errorf("message %d: unsupported role %q", i, m.Role)
		}
	}
	return mergeAnthropicMessages(converted), system, nil
}

// mergeAnthropicMessages joins consecutive messages with the same role, which
// Anthropic requires: consecutive tool results, for example, become one user
// message with several tool_result blocks. Empty messages are dropped.
func mergeAnthropicMessages(msgs []anthropicMessage) []anthropicMessage {
	out := make([]anthropicMessage, 0, len(msgs))
	for _, m := range msgs {
		if len(m.Content) == 0 {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Role == m.Role {
			out[n-1].Content = append(out[n-1].Content, m.Content...)
			continue
		}
		out = append(out, anthropicMessage{Role: m.Role, Content: append([]any(nil), m.Content...)})
	}
	return out
}

// anthropicContentBlocks converts neutral text and image parts into Anthropic
// content blocks. Empty text blocks are skipped because Anthropic rejects them.
func anthropicContentBlocks(parts []Part) []any {
	blocks := make([]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text":
			if p.Text == "" {
				continue
			}
			blocks = append(blocks, anthropicTextBlock{Type: "text", Text: p.Text})
		case "image":
			if !imageSupported(p) {
				blocks = append(blocks, anthropicTextBlock{Type: "text", Text: imagePlaceholder(p)})
				continue
			}
			blocks = append(blocks, anthropicImageBlock{
				Type: "image",
				Source: anthropicImageSource{
					Type:      "base64",
					MediaType: p.MediaType,
					Data:      p.Data,
				},
			})
		}
	}
	return blocks
}

// anthropicToolResultContent makes a tool result valid for Anthropic: content
// must not be empty, and error results may carry only non-empty text (images
// are not allowed in an is_error tool_result).
func anthropicToolResultContent(parts []Part, isError bool) []any {
	blocks := anthropicContentBlocks(parts)
	out := make([]any, 0, len(blocks))
	for _, b := range blocks {
		switch v := b.(type) {
		case anthropicTextBlock:
			if strings.TrimSpace(v.Text) != "" {
				out = append(out, v)
			}
		case anthropicImageBlock:
			if isError {
				out = append(out, anthropicTextBlock{Type: "text", Text: "[image omitted from an error tool result]"})
			} else {
				out = append(out, v)
			}
		}
	}
	if len(out) == 0 {
		out = append(out, anthropicTextBlock{Type: "text", Text: "(no output)"})
	}
	return out
}

func anthropicAssistantBlocks(parts []Part, calls []ToolCall) []any {
	blocks := make([]any, 0, len(parts)+len(calls))
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			blocks = append(blocks, anthropicTextBlock{Type: "text", Text: p.Text})
		}
	}
	for _, tc := range calls {
		blocks = append(blocks, anthropicToolUseBlock{
			Type:  "tool_use",
			ID:    tc.ID,
			Name:  tc.Name,
			Input: objectArgs(tc.Arguments),
		})
	}
	return blocks
}

func anthropicTools(tools []Tool) []anthropicTool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]anthropicTool, 0, len(tools))
	for _, t := range tools {
		out = append(out, anthropicTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: objectArgs(t.InputSchema),
		})
	}
	return out
}

type anthropicResponse struct {
	Type    string          `json:"type"`
	Error   json.RawMessage `json:"error"`
	Content []struct {
		Type  string          `json:"type"`
		Text  string          `json:"text"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
	Usage      struct {
		InputTokens              int64 `json:"input_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
	} `json:"usage"`
}

func parseAnthropicResponse(body []byte) (*Response, error) {
	var wire anthropicResponse
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, fmt.Errorf("decoding response: %w (body: %s)", err, truncateText(body, maxErrorSnippetBytes))
	}
	if wire.Type == "error" || (len(bytes.TrimSpace(wire.Error)) > 0 && !bytes.Equal(bytes.TrimSpace(wire.Error), []byte("null"))) {
		msg := apiErrorMessage(body)
		if msg == "" {
			msg = "unknown error"
		}
		return nil, fmt.Errorf("API error: %s", msg)
	}
	var parts []Part
	var calls []ToolCall
	for _, block := range wire.Content {
		switch block.Type {
		case "text":
			if block.Text != "" {
				parts = append(parts, TextPart(block.Text))
			}
		case "tool_use":
			calls = append(calls, ToolCall{
				ID:        block.ID,
				Name:      block.Name,
				Arguments: objectArgs(block.Input),
			})
		default:
			// thinking, redacted_thinking and unknown blocks are not part of
			// the neutral response.
		}
	}
	calls = assignCallIDs(calls)
	return &Response{
		Content:    parts,
		ToolCalls:  calls,
		StopReason: wire.StopReason,
		Usage: Usage{
			InputTokens: wire.Usage.InputTokens +
				wire.Usage.CacheCreationInputTokens +
				wire.Usage.CacheReadInputTokens,
			OutputTokens: wire.Usage.OutputTokens,
		},
	}, nil
}
