// Package server is axh's HTTP API. It has three audiences:
//
//   - sandboxes, under /task/ and at /mcp (their tools over MCP),
//     authenticated by their task token;
//   - Alertmanager, at /alertmanager/<kind>;
//   - the owner's CLI, under /api/, authenticated by the admin token.
//
// It also serves its own binary at /bin/axh, which workspaces download to run
// `axh agent` inside the sandbox.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/dr00tb/axh/internal/alerts"
	"github.com/dr00tb/axh/internal/github"
	"github.com/dr00tb/axh/internal/harness"
	"github.com/dr00tb/axh/internal/kube"
)

type Server struct {
	H          *harness.Harness
	AdminToken string
	Version    string
	// AlertKind is the kind /alertmanager (without a kind) starts, for
	// Alertmanager configs written for the old receiver.
	AlertKind string
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, map[string]any{"version": s.Version, "workspaces": s.H.Workspaces()})
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, map[string]any{"workspaces": s.H.Workspaces(), "tasks": s.H.Tasks()})
	})
	mux.HandleFunc("GET /bin/axh", s.binary)
	mux.HandleFunc("POST /alertmanager", s.alertmanager)
	mux.HandleFunc("POST /alertmanager/{kind}", s.alertmanager)

	mux.HandleFunc("GET /api/tasks", s.admin(func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, s.H.Tasks())
	}))
	mux.HandleFunc("POST /api/tasks", s.admin(s.createTask))

	mux.Handle("/mcp", s.mcpHandler())
	mux.HandleFunc("POST /task/notify", s.task(s.notify(false)))
	mux.HandleFunc("POST /task/ask", s.task(s.notify(true)))
	mux.HandleFunc("POST /task/propose", s.task(s.propose))
	mux.HandleFunc("GET /task/inbox", s.task(func(w http.ResponseWriter, r *http.Request, name string) {
		reply(w, http.StatusOK, map[string]any{"messages": s.H.Inbox(name)})
	}))
	mux.HandleFunc("POST /task/turn-start", s.task(func(w http.ResponseWriter, r *http.Request, name string) {
		s.H.TurnStart(name)
		reply(w, http.StatusOK, map[string]any{})
	}))
	mux.HandleFunc("GET /task/turn", s.task(func(w http.ResponseWriter, r *http.Request, name string) {
		reply(w, http.StatusOK, map[string]any{"sent": s.H.TurnSent(name)})
	}))
	mux.HandleFunc("POST /task/turn-done", s.task(func(w http.ResponseWriter, r *http.Request, name string) {
		reply(w, http.StatusOK, map[string]any{"continue": s.H.TurnDone(name)})
	}))
	mux.HandleFunc("GET /task/repo", s.task(s.repo))
	mux.HandleFunc("POST /task/pull-request", s.task(s.pullRequest))
	return logRequests(mux)
}

func reply(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func fail(w http.ResponseWriter, err error) {
	var ue *harness.UserError
	var ge *github.Error
	switch {
	case errors.As(err, &ue):
		reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case errors.As(err, &ge) && ge.Status == http.StatusConflict:
		reply(w, http.StatusConflict, map[string]string{"error": err.Error()})
	default:
		slog.Error("request failed", "err", err)
		reply(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
	}
}

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(v); err != nil {
		return &harness.UserError{Msg: "invalid JSON body: " + err.Error()}
	}
	return nil
}

func (s *Server) admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if s.AdminToken == "" || subtle.ConstantTimeCompare([]byte(token), []byte(s.AdminToken)) != 1 {
			reply(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func (s *Server) task(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name, ok := s.H.TaskByToken(r.Header.Get("X-Task-Token"))
		if !ok {
			reply(w, http.StatusUnauthorized, map[string]string{"error": "unknown task token"})
			return
		}
		next(w, r, name)
	}
}

func (s *Server) binary(w http.ResponseWriter, r *http.Request) {
	exe, err := os.Executable()
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Axh-Version", s.Version)
	http.ServeFile(w, r, exe)
}

func (s *Server) alertmanager(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	if kind == "" {
		kind = s.AlertKind
	}
	var p alerts.Payload
	if err := decode(r, &p); err != nil {
		fail(w, err)
		return
	}
	// Alertmanager retries on failure; the harness deduplicates, so always accept
	alerts.Handle(context.WithoutCancel(r.Context()), s.H, kind, p)
	reply(w, http.StatusOK, map[string]any{})
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind  string `json:"kind"`
		Title string `json:"title"`
		Goal  string `json:"goal"`
		Repo  string `json:"repo"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Title == "" {
		req.Title = firstLine(req.Goal, 40)
	}
	name, err := s.H.Submit(r.Context(), harness.NewTask{Kind: req.Kind, Title: req.Title, Goal: req.Goal, Repo: req.Repo})
	if err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	reply(w, http.StatusCreated, map[string]string{"name": name})
}

func firstLine(s string, n int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func (s *Server) notify(ask bool) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, name string) {
		var req struct {
			Text string `json:"text"`
		}
		if err := decode(r, &req); err != nil {
			fail(w, err)
			return
		}
		if err := s.H.Notify(r.Context(), name, strings.TrimSpace(req.Text), ask); err != nil {
			fail(w, err)
			return
		}
		reply(w, http.StatusOK, map[string]bool{"sent": true})
	}
}

func (s *Server) propose(w http.ResponseWriter, r *http.Request, name string) {
	var req struct {
		kube.Action
		Text string `json:"text"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if err := s.H.Propose(r.Context(), name, req.Action, strings.TrimSpace(req.Text)); err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]bool{"sent": true})
}

func (s *Server) repo(w http.ResponseWriter, r *http.Request, name string) {
	if !s.H.RepoEnabled() {
		reply(w, http.StatusServiceUnavailable, map[string]string{"error": "repository access is not configured"})
		return
	}
	sha, body, err := s.H.RepoTarball(r.Context(), name)
	if err != nil {
		fail(w, err)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("X-Base-Sha", sha)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, body)
}

func (s *Server) pullRequest(w http.ResponseWriter, r *http.Request, name string) {
	if !s.H.RepoEnabled() {
		reply(w, http.StatusServiceUnavailable, map[string]string{"error": "repository access is not configured"})
		return
	}
	var pr github.PullRequest
	if err := decode(r, &pr); err != nil {
		fail(w, err)
		return
	}
	url, err := s.H.PullRequest(r.Context(), name, &pr)
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]string{"url": url})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}

// Flush passes through, so streamed responses (MCP over SSE) reach the client.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/healthz" {
			return
		}
		slog.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.code, "duration", time.Since(start).Round(time.Millisecond))
	})
}
