// Command axh is an agent harness on AX.
//
//	axh serve                         the harness (runs in the cluster)
//	axh agent <command>               inside a task's sandbox
//	axh run [-kind k] [-repo o/r] goal start a task
//	axh tasks                         list tasks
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
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/dr00tb/axh/internal/agent"
	"github.com/dr00tb/axh/internal/axapi"
	"github.com/dr00tb/axh/internal/config"
	"github.com/dr00tb/axh/internal/github"
	"github.com/dr00tb/axh/internal/harness"
	"github.com/dr00tb/axh/internal/kube"
	"github.com/dr00tb/axh/internal/server"
	sig "github.com/dr00tb/axh/internal/signal"
	"github.com/dr00tb/axh/internal/store"
)

// version is set at build time with -ldflags "-X main.version=..."
var version = "dev"

const usage = `usage: axh <command>

  serve                                run the harness
  agent <command>                      commands for use inside a task (axh agent for help)
  run [-kind k] [-repo o/r] [-title t] "<goal>"
                                       start a task
  tasks                                list tasks
  version

run and tasks read AXH_SERVER (default http://localhost:8080) and AXH_ADMIN_TOKEN.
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
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "axh:", err)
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

	kinds, err := harness.LoadKinds(cfg.ConfigDir)
	if err != nil {
		return err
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

	h, err := harness.New(cfg, ax, st, messenger, kc, repo, kinds)
	if err != nil {
		return err
	}
	go h.Run(ctx)
	go messenger.Listen(ctx, func(m sig.Message) { h.OnMessage(ctx, m) })

	alertKind := "oncall"
	if _, ok := kinds[alertKind]; !ok {
		alertKind = ""
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           (&server.Server{H: h, AdminToken: cfg.AdminToken, Version: version, AlertKind: alertKind}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	names := make([]string, 0, len(kinds))
	for k := range kinds {
		names = append(names, k)
	}
	slog.Info("axh listening", "addr", cfg.Listen, "version", version, "kinds", names)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ------------------------------------------------------------------ client

func api(method, path string, body, out any) error {
	base := os.Getenv("AXH_SERVER")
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
	req.Header.Set("Authorization", "Bearer "+os.Getenv("AXH_ADMIN_TOKEN"))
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
	kind := fs.String("kind", "oncall", "task kind")
	title := fs.String("title", "", "message header (default: the goal's first line)")
	repo := fs.String("repo", "", "repository owner/name (default: the kind's first)")
	_ = fs.Parse(args)
	goal := strings.Join(fs.Args(), " ")
	if goal == "" {
		return errors.New(`usage: axh run [-kind k] [-repo owner/name] [-title t] "<goal>"`)
	}
	var res struct {
		Name string `json:"name"`
	}
	if err := api(http.MethodPost, "/api/tasks", map[string]string{"kind": *kind, "title": *title, "goal": goal, "repo": *repo}, &res); err != nil {
		return err
	}
	fmt.Println(res.Name)
	return nil
}

func tasks() error {
	var list []harness.Summary
	if err := api(http.MethodGet, "/api/tasks", nil, &list); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tKIND\tSTATE\tAGE\tTITLE")
	for _, t := range list {
		state := t.State
		if t.Proposal != "" {
			state += " (proposal)"
		} else if t.Asked {
			state += " (asked)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", t.Name, t.Kind, state, time.Since(t.Created).Round(time.Minute), t.Title)
	}
	return w.Flush()
}
