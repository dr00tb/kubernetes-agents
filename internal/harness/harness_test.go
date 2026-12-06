package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dr00tb/kubernetes-agents/internal/axapi"
	"github.com/dr00tb/kubernetes-agents/internal/config"
	"github.com/dr00tb/kubernetes-agents/internal/signal"
	"github.com/dr00tb/kubernetes-agents/internal/store"
)

type fakeAX struct {
	mu         sync.Mutex
	calls      []string
	created    []axapi.TaskSpec
	states     map[string]string
	deleted    map[string]bool
	workspaces []string
}

func (f *fakeAX) log(s string)                                       { f.mu.Lock(); f.calls = append(f.calls, s); f.mu.Unlock() }
func (f *fakeAX) ApplyGateway(ctx context.Context, m []byte) error   { f.log("gateway"); return nil }
func (f *fakeAX) ApplyWorkspace(ctx context.Context, m []byte) error { f.log("workspace"); return nil }
func (f *fakeAX) CreateTask(ctx context.Context, s axapi.TaskSpec) error {
	f.mu.Lock()
	f.created = append(f.created, s)
	f.mu.Unlock()
	f.log("create " + s.Name)
	return nil
}
func (f *fakeAX) ResumeTask(ctx context.Context, n string) error  { f.log("resume " + n); return nil }
func (f *fakeAX) SuspendTask(ctx context.Context, n string) error { f.log("suspend " + n); return nil }
func (f *fakeAX) DeleteTask(ctx context.Context, n string) error {
	f.mu.Lock()
	f.deleted[n] = true
	f.mu.Unlock()
	f.log("delete " + n)
	return nil
}
func (f *fakeAX) DeleteWorkspace(ctx context.Context, n string) error {
	f.log("delete workspace " + n)
	return nil
}
func (f *fakeAX) Workspaces(ctx context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.workspaces, nil
}

// Tasks reports every created task as running, unless states says otherwise.
func (f *fakeAX) Tasks(ctx context.Context) ([]axapi.TaskInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []axapi.TaskInfo
	seen := map[string]bool{}
	for _, s := range f.created {
		if seen[s.Name] || f.deleted[s.Name] {
			continue
		}
		seen[s.Name] = true
		st := axapi.StateRunning
		if v, ok := f.states[s.Name]; ok {
			st = v
		}
		out = append(out, axapi.TaskInfo{Name: s.Name, State: st, Labels: s.Labels})
	}
	return out, nil
}

type fakeSignal struct {
	mu   sync.Mutex
	sent []string
	ts   int64
	read []int64
}

func (f *fakeSignal) Read(ctx context.Context, timestamps []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.read = append(f.read, timestamps...)
	return nil
}

func (f *fakeSignal) Attachment(ctx context.Context, id string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("bytes of " + id)), nil
}

func (f *fakeSignal) receipts() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.read)
}

func (f *fakeSignal) Send(ctx context.Context, text string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, text)
	f.ts++
	return 1000 + f.ts, nil
}

func (f *fakeSignal) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		return ""
	}
	return f.sent[len(f.sent)-1]
}

