package llm

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// recordedRequest is one request seen by a test server.
type recordedRequest struct {
	Method   string
	Path     string
	RawQuery string
	Header   http.Header
	Body     []byte
}

// responseSpec is what a test server writes back.
type responseSpec struct {
	Status int
	Header map[string]string
	Body   string
}

// requestLog is a race-safe list of requests seen by a test server.
type requestLog struct {
	mu   sync.Mutex
	reqs []recordedRequest
}

func (l *requestLog) add(rec recordedRequest) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reqs = append(l.reqs, rec)
}

func (l *requestLog) all() []recordedRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]recordedRequest, len(l.reqs))
	copy(out, l.reqs)
	return out
}

func (l *requestLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.reqs)
}

func (l *requestLog) last(t *testing.T) recordedRequest {
	t.Helper()
	all := l.all()
	if len(all) == 0 {
		t.Fatal("the server received no requests")
	}
	return all[len(all)-1]
}

// newTestServer starts an httptest server that records every request and lets
// respond choose the reply. A zero Status in responseSpec means HTTP 200.
func newTestServer(t *testing.T, respond func(rec recordedRequest) responseSpec) (*httptest.Server, *requestLog) {
	t.Helper()
	log := &requestLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		rec := recordedRequest{
			Method:   r.Method,
			Path:     r.URL.Path,
			RawQuery: r.URL.RawQuery,
			Header:   r.Header.Clone(),
			Body:     body,
		}
		log.add(rec)
		spec := respond(rec)
		for k, v := range spec.Header {
			w.Header().Set(k, v)
		}
		if spec.Status == 0 {
			spec.Status = http.StatusOK
		}
		w.WriteHeader(spec.Status)
		_, _ = io.WriteString(w, spec.Body)
	}))
	t.Cleanup(srv.Close)
	return srv, log
}

func (r recordedRequest) jsonBody(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Body, &m); err != nil {
		t.Fatalf("request body is not a JSON object: %v\n%s", err, r.Body)
	}
	return m
}

func jsonMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected a JSON object, got %T (%v)", v, v)
	}
	return m
}

func jsonList(t *testing.T, v any) []any {
	t.Helper()
	l, ok := v.([]any)
	if !ok {
		t.Fatalf("expected a JSON array, got %T (%v)", v, v)
	}
	return l
}

func jsonString(t *testing.T, v any) string {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("expected a string, got %T (%v)", v, v)
	}
	return s
}

func jsonFloat(t *testing.T, v any) float64 {
	t.Helper()
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("expected a number, got %T (%v)", v, v)
	}
	return f
}

func decodeObject(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("decoding %q: %v", raw, err)
	}
	return m
}

func mustProvider(t *testing.T, cfg Config) Provider {
	t.Helper()
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New(%+v): %v", cfg, err)
	}
	return p
}

func withRetryBaseDelay(t *testing.T, d time.Duration) {
	t.Helper()
	old := RetryBaseDelay
	RetryBaseDelay = d
	t.Cleanup(func() { RetryBaseDelay = old })
}

func withMaxResponseBytes(t *testing.T, n int64) {
	t.Helper()
	old := maxResponseBytes
	maxResponseBytes = n
	t.Cleanup(func() { maxResponseBytes = old })
}
