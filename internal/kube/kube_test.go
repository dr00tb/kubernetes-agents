package kube

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRestart(t *testing.T) {
	strategy := "RollingUpdate"
	var patched string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/apis/apps/v1/namespaces/shop/statefulsets/db" {
			t.Errorf("%s %s (%s)", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"spec":{"updateStrategy":{"type":"`+strategy+`"}}}`)
		case http.MethodPatch:
			b, _ := io.ReadAll(r.Body)
			patched = r.Header.Get("Content-Type") + " " + string(b)
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected %s", r.Method)
		}
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(token, []byte("tok\n"), 0o600)
	c := &Client{API: srv.URL, http: srv.Client(), tokenFile: token, now: func() time.Time { return time.Unix(1796300000, 0) }}
	a := Restart{Kind: "StatefulSet", Namespace: "shop", Name: "db"}
	if err := a.validate(map[string]bool{"kube-system": true}); err != nil {
		t.Fatal(err)
	}
	if err := (&Restart{Kind: "deployment", Namespace: "kube-system", Name: "coredns"}).validate(map[string]bool{"kube-system": true}); err == nil {
		t.Fatal("a protected namespace was accepted")
	}

	got, err := c.restart(context.Background(), a)
	if err != nil || !strings.Contains(got, "rollout status statefulset/db") {
		t.Fatalf("%q %v", got, err)
	}
	want := `application/strategic-merge-patch+json {"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":"2026-12-03T12:13:20Z"}}}}}`
	if patched != want {
		t.Fatalf("patch:\n got %s\nwant %s", patched, want)
	}

	// OnDelete: stamping the template would restart nothing
	strategy, patched = "OnDelete", ""
	if _, err := c.restart(context.Background(), a); err == nil || patched != "" {
		t.Fatalf("OnDelete: err %v, patched %q", err, patched)
	}
}