type restart struct {
	Namespace string `json:"namespace"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
}

// fakeActor provides a restart action that records what it was asked to run.
type fakeActor struct{ ran []restart }

func (f *fakeActor) action() Action {
	return NewAction("restart", "Propose restarting a workload.",
		func(r *restart) (string, error) {
			r.Kind = strings.ToLower(r.Kind)
			if r.Namespace == "kube-system" {
				return "", errors.New("namespace kube-system is protected")
			}
			return fmt.Sprintf("restart %s `%s/%s`", r.Kind, r.Namespace, r.Name), nil
		},
		func(ctx context.Context, r restart) (string, error) {
			f.ran = append(f.ran, r)
			return "a rolling restart has started", nil
		})
}

type env struct {
	h     *Harness
	ax    *fakeAX
	sig   *fakeSignal
	actor *fakeActor
	db    string
	cfg   *config.Config
	agent *Agent
}

func testAgent(t *testing.T) *Agent {
	dir := t.TempDir()
	files := map[string]string{
		"agent.yaml":     "gateway: oncall-agent\nname: on-call agent\nbranchPrefix: oncall/\ncommand: [/workspace/bin/asre, agent, loop]\nrepos: [dr00tb/a, dr00tb/b]\nenv:\n  FOO: bar\n",
		"workspace.yaml": "metadata:\n  name: WORKSPACE_NAME\n# ASRE_URL/bin/asre?v=ASRE_VERSION\n",
		"gateway.yaml":   "metadata:\n  name: oncall-agent\n",
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a, err := LoadAgent(dir)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{
		ax: &fakeAX{states: map[string]string{}, deleted: map[string]bool{}}, sig: &fakeSignal{}, actor: &fakeActor{},
		db: filepath.Join(t.TempDir(), "asre.db"),
		cfg: &config.Config{
			App: "asre", SelfURL: "http://asre:8080", Version: "test", MaxRunning: 1, MaxTasksPerHour: 6,
			DoneTTL: 48 * time.Hour, AwaitingTTL: 168 * time.Hour, Reinvestigate: 168 * time.Hour,
			MaxMessageChars: 450, OwnerName: "Adam", RunTimeout: 45 * time.Minute,
			ProtectedNamespace: map[string]bool{"kube-system": true},
		},
		agent: testAgent(t),
	}
	e.reopen(t)
	return e
}

// reopen simulates a restart: a new harness on the same database.
func (e *env) reopen(t *testing.T) {
	t.Helper()
	st, err := store.Open(e.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h, err := New(e.cfg, e.ax, st, e.sig, nil, map[string]*Agent{"": e.agent}, Options{Actions: []Action{e.actor.action()}})
	if err != nil {
		t.Fatal(err)
	}
	// Run prepares the workspace in the background; tests step by hand
	if err := h.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	e.h = h
}

func (e *env) state(name string) Task {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return *e.h.tasks[name]
}

var ctx = context.Background()

func submit(t *testing.T, h *Harness, source string) string {
	t.Helper()
	name, err := h.Submit(ctx, NewTask{Title: "ShopWebUnavailable", Goal: "web is down", Source: source})
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func TestDedupAndResolveSurviveRestart(t *testing.T) {
	e := newEnv(t)
	name := submit(t, e.h, "alert-abc")
	if _, err := e.h.Submit(ctx, NewTask{Title: "x", Goal: "g", Source: "alert-abc"}); !errors.Is(err, ErrSkipped) {
		t.Fatalf("second submit for an active source: got %v, want ErrSkipped", err)
	}
	// finish the task, then restart: still within the reinvestigate window
	e.h.update(name, func(t *Task) { t.State = Done })
	e.reopen(t)
	if _, err := e.h.Submit(ctx, NewTask{Title: "x", Goal: "g", Source: "alert-abc"}); !errors.Is(err, ErrSkipped) {
		t.Fatalf("submit within the reinvestigate window after restart: got %v, want ErrSkipped", err)
	}
	// the alert resolves, the harness restarts, and the alert fires again:
	// it must be investigated (the receiver's 0.4.1 bug)
	e.h.SourceResolved(ctx, "alert-abc")
	e.reopen(t)
	if _, err := e.h.Submit(ctx, NewTask{Title: "x", Goal: "g", Source: "alert-abc"}); err != nil {
		t.Fatalf("submit after resolve and restart: %v", err)
	}
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t)
	e.cfg.MaxTasksPerHour = 2
	submit(t, e.h, "a")
	submit(t, e.h, "b")
	if _, err := e.h.Submit(ctx, NewTask{Title: "c", Goal: "g", Source: "c"}); !errors.Is(err, ErrSkipped) {
		t.Fatalf("got %v, want ErrSkipped", err)
	}
	e.h.now = func() time.Time { return time.Now().Add(61 * time.Minute) }
	if _, err := e.h.Submit(ctx, NewTask{Title: "c", Goal: "g", Source: "c"}); err != nil {
		t.Fatalf("after an hour: %v", err)
	}
}

func TestLifecycle(t *testing.T) {
	e := newEnv(t)
	a := submit(t, e.h, "a")
	b := submit(t, e.h, "b")
	if err := e.h.step(ctx); err != nil {
		t.Fatal(err)
	}
	// MaxRunning is 1: only the older task starts
	if got := e.state(a).State; got != Running {
		t.Fatalf("a: %s, want running", got)
	}
	if got := e.state(b).State; got != Pending {
		t.Fatalf("b: %s, want pending", got)
	}
	spec := e.ax.created[0]
	if spec.Env["FOO"] != "bar" || spec.Env["ASRE_TASK_TOKEN"] == "" || spec.Labels["asre-source"] != "a" || spec.Gateway != "oncall-agent" {
		t.Fatalf("task spec: %+v", spec)
	}
	if !strings.HasPrefix(spec.Workspace, "asre-") {
		t.Fatalf("workspace %q", spec.Workspace)
	}

	// the agent asks a question and ends its turn: suspended, awaiting a reply
	if err := e.h.Notify(ctx, a, "**What** x\n**Choose** 1) a 2) b", true); err != nil {
		t.Fatal(err)
	}
	if e.h.TurnDone(a) {
		t.Fatal("turn-done with an empty inbox should not continue")
	}
	if err := e.h.step(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.state(a); got.State != Awaiting || got.WantSuspend {
		t.Fatalf("a after turn-done: %+v", got)
	}
	// the slot is free, so b starts
	if got := e.state(b).State; got != Running {
		t.Fatalf("b: %s, want running", got)
	}

	// a reply (not quoting) goes to the task that asked; it resumes once a slot is free
	e.h.OnMessage(ctx, signal.Message{Text: "2"})
	if got := e.state(a).State; got != Resuming {
		t.Fatalf("a after reply: %s", got)
	}
	e.h.TurnDone(b)
	_ = e.h.step(ctx) // suspends b, frees the slot
	_ = e.h.step(ctx) // resumes a
	if got := e.state(a).State; got != Running {
		t.Fatalf("a: %s, want running", got)
	}
	if msgs := e.h.Inbox(a); len(msgs) != 1 || msgs[0] != "Reply from Adam on Signal: 2" {
		t.Fatalf("inbox: %q", msgs)
	}
}

func TestQuotedReplyAndApproval(t *testing.T) {
	e := newEnv(t)
	a := submit(t, e.h, "a")
	b := submit(t, e.h, "b")
	e.cfg.MaxRunning = 2
	_ = e.h.step(ctx)

	act := json.RawMessage(`{"kind": "Deployment", "namespace": "shop", "name": "api"}`)
	if err := e.h.Propose(ctx, a, "restart", act, "**What** api uses an old token"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.sig.last(), "**Proposed** restart deployment `shop/api`") {
		t.Fatalf("proposal message: %q", e.sig.last())
	}
	quoted := e.state(a).Sent[0]
	// b asked more recently, but the reply quotes a's message
	_ = e.h.Notify(ctx, b, "**Choose** 1) x", true)
	e.h.OnMessage(ctx, signal.Message{Text: "yes", Quoted: quoted})
	if len(e.actor.ran) != 1 || e.actor.ran[0] != (restart{Namespace: "shop", Kind: "deployment", Name: "api"}) {
		t.Fatalf("approved action not run: %+v", e.actor.ran)
	}
	inbox := e.h.Inbox(a)
	if len(inbox) != 1 || !strings.Contains(inbox[0], "Adam approved your proposal and it was carried out: restart deployment `shop/api`; a rolling restart has started") {
		t.Fatalf("inbox: %q", inbox)
	}

	// an approval with a condition attached is not an approval
	for _, text := range []string{"ok but wait until tonight", "go away", "yesterday", "yes and restart web too"} {
		_ = e.h.Propose(ctx, a, "restart", act, "**What** again")
		e.h.OnMessage(ctx, signal.Message{Text: text})
		if len(e.actor.ran) != 1 {
			t.Fatalf("%q was taken as an approval", text)
		}
		e.h.Inbox(a)
	}
	for i, text := range []string{"👍", "Yes, go ahead.", " ok do it!"} {
		_ = e.h.Propose(ctx, a, "restart", act, "**What** again")
		e.h.OnMessage(ctx, signal.Message{Text: text})
		if len(e.actor.ran) != 2+i {
			t.Fatalf("%q was not taken as an approval", text)
		}
		e.h.Inbox(a)
	}
	ran := len(e.actor.ran)

	// a refusal runs nothing
	_ = e.h.Propose(ctx, a, "restart", act, "**What** again")
	sent := e.state(a).Sent
	e.h.OnMessage(ctx, signal.Message{Text: "no, check the cache first", Quoted: sent[len(sent)-1]})
	if len(e.actor.ran) != ran {
		t.Fatal("a refused proposal was run")
	}
	if inbox := e.h.Inbox(a); !strings.Contains(inbox[0], "did not approve") {
		t.Fatalf("inbox: %q", inbox)
	}
}

func TestWaitsForWorkspace(t *testing.T) {
	e := newEnv(t)
	e.h.workspaces = nil
	a := submit(t, e.h, "a")
	if err := e.h.step(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.state(a).State; got != Pending {
		t.Fatalf("without a ready workspace: %s, want pending", got)
	}
	if err := e.h.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	_ = e.h.step(ctx)
	if got := e.state(a).State; got != Running {
		t.Fatalf("with a ready workspace: %s, want running", got)
	}
}

func TestBurstStartsTogether(t *testing.T) {
	e := newEnv(t)
	e.cfg.MaxRunning = 2
	a, b, c := submit(t, e.h, "a"), submit(t, e.h, "b"), submit(t, e.h, "c")
	_ = e.h.step(ctx)
	if e.state(a).State != Running || e.state(b).State != Running || e.state(c).State != Pending {
		t.Fatalf("states: %s %s %s", e.state(a).State, e.state(b).State, e.state(c).State)
	}
}

func TestCancel(t *testing.T) {
	e := newEnv(t)
	e.cfg.MaxRunning = 1
	a, b := submit(t, e.h, "a"), submit(t, e.h, "b")
	_ = e.h.step(ctx)
	// from the CLI: a running task and a queued one
	for _, name := range []string{a, b} {
		if err := e.h.Cancel(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.h.Cancel("nope"); !errors.Is(err, ErrNoTask) {
		t.Fatalf("unknown task: %v", err)
	}
	_ = e.h.step(ctx)
	if len(e.h.tasks) != 0 || !slices.Contains(e.ax.calls, "delete "+a) {
		t.Fatalf("tasks %v, calls %v", e.h.tasks, e.ax.calls)
	}
	// a cancelled alert is not picked up again while it keeps firing
	if _, err := e.h.Submit(ctx, NewTask{Title: "x", Goal: "g", Source: "a"}); !errors.Is(err, ErrSkipped) {
		t.Fatalf("resubmit after cancel: %v", err)
	}

	// on Signal: the only task there is needs no quote
	c := submit(t, e.h, "c")
	_ = e.h.step(ctx)
	e.h.OnMessage(ctx, signal.Message{Text: "Cancel"})
	if got := e.state(c); got.State != Done || !got.WantDelete {
		t.Fatalf("after cancel on Signal: %+v", got)
	}
	if !strings.Contains(e.sig.last(), "Cancelled.") {
		t.Fatalf("message: %q", e.sig.last())
	}
	_ = e.h.step(ctx)

	// with two tasks and none asking, it has to be quoted
	d, f := submit(t, e.h, "d"), submit(t, e.h, "f")
	e.cfg.MaxRunning = 2
	_ = e.h.step(ctx)
	e.h.OnMessage(ctx, signal.Message{Text: "cancel"})
	if !strings.Contains(e.sig.last(), "can't tell which task") || e.state(d).State != Running {
		t.Fatalf("ambiguous cancel: %q, %s", e.sig.last(), e.state(d).State)
	}
	_ = e.h.Notify(ctx, f, "**What** x", false)
	e.h.OnMessage(ctx, signal.Message{Text: "cancel", Quoted: e.state(f).Sent[0]})
	if e.state(f).State != Done || e.state(d).State != Running {
		t.Fatalf("quoted cancel: f %s, d %s", e.state(f).State, e.state(d).State)
	}
}

func TestStatus(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	e.h.now = func() time.Time { return now }
	e.h.OnMessage(ctx, signal.Message{Text: "status"})
	if e.sig.last() != "🤖 No active tasks." {
		t.Fatalf("no tasks: %q", e.sig.last())
	}
	a := submit(t, e.h, "a")
	_ = e.h.step(ctx)
	_ = e.h.Notify(ctx, a, "**Choose** 1) x", true)
	now = now.Add(12 * time.Minute)
	e.h.OnMessage(ctx, signal.Message{Text: "Status?"})
	want := "🤖 **Tasks**\n\n**ShopWebUnavailable** waiting for your reply, started 12m ago"
	if e.sig.last() != want {
		t.Fatalf("got %q\nwant %q", e.sig.last(), want)
	}
	// it was a command, not an answer to the task
	if got := e.state(a); !got.Asked || len(got.Inbox) != 0 {
		t.Fatalf("task after status: %+v", got)
	}
}

func TestDeafNotice(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	e.h.now = func() time.Time { return now }
	a := submit(t, e.h, "a")
	_ = e.h.step(ctx)
	e.h.SignalState(ctx, true) // first connection ever: nothing to compare with
	_ = e.h.Notify(ctx, a, "**Choose** 1) x", true)
	sent := len(e.sig.sent)

	// a quick reconnect is not worth a message
	e.h.SignalState(ctx, false)
	now = now.Add(10 * time.Second)
	e.h.SignalState(ctx, true)
	if len(e.sig.sent) != sent {
		t.Fatalf("message after a short gap: %q", e.sig.last())
	}

	// a crash: no disconnect is recorded, only the last heartbeat
	now = now.Add(20 * time.Second)
	_ = e.h.step(ctx)
	now = now.Add(5 * time.Minute)
	e.reopen(t)
	e.h.now = func() time.Time { return now }
	e.h.SignalState(ctx, true)
	if !strings.Contains(e.sig.last(), "could not hear Signal for the last 5m") {
		t.Fatalf("after a long gap: %q", e.sig.last())
	}

	// nobody is waiting for a reply: nothing to resend
	e.h.Inbox(a)
	e.h.update(a, func(t *Task) { t.Asked = false })
	sent = len(e.sig.sent)
	e.h.SignalState(ctx, false)
	now = now.Add(time.Hour)
	e.h.SignalState(ctx, true)
	if len(e.sig.sent) != sent {
		t.Fatalf("message with no task waiting: %q", e.sig.last())
	}
}

func TestProposeValidation(t *testing.T) {
	e := newEnv(t)
	a := submit(t, e.h, "a")
	var ue *UserError
	err := e.h.Propose(ctx, a, "restart", json.RawMessage(`{"kind": "deployment", "namespace": "kube-system", "name": "coredns"}`), "x")
	if !errors.As(err, &ue) {
		t.Fatalf("protected namespace: got %v", err)
	}
	if err := e.h.Propose(ctx, a, "reboot", json.RawMessage(`{}`), "x"); !errors.As(err, &ue) {
		t.Fatalf("unknown action: got %v", err)
	}
	if err := e.h.Notify(ctx, a, strings.Repeat("x", 451), false); !errors.As(err, &ue) {
		t.Fatalf("long message: got %v", err)
	}
}

func TestNoTaskWaiting(t *testing.T) {
	e := newEnv(t)
	e.h.OnMessage(ctx, signal.Message{Text: "hello"})
	if !strings.Contains(e.sig.last(), "No agent task is waiting") {
		t.Fatalf("got %q", e.sig.last())
	}
}

func TestResolvedWhileAwaiting(t *testing.T) {
	e := newEnv(t)
	a := submit(t, e.h, "a")
	_ = e.h.step(ctx)
	_ = e.h.Notify(ctx, a, "**Choose** 1) x", true)
	e.h.TurnDone(a)
	_ = e.h.step(ctx)
	e.h.SourceResolved(ctx, "a")
	if !strings.Contains(e.sig.last(), "**Resolved**") {
		t.Fatalf("got %q", e.sig.last())
	}
	_ = e.h.step(ctx)
	if _, ok := e.h.tasks[a]; ok {
		t.Fatal("task should be deleted")
	}
}

func TestSpaced(t *testing.T) {
	got := spaced("**What** a\n**Why** b\n\n\n**Fix** c")
	want := "**What** a\n\n**Why** b\n\n**Fix** c"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestWorkspaceName(t *testing.T) {
	k := testAgent(t)
	n1, m1 := k.workspace(&config.Config{App: "asre", SelfURL: "http://asre:8080", Version: "1"})
	n2, _ := k.workspace(&config.Config{App: "asre", SelfURL: "http://asre:8080", Version: "2"})
	if n1 == n2 {
		t.Fatal("a new version must give a new workspace")
	}
	if !strings.Contains(string(m1), "name: "+n1) || !strings.Contains(string(m1), "http://asre:8080/bin/asre?v=1") {
		t.Fatalf("manifest: %s", m1)
	}
}

func TestReconcileCrashed(t *testing.T) {
	e := newEnv(t)
	a := submit(t, e.h, "a")
	_ = e.h.step(ctx)
	e.ax.states[a] = axapi.StateCrashed
	_ = e.h.step(ctx)
	if got := e.state(a).State; got != Done {
		t.Fatalf("crashed task: %s, want done", got)
	}
	if !strings.Contains(e.sig.last(), "sandbox crashed") {
		t.Fatalf("message: %q", e.sig.last())
	}
}

func TestReconcileSuspendedGrace(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	e.h.now = func() time.Time { return now }
	a := submit(t, e.h, "a")
	_ = e.h.step(ctx)
	e.ax.states[a] = axapi.StateSuspended
	_ = e.h.step(ctx)
	now = now.Add(time.Minute)
	_ = e.h.step(ctx)
	if got := e.state(a).State; got != Running {
		t.Fatalf("within the grace period: %s, want running", got)
	}
	now = now.Add(2 * time.Minute)
	_ = e.h.step(ctx)
	if got := e.state(a).State; got != Done {
		t.Fatalf("after the grace period: %s, want done", got)
	}
}

func TestReconcileTimeout(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	e.h.now = func() time.Time { return now }
	a := submit(t, e.h, "a")
	_ = e.h.step(ctx)
	now = now.Add(46 * time.Minute)
	_ = e.h.step(ctx)
	if got := e.state(a); got.State != Done {
		t.Fatalf("idle task: %+v", got)
	}
	if !slices.Contains(e.ax.calls, "suspend "+a) {
		t.Fatalf("idle task not suspended: %v", e.ax.calls)
	}
}

type failingAX struct{ *fakeAX }

func (f failingAX) ResumeTask(ctx context.Context, n string) error { return errors.New("no capacity") }

func TestStartFailuresCloseTask(t *testing.T) {
	e := newEnv(t)
	e.h.ax = failingAX{e.ax}
	a := submit(t, e.h, "a")
	for range maxFailures {
		_ = e.h.step(ctx)
	}
	if got := e.state(a); got.State != Done || !got.NeverStarted {
		t.Fatalf("after %d failures: %+v", maxFailures, got)
	}
	if !strings.Contains(e.sig.last(), "could not be started") {
		t.Fatalf("message: %q", e.sig.last())
	}
}

func TestCleanup(t *testing.T) {
	e := newEnv(t)
	a := submit(t, e.h, "a")
	_ = e.h.step(ctx)
	current := e.state(a).Workspace
	e.ax.workspaces = []string{current, "asre-0123456789", "asre-other", "oncall-0123456789"}
	// an AX task asre created but no longer tracks, and one it never created
	e.ax.created = append(e.ax.created,
		axapi.TaskSpec{Name: "orphan", Labels: map[string]string{"asre-task": "true"}},
		axapi.TaskSpec{Name: "someone-elses"})
	e.h.lastCleanup = time.Time{}
	_ = e.h.step(ctx)
	calls := strings.Join(e.ax.calls, "\n")
	for _, want := range []string{"delete workspace asre-0123456789", "delete orphan"} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing %q in\n%s", want, calls)
		}
	}
	for _, not := range []string{"delete workspace " + current, "asre-other", "oncall-0123456789", "someone-elses", "delete " + a} {
		if strings.Contains(calls, not) {
			t.Errorf("unexpected %q in\n%s", not, calls)
		}
	}
}

func TestRepoFor(t *testing.T) {
	e := newEnv(t)
	if r, _ := e.h.repoFor("", ""); r != "dr00tb/a" {
		t.Fatalf("first repo: %q", r)
	}
	if r, err := e.h.repoFor("", "dr00tb/b"); err != nil || r != "dr00tb/b" {
		t.Fatalf("allowed repo: %q %v", r, err)
	}
	if _, err := e.h.repoFor("", "dr00tb/c"); err == nil {
		t.Fatal("accepted a repository the agent does not list")
	}
	e.agent.Repos = nil
	if r, err := e.h.repoFor("", ""); err != nil || r != "" {
		t.Fatalf("no repositories: %q %v", r, err)
	}
}

func TestTurnSent(t *testing.T) {
	e := newEnv(t)
	a := submit(t, e.h, "a")
	e.h.TurnStart(a)
	if e.h.TurnSent(a) {
		t.Fatal("sent before any message")
	}
	_ = e.h.Notify(ctx, a, "**What** x", false)
	if !e.h.TurnSent(a) {
		t.Fatal("not sent after notify")
	}
	e.h.TurnStart(a)
	if e.h.TurnSent(a) {
		t.Fatal("turn-start did not reset")
	}
}

// The owner sees a message as read once something acted on it: at once when
// asre answers it itself, and for one meant for an agent, when the agent
// picks it up.
func TestReadReceipts(t *testing.T) {
	e := newEnv(t)
	wait := func(want ...int64) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for !slices.Equal(e.sig.receipts(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("receipts: %v, want %v", e.sig.receipts(), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	e.h.OnMessage(ctx, signal.Message{Text: "status", Timestamp: 1})
	wait(1)

	name, err := e.h.Submit(ctx, NewTask{Title: "x", Goal: "g", Received: 2})
	if err != nil {
		t.Fatal(err)
	}
	_ = e.h.step(ctx)
	wait(1)
	e.h.TurnStart(name)
	wait(1, 2)

	if err := e.h.TaskSend(ctx, name, "found it"); err != nil {
		t.Fatal(err)
	}
	e.h.OnMessage(ctx, signal.Message{Text: "and another thing", Timestamp: 3, Quoted: e.state(name).Sent[0]})
	wait(1, 2)
	// a turn starting before the agent has fetched the reply does not claim it
	e.h.TurnStart(name)
	wait(1, 2)
	if got := e.h.Inbox(name); len(got) != 1 {
		t.Fatalf("inbox: %v", got)
	}
	wait(1, 2, 3)
}

// Attachments reach the agent as files: the goal or the reply names them,
// and the task can fetch exactly its own.
func TestAttachments(t *testing.T) {
	e := newEnv(t)
	name, err := e.h.Submit(ctx, NewTask{Title: "x", Goal: "build this", Attachments: []signal.Attachment{
		{ID: "abc.png", Type: "image/png", Size: 1500},
		{ID: "def.pdf", Name: "../My Spec (v2).pdf", Type: "application/pdf", Size: 20},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := e.state(name)
	want := "build this\n\nAttached, in /workspace/attachments (the Read tool opens images and PDFs):\n- 1-abc.png (image/png, 2 kB)\n- 2-My-Spec-v2-.pdf (application/pdf, 1 kB)\nIf one is not there, fetch it: curl -fsS --create-dirs -H \"X-Task-Token: $ASRE_TASK_TOKEN\" -o /workspace/attachments/NAME \"$ASRE_URL/task/attachments/NAME\""
	if got.Goal != want {
		t.Fatalf("goal:\n%q\nwant\n%q", got.Goal, want)
	}
	_ = e.h.step(ctx)
	if err := e.h.TaskSend(ctx, name, "which one?"); err != nil {
		t.Fatal(err)
	}
	e.h.OnMessage(ctx, signal.Message{Quoted: e.state(name).Sent[0], Attachments: []signal.Attachment{{ID: "ghi.jpg", Name: "abc.png", Type: "image/jpeg", Size: 1}}})
	inbox := e.h.Inbox(name)
	if len(inbox) != 1 || !strings.Contains(inbox[0], "(no text, only attachments)") || !strings.Contains(inbox[0], "- 3-abc.png (image/jpeg, 1 kB)") {
		t.Fatalf("inbox: %q", inbox)
	}
	if files := e.h.Files(name); len(files) != 3 {
		t.Fatalf("files: %+v", files)
	}
	body, f, err := e.h.OpenFile(ctx, name, "2-My-Spec-v2-.pdf")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(body)
	if string(raw) != "bytes of def.pdf" || f.Type != "application/pdf" {
		t.Fatalf("got %q %+v", raw, f)
	}
	other := submit(t, e.h, "other")
	if _, _, err := e.h.OpenFile(ctx, other, "1-abc.png"); err == nil {
		t.Fatal("a task opened another task's attachment")
	}
}

// A running turn tells the owner where it is now and then, warns once if the
// agent repeats itself, and shows in the status list.
func TestProgress(t *testing.T) {
	e := newEnv(t)
	e.cfg.ProgressEvery = 15 * time.Minute
	now := time.Now()
	e.h.now = func() time.Time { return now }
	name := submit(t, e.h, "a")
	_ = e.h.step(ctx)
	e.h.TurnStart(name)
	sent := func() int { e.sig.mu.Lock(); defer e.sig.mu.Unlock(); return len(e.sig.sent) }
	before := sent()

	now = now.Add(5 * time.Minute)
	e.h.Progress(ctx, name, Progress{Steps: 12, Last: "Bash: kubectl get pods", Said: "Checking the pods.", Tokens: 1_250_000, Written: 4200, Repeats: 2})
	if sent() != before {
		t.Fatalf("told the owner too early: %q", e.sig.last())
	}
	e.h.OnMessage(ctx, signal.Message{Text: "status"})
	want := "5m into this turn: 12 steps, 1.2M tokens (4k written).\nLatest, 0s ago: `Bash: kubectl get pods`\n“Checking the pods.”"
	if got := e.sig.last(); !strings.Contains(got, want) {
		t.Fatalf("status:\n%s\nwant it to contain\n%s", got, want)
	}

	now = now.Add(11 * time.Minute)
	e.h.Progress(ctx, name, Progress{Steps: 12, Last: "Bash: kubectl get pods", Idle: 600})
	if got := e.sig.last(); !strings.Contains(got, "**Progress** 16m into this turn: 12 steps") || !strings.Contains(got, "Latest, 10m ago") {
		t.Fatalf("progress: %s", got)
	}
	// reporting that nothing happened is not activity
	if idle := now.Sub(e.state(name).Updated); idle < 10*time.Minute {
		t.Fatalf("a report without new steps counted as activity: idle %s", idle)
	}
	if e.h.TurnSent(name) {
		t.Fatal("a progress message counted as the agent's own")
	}
	n := sent()
	e.h.Progress(ctx, name, Progress{Steps: 13})
	if sent() != n {
		t.Fatal("told the owner again right away")
	}

	e.h.Progress(ctx, name, Progress{Steps: 30, Last: "Bash: curl x", Repeats: 8})
	if got := e.sig.last(); !strings.Contains(got, "**Possibly stuck**") || !strings.Contains(got, "(8 times in a row)") {
		t.Fatalf("stuck: %s", got)
	}
	n = sent()
	e.h.Progress(ctx, name, Progress{Steps: 31, Last: "Bash: curl x", Repeats: 9})
	if sent() != n {
		t.Fatal("warned twice")
	}
	// quoting a progress message reaches the task
	e.h.OnMessage(ctx, signal.Message{Text: "try the other port", Quoted: e.state(name).Sent[len(e.state(name).Sent)-1]})
	if got := e.h.Inbox(name); len(got) != 1 {
		t.Fatalf("inbox: %v", got)
	}
}
