package github

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestOpenUsesDefaultBranch runs Open against a repository whose default
// branch is not main.
func TestOpenUsesDefaultBranch(t *testing.T) {
	base := strings.Repeat("a", 40)
	var created map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := func(v string) { _, _ = io.WriteString(w, v) }
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/o/r":
			reply(`{"default_branch":"trunk"}`)
		case "GET /repos/o/r/git/ref/heads/trunk":
			reply(`{"object":{"sha":"` + base + `"}}`)
		case "GET /repos/o/r/git/commits/" + base:
			reply(`{"tree":{"sha":"t1"}}`)
		case "GET /repos/o/r/git/trees/t1":
			reply(`{"tree":[{"path":"apps/x.yaml","mode":"100644","type":"blob"}]}`)
		case "POST /repos/o/r/git/trees", "POST /repos/o/r/git/commits":
			reply(`{"sha":"n1"}`)
		case "POST /repos/o/r/git/refs":
			reply(`{}`)
		case "GET /repos/o/r/pulls":
			reply(`[]`)
		case "POST /repos/o/r/pulls":
			_ = json.NewDecoder(r.Body).Decode(&created)
			reply(`{"html_url":"https://example.test/o/r/pull/1"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := &Client{API: srv.URL, Token: "x"}
	content := "a: 1\n"
	url, err := c.Open(context.Background(), "o/r", &PullRequest{Title: "t", BaseSHA: base, Files: map[string]*string{"apps/x.yaml": &content}}, "oncall/task", "footer")
	if err != nil || url != "https://example.test/o/r/pull/1" {
		t.Fatalf("%q %v", url, err)
	}
	if created["base"] != "trunk" || created["head"] != "oncall/task" {
		t.Fatalf("pull request: %v", created)
	}
}
