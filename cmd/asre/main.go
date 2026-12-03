// Command asre is an SRE agent on AX: it investigates alerts in sandboxes and
// works with its owner over Signal.
//
//	asre serve                          the server (runs in the cluster)
//	asre agent <command>                inside a task's sandbox
//	asre run [-repo o/r] goal           start a task
//	asre tasks                          list tasks
//	asre cancel <task>                  stop a task and delete its sandbox
package main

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

	"github.com/dr00tb/asre/internal/agent"
	"github.com/dr00tb/asre/internal/axapi"
	"github.com/dr00tb/asre/internal/config"
	"github.com/dr00tb/asre/internal/github"
	"github.com/dr00tb/asre/internal/harness"
	"github.com/dr00tb/asre/internal/kube"
	"github.com/dr00tb/asre/internal/server"
	sig "github.com/dr00tb/asre/internal/signal"
	"github.com/dr00tb/asre/internal/store"
)

// version is set at build time with -ldflags "-X main.version=..."
var version = "dev"

const usage = `usage: asre <command>

  serve                                run the server
  agent <command>                      commands for use inside a task (asre agent for help)
  run [-repo o/r] [-title t] "<goal>"  start a task
  tasks                                list tasks
  cancel <task>                        stop a task and delete its sandbox
  version

run, tasks and cancel read ASRE_SERVER (default http://localhost:8080) and ASRE_ADMIN_TOKEN.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve()
	case "agent":
		os.Exit(agent.Main(os.Args[2:]))
	case "run":
		err = run(os.Args[2:])
	case "tasks":
		err = tasks()
	case "cancel":
		err = cancel(os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "asre:", err)
		os.Exit(1)
	}
}

func serve() error {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	cfg, err := config.FromEnv(version)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	agentCfg, err := harness.LoadAgent(cfg.ConfigDir)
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

	h, err := harness.New(cfg, ax, st, messenger, repo, agentCfg, kc.RestartAction(cfg.ProtectedNamespace))
	if err != nil {
		return err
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
		Handler:           (&server.Server{H: h, AdminToken: cfg.AdminToken, Version: version}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	// ListenAndServe returns as soon as Shutdown begins; wg makes serve wait for it to finish
	wg.Go(func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	})
	slog.Info("asre listening", "addr", cfg.Listen, "version", version)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ------------------------------------------------------------------ client

func api(method, path string, body, out any) error {
	base := os.Getenv("ASRE_SERVER")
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
	req.Header.Set("Authorization", "Bearer "+os.Getenv("ASRE_ADMIN_TOKEN"))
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

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	title := fs.String("title", "", "message header (default: the goal's first line)")
	repo := fs.String("repo", "", "repository owner/name (default: the agent's first)")
	_ = fs.Parse(args)
	goal := strings.Join(fs.Args(), " ")
	if goal == "" {
		return errors.New(`usage: asre run [-repo owner/name] [-title t] "<goal>"`)
	}
	var res struct {
		Name string `json:"name"`
	}
	if err := api(http.MethodPost, "/api/tasks", map[string]string{"title": *title, "goal": goal, "repo": *repo}, &res); err != nil {
		return err
	}
	fmt.Println(res.Name)
	return nil
}

func cancel(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: asre cancel <task>")
	}
	var res struct {
		Name string `json:"name"`
	}
	if err := api(http.MethodDelete, "/api/tasks/"+url.PathEscape(args[0]), nil, &res); err != nil {
		return err
	}
	fmt.Println("cancelled", res.Name)
	return nil
}

func tasks() error {
	var list []harness.Summary
	if err := api(http.MethodGet, "/api/tasks", nil, &list); err != nil {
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
