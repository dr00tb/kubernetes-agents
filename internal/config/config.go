// Package config reads axh's settings from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is everything `axh serve` needs. Secrets come from the environment
// too, so they can be mounted from Kubernetes Secrets.
type Config struct {
	Listen    string
	AXServer  string // ax-server address, e.g. http://ax-server.ax-system.svc.cluster.local:8080
	Atespace  string
	SelfURL   string // how sandboxes reach this server
	ConfigDir string // one directory per task kind
	DBPath    string
	Version   string

	MaxRunning      int
	MaxTasksPerHour int
	TaskDebug       bool
	DoneTTL         time.Duration // finished tasks are deleted after this
	AwaitingTTL     time.Duration // unanswered questions are dropped after this
	Reinvestigate   time.Duration // a still-firing source is picked up again after this
	RunTimeout      time.Duration // a running task with no activity for this long is stopped
	MaxMessageChars int
	OwnerName       string
	AdminToken      string // bearer token for /api; the API is disabled without one

	SignalURL     string
	SignalRPCAddr string
	SignalBot     string
	SignalMe      string

	GitHubRepo         string
	GitHubToken        string
	GitHubAPI          string
	PRPathPrefixes     []string
	ProtectedNamespace map[string]bool
	KubeAPI            string
}

// FromEnv reads the configuration. Missing required values are an error.
func FromEnv(version string) (*Config, error) {
	c := &Config{
		Listen:             env("LISTEN", ":8080"),
		AXServer:           env("AX_SERVER", "http://ax-server.ax-system.svc.cluster.local:8080"),
		Atespace:           env("ATESPACE", "ax-agents"),
		SelfURL:            env("SELF_URL", "http://axh.axh.svc.cluster.local:8080"),
		ConfigDir:          env("CONFIG_DIR", "/config"),
		DBPath:             env("DB_PATH", "/state/axh.db"),
		Version:            version,
		TaskDebug:          env("TASK_DEBUG", "false") == "true",
		OwnerName:          env("OWNER_NAME", "the owner"),
		AdminToken:         os.Getenv("AXH_ADMIN_TOKEN"),
		SignalURL:          env("SIGNAL_URL", "http://signal-cli.signal-cli.svc.cluster.local:8080"),
		SignalRPCAddr:      env("SIGNAL_RPC_ADDR", "signal-cli.signal-cli.svc.cluster.local:6002"),
		SignalBot:          os.Getenv("SIGNAL_BOT_ACI"),
		SignalMe:           os.Getenv("SIGNAL_ME_ACI"),
		GitHubRepo:         env("GITHUB_REPO", "dr00tb/kubernetes"),
		GitHubToken:        firstEnv("GITHUB_TOKEN", "ONCALL_AGENT_GITHUB_TOKEN"),
		GitHubAPI:          env("GITHUB_API", "https://api.github.com"),
		PRPathPrefixes:     split(env("PR_PATH_PREFIXES", "apps/,system/")),
		KubeAPI:            env("KUBE_API", "https://kubernetes.default.svc"),
		ProtectedNamespace: map[string]bool{},
	}
	for _, ns := range split(env("PROTECTED_NAMESPACES", "kube-system,longhorn-system")) {
		c.ProtectedNamespace[ns] = true
	}
	var err error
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
	}
	for _, d := range durs {
		if *d.dst, err = time.ParseDuration(env(d.key, d.def)); err != nil {
			return nil, fmt.Errorf("%s: %w", d.key, err)
		}
	}
	if c.SignalBot == "" || c.SignalMe == "" {
		return nil, fmt.Errorf("SIGNAL_BOT_ACI and SIGNAL_ME_ACI are required")
	}
	return c, nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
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
