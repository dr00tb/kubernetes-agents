package agent

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

const sessionVersion = 1

// session is a task's conversation, kept in the workspace so a resumed turn
// continues where the last one stopped.
type session struct {
	Version  int           `json:"version"`
	Messages []llm.Message `json:"messages"`
}

// loadSession reads the conversation at path. existed is false when there is
// none yet, which means this is the task's first run. Dangling tool calls from
// an interrupted process are repaired with error results.
func loadSession(path string) (s *session, existed bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &session{Version: sessionVersion}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	s = &session{}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, false, fmt.Errorf("reading the conversation: %w", err)
	}
	if s.Version == 0 {
		s.Version = sessionVersion
	}
	s.repair()
	return s, true, nil
}

// repair gives every assistant tool call without a result an error result, so
// the next provider request is a valid conversation.
func (s *session) repair() {
	if len(s.Messages) == 0 {
		return
	}
	seen := map[string]bool{}
	out := make([]llm.Message, 0, len(s.Messages))
	for i := 0; i < len(s.Messages); i++ {
		m := s.Messages[i]
		if m.Role == "tool" {
			// A tool result with no preceding assistant message is an orphan.
			continue
		}
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			out = append(out, m)
			continue
		}
		originalIDs := make([]string, len(m.ToolCalls))
		calls := make([]llm.ToolCall, len(m.ToolCalls))
		for ci, tc := range m.ToolCalls {
			originalIDs[ci] = tc.ID
			tc.Arguments = normalizeArguments(tc.Arguments)
			if tc.ID == "" || seen[tc.ID] {
				tc.ID = uniqueCallID(seen)
			}
			seen[tc.ID] = true
			calls[ci] = tc
		}
		m.ToolCalls = calls
		out = append(out, m)
		matched := make([]bool, len(calls))
		for i+1 < len(s.Messages) && s.Messages[i+1].Role == "tool" {
			i++
			tm := s.Messages[i]
			idx := -1
			for ci := range originalIDs {
				if !matched[ci] && originalIDs[ci] != "" && originalIDs[ci] == tm.ToolCallID {
					idx = ci
					break
				}
			}
			if idx < 0 {
				continue
			}
			matched[idx] = true
			tm.ToolCallID = calls[idx].ID
			if tm.ToolName == "" {
				tm.ToolName = calls[idx].Name
			}
			out = append(out, tm)
		}
		for ci, tc := range calls {
			if matched[ci] {
				continue
			}
			out = append(out, llm.Message{
				Role: "tool", ToolCallID: tc.ID, ToolName: tc.Name, IsError: true,
				Content: []llm.Part{llm.TextPart("The turn was interrupted before this tool call returned a result.")},
			})
		}
	}
	s.Messages = out
}

func (s *session) save(path string) error {
	if s.Version == 0 {
		s.Version = sessionVersion
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".conversation-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func (s *session) user(text string) {
	s.Messages = append(s.Messages, llm.Message{
		Role: "user", Content: []llm.Part{llm.TextPart(text)},
	})
}

func (s *session) assistant(resp *llm.Response) {
	content := make([]llm.Part, 0, len(resp.Content))
	for _, p := range resp.Content {
		if p.Type == "text" && p.Text == "" {
			continue
		}
		content = append(content, p)
	}
	s.Messages = append(s.Messages, llm.Message{
		Role: "assistant", Content: content, ToolCalls: resp.ToolCalls,
	})
}

// normalizeNewToolCalls makes a response's tool call ids unique across the
// whole conversation, not only within this response, so providers that reuse
// or omit ids cannot confuse old and new tool results.
func (s *session) normalizeNewToolCalls(calls []llm.ToolCall) []llm.ToolCall {
	calls = normalizeToolCalls(calls)
	used := map[string]bool{}
	for _, m := range s.Messages {
		for _, tc := range m.ToolCalls {
			if tc.ID != "" {
				used[tc.ID] = true
			}
		}
	}
	for i := range calls {
		if used[calls[i].ID] {
			calls[i].ID = uniqueCallID(used)
		}
		used[calls[i].ID] = true
	}
	return calls
}

func (s *session) toolResult(tc llm.ToolCall, r llm.ToolResult) {
	content := r.Content
	hasContent := false
	for _, p := range content {
		if (p.Type == "text" && p.Text != "") || (p.Type == "image" && p.Data != "") {
			hasContent = true
			break
		}
	}
	if !hasContent {
		content = []llm.Part{llm.TextPart("(no output)")}
	}
	s.Messages = append(s.Messages, llm.Message{
		Role: "tool", ToolCallID: tc.ID, ToolName: tc.Name, Content: content, IsError: r.IsError,
	})
}

// normalizeToolCalls gives every call a unique non-empty id and arguments
// that are a valid JSON object, the shape both wire APIs require.
func normalizeToolCalls(calls []llm.ToolCall) []llm.ToolCall {
	if len(calls) == 0 {
		return calls
	}
	seen := make(map[string]bool, len(calls))
	out := make([]llm.ToolCall, len(calls))
	for i, c := range calls {
		if c.ID == "" || seen[c.ID] {
			c.ID = newCallID()
		}
		seen[c.ID] = true
		c.Arguments = normalizeArguments(c.Arguments)
		out[i] = c
	}
	return out
}

func normalizeArguments(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) == nil && obj != nil {
		return raw
	}
	wrapped, _ := json.Marshal(map[string]string{"__invalid_json__": string(raw)})
	return wrapped
}

func newCallID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "call_" + hex.EncodeToString(b)
}

func uniqueCallID(used map[string]bool) string {
	for {
		id := newCallID()
		if !used[id] {
			return id
		}
	}
}
