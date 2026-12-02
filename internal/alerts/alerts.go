// Package alerts turns Alertmanager webhook notifications into tasks: one per
// firing alert, keyed by its fingerprint.
package alerts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/dr00tb/axh/internal/harness"
)

// Payload is the part of an Alertmanager webhook body axh reads.
type Payload struct {
	Alerts []Alert `json:"alerts"`
}

type Alert struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     string            `json:"startsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
}

// Submitter is the part of the harness alerts need.
type Submitter interface {
	Submit(ctx context.Context, n harness.NewTask) (string, error)
	SourceResolved(ctx context.Context, source string)
}

// Handle starts a task of the given kind for every firing alert not already
// being handled, and reports resolved ones.
func Handle(ctx context.Context, h Submitter, kind string, p Payload) {
	for _, a := range p.Alerts {
		if a.Fingerprint == "" {
			continue
		}
		source := "alert-" + a.Fingerprint
		if a.Status == "resolved" {
			h.SourceResolved(ctx, source)
			continue
		}
		name := alertName(a)
		_, err := h.Submit(ctx, harness.NewTask{
			Kind:   kind,
			Title:  name,
			Goal:   Goal(a),
			Source: source,
			Name:   TaskName(name, a.Fingerprint, time.Now()),
		})
		switch {
		case errors.Is(err, harness.ErrSkipped):
			slog.Info("not starting a task", "alert", name, "reason", err)
		case err != nil:
			slog.Error("starting a task", "alert", name, "err", err)
		}
	}
}

func alertName(a Alert) string {
	if n := a.Labels["alertname"]; n != "" {
		return n
	}
	return "alert"
}

// TaskName is alert-<alertname>-<fingerprint>-<time>, at most 63 characters.
func TaskName(alertname, fingerprint string, now time.Time) string {
	fp := fingerprint
	if len(fp) > 8 {
		fp = fp[:8]
	}
	s := strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, strings.ToLower(alertname)), "-")
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	if len(s) > 30 {
		s = strings.TrimRight(s[:30], "-")
	}
	return fmt.Sprintf("alert-%s-%s-%05d", s, fp, now.Unix()%100000)
}

// Goal is the agent's first prompt: the alert as text.
func Goal(a Alert) string {
	sev := a.Labels["severity"]
	if sev == "" {
		sev = "unknown"
	}
	started := a.StartsAt
	if started == "" {
		started = "unknown"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Alert %s is firing (severity %s).\nStarted: %s\n\nLabels:\n", alertName(a), sev, started)
	writeSorted(&b, a.Labels)
	b.WriteString("\nAnnotations:\n")
	writeSorted(&b, a.Annotations)
	if a.GeneratorURL != "" {
		fmt.Fprintf(&b, "\nExpression: %s\n", a.GeneratorURL)
	}
	return strings.TrimRight(b.String(), "\n")
}

func writeSorted(b *strings.Builder, m map[string]string) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(b, "  %s: %s\n", k, m[k])
	}
}
