package ard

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

	"github.com/dr00tb/kubernetes-agents/internal/axapi"
	"github.com/dr00tb/kubernetes-agents/internal/config"
	"github.com/dr00tb/kubernetes-agents/internal/github"
	"github.com/dr00tb/kubernetes-agents/internal/harness"
	"github.com/dr00tb/kubernetes-agents/internal/kube"
	"github.com/dr00tb/kubernetes-agents/internal/signal"
	"github.com/dr00tb/kubernetes-agents/internal/store"
)

// fakeAX reports every task it was asked to create as running.
type fakeAX struct {
	mu    sync.Mutex
	tasks map[string]bool
}

func (*fakeAX) ApplyGateway(context.Context, []byte) error   { return nil }
func (*fakeAX) ApplyWorkspace(context.Context, []byte) error { return nil }
func (f *fakeAX) CreateTask(_ context.Context, s axapi.TaskSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tasks[s.Name] = true
	return nil
}
func (*fakeAX) ResumeTask(context.Context, string) error  { return nil }
func (*fakeAX) SuspendTask(context.Context, string) error { return nil }
func (f *fakeAX) DeleteTask(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.tasks, name)
	return nil
}
func (f *fakeAX) Tasks(context.Context) ([]axapi.TaskInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []axapi.TaskInfo
	for name := range f.tasks {
		out = append(out, axapi.TaskInfo{Name: name, State: axapi.StateRunning})
	}
	return out, nil
}
func (*fakeAX) Workspaces(context.Context) ([]string, error)  { return nil, nil }
func (*fakeAX) DeleteWorkspace(context.Context, string) error { return nil }

// calls records the requests a fake server got, as "METHOD path".
type calls struct {
	mu   sync.Mutex
	list []string
}

func (c *calls) add(s string) { c.mu.Lock(); c.list = append(c.list, s); c.mu.Unlock() }

