package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dr00tb/asre/internal/axapi"
	"github.com/dr00tb/asre/internal/config"
	"github.com/dr00tb/asre/internal/harness"
	"github.com/dr00tb/asre/internal/kube"
	"github.com/dr00tb/asre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type nopAX struct{}

func (nopAX) ApplyGateway(context.Context, []byte) error          { return nil }
func (nopAX) ApplyWorkspace(context.Context, []byte) error        { return nil }
func (nopAX) CreateTask(context.Context, axapi.TaskSpec) error    { return nil }
func (nopAX) ResumeTask(context.Context, string) error            { return nil }
func (nopAX) SuspendTask(context.Context, string) error           { return nil }
func (nopAX) DeleteTask(context.Context, string) error            { return nil }
func (nopAX) Tasks(context.Context) ([]axapi.TaskInfo, error)     { return nil, nil }
func (nopAX) Workspaces(context.Context) ([]string, error)        { return nil, nil }
func (nopAX) DeleteWorkspace(context.Context, string) error       { return nil }
func (nopActor) Run(context.Context, kube.Action) (string, error) { return "", nil }
func (s *sink) Send(_ context.Context, text string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, text)
	return int64(len(s.sent)), nil
}

type nopActor struct{}

type sink struct {
	mu   sync.Mutex
	sent []string
}

type headerTransport struct{ token string }

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Task-Token", h.token)
	return http.DefaultTransport.RoundTrip(r)
}

func TestMCPTools(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte("gateway: g\ncommand: [x]\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "workspace.yaml"), []byte("metadata:\n  name: WORKSPACE_NAME\n"), 0o644)
	agent, err := harness.LoadAgent(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &config.Config{MaxRunning: 1, MaxTasksPerHour: 6, MaxMessageChars: 450, Reinvestigate: time.Hour,
		DoneTTL: time.Hour, AwaitingTTL: time.Hour, RunTimeout: time.Hour, ProtectedNamespace: map[string]bool{"kube-system": true}}
	out := &sink{}
	h, err := harness.New(cfg, nopAX{}, st, out, nopActor{}, nil, agent)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	name, err := h.Submit(ctx, harness.NewTask{Title: "Demo", Goal: "g"})
	if err != nil {
		t.Fatal(err)
	}
	// the token is only in the task record; read it back through the store
	var token string
	_ = st.Tasks(func(data []byte) error {
		token = strings.Split(strings.Split(string(data), `"token":"`)[1], `"`)[0]
		return nil
	})

	srv := httptest.NewServer((&Server{H: h, Version: "test"}).Handler())
	defer srv.Close()

	// the task list is the owner's
	if resp, err := http.Get(srv.URL + "/status"); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/status without the admin token: %v %v", resp, err)
	}

	// a request without a valid token never reaches MCP
	resp, err := http.Post(srv.URL+"/mcp", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: HTTP %d", resp.StatusCode)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: headerTransport{token}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "ask,notify,propose_restart" && strings.Join(names, ",") != "notify,ask,propose_restart" {
		t.Fatalf("tools: %v", names)
	}

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "notify", Arguments: map[string]any{"text": "**What** hello"}})
	if err != nil || res.IsError {
		t.Fatalf("notify: %v %+v", err, res)
	}
	if !strings.Contains(out.sent[0], "**Demo**") || !strings.Contains(out.sent[0], "**What** hello") || !h.TurnSent(name) {
		t.Fatalf("sent: %q", out.sent)
	}

	// a rejected call is a tool error the agent can read and fix
	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "propose_restart", Arguments: map[string]any{
		"namespace": "kube-system", "kind": "deployment", "name": "coredns", "text": "**What** x"}})
	if err != nil || !res.IsError {
		t.Fatalf("protected namespace: %v %+v", err, res)
	}
	if text := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, "protected") {
		t.Fatalf("error text: %q", text)
	}
}
