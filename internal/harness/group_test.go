package harness

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// A task that helps another is cancelled with it, and cancelling the helper
// cancels both.
func TestGroup(t *testing.T) {
	e := newEnv(t)
	var (
		mu      sync.Mutex
		deleted []string
	)
	// tasks are deleted side by side
	e.h.opts.Deleted = func(_ context.Context, t Task) { mu.Lock(); deleted = append(deleted, t.Name); mu.Unlock() }
	lead := submit(t, e.h, "")
	helper, err := e.h.Submit(ctx, NewTask{Name: lead + "-review", Title: "x", Goal: "review", Group: lead})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.h.Cancel(helper); err != nil {
		t.Fatal(err)
	}
	if l, h := e.state(lead), e.state(helper); !l.WantDelete || !h.WantDelete {
		t.Fatalf("lead %+v helper %+v", l, h)
	}
	_ = e.h.step(ctx)
	if _, ok := e.h.Task(lead); ok {
		t.Fatal("the lead is still there")
	}
	if len(deleted) != 2 {
		t.Fatalf("Deleted was called for %q", deleted)
	}
}

// Tell queues a message for another task and resumes it.
func TestTell(t *testing.T) {
	e := newEnv(t)
	a := submit(t, e.h, "")
	_ = e.h.step(ctx)
	e.h.TurnDone(a)
	_ = e.h.step(ctx)
	if got := e.state(a).State; got != Done {
		t.Fatalf("state %s", got)
	}
	if err := e.h.Tell(a, "The reviewer requests changes."); err != nil {
		t.Fatal(err)
	}
	_ = e.h.step(ctx)
	if got := e.state(a).State; got != Running {
		t.Fatalf("state after Tell: %s", got)
	}
	if msgs := e.h.Inbox(a); len(msgs) != 1 || msgs[0] != "The reviewer requests changes." {
		t.Fatalf("inbox %q", msgs)
	}
	if err := e.h.Tell("nope", "x"); err == nil {
		t.Fatal("told a task that does not exist")
	}
}

type echoIn struct {
	Text string `json:"text"`
}

func TestTools(t *testing.T) {
	e := newEnv(t)
	echo := NewTool("echo", "Echo.", func(_ context.Context, t Task, p echoIn) (string, error) {
		return t.Name + ": " + p.Text, nil
	})
	e.h.tools["echo"] = echo.Ending()
	e.h.tools["other"] = echo.For("reviewer")
	a := submit(t, e.h, "")
	if tools := e.h.Tools(a); len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("tools: %+v", tools)
	}
	got, err := e.h.CallTool(ctx, a, "echo", []byte(`{"text":"hi"}`))
	if err != nil || got != a+": hi" {
		t.Fatalf("%q %v", got, err)
	}
	// the call was what the turn was for: no fallback message to the owner
	if !e.h.TurnSent(a) {
		t.Fatal("a tool that ends the turn did not mark it")
	}
	if _, err := e.h.CallTool(ctx, a, "other", []byte(`{}`)); err == nil {
		t.Fatal("called a tool of another role")
	}
}

func TestLoadAgents(t *testing.T) {
	dir := t.TempDir()
	for _, role := range []string{"developer", "reviewer", "..data"} {
		sub := filepath.Join(dir, role)
		_ = os.MkdirAll(sub, 0o755)
		_ = os.WriteFile(filepath.Join(sub, "agent.yaml"), []byte("gateway: g\ncommand: [x]\ndoing: "+role+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(sub, "workspace.yaml"), []byte("metadata:\n  name: WORKSPACE_NAME\n# ARD_URL "+role+"\n"), 0o644)
	}
	agents, err := LoadAgents(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 2 || agents["developer"].Doing != "developer" || agents["reviewer"] == nil {
		t.Fatalf("agents: %v", agents)
	}
	cfg := *newEnv(t).cfg
	cfg.App = "ard"
	name, manifest := agents["developer"].workspace(&cfg)
	if !strings.HasPrefix(name, "ard-") || !strings.Contains(string(manifest), "http://asre:8080 developer") {
		t.Fatalf("%s: %s", name, manifest)
	}
}
