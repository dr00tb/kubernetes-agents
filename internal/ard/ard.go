// Package ard is what makes the task engine "agentic R&D": the owner sends an
// idea, and agents build it and deploy a proof of concept.
//
// Every idea gets a Kubernetes namespace of its own, ard-<name>, created from
// a template when its task starts and deleted with the task. The agents work
// in it through a proxy that acts as a service account of that namespace, so
// what they can do there is what the template grants. Their code goes to one
// directory of a shared repository, as a pull request one agent writes and
// another reviews; an approved pull request is merged.
package ard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dr00tb/kubernetes-agents/internal/config"
	"github.com/dr00tb/kubernetes-agents/internal/github"
	"github.com/dr00tb/kubernetes-agents/internal/harness"
	"github.com/dr00tb/kubernetes-agents/internal/kube"
	"github.com/dr00tb/kubernetes-agents/internal/signal"
	"gopkg.in/yaml.v3"
)

// nsPrefix starts the name of every namespace ard creates or deletes. The
// cluster should hold ard's service account to it as well.
const nsPrefix = "ard-"

// Settings is ard.yaml in CONFIG_DIR. Next to it, namespace.yaml is the
// template of an idea's namespace: the Namespace itself and what goes in it,
// with the placeholders NAMESPACE, NAME (the idea's) and HOST.
type Settings struct {
	// Lead is the role of the agent an idea starts with and the owner talks
	// to. Default "developer".
	Lead string `yaml:"lead"`
	// Reviewer is the role of the agent that reviews the lead's pull
	// request. Default "reviewer".
	Reviewer string `yaml:"reviewer"`
	// Host is the hostname the proof of concept is served at, with the
	// placeholder NAMESPACE, e.g. NAMESPACE.example.com.
	Host string `yaml:"host"`
	// ServiceAccounts maps a role to the service account, created by
	// namespace.yaml, its agent acts as in the idea's namespace.
	ServiceAccounts map[string]string `yaml:"serviceAccounts"`
	// MaxRounds is how many reviews one pull request gets before the lead
	// has to wrap up. Default 5.
	MaxRounds int `yaml:"maxRounds"`
	Build     struct {
		// Registry prefixes the images agents build, e.g. registry.example.com/ard.
		Registry string `yaml:"registry"`
		// Builder is the rootless BuildKit image. Default moby/buildkit:rootless.
		Builder string `yaml:"builder"`
		// Secret is the dockerconfigjson Secret, in ard's own namespace,
		// with the credentials to push to Registry.
		Secret string `yaml:"secret"`
	} `yaml:"build"`
}

// App is ard on top of the engine. Make one with New, pass Options to
// harness.New, then Bind the engine.
type App struct {
	cfg       *config.Config
	set       Settings
	namespace string // the template
	agents    map[string]*harness.Agent
	kube      *kube.Client
	author    *github.Client
	reviewer  *github.Client // nil when there is no second account
	h         *harness.Harness
	buildDir  string
	// siteTransport carries requests to an idea's address; the default one outside tests.
	siteTransport http.RoundTripper

	mu      sync.Mutex
	builds  map[string]*build
	touched map[string]time.Time
}

// New reads ard.yaml and namespace.yaml from the configuration directory.
func New(cfg *config.Config, agents map[string]*harness.Agent, kc *kube.Client, author *github.Client) (*App, error) {
	a := &App{
		cfg: cfg, agents: agents, kube: kc, author: author,
		buildDir: filepath.Join(filepath.Dir(cfg.DBPath), "builds"),
		builds:   map[string]*build{}, touched: map[string]time.Time{},
	}
	data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, "ard.yaml"))
	if err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(data, &a.set); err != nil {
		return nil, fmt.Errorf("ard.yaml: %w", err)
	}
	s := &a.set
	if s.Lead == "" {
		s.Lead = "developer"
	}
	if s.Reviewer == "" {
		s.Reviewer = "reviewer"
	}
	if s.MaxRounds == 0 {
		s.MaxRounds = 5
	}
	if s.Build.Builder == "" {
		s.Build.Builder = "moby/buildkit:rootless"
	}
	for _, role := range []string{s.Lead, s.Reviewer} {
		if agents[role] == nil {
			return nil, fmt.Errorf("ard.yaml names the role %q, which has no agent in %s", role, cfg.ConfigDir)
		}
		if s.ServiceAccounts[role] == "" {
			return nil, fmt.Errorf("ard.yaml: serviceAccounts needs an entry for %q", role)
		}
	}
	if !strings.Contains(s.Host, "NAMESPACE") {
		return nil, errors.New("ard.yaml: host needs the placeholder NAMESPACE")
	}
	tmpl, err := os.ReadFile(filepath.Join(cfg.ConfigDir, "namespace.yaml"))
	if err != nil {
		return nil, err
	}
	a.namespace = string(tmpl)
	if cfg.GitHubReviewToken != "" {
		a.reviewer = &github.Client{API: cfg.GitHubAPI, Token: cfg.GitHubReviewToken}
	}
	// contexts of builds that a restart interrupted
	_ = os.RemoveAll(a.buildDir)
	return a, os.MkdirAll(a.buildDir, 0o700)
}

