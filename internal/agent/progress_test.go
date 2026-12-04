package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestFollow(t *testing.T) {
	var mu sync.Mutex
	var got progress
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/task/progress" || r.Header.Get("X-Task-Token") != "tok" {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	e := &Env{App: "asre", URL: srv.URL, Token: "tok", HTTP: srv.Client()}
	bash := `{"type":"assistant","message":{"id":"m%s","content":[{"type":"tool_use","name":"Bash","input":{"command":"kubectl get pods","description":"List the pods"}}],"usage":{"input_tokens":2,"cache_read_input_tokens":100,"cache_creation_input_tokens":10,"output_tokens":8}}}`
	stream := strings.Join([]string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"Checking the\n pods first."}],"usage":{"input_tokens":2,"cache_read_input_tokens":100,"cache_creation_input_tokens":10,"output_tokens":8}}}`,
		strings.Replace(bash, "%s", "1", 1), // the same message's second part: its usage counts once
		strings.Replace(bash, "%s", "2", 1),
		strings.Replace(bash, "%s", "3", 1),
		`{"type":"assistant","message":{"id":"m4","content":[{"type":"tool_use","name":"mcp__asre__web_fetch","input":{"url":"https://example.com/a"}}]}}`,
		`not json`,
		`{"type":"result","result":"All done."}`,
	}, "\n")
	var log strings.Builder
	if final := e.follow(strings.NewReader(stream), &log); final != "All done." {
		t.Fatalf("final: %q", final)
	}
	if log.String() != stream {
		t.Fatal("the log is not the stream")
	}
	mu.Lock()
	defer mu.Unlock()
	if got.Steps != 4 || got.Last != "web_fetch: https://example.com/a" || got.Said != "Checking the pods first." || got.Tokens != 360 || got.Written != 24 || got.Repeats != 1 {
		t.Fatalf("got %+v", &got)
	}
	// the same call three times in a row
	p := &progress{}
	for _, id := range []string{"1", "2", "3"} {
		p.add([]byte(strings.Replace(bash, "%s", id, 1)))
	}
	if p.Repeats != 3 || p.Last != "Bash: List the pods" {
		t.Fatalf("got %+v", p)
	}
}
