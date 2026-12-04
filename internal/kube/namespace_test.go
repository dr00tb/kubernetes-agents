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
)

func TestApply(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Content-Type")+" "+string(b))
		if r.URL.Query().Get("fieldManager") != "ard" {
			t.Errorf("query: %s", r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(token, []byte("tok"), 0o600)
	c := NewClient(srv.URL, "ard", token, srv.Client())
	manifest := `apiVersion: v1
kind: Namespace
metadata:
  name: ard-x
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: default-deny
  namespace: kube-system
spec:
  podSelector: {}
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: web
`
	if err := c.Apply(context.Background(), "ard", "ard-x", []byte(manifest)); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"PATCH /api/v1/namespaces/ard-x application/apply-patch+yaml",
		// wherever the manifest says an object goes, it goes to the idea's namespace
		"PATCH /apis/networking.k8s.io/v1/namespaces/ard-x/networkpolicies/default-deny application/apply-patch+yaml",
		"PATCH /apis/gateway.networking.k8s.io/v1/namespaces/ard-x/httproutes/web application/apply-patch+yaml",
	}
	if len(got) != len(want) {
		t.Fatalf("calls: %q", got)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("call %d: %s", i, got[i])
		}
	}
	if !strings.Contains(got[1], `"namespace":"ard-x"`) || strings.Contains(got[1], "kube-system") {
		t.Errorf("the object kept its own namespace: %s", got[1])
	}
	other := "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: kube-system\n"
	if err := c.Apply(context.Background(), "ard", "ard-x", []byte(other)); err == nil {
		t.Fatal("a manifest for another namespace was applied")
	}
}

func TestBuildStatusStuck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/jobs/"):
			_, _ = io.WriteString(w, `{"status":{}}`)
		case strings.HasSuffix(r.URL.Path, "/pods"):
			_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"p"},"status":{"containerStatuses":[{"state":{"waiting":{"reason":"ImagePullBackOff","message":"no such image"}}}]}}]}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(token, []byte("tok"), 0o600)
	done, ok, log, err := NewClient(srv.URL, "ard", token, srv.Client()).BuildStatus(context.Background(), "build-x")
	if err != nil || !done || ok || !strings.Contains(log, "ImagePullBackOff") || !strings.Contains(log, "no such image") {
		t.Fatalf("done=%v ok=%v log=%q err=%v", done, ok, log, err)
	}
}