// Bind gives the app the engine its Options were passed to.
func (a *App) Bind(h *harness.Harness) { a.h = h }

// Options are ard's additions to the engine.
func (a *App) Options() harness.Options {
	return harness.Options{
		Submitting: a.submitting,
		Starting:   a.starting,
		Deleted:    a.deleted,
		Intake:     a.intake,
		Tools: []harness.Tool{
			harness.NewTool("request_review",
				"Hand your pull request to the reviewer. Call it once the proof of concept is deployed and its pull request is up to date, then end your turn; the review arrives as your next message.",
				a.requestReview).For(a.set.Lead).Ending(),
			harness.NewTool("review",
				"Give your verdict on the pull request. It is posted on the pull request and sent to the developer; an approval also merges it. Call it once per review, then end your turn.",
				a.review).For(a.set.Reviewer).Ending(),
		},
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func firstLine(s string, n int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// submitting turns an idea into the lead's task: it names the idea, and with
// it the namespace, the address and the directory of the repository.
func (a *App) submitting(n *harness.NewTask) error {
	if n.Title == "" {
		n.Title = firstLine(n.Goal, 40)
	}
	slug := harness.Slug(n.Title, 28)
	if slug == "" {
		slug = "idea"
	}
	n.Name = slug + "-" + randHex(2)
	n.Role = a.set.Lead
	ns := nsPrefix + n.Name
	host := strings.ReplaceAll(a.set.Host, "NAMESPACE", ns)
	n.Vars = map[string]string{"namespace": ns, "host": host}
	n.PRPaths = []string{n.Name + "/"}
	n.Goal = strings.TrimSpace(n.Goal) + "\n\n---\n" + a.facts(n.Name, ns, host)
	return nil
}

// facts is what an agent needs to know about an idea's place in the cluster
// and the repository. How to use them is in the agent's own instructions.
func (a *App) facts(name, ns, host string) string {
	return fmt.Sprintf("Name: %s\nNamespace: %s\nAddress: https://%s\nDirectory in the repository: %s/", name, ns, host, name)
}

// namespaceOf returns the namespace of the idea a task belongs to.
func (a *App) namespaceOf(t harness.Task) (string, harness.Task, error) {
	root := t
	if t.Group != "" {
		var ok bool
		if root, ok = a.h.Task(t.Group); !ok {
			return "", root, fmt.Errorf("the task %s helps, %s, is gone", t.Name, t.Group)
		}
	}
	ns := root.Vars["namespace"]
	// never act on a namespace that is not ard's, whatever the record says
	if !strings.HasPrefix(ns, nsPrefix) || len(ns) == len(nsPrefix) {
		return "", root, fmt.Errorf("task %s has no namespace", root.Name)
	}
	return ns, root, nil
}

// starting creates the idea's namespace before its lead's sandbox starts.
func (a *App) starting(ctx context.Context, t harness.Task) error {
	if t.Group != "" {
		return nil
	}
	ns, _, err := a.namespaceOf(t)
	if err != nil {
		return err
	}
	manifest := strings.NewReplacer("NAMESPACE", ns, "NAME", t.Name, "HOST", t.Vars["host"]).Replace(a.namespace)
	if err := a.kube.Apply(ctx, a.cfg.App, ns, []byte(manifest)); err != nil {
		return fmt.Errorf("creating namespace %s: %w", ns, err)
	}
	slog.Info("namespace is ready", "task", t.Name, "namespace", ns)
	return nil
}

// deleted removes the idea's namespace, and with it the proof of concept,
// once its lead's task is gone.
func (a *App) deleted(ctx context.Context, t harness.Task) {
	if t.Group != "" {
		return
	}
	ns := t.Vars["namespace"]
	if !strings.HasPrefix(ns, nsPrefix) || len(ns) == len(nsPrefix) {
		return
	}
	if err := a.kube.DeleteNamespace(ctx, ns); err != nil {
		slog.Error("deleting namespace", "task", t.Name, "namespace", ns, "err", err)
		return
	}
	slog.Info("deleted namespace", "task", t.Name, "namespace", ns)
}

var ideaWord = regexp.MustCompile(`(?is)^idea\b[:\s]*(.+)$`)

// intake starts an idea from a message that begins with "idea".
func (a *App) intake(ctx context.Context, msg signal.Message) bool {
	m := ideaWord.FindStringSubmatch(strings.TrimSpace(msg.Text))
	if m == nil {
		return false
	}
	name, err := a.h.Submit(ctx, harness.NewTask{Goal: m[1], Received: msg.Timestamp, Attachments: msg.Attachments})
	if err != nil {
		slog.Error("starting idea", "err", err)
		// the hourly limit has already told the owner
		if !errors.Is(err, harness.ErrSkipped) {
			_, _ = a.h.Say(ctx, "🤖 I could not start that: "+err.Error())
		}
		return true
	}
	t, _ := a.h.Task(name)
	if err := a.h.TaskSend(ctx, name, fmt.Sprintf("**Started** as `%s`. It will be at https://%s\nQuote this message to tell the agent more, or reply `cancel` to it to drop the idea and delete what was built.", name, t.Vars["host"])); err != nil {
		slog.Error("signal send failed", "task", name, "err", err)
	}
	return true
}

// ------------------------------------------------------------------ review

type reviewRequest struct {
	Summary string `json:"summary" jsonschema:"what you built, how it is deployed and how to try it, for the reviewer"`
}

// requestReview hands the lead's pull request to the reviewer, whose task is
// started on the first request and resumed on later ones.
func (a *App) requestReview(ctx context.Context, t harness.Task, p reviewRequest) (string, error) {
	if t.PR == "" {
		return "", &harness.UserError{Msg: "there is nothing to review yet: open the pull request first"}
	}
	if strings.TrimSpace(p.Summary) == "" {
		return "", &harness.UserError{Msg: "summary is required"}
	}
	rounds, _ := strconv.Atoi(t.Vars["rounds"])
	if rounds >= a.set.MaxRounds {
		return "", &harness.UserError{Msg: fmt.Sprintf("this pull request has had its %d reviews; tell the owner what is done and what is left instead", a.set.MaxRounds)}
	}
	a.h.SetVar(t.Name, "rounds", strconv.Itoa(rounds+1))
	name := t.Name + "-" + a.set.Reviewer
	text := fmt.Sprintf("The developer asks for review %d of %d of %s\n\n%s", rounds+1, a.set.MaxRounds, t.PR, p.Summary)
	if err := a.h.Tell(name, text); err == nil {
		return "The reviewer has it. End your turn; the review arrives as your next message.", nil
	}
	_, err := a.h.Submit(ctx, harness.NewTask{
		Name: name, Title: t.Title, Role: a.set.Reviewer, Group: t.Name, Repo: t.Repo,
		Ref:  a.agents[t.Role].BranchPrefix + t.Name,
		Goal: fmt.Sprintf("Review this proof of concept.\n\nThe idea, as the owner gave it to the developer:\n\n%s\n\n---\n%s", t.Goal, text),
	})
	if err != nil {
		return "", err
	}
	return "The reviewer has it. End your turn; the review arrives as your next message.", nil
}

type verdict struct {
	Approve  bool   `json:"approve" jsonschema:"true to approve and merge the pull request, false to request changes"`
	Comments string `json:"comments" jsonschema:"the review: what must change and why, or what you verified"`
}

// review posts the reviewer's verdict on the pull request and sends it to the
// lead; an approval merges the pull request.
func (a *App) review(ctx context.Context, t harness.Task, v verdict) (string, error) {
	if strings.TrimSpace(v.Comments) == "" {
		return "", &harness.UserError{Msg: "comments is required"}
	}
	lead, ok := a.h.Task(t.Group)
	if !ok || lead.PR == "" {
		return "", errors.New("the task under review is gone")
	}
	// GitHub does not let an account approve its own pull request
	gh, asComment := a.reviewer, false
	if gh == nil {
		gh, asComment = a.author, true
	}
	if err := gh.Review(ctx, lead.Repo, lead.PR, v.Approve, asComment, v.Comments); err != nil {
		return "", fmt.Errorf("posting the review: %w", err)
	}
	rounds, _ := strconv.Atoi(lead.Vars["rounds"])
	owner := a.cfg.OwnerName
	var note string
	switch {
	case v.Approve:
		if err := gh.Merge(ctx, lead.Repo, lead.PR); err != nil {
			slog.Error("merging", "task", lead.Name, "pr", lead.PR, "err", err)
			note = fmt.Sprintf("The reviewer approved %s, but merging it failed: %v. Tell %s that it is ready and that the pull request needs merging by hand.\n\nThe review:\n%s", lead.PR, err, owner, v.Comments)
		} else {
			note = fmt.Sprintf("The reviewer approved %s and it is merged. Tell %s that the proof of concept is ready, where it is and how to try it.\n\nThe review:\n%s", lead.PR, owner, v.Comments)
		}
		// a later change starts a new pull request, with its own reviews
		a.h.SetVar(lead.Name, "rounds", "0")
	case rounds >= a.set.MaxRounds:
		note = fmt.Sprintf("The reviewer requests changes to %s. This was the last review: fix what you can, update the pull request, then tell %s what works and what is left.\n\nThe review:\n%s", lead.PR, owner, v.Comments)
	default:
		note = fmt.Sprintf("The reviewer requests changes to %s. Make them, update the deployment and the pull request, then request a review again.\n\nThe review:\n%s", lead.PR, v.Comments)
	}
	if err := a.h.Tell(lead.Name, note); err != nil {
		return "", err
	}
	return "Posted, and the developer has it. End your turn.", nil
}

// ------------------------------------------------------------------ routes

// Mount adds ard's routes: the Kubernetes proxy, the idea's own address and
// image builds.
func (a *App) Mount(mux *http.ServeMux, task func(func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc) {
	mux.HandleFunc("/kube/{token}/{rest...}", a.proxy)
	mux.HandleFunc("/site/{token}/{rest...}", a.site)
	// what the agent's kubeconfig needs besides the proxy's address
	mux.HandleFunc("GET /task/kube", task(func(w http.ResponseWriter, r *http.Request, name string) {
		t, _ := a.h.Task(name)
		ns, _, err := a.namespaceOf(t)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"namespace": ns})
	}))
	mux.HandleFunc("POST /task/build", task(a.startBuild))
	mux.HandleFunc("GET /task/build/{id}", task(a.buildStatus))
	mux.HandleFunc("GET /build/{id}/context", a.buildContext)
}

// proxy is the Kubernetes API for a task's kubectl: the API server, as the
// service account its role has in the idea's namespace.
func (a *App) proxy(w http.ResponseWriter, r *http.Request) {
	name, ok := a.h.TaskByToken(r.PathValue("token"))
	if !ok {
		http.Error(w, "unknown task token", http.StatusUnauthorized)
		return
	}
	t, _ := a.h.Task(name)
	ns, _, err := a.namespaceOf(t)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	// kubectl at work is activity, which keeps a long turn from being stopped as idle
	a.mu.Lock()
	touch := time.Since(a.touched[name]) > time.Minute
	if touch {
		a.touched[name] = time.Now()
	}
	a.mu.Unlock()
	if touch {
		a.h.SetVar(name, "kubectl", time.Now().UTC().Format(time.RFC3339))
	}
	a.kube.Proxy(w, r, ns, a.set.ServiceAccounts[t.Role], "/"+r.PathValue("rest"))
}

// site is the idea's own address for its agents: /site/<token>/<path> is
// https://<host>/<path>. A sandbox's gateway lists the hosts it may reach and
// cannot name one per idea, and opening every host of the internal domain to
// an agent with internet access would be far too much.
func (a *App) site(w http.ResponseWriter, r *http.Request) {
	name, ok := a.h.TaskByToken(r.PathValue("token"))
	if !ok {
		http.Error(w, "unknown task token", http.StatusUnauthorized)
		return
	}
	t, _ := a.h.Task(name)
	_, root, err := a.namespaceOf(t)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	host := root.Vars["host"]
	(&httputil.ReverseProxy{
		Transport:     a.siteTransport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "https", host
			pr.Out.URL.Path, pr.Out.URL.RawPath = "/"+r.PathValue("rest"), ""
			pr.Out.Host = host
		},
	}).ServeHTTP(w, r)
}
