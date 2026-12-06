// Package server is the HTTP API of asre and ard. It has three audiences:
//
//   - Alertmanager, at /alertmanager;
//   - sandboxes, under /task/ and at /mcp (their tools over MCP),
//     authenticated by their task token;
//   - the owner's CLI, under /api/, authenticated by the admin token.
//
// It also serves its own binary at /bin/<app>, which workspaces download to
// run `<app> agent` inside the sandbox.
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

	"github.com/dr00tb/kubernetes-agents/internal/alerts"
	"github.com/dr00tb/kubernetes-agents/internal/github"
	"github.com/dr00tb/kubernetes-agents/internal/harness"
)

type Server struct {
	App        string // "asre" or "ard"
	H          *harness.Harness
	AdminToken string
	Version    string
	// Mount, if set, adds the application's own routes. Task wraps a handler
	// so that it only runs for a request carrying a task's token, and gets
	// that task's name.
	Mount func(mux *http.ServeMux, task func(func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, map[string]any{"version": s.Version, "workspace": s.H.Workspace()})
	})
	// behind the token: it shows what the agent told the owner, and sandboxes can reach this server
	mux.HandleFunc("GET /status", s.admin(func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, map[string]any{"workspace": s.H.Workspace(), "tasks": s.H.Tasks()})
	}))
	mux.HandleFunc("GET /bin/"+s.App, s.binary)
	mux.HandleFunc("POST /alertmanager", s.alertmanager)

	mux.HandleFunc("GET /api/tasks", s.admin(func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, s.H.Tasks())
	}))
	mux.HandleFunc("POST /api/tasks", s.admin(s.createTask))
	mux.HandleFunc("DELETE /api/tasks/{name}", s.admin(func(w http.ResponseWriter, r *http.Request) {
		if err := s.H.Cancel(r.PathValue("name")); err != nil {
			reply(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		reply(w, http.StatusOK, map[string]string{"name": r.PathValue("name")})
	}))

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
	mux.HandleFunc("POST /task/progress", s.task(func(w http.ResponseWriter, r *http.Request, name string) {
		var p harness.Progress
		if err := decode(r, &p); err != nil {
			fail(w, err)
			return
		}
		s.H.Progress(context.WithoutCancel(r.Context()), name, p)
		reply(w, http.StatusOK, map[string]any{})
	}))
	mux.HandleFunc("GET /task/attachments", s.task(func(w http.ResponseWriter, r *http.Request, name string) {
		reply(w, http.StatusOK, map[string]any{"files": s.H.Files(name)})
	}))
	mux.HandleFunc("GET /task/attachments/{file}", s.task(func(w http.ResponseWriter, r *http.Request, name string) {
		body, f, err := s.H.OpenFile(r.Context(), name, r.PathValue("file"))
		if err != nil {
			fail(w, err)
			return
		}
		defer body.Close()
		if f.Type != "" {
			w.Header().Set("Content-Type", f.Type)
		}
		_, _ = io.Copy(w, body)
	}))
	mux.HandleFunc("GET /task/repo", s.task(s.repo))
	mux.HandleFunc("POST /task/pull-request", s.task(s.pullRequest))
	mux.HandleFunc("POST /task/tool/{tool}", s.task(func(w http.ResponseWriter, r *http.Request, name string) {
		params, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			fail(w, &harness.UserError{Msg: err.Error()})
			return
		}
		result, err := s.H.CallTool(r.Context(), name, r.PathValue("tool"), params)
		if err != nil {
			fail(w, err)
			return
		}
		reply(w, http.StatusOK, map[string]string{"result": result})
	}))
	if s.Mount != nil {
		s.Mount(mux, s.task)
	}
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
	w.Header().Set("X-Version", s.Version)
	http.ServeFile(w, r, exe)
}

func (s *Server) alertmanager(w http.ResponseWriter, r *http.Request) {
	var p alerts.Payload
	if err := decode(r, &p); err != nil {
		fail(w, err)
		return
	}
	// Alertmanager retries on failure and the engine deduplicates, so always accept
	alerts.Handle(context.WithoutCancel(r.Context()), s.H, p)
	reply(w, http.StatusOK, map[string]any{})
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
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
	name, err := s.H.Submit(r.Context(), harness.NewTask{Title: req.Title, Goal: req.Goal, Repo: req.Repo})
	switch {
	case errors.Is(err, harness.ErrSkipped):
		reply(w, http.StatusTooManyRequests, map[string]string{"error": err.Error()})
		return
	case err != nil:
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
			// Fallback marks what the agent loop sends for an agent that sent
			// nothing: it is shortened to fit instead of refused.
			Fallback bool `json:"fallback"`
		}
		if err := decode(r, &req); err != nil {
			fail(w, err)
			return
		}
		var err error
		if req.Fallback && !ask {
			err = s.H.Report(r.Context(), name, req.Text)
		} else {
			err = s.H.Notify(r.Context(), name, req.Text, ask)
		}
		if err != nil {
			fail(w, err)
			return
		}
		reply(w, http.StatusOK, map[string]bool{"sent": true})
	}
}

func (s *Server) propose(w http.ResponseWriter, r *http.Request, name string) {
	// {"action": "restart", "text": "...", and the action's parameters}
	var req map[string]json.RawMessage
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	var action, text string
	_ = json.Unmarshal(req["action"], &action)
	_ = json.Unmarshal(req["text"], &text)
	delete(req, "action")
	delete(req, "text")
	params, _ := json.Marshal(req)
	if err := s.H.Propose(r.Context(), name, action, params, text); err != nil {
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
		path := r.URL.Path
		// these addresses carry the task's token
		for _, prefix := range []string{"/kube/", "/site/"} {
			if rest, ok := strings.CutPrefix(path, prefix); ok {
				_, rest, _ = strings.Cut(rest, "/")
				path = prefix + "…/" + rest
			}
		}
		slog.Info("http", "method", r.Method, "path", path, "status", rec.code, "duration", time.Since(start).Round(time.Millisecond))
	})
}
