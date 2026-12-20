package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRetryBackoffExponentialAndConfigurable(t *testing.T) {
	withRetryBaseDelay(t, 20*time.Millisecond)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n < 3 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	start := time.Now()
	body, err := postJSON(context.Background(), srv.Client(), srv.URL, map[string]string{"Content-Type": "application/json"}, []byte(`{"x":1}`))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("postJSON: %v", err)
	}
	if string(body) != `{"ok":true}` {
		t.Fatalf("body = %q", body)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
	// The two waits are 20ms and 40ms; a fixed 20ms delay would total 40ms.
	if elapsed < 50*time.Millisecond {
		t.Fatalf("retries took %v, want at least the 60ms exponential backoff", elapsed)
	}
}

func TestRetryAfterHonoredAndIgnoredWhenUnreasonable(t *testing.T) {
	t.Run("honors one second", func(t *testing.T) {
		withRetryBaseDelay(t, 5*time.Second)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				http.Error(w, "slow down", http.StatusTooManyRequests)
				return
			}
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer srv.Close()

		start := time.Now()
		body, err := postJSON(context.Background(), srv.Client(), srv.URL, nil, []byte(`{}`))
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("postJSON: %v", err)
		}
		if string(body) != `{"ok":true}` || calls.Load() != 2 {
			t.Fatalf("body %q, calls %d", body, calls.Load())
		}
		// Retry-After (1s) must win over the 5s base delay, but not be absurdly
		// long either.
		if elapsed < 900*time.Millisecond || elapsed > 4*time.Second {
			t.Fatalf("retry after 1s took %v", elapsed)
		}
	})

	t.Run("ignores unreasonable retry after", func(t *testing.T) {
		withRetryBaseDelay(t, time.Millisecond)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "3600")
				http.Error(w, "overloaded", http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer srv.Close()

		start := time.Now()
		if _, err := postJSON(context.Background(), srv.Client(), srv.URL, nil, []byte(`{}`)); err != nil {
			t.Fatalf("postJSON: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("unreasonable Retry-After was honored: %v", elapsed)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}
	})
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name   string
		value  string
		want   time.Duration
		wantOK bool
	}{
		{name: "empty", value: ""},
		{name: "zero", value: "0", want: 0, wantOK: true},
		{name: "seconds", value: "2", want: 2 * time.Second, wantOK: true},
		{name: "max", value: "60", want: 60 * time.Second, wantOK: true},
		{name: "too long", value: "61"},
		{name: "negative", value: "-1"},
		{name: "garbage", value: "soon"},
		{name: "date ahead", value: now.Add(15 * time.Second).Format(http.TimeFormat), want: 15 * time.Second, wantOK: true},
		{name: "date far ahead", value: now.Add(2 * time.Minute).Format(http.TimeFormat)},
		{name: "date in past", value: now.Add(-time.Minute).Format(http.TimeFormat), want: 0, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseRetryAfter(tc.value, now)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("parseRetryAfter(%q) = (%v, %v), want (%v, %v)", tc.value, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestPostJSONRetriesNetworkErrors(t *testing.T) {
	withRetryBaseDelay(t, time.Millisecond)

	t.Run("recovers on third attempt", func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) < 3 {
				return nil, errors.New("connection reset")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				Request:    r,
			}, nil
		})}
		body, err := postJSON(context.Background(), client, "http://example.invalid/v1", nil, []byte(`{}`))
		if err != nil {
			t.Fatalf("postJSON: %v", err)
		}
		if string(body) != `{"ok":true}` {
			t.Fatalf("body = %q", body)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
	})

	t.Run("reports last error after three attempts", func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return nil, errors.New("dial tcp: connection refused")
		})}
		_, err := postJSON(context.Background(), client, "http://example.invalid/v1", nil, []byte(`{}`))
		if err == nil {
			t.Fatal("expected an error")
		}
		if !strings.Contains(err.Error(), "after 3 attempts") || !strings.Contains(err.Error(), "connection refused") {
			t.Fatalf("error = %q", err)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
	})
}

func TestPostJSONDoesNotRetryNonRetryable4xx(t *testing.T) {
	withRetryBaseDelay(t, time.Millisecond)
	srv, log := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{
			Status: http.StatusBadRequest,
			Body:   `{"error":{"type":"invalid_request_error","message":"bad thing"}}`,
		}
	})
	_, err := postJSON(context.Background(), srv.Client(), srv.URL, nil, []byte(`{}`))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"400", "Bad Request", "invalid_request_error: bad thing", `"message":"bad thing"`} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
	if got := log.count(); got != 1 {
		t.Fatalf("requests = %d, want 1 (400 must not be retried)", got)
	}
}

func TestPostJSONErrorBodyTruncation(t *testing.T) {
	withRetryBaseDelay(t, time.Millisecond)
	bigBody := `{"error":{"type":"api_error","message":"backend exploded"},"pad":"` + strings.Repeat("x", 10_000) + `"}`
	srv, log := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{Status: http.StatusBadGateway, Body: bigBody}
	})
	_, err := postJSON(context.Background(), srv.Client(), srv.URL, nil, []byte(`{}`))
	if err == nil {
		t.Fatal("expected an error")
	}
	msg := err.Error()
	for _, want := range []string{"502", "Bad Gateway", "backend exploded", "truncated"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q does not contain %q", msg, want)
		}
	}
	if len(msg) > 4096 {
		t.Fatalf("error message is %d bytes, want a truncated body", len(msg))
	}
	if got := log.count(); got != 3 {
		t.Fatalf("requests = %d, want 3 (502 must be retried)", got)
	}
}

