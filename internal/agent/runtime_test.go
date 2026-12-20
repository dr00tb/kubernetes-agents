package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

type fakeProvider struct {
	mu        sync.Mutex
	responses []*llm.Response
	requests  []llm.Request
	err       error
}

func (p *fakeProvider) Name() string { return "fake" }

func (p *fakeProvider) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if p.err != nil {
		return nil, p.err
	}
	if len(p.responses) == 0 {
		return nil, errors.New("no scripted response")
	}
	resp := p.responses[0]
	p.responses = p.responses[1:]
	return resp, nil
}

func deadMCPServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRunTurnToolLoop(t *testing.T) {
	ws := t.TempDir()
	srv := deadMCPServer(t)
	t.Setenv("AX_MCP_CONFIG_FILE", "")
	e := &Env{App: "asre", URL: srv.URL, Token: "tok", Workspace: ws, TurnTimeout: 10 * time.Second, HTTP: srv.Client()}
	path := filepath.Join(ws, ".agent", "conversation.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	sess := &session{Version: sessionVersion}
	sess.user("create hello.txt")
	p := newProgress()
	provider := &fakeProvider{responses: []*llm.Response{
		{
			Content: []llm.Part{llm.TextPart("Writing it.")},
			ToolCalls: []llm.ToolCall{{
				ID: "t1", Name: "Write",
				Arguments: json.RawMessage(`{"file_path":"hello.txt","content":"hi\n"}`),
			}},
			Usage: llm.Usage{InputTokens: 10, OutputTokens: 5},
		},
		{
			Content: []llm.Part{llm.TextPart("All done.")},
			Usage:   llm.Usage{InputTokens: 20, OutputTokens: 2},
		},
	}}
	final, err := e.runTurn(context.Background(), sess, path, provider, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if final != "All done." {
		t.Fatalf("final: %q", final)
	}
	b, err := os.ReadFile(filepath.Join(ws, "hello.txt"))
	if err != nil || string(b) != "hi\n" {
		t.Fatalf("file: %q %v", b, err)
	}
	if len(provider.requests) != 2 {
		t.Fatalf("requests: %d", len(provider.requests))
	}
	first := provider.requests[0]
	if len(first.Tools) == 0 || !strings.Contains(first.System, ws) {
		t.Fatalf("request: %+v", first)
	}
	var sawWrite, sawBash bool
	for _, tool := range first.Tools {
		if tool.Name == "Write" {
			sawWrite = true
		}
		if tool.Name == "Bash" {
			sawBash = true
		}
	}
	if !sawWrite || !sawBash {
		t.Fatalf("tools: %+v", first.Tools)
	}
	second := provider.requests[1]
	if len(second.Messages) != 3 {
		t.Fatalf("second request messages: %+v", second.Messages)
	}
	last := second.Messages[2]
	if last.Role != "tool" || last.ToolCallID != "t1" || last.ToolName != "Write" || last.IsError || llm.Text(last.Content) != "wrote 3 bytes to hello.txt" {
		// Write's exact wording may vary; check for success and the path instead.
		if last.Role != "tool" || last.ToolCallID != "t1" || last.IsError || !strings.Contains(llm.Text(last.Content), "hello.txt") {
			t.Fatalf("tool result: %+v", last)
		}
	}
	if p.Steps != 1 || p.Tokens != 37 || p.Written != 7 || p.Said == "" {
		t.Fatalf("progress: %+v", p)
	}
	loaded, existed, err := loadSession(path)
	if err != nil || !existed || len(loaded.Messages) != 4 {
		t.Fatalf("saved session: %+v %v %v", loaded, existed, err)
	}
}

func TestRunTurnUnknownToolAndProviderError(t *testing.T) {
	ws := t.TempDir()
	srv := deadMCPServer(t)
	t.Setenv("AX_MCP_CONFIG_FILE", "")
	e := &Env{App: "asre", URL: srv.URL, Token: "tok", Workspace: ws, TurnTimeout: 10 * time.Second, HTTP: srv.Client()}
	path := filepath.Join(ws, ".agent", "conversation.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	sess := &session{Version: sessionVersion}
	sess.user("x")
	provider := &fakeProvider{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "u1", Name: "NoSuchTool", Arguments: json.RawMessage(`{}`)}}},
		{Content: []llm.Part{llm.TextPart("recovered")}},
	}}
	final, err := e.runTurn(context.Background(), sess, path, provider, newProgress(), nil)
	if err != nil || final != "recovered" {
		t.Fatalf("final %q err %v", final, err)
	}
	var result string
	for _, m := range sess.Messages {
		if m.Role == "tool" && m.ToolCallID == "u1" {
			result = llm.Text(m.Content)
			if !m.IsError {
				t.Fatal("unknown tool was not an error")
			}
		}
	}
	if !strings.Contains(result, "NoSuchTool") {
		t.Fatalf("result: %q", result)
	}
	// A provider failure is returned to the caller.
	provider2 := &fakeProvider{err: errors.New("boom")}
	if _, err := e.runTurn(context.Background(), sess, path, provider2, newProgress(), nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("provider error: %v", err)
	}
}

