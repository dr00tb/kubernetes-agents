package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

func TestRepairUniqueIDsAcrossTurnsAndEmptyResults(t *testing.T) {
	s := &session{Version: sessionVersion, Messages: []llm.Message{
		{Role: "user", Content: []llm.Part{llm.TextPart("one")}},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call_0", Name: "Bash", Arguments: json.RawMessage(`{}`)}}},
		{Role: "tool", ToolCallID: "call_0", ToolName: "Bash", Content: []llm.Part{llm.TextPart("ok")}},
		{Role: "user", Content: []llm.Part{llm.TextPart("two")}},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call_0", Name: "Read", Arguments: json.RawMessage(`{}`)}}},
	}}
	s.repair()
	seen := map[string]bool{}
	var secondID string
	for i, m := range s.Messages {
		for _, tc := range m.ToolCalls {
			if tc.ID == "" || seen[tc.ID] {
				t.Fatalf("duplicate/blank tool call id: %+v", s.Messages)
			}
			seen[tc.ID] = true
			if i > 2 {
				secondID = tc.ID
			}
		}
	}
	if len(seen) != 2 || secondID == "call_0" {
		t.Fatalf("ids were not made unique across turns: %+v", s.Messages)
	}
	found := false
	for _, m := range s.Messages {
		if m.Role == "tool" && m.ToolCallID == secondID && m.IsError {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing synthetic result for %s: %+v", secondID, s.Messages)
	}
	// Blank/empty tool results become visible non-empty output.
	tc := llm.ToolCall{ID: secondID, Name: "Read"}
	s.toolResult(tc, llm.ToolResult{Content: []llm.Part{llm.TextPart("")}})
	last := s.Messages[len(s.Messages)-1]
	if last.Role != "tool" || llm.Text(last.Content) != "(no output)" {
		t.Fatalf("empty result was not normalized: %+v", last)
	}
}

func TestRunTurnRejectsTruncatedOutput(t *testing.T) {
	ws := t.TempDir()
	srv := deadMCPServer(t)
	t.Setenv("AX_MCP_CONFIG_FILE", "")
	e := &Env{App: "asre", URL: srv.URL, Token: "tok", Workspace: ws, TurnTimeout: 10 * time.Second, HTTP: srv.Client()}
	path := filepath.Join(ws, ".agent", "conversation.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	sess := &session{Version: sessionVersion}
	sess.user("write a lot")
	provider := &fakeProvider{responses: []*llm.Response{{
		Content: []llm.Part{llm.TextPart("partial answer")}, StopReason: "length",
	}}}
	if _, err := e.runTurn(context.Background(), sess, path, provider, newProgress(), nil); err == nil || !strings.Contains(err.Error(), "output limit") {
		t.Fatalf("err: %v", err)
	}
	if len(sess.Messages) != 1 {
		t.Fatalf("partial truncated reply was saved as final: %+v", sess.Messages)
	}
}

func TestGlobAndGrepFollowSymlinkRoot(t *testing.T) {
	ws := t.TempDir()
	real := filepath.Join(ws, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	builtinWriteFile(t, filepath.Join(real, "one.txt"), "hello symlink\n", 0o644)
	if err := os.Symlink(real, filepath.Join(ws, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	tools := builtinTools(ws)
	res := callBuiltin(t, tools, "Glob", map[string]any{"pattern": "**/*.txt", "path": "link"})
	if res.IsError || !strings.Contains(builtinResultText(t, res), "one.txt") {
		t.Fatalf("Glob through symlink: %q %v", builtinResultText(t, res), res.IsError)
	}
	res = callBuiltin(t, tools, "Grep", map[string]any{"pattern": "hello", "path": "link"})
	if res.IsError || !strings.Contains(builtinResultText(t, res), "one.txt") {
		t.Fatalf("Grep through symlink: %q %v", builtinResultText(t, res), res.IsError)
	}
}

func TestTurnRepairsDanglingCallBetweenTurns(t *testing.T) {
	ws := t.TempDir()
	backend := &taskBackend{}
	taskSrv := httptest.NewServer(backend.handler(t))
	defer taskSrv.Close()
	var reqs []map[string]any
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		reqs = append(reqs, req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer llmSrv.Close()
	t.Setenv("AX_MCP_CONFIG_FILE", "")
	t.Setenv("LLM_PROVIDER", "openai")
	t.Setenv("LLM_BASE_URL", llmSrv.URL)
	t.Setenv("LLM_MODEL", "test")
	t.Setenv("LLM_API_KEY", "key")
	path := filepath.Join(ws, ".agent", "conversation.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	sess := &session{Version: sessionVersion, Messages: []llm.Message{
		{Role: "user", Content: []llm.Part{llm.TextPart("old goal")}},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t1", Name: "Bash", Arguments: json.RawMessage(`{"command":"sleep 100"}`)}}},
	}}
	e := &Env{App: "asre", URL: taskSrv.URL, Token: "tok", Workspace: ws, TurnTimeout: 10 * time.Second, HTTP: taskSrv.Client()}
	e.turn(context.Background(), sess, path, "new reply")
	if len(reqs) != 1 {
		t.Fatalf("llm requests: %d", len(reqs))
	}
	msgs, _ := reqs[0]["messages"].([]any)
	foundResult := false
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		if m["role"] == "tool" && m["tool_call_id"] == "t1" {
			foundResult = true
			if s, _ := m["content"].(string); !strings.Contains(s, "interrupted") {
				t.Fatalf("synthetic result: %+v", m)
			}
		}
	}
	if !foundResult {
		t.Fatalf("dangling call not repaired before next turn: %+v", reqs[0]["messages"])
	}
}
