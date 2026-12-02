package alerts

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dr00tb/axh/internal/harness"
)

func TestTaskName(t *testing.T) {
	now := time.Unix(1796158081, 0)
	got := TaskName("ShopWebUnavailable", "1929b34af52f3fef", now)
	if got != "alert-shopwebunavailable-1929b34a-58081" {
		t.Fatalf("got %s", got)
	}
	long := TaskName(strings.Repeat("VeryLongAlertName", 10), "1929b34af52f3fef", now)
	if len(long) > 63 {
		t.Fatalf("%d characters: %s", len(long), long)
	}
}

func TestGoal(t *testing.T) {
	g := Goal(Alert{
		Labels:      map[string]string{"alertname": "X", "severity": "warning", "namespace": "shop"},
		Annotations: map[string]string{"summary": "web down"},
		StartsAt:    "2026-12-02T08:17:01Z",
	})
	want := "Alert X is firing (severity warning).\nStarted: 2026-12-02T08:17:01Z\n\nLabels:\n  alertname: X\n  namespace: shop\n  severity: warning\n\nAnnotations:\n  summary: web down"
	if g != want {
		t.Fatalf("got\n%s\nwant\n%s", g, want)
	}
}

type rec struct {
	submitted []harness.NewTask
	resolved  []string
}

func (r *rec) Submit(ctx context.Context, n harness.NewTask) (string, error) {
	r.submitted = append(r.submitted, n)
	return n.Name, nil
}
func (r *rec) SourceResolved(ctx context.Context, s string) { r.resolved = append(r.resolved, s) }

func TestHandle(t *testing.T) {
	r := &rec{}
	Handle(context.Background(), r, "oncall", Payload{Alerts: []Alert{
		{Status: "firing", Labels: map[string]string{"alertname": "A"}, Fingerprint: "f1"},
		{Status: "resolved", Labels: map[string]string{"alertname": "B"}, Fingerprint: "f2"},
		{Status: "firing", Labels: map[string]string{"alertname": "C"}},
	}})
	if len(r.submitted) != 1 || r.submitted[0].Source != "alert-f1" || r.submitted[0].Title != "A" || r.submitted[0].Kind != "oncall" {
		t.Fatalf("submitted: %+v", r.submitted)
	}
	if len(r.resolved) != 1 || r.resolved[0] != "alert-f2" {
		t.Fatalf("resolved: %v", r.resolved)
	}
}