func (c *calls) has(prefix string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.list {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func (c *calls) Send(_ context.Context, text string) (int64, error) {
	c.add(text)
	return time.Now().UnixNano(), nil
}

func (c *calls) fake(t *testing.T, body string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.add(r.Method + " " + r.URL.Path + " " + string(b))
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// repo stands in for opening the pull request.
type repo struct{}

func (repo) Enabled() bool { return true }
func (repo) Tarball(context.Context, string, string) (string, io.ReadCloser, error) {
	return "", nil, nil
}
func (repo) Open(_ context.Context, _ string, _ *github.PullRequest, branch, _ string) (string, error) {
	return "https://github.com/o/ard/pull/7", nil
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 300 {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("never happened: %s", what)
}

func TestIdea(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(dir, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{"developer", "reviewer"} {
		write(role+"/agent.yaml", "gateway: g\ncommand: [x]\nrepos: [o/ard]\nbranchPrefix: idea/\nmaxPRCalls: 50\n")
		write(role+"/workspace.yaml", "metadata:\n  name: WORKSPACE_NAME\n")
	}
	write("ard.yaml", "host: NAMESPACE.example.com\nmaxRounds: 2\nserviceAccounts:\n  developer: agent\n  reviewer: viewer\n")
	write("namespace.yaml", "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: NAMESPACE\n---\napiVersion: gateway.networking.k8s.io/v1\nkind: HTTPRoute\nmetadata:\n  name: web\nspec:\n  hostnames: [HOST]\n")
	write("token", "tok")

	cfg := &config.Config{
		App: "ard", ConfigDir: dir, DBPath: filepath.Join(dir, "state", "ard.db"), SelfURL: "http://ard:8080",
		MaxRunning: 2, MaxTasksPerHour: 6, MaxMessageChars: 450, OwnerName: "Adam",
		DoneTTL: time.Hour, AwaitingTTL: time.Hour, Reinvestigate: time.Hour, RunTimeout: time.Hour,
	}
	_ = os.MkdirAll(filepath.Dir(cfg.DBPath), 0o755)
	agents, err := harness.LoadAgents(dir)
	if err != nil {
		t.Fatal(err)
	}
	kubeCalls, ghCalls, sent := &calls{}, &calls{}, &calls{}
	kubeSrv := kubeCalls.fake(t, `{}`)
	ghSrv := ghCalls.fake(t, `{"head":{"ref":"idea/x"}}`)
	app, err := New(cfg, agents, kube.NewClient(kubeSrv.URL, "ard", filepath.Join(dir, "token"), kubeSrv.Client()),
		&github.Client{API: ghSrv.URL, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	h, err := harness.New(cfg, &fakeAX{tasks: map[string]bool{}}, st, sent, repo{}, agents, app.Options())
	if err != nil {
		t.Fatal(err)
	}
	app.Bind(h)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()
	// the worker must be gone before the database is
	defer func() { stop(); <-done; st.Close() }()

	// anything else is a reply to a task, not an idea
	h.OnMessage(ctx, signal.Message{Text: "ideas are cheap"})
	if len(h.Tasks()) != 0 {
		t.Fatal("a message that is not an idea started one")
	}
	h.OnMessage(ctx, signal.Message{Text: "Idea: a Todo app\nwith tags"})
	tasks := h.Tasks()
	if len(tasks) != 1 || !strings.HasPrefix(tasks[0].Name, "a-todo-app-") {
		t.Fatalf("tasks: %+v", tasks)
	}
	lead := tasks[0].Name
	ns := "ard-" + lead
	l, _ := h.Task(lead)
	if l.Role != "developer" || l.Vars["host"] != ns+".example.com" || l.PRPaths[0] != lead+"/" ||
		!strings.Contains(l.Goal, "a Todo app\nwith tags") || !strings.Contains(l.Goal, "Namespace: "+ns) {
		t.Fatalf("lead: %+v", l)
	}
	if !sent.has("🤖 **a Todo app**\n\n**Started** as `" + lead + "`. It will be at https://" + ns + ".example.com") {
		t.Fatalf("sent: %q", sent.list)
	}
	eventually(t, "the namespace is created", func() bool {
		return kubeCalls.has("PATCH /api/v1/namespaces/"+ns+" ") &&
			kubeCalls.has("PATCH /apis/gateway.networking.k8s.io/v1/namespaces/"+ns+"/httproutes/web ")
	})
	eventually(t, "the lead runs", func() bool { t, _ := h.Task(lead); return t.State == harness.Running })

	call := func(task, tool, params string) (string, error) {
		return h.CallTool(ctx, task, tool, []byte(params))
	}
	if _, err := call(lead, "request_review", `{"summary":"done"}`); err == nil {
		t.Fatal("a review was requested with no pull request")
	}
	content := "x"
	if _, err := h.PullRequest(ctx, lead, &github.PullRequest{Title: "feat: todo", BaseSHA: strings.Repeat("a", 40),
		Files: map[string]*string{"elsewhere/main.go": &content}}); err == nil {
		t.Fatal("a pull request outside the idea's directory was accepted")
	}
	if _, err := h.PullRequest(ctx, lead, &github.PullRequest{Title: "feat: todo", BaseSHA: strings.Repeat("a", 40),
		Files: map[string]*string{lead + "/main.go": &content}}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(lead, "request_review", `{"summary":"It is deployed; open the address."}`); err != nil {
		t.Fatal(err)
	}
	reviewer := lead + "-reviewer"
	r, ok := h.Task(reviewer)
	if !ok || r.Role != "reviewer" || r.Group != lead || r.Ref != "idea/"+lead ||
		!strings.Contains(r.Goal, "a Todo app") || !strings.Contains(r.Goal, "review 1 of 2 of https://github.com/o/ard/pull/7") {
		t.Fatalf("reviewer: %+v", r)
	}
	if _, err := call(lead, "review", `{"approve":true,"comments":"lgtm"}`); err == nil {
		t.Fatal("the developer reviewed its own work")
	}

	// there is no second account, so the review is a comment
	if _, err := call(reviewer, "review", `{"approve":false,"comments":"The form loses its input."}`); err != nil {
		t.Fatal(err)
	}
	if !ghCalls.has(`POST /repos/o/ard/pulls/7/reviews {"body":"**Changes requested**\n\nThe form loses its input.","event":"COMMENT"}`) {
		t.Fatalf("github: %q", ghCalls.list)
	}
	if msgs := h.Inbox(lead); len(msgs) != 1 || !strings.Contains(msgs[0], "requests changes") || !strings.Contains(msgs[0], "request a review again") {
		t.Fatalf("lead's inbox: %q", msgs)
	}

	// the second review is the last one; approving merges
	if _, err := call(lead, "request_review", `{"summary":"Fixed."}`); err != nil {
		t.Fatal(err)
	}
	if msgs := h.Inbox(reviewer); len(msgs) != 1 || !strings.Contains(msgs[0], "review 2 of 2") {
		t.Fatalf("reviewer's inbox: %q", msgs)
	}
	if _, err := call(lead, "request_review", `{"summary":"Again."}`); err == nil {
		t.Fatal("a third review was accepted")
	}
	if _, err := call(reviewer, "review", `{"approve":true,"comments":"Works."}`); err != nil {
		t.Fatal(err)
	}
	if !ghCalls.has("PUT /repos/o/ard/pulls/7/merge") || !ghCalls.has("DELETE /repos/o/ard/git/refs/heads/idea/x") {
		t.Fatalf("github: %q", ghCalls.list)
	}
	if msgs := h.Inbox(lead); len(msgs) != 1 || !strings.Contains(msgs[0], "approved") || !strings.Contains(msgs[0], "Tell Adam") {
		t.Fatalf("lead's inbox: %q", msgs)
	}

	// both agents reach the idea's address through ard, and only that address
	app.siteTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		_, _ = io.WriteString(rec, r.URL.Scheme+"://"+r.Host+r.URL.Path+"?"+r.URL.RawQuery)
		return rec.Result(), nil
	})
	mux := http.NewServeMux()
	mux.HandleFunc("/site/{token}/{rest...}", app.site)
	for _, task := range []string{lead, reviewer} {
		tk, _ := h.Task(task)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/site/"+tk.Token+"/api/todos?done=1", nil))
		if got, want := rec.Body.String(), "https://"+ns+".example.com/api/todos?done=1"; got != want {
			t.Fatalf("%s got %q, want %q", task, got, want)
		}
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/site/nope/", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("an unknown token got %d", rec.Code)
	}

	// dropping the idea deletes what was built
	if err := h.Cancel(lead); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the namespace is deleted", func() bool { return kubeCalls.has("DELETE /api/v1/namespaces/" + ns + " ") })
	eventually(t, "both tasks are gone", func() bool { return len(h.Tasks()) == 0 })
}
