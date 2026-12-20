package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

func TestSessionSaveLoadAndRepair(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversation.json")
	s := &session{Version: sessionVersion}
	s.user("goal")
	s.assistant(&llm.Response{
		Content: []llm.Part{llm.TextPart("working")},
		ToolCalls: []llm.ToolCall{
			{ID: "a", Name: "Bash", Arguments: json.RawMessage(`{"command":"true"}`)},
			{ID: "b", Name: "Read", Arguments: json.RawMessage(`{"file_path":"x"}`)},
		},
	})
	s.toolResult(llm.ToolCall{ID: "a", Name: "Bash"}, llm.ToolResult{Content: []llm.Part{llm.TextPart("ok")}})
	if err := s.save(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", info, err)
	}
	loaded, existed, err := loadSession(path)
	if err != nil || !existed {
		t.Fatalf("load: %v %v", existed, err)
	}
	// The interrupted second call gets a synthetic error result.
	if len(loaded.Messages) != 4 {
		t.Fatalf("messages: %+v", loaded.Messages)
	}
	var repaired *llm.Message
	for i := range loaded.Messages {
		if loaded.Messages[i].Role == "tool" && loaded.Messages[i].ToolCallID == "b" {
			repaired = &loaded.Messages[i]
		}
	}
	if repaired == nil || !repaired.IsError {
		t.Fatalf("repaired result missing: %+v", loaded.Messages)
	}
	// A missing file is a new conversation.
	if _, existed, err := loadSession(filepath.Join(t.TempDir(), "none")); err != nil || existed {
		t.Fatalf("missing: %v %v", existed, err)
	}
}

func TestSessionCorrupt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversation.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadSession(path); err == nil {
		t.Fatal("corrupt conversation loaded")
	}
}

func TestSessionRepairDoesNotDuplicateResults(t *testing.T) {
	s := &session{Messages: []llm.Message{
		{Role: "user", Content: []llm.Part{llm.TextPart("g")}},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "a", Name: "Bash", Arguments: json.RawMessage(`{}`)}}},
		{Role: "tool", ToolCallID: "a", ToolName: "Bash", Content: []llm.Part{llm.TextPart("ok")}},
	}}
	s.repair()
	if len(s.Messages) != 3 {
		t.Fatalf("messages: %+v", s.Messages)
	}
}

func TestNormalizeToolCalls(t *testing.T) {
	calls := []llm.ToolCall{
		{Name: "Bash", Arguments: nil},
		{ID: "x", Name: "Read", Arguments: json.RawMessage("not json")},
		{ID: "x", Name: "Write", Arguments: json.RawMessage("[1,2]")},
	}
	out := normalizeToolCalls(calls)
	if len(out) != 3 {
		t.Fatal("len")
	}
	seen := map[string]bool{}
	for _, c := range out {
		if c.ID == "" || seen[c.ID] {
			t.Fatalf("bad id: %+v", out)
		}
		seen[c.ID] = true
		var obj map[string]any
		if err := json.Unmarshal(c.Arguments, &obj); err != nil || obj == nil {
			t.Fatalf("bad arguments %q: %v", c.Arguments, err)
		}
	}
}
