package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

func TestProgress(t *testing.T) {
	p := newProgress()
	p.text("Checking the\n pods first.")
	p.usage(llm.Usage{InputTokens: 112, OutputTokens: 8})
	p.step("Bash", json.RawMessage(`{"command":"kubectl get pods","description":"List the pods"}`))
	p.step("mcp__asre__web_fetch", json.RawMessage(`{"url":"https://example.com/a"}`))
	if p.Steps != 2 || p.Last != "web_fetch: https://example.com/a" || p.Said != "Checking the pods first." ||
		p.Tokens != 120 || p.Written != 8 || p.Repeats != 1 {
		t.Fatalf("got %+v", p)
	}
	for range 2 {
		p.step("Bash", json.RawMessage(`{"command":"kubectl get pods","description":"List the pods"}`))
	}
	if p.Repeats != 2 || p.Steps != 4 {
		t.Fatalf("got %+v", p)
	}
	p.step("Bash", json.RawMessage(`{"command":"kubectl get pods","description":"List the pods"}`))
	if p.Repeats != 3 || p.Last != "Bash: List the pods" {
		t.Fatalf("got %+v", p)
	}
}

func TestReportProgress(t *testing.T) {
	type snapshot struct {
		Steps   int
		Last    string
		Said    string
		Tokens  int64
		Written int64
		Repeats int
		Idle    int
	}
	var mu sync.Mutex
	var got []snapshot
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/task/progress" || r.Header.Get("X-Task-Token") != "tok" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		var p snapshot
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Errorf("decode: %v", err)
		}
		mu.Lock()
		got = append(got, p)
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	e := &Env{App: "asre", URL: srv.URL, Token: "tok", HTTP: srv.Client()}
	p := newProgress()
	e.reportProgress(p, false)
	if len(got) != 0 {
		t.Fatalf("unchanged progress was reported: %+v", got)
	}
	p.step("Read", json.RawMessage(`{"file_path":"/workspace/repo/main.go"}`))
	e.reportProgress(p, false)
	e.reportProgress(p, false)
	if len(got) != 1 {
		t.Fatalf("reports: %d", len(got))
	}
	if got[0].Steps != 1 || got[0].Last != "Read: main.go" || got[0].Idle < 0 {
		t.Fatalf("got %+v", got[0])
	}
	e.reportProgress(p, true)
	if len(got) != 2 {
		t.Fatalf("forced report missing: %d", len(got))
	}
	// Idle grows between events.
	if got[1].Idle < got[0].Idle {
		t.Fatalf("idle went backwards: %+v", got)
	}
}