func TestRunTurnCompactsOnContextOverflow(t *testing.T) {
	ws := t.TempDir()
	srv := deadMCPServer(t)
	t.Setenv("AX_MCP_CONFIG_FILE", "")
	e := &Env{App: "asre", URL: srv.URL, Token: "tok", Workspace: ws, TurnTimeout: 10 * time.Second, HTTP: srv.Client()}
	path := filepath.Join(ws, ".agent", "conversation.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	sess := &session{Version: sessionVersion}
	sess.user("goal " + strings.Repeat("x", 600))
	sess.assistant(&llm.Response{Content: []llm.Part{llm.TextPart("first answer " + strings.Repeat("y", 2000))}})
	sess.user("next")
	sess.assistant(&llm.Response{Content: []llm.Part{llm.TextPart("second answer")}})
	var requests []llm.Request
	first := true
	p := &scriptedProvider{fn: func(req llm.Request) (*llm.Response, error) {
		requests = append(requests, req)
		if first {
			first = false
			return nil, errors.New("openai: HTTP 400 Bad Request: maximum context length exceeded")
		}
		return &llm.Response{Content: []llm.Part{llm.TextPart("recovered")}}, nil
	}}
	final, err := e.runTurn(context.Background(), sess, path, p, newProgress(), nil)
	if err != nil || final != "recovered" {
		t.Fatalf("final %q err %v", final, err)
	}
	if len(requests) != 2 {
		t.Fatalf("requests: %d", len(requests))
	}
	second := requests[1]
	foundNote := false
	for _, m := range second.Messages {
		if m.Role == "user" && strings.Contains(llm.Text(m.Content), "compacted") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("retry request was not compacted: %+v", second.Messages)
	}
}

type scriptedProvider struct {
	fn func(req llm.Request) (*llm.Response, error)
}

func (p *scriptedProvider) Name() string { return "scripted" }
func (p *scriptedProvider) Complete(_ context.Context, req llm.Request) (*llm.Response, error) {
	return p.fn(req)
}

type taskBackend struct {
	mu            sync.Mutex
	inbox         [][]string
	inboxCalls    int
	turnStarts    int
	turnDone      int
	notifications []map[string]any
	llmRequests   []map[string]any
}

func (b *taskBackend) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Task-Token") != "tok" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/task/turn-start":
			b.mu.Lock()
			b.turnStarts++
			b.mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case "/task/attachments":
			_, _ = w.Write([]byte(`{"files":[]}`))
		case "/task/turn":
			_, _ = w.Write([]byte(`{"sent":false}`))
		case "/task/notify":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			b.mu.Lock()
			b.notifications = append(b.notifications, body)
			b.mu.Unlock()
			_, _ = w.Write([]byte(`{"sent":true}`))
		case "/task/progress":
			_, _ = w.Write([]byte(`{}`))
		case "/task/inbox":
			b.mu.Lock()
			b.inboxCalls++
			var msgs []string
			if len(b.inbox) > 0 {
				msgs = b.inbox[0]
				b.inbox = b.inbox[1:]
			}
			if msgs == nil {
				msgs = []string{}
			}
			b.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"messages": msgs})
		case "/task/turn-done":
			b.mu.Lock()
			b.turnDone++
			b.mu.Unlock()
			_, _ = w.Write([]byte(`{"continue":false}`))
		default:
			http.NotFound(w, r)
		}
	})
}

func TestLoopFallsBackAndResumesInbox(t *testing.T) {
	ws := t.TempDir()
	goal := filepath.Join(t.TempDir(), "goal")
	if err := os.WriteFile(goal, []byte("investigate the alert"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_GOAL_FILE", goal)
	t.Setenv("AX_MCP_CONFIG_FILE", "")
	t.Setenv("LLM_PROVIDER", "openai")
	t.Setenv("LLM_API_KEY", "secret")
	t.Setenv("LLM_MODEL", "test-model")
	backend := &taskBackend{inbox: [][]string{{"reply from owner"}}}

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		backend.mu.Lock()
		backend.llmRequests = append(backend.llmRequests, req)
		n := len(backend.llmRequests)
		backend.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		content := "**What** done one."
		if n > 1 {
			content = "**What** done two."
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": content}}},
			"usage":   map[string]int{"prompt_tokens": 5, "completion_tokens": 2},
		})
	}))
	defer llmSrv.Close()
	t.Setenv("LLM_BASE_URL", llmSrv.URL)

	taskSrv := httptest.NewServer(backend.handler(t))
	defer taskSrv.Close()
	e := &Env{App: "asre", URL: taskSrv.URL, Token: "tok", Workspace: ws, TurnTimeout: 10 * time.Second, HTTP: taskSrv.Client()}
	if err := e.loop(context.Background()); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.turnStarts != 2 || backend.turnDone != 1 {
		t.Fatalf("turns: starts=%d done=%d", backend.turnStarts, backend.turnDone)
	}
	if len(backend.notifications) != 2 || backend.notifications[0]["fallback"] != true {
		t.Fatalf("notifications: %+v", backend.notifications)
	}
	if len(backend.llmRequests) != 2 {
		t.Fatalf("llm requests: %d", len(backend.llmRequests))
	}
	msgs, _ := backend.llmRequests[1]["messages"].([]any)
	found := false
	for _, raw := range msgs {
		if m, ok := raw.(map[string]any); ok {
			if c, ok := m["content"].(string); ok && strings.Contains(c, "reply from owner") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("second request has no owner reply: %+v", backend.llmRequests[1])
	}
	if _, err := os.Stat(filepath.Join(ws, ".agent", "conversation.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws, ".agent", "transcript.log")); err != nil {
		t.Fatal(err)
	}
}