func TestFormatHTTPError(t *testing.T) {
	cases := []struct {
		name   string
		status string
		body   string
		want   []string
	}{
		{name: "empty", status: "500 Internal Server Error", body: "", want: []string{"500", "empty response body"}},
		{name: "plain", status: "401 Unauthorized", body: "  denied  ", want: []string{"401", "denied"}},
		{name: "string error", status: "403 Forbidden", body: `{"error":"no access"}`, want: []string{"403", "no access"}},
		{name: "openai object error", status: "400 Bad Request", body: `{"error":{"type":"bad","message":"nope"}}`, want: []string{"400", "bad: nope", `"message":"nope"`}},
		{name: "anthropic object error", status: "429 Too Many Requests", body: `{"type":"error","error":{"type":"rate_limit_error","message":"slow"}}`, want: []string{"429", "rate_limit_error: slow"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := formatHTTPError(tc.status, []byte(tc.body))
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestPostJSONContextHandling(t *testing.T) {
	t.Run("canceled before request", func(t *testing.T) {
		srv, log := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{Body: `{}`}
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := postJSON(ctx, srv.Client(), srv.URL, nil, []byte(`{}`))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if log.count() != 0 {
			t.Fatalf("requests = %d, want 0", log.count())
		}
	})

	t.Run("deadline shorter than retry delay", func(t *testing.T) {
		withRetryBaseDelay(t, 2*time.Second)
		srv, log := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{Status: http.StatusInternalServerError, Body: "boom"}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := postJSON(ctx, srv.Client(), srv.URL, nil, []byte(`{}`))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("postJSON slept past the context deadline: %v", elapsed)
		}
		if log.count() != 1 {
			t.Fatalf("requests = %d, want 1", log.count())
		}
	})

	t.Run("deadline during request", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
		}))
		defer srv.Close()
		defer close(release)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := postJSON(ctx, srv.Client(), srv.URL, nil, []byte(`{}`))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		select {
		case <-started:
		default:
			t.Fatal("the server never saw the request")
		}
	})
}

func TestPostJSONResponseBodyLimit(t *testing.T) {
	t.Run("oversized response is rejected", func(t *testing.T) {
		withMaxResponseBytes(t, 16)
		srv, log := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{Body: `{"choices":[{"message":{"content":"too big"}}]}`}
		})
		_, err := postJSON(context.Background(), srv.Client(), srv.URL, nil, []byte(`{}`))
		if err == nil {
			t.Fatal("expected an error for an oversized body")
		}
		if !strings.Contains(err.Error(), "exceeds limit") || !strings.Contains(err.Error(), "16") || !strings.Contains(err.Error(), "200") {
			t.Fatalf("error = %q", err)
		}
		if log.count() != 1 {
			t.Fatalf("requests = %d, want 1 (oversized body is not retried)", log.count())
		}
	})

	t.Run("response at the limit is accepted", func(t *testing.T) {
		body := `{"ok":true}`
		withMaxResponseBytes(t, int64(len(body)))
		srv, _ := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{Body: body}
		})
		got, err := postJSON(context.Background(), srv.Client(), srv.URL, nil, []byte(`{}`))
		if err != nil {
			t.Fatalf("postJSON: %v", err)
		}
		if string(got) != body {
			t.Fatalf("body = %q, want %q", got, body)
		}
	})
}

type failingBody struct {
	data []byte
	err  error
}

func (r *failingBody) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func TestPostJSONRetriesResponseReadErrors(t *testing.T) {
	withRetryBaseDelay(t, time.Millisecond)

	t.Run("recovers on third attempt", func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := io.NopCloser(strings.NewReader(`{"ok":true}`))
			if calls.Add(1) < 3 {
				body = io.NopCloser(&failingBody{data: []byte(`{"partial":`), err: io.ErrUnexpectedEOF})
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     make(http.Header),
				Body:       body,
				Request:    r,
			}, nil
		})}
		got, err := postJSON(context.Background(), client, "http://example.invalid/v1", nil, []byte(`{}`))
		if err != nil {
			t.Fatalf("postJSON: %v", err)
		}
		if string(got) != `{"ok":true}` {
			t.Fatalf("body = %q", got)
		}
		if calls.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", calls.Load())
		}
	})

	t.Run("reports read error after three attempts", func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     make(http.Header),
				Body:       io.NopCloser(&failingBody{data: []byte(`{"partial":`), err: io.ErrUnexpectedEOF}),
				Request:    r,
			}, nil
		})}
		_, err := postJSON(context.Background(), client, "http://example.invalid/v1", nil, []byte(`{}`))
		if err == nil || !strings.Contains(err.Error(), "reading response") || !strings.Contains(err.Error(), "after 3 attempts") {
			t.Fatalf("error = %v", err)
		}
		if calls.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", calls.Load())
		}
	})
}

func TestRetryWithZeroBaseDelay(t *testing.T) {
	withRetryBaseDelay(t, 0)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "retry me", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()
	if _, err := postJSON(context.Background(), srv.Client(), srv.URL, nil, []byte(`{}`)); err != nil {
		t.Fatalf("postJSON: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", calls.Load())
	}
}

func TestPostJSONCancellationDuringBackoff(t *testing.T) {
	withRetryBaseDelay(t, 500*time.Millisecond)
	srv, log := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{Status: http.StatusInternalServerError, Body: "boom"}
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := postJSON(ctx, srv.Client(), srv.URL, nil, []byte(`{}`))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("postJSON slept through cancellation: %v", elapsed)
	}
	if log.count() != 1 {
		t.Fatalf("requests = %d, want 1", log.count())
	}
}
