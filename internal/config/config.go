// Package config reads the server's settings from the environment.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is everything `serve` needs. Secrets come from the environment
// too, so they can be mounted from Kubernetes Secrets.
type Config struct {
	// App is the application's name, "asre" or "ard". It names what the
	// application owns in AX and prefixes what it passes to sandboxes: an app
	// "ard" sets ARD_URL, labels its tasks ard-task and serves /bin/ard.
	App       string
	Listen    string
	AXServer  string // ax-server address, e.g. http://ax-server.ax-system.svc.cluster.local:8080
	Atespace  string
	SelfURL   string // how sandboxes reach this server
	ConfigDir string // agent.yaml, workspace.yaml and the Gateways
	DBPath    string
	Version   string

	MaxRunning      int
	MaxTasksPerHour int
	TaskDebug       bool
	DoneTTL         time.Duration // finished tasks are deleted after this
	AwaitingTTL     time.Duration // unanswered questions are dropped after this
	Reinvestigate   time.Duration // a still-firing source is picked up again after this
	RunTimeout      time.Duration // a running task with no activity for this long is stopped
	TurnTimeout     time.Duration // how long one turn of the agent may take
	ProgressEvery   time.Duration // how often a running turn tells the owner where it is; 0: never
	MaxMessageChars int
	OwnerName       string
	AdminToken      string // bearer token for /api; the API is disabled without one

	SignalURL     string
	SignalRPCAddr string
	SignalBot     string
	SignalMe      string

	GitHubToken        string
	GitHubReviewToken  string // a second account, which reviews what the first one wrote
	GitHubAPI          string
	FirecrawlURL       string // unset: agents get no web_fetch tool
	ProtectedNamespace map[string]bool
	KubeAPI            string
}

// Prefix is the prefix of the environment variables a sandbox gets, e.g. "ASRE_".
func (c *Config) Prefix() string { return strings.ToUpper(c.App) + "_" }

// FromEnv reads the configuration of app. Missing required values are an error.
func FromEnv(app, version string) (*Config, error) {
	c := &Config{
		App:                app,
		Listen:             env("LISTEN", ":8080"),
		AXServer:           env("AX_SERVER", "http://ax-server.ax-system.svc.cluster.local:8080"),
		Atespace:           env("ATESPACE", "ax-agents"),
		SelfURL:            env("SELF_URL", fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", app, app)),
		ConfigDir:          env("CONFIG_DIR", "/config"),
		DBPath:             env("DB_PATH", "/state/"+app+".db"),
		Version:            version,
		OwnerName:          env("OWNER_NAME", "the owner"),
		AdminToken:         os.Getenv(strings.ToUpper(app) + "_ADMIN_TOKEN"),
		SignalURL:          env("SIGNAL_URL", "http://signal-cli.signal-cli.svc.cluster.local:8080"),
		SignalRPCAddr:      env("SIGNAL_RPC_ADDR", "signal-cli.signal-cli.svc.cluster.local:6002"),
		SignalBot:          os.Getenv("SIGNAL_BOT_ACI"),
		SignalMe:           os.Getenv("SIGNAL_ME_ACI"),
		GitHubToken:        os.Getenv("GITHUB_TOKEN"),
		GitHubReviewToken:  os.Getenv("GITHUB_REVIEW_TOKEN"),
		GitHubAPI:          env("GITHUB_API", "https://api.github.com"),
		FirecrawlURL:       os.Getenv("FIRECRAWL_URL"),
		KubeAPI:            env("KUBE_API", "https://kubernetes.default.svc"),
		ProtectedNamespace: map[string]bool{},
	}
	for _, ns := range split(env("PROTECTED_NAMESPACES", "kube-system,longhorn-system")) {
		c.ProtectedNamespace[ns] = true
	}
	var err error
	if c.TaskDebug, err = strconv.ParseBool(env("TASK_DEBUG", "false")); err != nil {
		return nil, fmt.Errorf("TASK_DEBUG: %w", err)
	}
	ints := []struct {
		dst *int
		key string
		def int
	}{
		{&c.MaxRunning, "MAX_RUNNING", 2},
		{&c.MaxTasksPerHour, "MAX_TASKS_PER_HOUR", 6},
		{&c.MaxMessageChars, "MAX_MESSAGE_CHARS", 450},
	}
	for _, i := range ints {
		if *i.dst, err = strconv.Atoi(env(i.key, strconv.Itoa(i.def))); err != nil {
			return nil, fmt.Errorf("%s: %w", i.key, err)
		}
		// zero would quietly stop every task from starting or every message from being sent
		if *i.dst < 1 {
			return nil, fmt.Errorf("%s must be at least 1", i.key)
		}
	}
	durs := []struct {
		dst *time.Duration
		key string
		def string
	}{
		{&c.DoneTTL, "DONE_TTL", "48h"},
		{&c.AwaitingTTL, "AWAITING_TTL", "168h"},
		{&c.Reinvestigate, "REINVESTIGATE_AFTER", "168h"},
		{&c.RunTimeout, "RUN_TIMEOUT", "45m"},
		{&c.TurnTimeout, "TURN_TIMEOUT", "30m"},
		{&c.ProgressEvery, "PROGRESS_EVERY", "15m"},
	}
	for _, d := range durs {
		if *d.dst, err = time.ParseDuration(env(d.key, d.def)); err != nil {
			return nil, fmt.Errorf("%s: %w", d.key, err)
		}
	}
	if c.SignalBot == "" || c.SignalMe == "" {
		return nil, errors.New("SIGNAL_BOT_ACI and SIGNAL_ME_ACI are required")
	}
	return c, nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
