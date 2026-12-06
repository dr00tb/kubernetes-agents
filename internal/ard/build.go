package ard

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"

	"github.com/dr00tb/kubernetes-agents/internal/kube"
)

// maxContext is the largest build context an agent can send.
const maxContext = 256 << 20

// build is an image being built. The record is kept in memory only: after a
// restart the agent is told there is no such build and starts it again.
type build struct {
	task  string
	image string
	key   string // lets the build Job fetch the context
	file  string
}

var imageName = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,40}[a-z0-9])?$`)

func reply(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func fail(w http.ResponseWriter, code int, err error) {
	reply(w, code, map[string]string{"error": err.Error()})
}

// startBuild stores the build context an agent sent and starts a Job that
// builds it and pushes <registry>/<idea>/<image>:<build id>.
func (a *App) startBuild(w http.ResponseWriter, r *http.Request, name string) {
	t, _ := a.h.Task(name)
	if a.set.Build.Registry == "" || a.set.Build.Secret == "" {
		fail(w, http.StatusServiceUnavailable, errors.New("image builds are not configured"))
		return
	}
	if t.Role != a.set.Lead {
		fail(w, http.StatusForbidden, errors.New("only the developer builds images"))
		return
	}
	image := r.URL.Query().Get("image")
	if !imageName.MatchString(image) {
		fail(w, http.StatusBadRequest, errors.New("image must be a short lower-case name, e.g. web"))
		return
	}
	id := randHex(6)
	b := &build{task: name, key: randHex(16), file: filepath.Join(a.buildDir, id+".tgz"),
		image: fmt.Sprintf("%s/%s/%s:%s", a.set.Build.Registry, name, image, id)}
	f, err := os.OpenFile(b.file, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	n, err := io.Copy(f, io.LimitReader(r.Body, maxContext+1))
	f.Close()
	if err == nil && n > maxContext {
		err = fmt.Errorf("the build context is larger than %d MiB; build from a smaller directory", maxContext>>20)
	}
	if err != nil {
		os.Remove(b.file)
		fail(w, http.StatusBadRequest, err)
		return
	}
	err = a.kube.StartBuild(r.Context(), kube.Build{
		Name: "build-" + id, Image: b.image,
		ContextURL: fmt.Sprintf("%s/build/%s/context?key=%s", a.cfg.SelfURL, id, b.key),
		Builder:    a.set.Build.Builder, Secret: a.set.Build.Secret,
		Labels: map[string]string{"app": "ard-build", "ard-task": name},
	})
	if err != nil {
		os.Remove(b.file)
		slog.Error("starting build", "task", name, "err", err)
		fail(w, http.StatusBadGateway, err)
		return
	}
	a.mu.Lock()
	a.builds[id] = b
	a.mu.Unlock()
	slog.Info("build started", "task", name, "image", b.image)
	reply(w, http.StatusOK, map[string]string{"id": id, "image": b.image})
}

// buildStatus tells the agent whether its build has finished.
func (a *App) buildStatus(w http.ResponseWriter, r *http.Request, name string) {
	id := r.PathValue("id")
	a.mu.Lock()
	b := a.builds[id]
	a.mu.Unlock()
	if b == nil || b.task != name {
		fail(w, http.StatusNotFound, errors.New("there is no such build; start it again"))
		return
	}
	done, ok, log, err := a.kube.BuildStatus(r.Context(), "build-"+id)
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	// a build can take longer than the engine lets a turn sit idle
	a.h.SetVar(name, "build", id)
	if done {
		os.Remove(b.file)
		slog.Info("build finished", "task", name, "image", b.image, "ok", ok)
	}
	reply(w, http.StatusOK, map[string]any{"done": done, "ok": ok, "image": b.image, "log": log})
}

// buildContext serves a build's context to its Job, which has the key.
func (a *App) buildContext(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	b := a.builds[r.PathValue("id")]
	a.mu.Unlock()
	if b == nil || subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("key")), []byte(b.key)) != 1 {
		http.Error(w, "no such build", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	http.ServeFile(w, r, b.file)
}
