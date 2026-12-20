package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type openAIProvider struct {
	endpoint  string
	apiKey    string
	model     string
	maxTokens int
	client    *http.Client
}

// newOpenAI returns a Provider for OpenAI-compatible Chat Completions APIs.
func newOpenAI(cfg Config) Provider {
	return &openAIProvider{
		endpoint:  openAIEndpoint(cfg.BaseURL),
		apiKey:    strings.TrimSpace(cfg.APIKey),
		model:     strings.TrimSpace(cfg.Model),
		maxTokens: cfg.MaxTokens,
		client:    defaultHTTPClient,
	}
}

func (p *openAIProvider) Name() string { return "openai:" + p.model }

type openAIRequest struct {
	Model     string          `json:"model"`
	Messages  []openAIMessage `json:"messages"`
	Tools     []openAITool    `json:"tools,omitempty"`
	MaxTokens *int            `json:"max_tokens,omitempty"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	Name       string           `json:"name,omitempty"`
}

type openAIToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openAIFunctionCall `json:"function"`
}

type openAIFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL *openAIImageURL `json:"image_url,omitempty"`
}

type openAIImageURL struct {
	URL string `json:"url"`
}

type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// Complete sends one Request to the OpenAI-compatible endpoint and converts
// the Chat Completions reply to the neutral Response.
func (p *openAIProvider) Complete(ctx context.Context, req Request) (*Response, error) {
	payload, err := p.buildRequest(req)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	headers := map[string]string{
		"Content-Type": "application/json",
	}
	if p.apiKey != "" {
		headers["Authorization"] = "Bearer " + p.apiKey
	}
	body, err := postJSON(ctx, p.client, p.endpoint, headers, payload)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	resp, err := parseOpenAIResponse(body)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	return resp, nil
}

func (p *openAIProvider) buildRequest(req Request) ([]byte, error) {
	messages, err := openAIMessages(req)
	if err != nil {
		return nil, err
	}
	wire := openAIRequest{
		Model:    p.model,
		Messages: messages,
		Tools:    openAITools(req.Tools),
	}
	if p.maxTokens > 0 {
		n := p.maxTokens
		wire.MaxTokens = &n
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", err)
	}
	return body, nil
}

func openAIMessages(req Request) ([]openAIMessage, error) {
	out := make([]openAIMessage, 0, len(req.Messages)+1)
	if req.System != "" {
		out = append(out, openAIMessage{Role: "system", Content: req.System})
	}
	for i := 0; i < len(req.Messages); {
		m := req.Messages[i]
		switch m.Role {
		case "system":
			if text := Text(m.Content); text != "" {
				out = append(out, openAIMessage{Role: "system", Content: text})
			}
			i++
		case "user":
			out = append(out, openAIMessage{Role: "user", Content: openAIUserContent(m.Content)})
			i++
		case "assistant":
			if msg, ok := openAIAssistantMessage(m); ok {
				out = append(out, msg)
			}
			i++
		case "tool":
			var images []Part
			for i < len(req.Messages) && req.Messages[i].Role == "tool" {
				tm := req.Messages[i]
				text, imgs := openAIToolResultContent(tm.Content)
				out = append(out, openAIMessage{
					Role:       "tool",
					Content:    text,
					ToolCallID: tm.ToolCallID,
					Name:       tm.ToolName,
				})
				images = append(images, imgs...)
				i++
			}
			// Tool messages must come directly after the assistant tool_calls.
			// Images cannot ride in a tool message, so one user message after
			// the whole consecutive group carries them.
			if len(images) > 0 {
				out = append(out, openAIMessage{Role: "user", Content: openAIImageContent(images)})
			}
		default:
			return nil, fmt.Errorf("message %d: unsupported role %q", i, m.Role)
		}
	}
	return out, nil
}

func openAIUserContent(parts []Part) any {
	hasImage := false
	for _, p := range parts {
		if p.Type == "image" && imageSupported(p) {
			hasImage = true
			break
		}
	}
	if !hasImage {
		var b strings.Builder
		for _, p := range parts {
			switch p.Type {
			case "text":
				if p.Text == "" {
					continue
				}
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(p.Text)
			case "image":
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(imagePlaceholder(p))
			}
		}
		return b.String()
	}
	blocks := make([]openAIContentPart, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text":
			if p.Text == "" {
				continue
			}
			blocks = append(blocks, openAIContentPart{Type: "text", Text: p.Text})
		case "image":
			if !imageSupported(p) {
				blocks = append(blocks, openAIContentPart{Type: "text", Text: imagePlaceholder(p)})
				continue
			}
			blocks = append(blocks, openAIContentPart{Type: "image_url", ImageURL: &openAIImageURL{URL: openAIDataURL(p)}})
		}
	}
	return blocks
}

func openAIImageContent(images []Part) []openAIContentPart {
	blocks := make([]openAIContentPart, 0, len(images))
	for _, p := range images {
		if !imageSupported(p) {
			blocks = append(blocks, openAIContentPart{Type: "text", Text: imagePlaceholder(p)})
			continue
		}
		blocks = append(blocks, openAIContentPart{Type: "image_url", ImageURL: &openAIImageURL{URL: openAIDataURL(p)}})
	}
	return blocks
}

func openAIDataURL(p Part) string {
	return "data:" + p.MediaType + ";base64," + p.Data
}

func openAIToolResultContent(parts []Part) (string, []Part) {
	var b strings.Builder
	addText := func(s string) {
		if s == "" {
			return
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(s)
	}
	var images []Part
	for _, p := range parts {
		switch p.Type {
		case "text":
			addText(p.Text)
		case "image":
			if imageSupported(p) {
				images = append(images, p)
			} else {
				addText(imagePlaceholder(p))
			}
		}
	}
	text := b.String()
	if len(images) > 0 {
		note := fmt.Sprintf("[Tool result included %d image(s); attached in the following user message.]", len(images))
		if text == "" {
			text = note
		} else {
			text += "\n" + note
		}
	}
	return text, images
}

func openAIAssistantMessage(m Message) (openAIMessage, bool) {
	text := Text(m.Content)
	calls := make([]openAIToolCall, 0, len(m.ToolCalls))
	for _, tc := range m.ToolCalls {
		args := normalizeToolArgs(tc.Arguments)
		calls = append(calls, openAIToolCall{
			ID:   tc.ID,
			Type: "function",
			Function: openAIFunctionCall{
				Name:      tc.Name,
				Arguments: string(args),
			},
		})
	}
	if text == "" && len(calls) == 0 {
		return openAIMessage{}, false
	}
	return openAIMessage{Role: "assistant", Content: text, ToolCalls: calls}, true
}

func openAITools(tools []Tool) []openAITool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]openAITool, 0, len(tools))
	for _, t := range tools {
		out = append(out, openAITool{
			Type: "function",
			Function: openAIFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  objectArgs(t.InputSchema),
			},
		})
	}
	return out
}

type openAIResponse struct {
	Choices []struct {
		Message struct {
			Content   json.RawMessage `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
}

