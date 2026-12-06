package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dr00tb/kubernetes-agents/internal/harness"
)

func TestFetch(t *testing.T) {
	long := strings.Repeat("é", page+10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			URL string `json:"url"`
		}
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v2/scrape" || json.Unmarshal(raw, &req) != nil {
			t.Errorf("unexpected %s %s", r.URL.Path, raw)
		}
		reply := map[string]any{"success": true, "data": map[string]any{"markdown": "", "metadata": map[string]any{}}}
		switch req.URL {
		case "https://example.com/a":
			reply["data"] = map[string]any{"markdown": "# Hello\n", "metadata": map[string]any{"title": "A", "statusCode": 200}}
		case "https://example.com/long":
			reply["data"] = map[string]any{"markdown": long, "metadata": map[string]any{}}
		case "https://example.com/gone":
			reply["data"] = map[string]any{"markdown": "", "metadata": map[string]any{"statusCode": 404}}
		case "https://example.com/bad":
			reply = map[string]any{"success": false, "error": "no such host"}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL + "/"}
	ctx := context.Background()

	if got, err := c.Fetch(ctx, " https://example.com/a ", 0); err != nil || got != "Title: A\n\n# Hello" {
		t.Fatalf("got %q %v", got, err)
	}
	got, err := c.Fetch(ctx, "https://example.com/long", 0)
	if err != nil || !strings.HasSuffix(got, "(50000 of 50010 characters; call again with start=50000 for more)") {
		t.Fatalf("got …%q %v", got[max(0, len(got)-80):], err)
	}
	if got, err := c.Fetch(ctx, "https://example.com/long", page); err != nil || got != strings.Repeat("é", 10) {
		t.Fatalf("got %q %v", got, err)
	}
	for address, want := range map[string]string{
		"https://example.com/gone":  "HTTP 404",
		"https://example.com/bad":   "no such host",
		"https://example.com/empty": "not reachable from here",
		"file:///etc/passwd":        "http or https",
		"example.com":               "http or https",
	} {
		_, err := c.Fetch(ctx, address, 0)
		var ue *harness.UserError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want a UserError with %q", address, err, want)
		}
	}
}
