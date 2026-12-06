// Package cli is what the commands asre and ard share: running the server,
// and the owner's commands that talk to it.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/dr00tb/kubernetes-agents/internal/agent"
	"github.com/dr00tb/kubernetes-agents/internal/axapi"
	"github.com/dr00tb/kubernetes-agents/internal/config"
	"github.com/dr00tb/kubernetes-agents/internal/github"
	"github.com/dr00tb/kubernetes-agents/internal/harness"
	"github.com/dr00tb/kubernetes-agents/internal/kube"
	"github.com/dr00tb/kubernetes-agents/internal/server"
	sig "github.com/dr00tb/kubernetes-agents/internal/signal"
	"github.com/dr00tb/kubernetes-agents/internal/store"
	"github.com/dr00tb/kubernetes-agents/internal/web"
)

// App is one of the commands.
type App struct {
	Name    string // "asre" or "ard"
	Version string
	// What is what `run` starts, for the usage text: "task" or "idea".
	What string
	// Setup returns the application's additions to the engine. bind, if not
	// nil, is given the engine once it exists.
	Setup func(d *Deps) (opts harness.Options, mount func(*http.ServeMux, func(func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc), bind func(*harness.Harness), err error)
}

// Deps is what an application's additions are built from.
type Deps struct {
	Config *config.Config
	Agents map[string]*harness.Agent
	Kube   *kube.Client
	GitHub *github.Client
}

// Main runs the command line and exits.
func (a *App) Main() {
	usage := fmt.Sprintf(`usage: %[1]s <command>

  serve                                run the server
  agent <command>                      commands for use inside a task (%[1]s agent for help)
  run [-repo o/r] [-title t] "<%[3]s>"  start %[4]s
  tasks                                list tasks
  cancel <task>                        stop a task and delete its sandbox
  version

run, tasks and cancel read %[2]s_SERVER (default http://localhost:8080) and %[2]s_ADMIN_TOKEN.
`, a.Name, strings.ToUpper(a.Name), a.goal(), a.article())
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = a.serve()
	case "agent":
		os.Exit(agent.Main(a.Name, a.Version, os.Args[2:]))
	case "run":
		err = a.run(os.Args[2:])
	case "tasks":
		err = a.tasks()
	case "cancel":
		err = a.cancel(os.Args[2:])
	case "version":
		fmt.Println(a.Version)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, a.Name+":", err)
		os.Exit(1)
	}
}

func (a *App) goal() string {
	if a.What == "idea" {
		return "idea"
	}
	return "goal"
}

func (a *App) article() string {
	if a.What == "idea" {
		return "an idea"
	}
	return "a task"
}

func (a *App) serve() error {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	cfg, err := config.FromEnv(a.Name, a.Version)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	agents, err := harness.LoadAgents(cfg.ConfigDir)
	if err != nil {
		return fmt.Errorf("agent configuration: %w", err)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()
	ax, err := axapi.Dial(ctx, cfg.AXServer, cfg.Atespace)
	if err != nil {
		return err
	}
	defer ax.Close()
	kc, err := kube.InCluster(cfg.KubeAPI)
	if err != nil {
		return fmt.Errorf("kubernetes client: %w", err)
	}
	messenger := &sig.Client{URL: cfg.SignalURL, RPCAddr: cfg.SignalRPCAddr, Bot: cfg.SignalBot, Owner: cfg.SignalMe}
	repo := &github.Client{API: cfg.GitHubAPI, Token: cfg.GitHubToken}

	opts, mount, bind, err := a.Setup(&Deps{Config: cfg, Agents: agents, Kube: kc, GitHub: repo})
	if err != nil {
		return err
	}
	if cfg.FirecrawlURL != "" {
		opts.Tools = append(opts.Tools, (&web.Client{URL: cfg.FirecrawlURL}).Tool())
	}
	h, err := harness.New(cfg, ax, st, messenger, repo, agents, opts)
	if err != nil {
		return err
	}
	if bind != nil {
		bind(h)
	}
	// stop the worker before the deferred closes take its database and AX connection away
	var wg sync.WaitGroup
	defer func() { stop(); wg.Wait() }()
	wg.Go(func() { h.Run(ctx) })
	wg.Go(func() {
		messenger.Listen(ctx, func(m sig.Message) { h.OnMessage(ctx, m) }, func(connected bool) { h.SignalState(ctx, connected) })
	})

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           (&server.Server{App: a.Name, H: h, AdminToken: cfg.AdminToken, Version: a.Version, Mount: mount}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	// ListenAndServe returns as soon as Shutdown begins; wg makes serve wait for it to finish
	wg.Go(func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	})
	slog.Info(a.Name+" listening", "addr", cfg.Listen, "version", a.Version)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ------------------------------------------------------------------ client

func (a *App) api(method, path string, body, out any) error {
	p := strings.ToUpper(a.Name)
	base := os.Getenv(p + "_SERVER")
	if base == "" {
		base = "http://localhost:8080"
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, strings.TrimRight(base, "/")+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv(p+"_ADMIN_TOKEN"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(data))
	}
	return json.Unmarshal(data, out)
}

func (a *App) run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	title := fs.String("title", "", "message header (default: the first line)")
	repo := fs.String("repo", "", "repository owner/name (default: the agent's first)")
	_ = fs.Parse(args)
	goal := strings.Join(fs.Args(), " ")
	if goal == "" {
		return fmt.Errorf(`usage: %s run [-repo owner/name] [-title t] "<%s>"`, a.Name, a.goal())
	}
	var res struct {
		Name string `json:"name"`
	}
	if err := a.api(http.MethodPost, "/api/tasks", map[string]string{"title": *title, "goal": goal, "repo": *repo}, &res); err != nil {
		return err
	}
	fmt.Println(res.Name)
	return nil
}

func (a *App) cancel(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: %s cancel <task>", a.Name)
	}
	var res struct {
		Name string `json:"name"`
	}
	if err := a.api(http.MethodDelete, "/api/tasks/"+url.PathEscape(args[0]), nil, &res); err != nil {
		return err
	}
	fmt.Println("cancelled", res.Name)
	return nil
}

func (a *App) tasks() error {
	var list []harness.Summary
	if err := a.api(http.MethodGet, "/api/tasks", nil, &list); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSTATE\tAGE\tTITLE")
	for _, t := range list {
		state := t.State
		if t.Proposal != "" {
			state += " (proposal)"
		} else if t.Asked {
			state += " (asked)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", t.Name, state, time.Since(t.Created).Round(time.Minute), t.Title)
	}
	return w.Flush()
}