func parseOpenAIResponse(body []byte) (*Response, error) {
	var wire openAIResponse
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, fmt.Errorf("decoding response: %w (body: %s)", err, truncateText(body, maxErrorSnippetBytes))
	}
	if len(wire.Choices) == 0 {
		if msg := apiErrorMessage(body); msg != "" {
			return nil, fmt.Errorf("no choices in response (API error: %s)", msg)
		}
		return nil, fmt.Errorf("no choices in response")
	}
	choice := wire.Choices[0]
	content, err := parseOpenAIContent(choice.Message.Content)
	if err != nil {
		return nil, fmt.Errorf("decoding response content: %w", err)
	}
	var calls []ToolCall
	for i, tc := range choice.Message.ToolCalls {
		args, err := parseOpenAIArguments(tc.Function.Arguments)
		if err != nil {
			return nil, fmt.Errorf("tool call %d: %w", i, err)
		}
		calls = append(calls, ToolCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: args,
		})
	}
	calls = assignCallIDs(calls)
	return &Response{
		Content:   content,
		ToolCalls: calls,
		Usage: Usage{
			InputTokens:  wire.Usage.PromptTokens,
			OutputTokens: wire.Usage.CompletionTokens,
		},
		StopReason: choice.FinishReason,
	}, nil
}

func parseOpenAIContent(raw json.RawMessage) ([]Part, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, fmt.Errorf("decoding content: %w", err)
		}
		if text == "" {
			return nil, nil
		}
		return []Part{TextPart(text)}, nil
	case '[':
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return nil, fmt.Errorf("decoding content parts: %w", err)
		}
		var parts []Part
		for _, b := range blocks {
			if (b.Type == "text" || b.Type == "") && b.Text != "" {
				parts = append(parts, TextPart(b.Text))
			}
		}
		return parts, nil
	default:
		return nil, fmt.Errorf("unexpected message content %s", truncateText(trimmed, 80))
	}
}

func parseOpenAIArguments(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{}`), nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, fmt.Errorf("decoding arguments: %w", err)
		}
		return normalizeToolArgs(json.RawMessage(text)), nil
	}
	// Be tolerant of compatible servers that send an object instead of the
	// spec's JSON-encoded string.
	return normalizeToolArgs(json.RawMessage(trimmed)), nil
}
