package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// maxAttempts is the total number of tries for one request: the initial
	// call plus two retries.
	maxAttempts = 3

	defaultRetryBaseDelay = 500 * time.Millisecond

	// maxRetryAfter caps how long a server-provided Retry-After may delay a
	// retry. A larger value is treated as unreasonable and ignored.
	maxRetryAfter = 60 * time.Second

	// maxErrorReadBytes bounds how much of an error body is read, so a JSON
	// error message can still be parsed. maxErrorSnippetBytes bounds how much
	// of the body appears in the returned error.
	maxErrorReadBytes    = 64 << 10
	maxErrorSnippetBytes = 2 << 10
)

// RetryBaseDelay is the base delay for exponential backoff between retries.
// The wait after the first failed attempt is RetryBaseDelay, then twice that.
// It is a variable so tests can make retries fast.
var RetryBaseDelay = defaultRetryBaseDelay

// maxResponseBytes bounds how much of a successful response body is read.
// It is a variable so tests can exercise the limit without large payloads.
var maxResponseBytes int64 = 32 << 20

// defaultHTTPClient has no fixed timeout: the caller's request context (the
// turn timeout) bounds each call, including long model responses.
var defaultHTTPClient = &http.Client{}

// postJSON sends payload as a JSON POST and returns the successful response
// body. Network failures, HTTP 429 and HTTP 5xx are retried up to maxAttempts
// times with exponential backoff; other non-2xx responses fail immediately.
func postJSON(ctx context.Context, client *http.Client, url string, headers map[string]string, payload []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if client == nil {
		client = defaultHTTPClient
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			return nil, fmt.Errorf("building request: %w", err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := client.Do(req)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if isTimeoutError(err) {
				return nil, fmt.Errorf("request timed out: %w", err)
			}
			if attempt == maxAttempts {
				return nil, fmt.Errorf("request failed after %d attempts: %w", maxAttempts, err)
			}
			if err := waitRetry(ctx, attempt, nil); err != nil {
				return nil, err
			}
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			body, truncated, readErr := readLimited(resp.Body, maxResponseBytes)
			resp.Body.Close()
			if readErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				if attempt == maxAttempts {
					return nil, fmt.Errorf("reading response (HTTP %s) after %d attempts: %w", resp.Status, maxAttempts, readErr)
				}
				if err := waitRetry(ctx, attempt, resp.Header); err != nil {
					return nil, err
				}
				continue
			}
			if truncated {
				return nil, fmt.Errorf("HTTP %s: response body exceeds limit of %d bytes", resp.Status, maxResponseBytes)
			}
			return body, nil
		}

		retryable := isRetryableStatus(resp.StatusCode)
		body, _, _ := readLimited(resp.Body, maxErrorReadBytes)
		resp.Body.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		statusErr := formatHTTPError(resp.Status, body)
		if !retryable || attempt == maxAttempts {
			return nil, statusErr
		}
		if err := waitRetry(ctx, attempt, resp.Header); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("request failed after %d attempts", maxAttempts)
}

// waitRetry waits before the next attempt. It honors Retry-After when it is
// present and reasonable, otherwise it uses exponential backoff from
// RetryBaseDelay. It fails early when the wait would outlast the context.
func waitRetry(ctx context.Context, attempt int, header http.Header) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	delay := retryDelay(attempt, header, time.Now())
	if delay <= 0 {
		return ctx.Err()
	}
	if deadline, ok := ctx.Deadline(); ok && time.Now().Add(delay).After(deadline) {
		return context.DeadlineExceeded
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func retryDelay(attempt int, header http.Header, now time.Time) time.Duration {
	if header != nil {
		if delay, ok := parseRetryAfter(header.Get("Retry-After"), now); ok {
			return delay
		}
	}
	if RetryBaseDelay <= 0 {
		return 0
	}
	shift := attempt - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 30 {
		shift = 30
	}
	delay := RetryBaseDelay << shift
	if delay < 0 {
		return 0
	}
	return delay
}

// parseRetryAfter parses a Retry-After header value, either delta-seconds or
// an HTTP date. Values longer than maxRetryAfter are rejected as unreasonable.
func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		if secs < 0 || secs > int64(maxRetryAfter/time.Second) {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(value); err == nil {
		delay := t.Sub(now)
		if delay <= 0 {
			return 0, true
		}
		if delay > maxRetryAfter {
			return 0, false
		}
		return delay, true
	}
	return 0, false
}

// readLimited reads at most limit bytes from r. truncated reports whether r
// had more data than limit.
func readLimited(r io.Reader, limit int64) (data []byte, truncated bool, err error) {
	if limit < 0 {
		limit = 0
	}
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return b, false, err
	}
	if int64(len(b)) > limit {
		return b[:limit], true, nil
	}
	return b, false, nil
}

// formatHTTPError describes a non-2xx response with its status, any API error
// message it carries, and a truncated copy of the raw body.
func formatHTTPError(status string, body []byte) error {
	status = strings.TrimSpace(status)
	if status == "" {
		status = "unknown status"
	}
	snippet := truncateText(body, maxErrorSnippetBytes)
	msg := apiErrorMessage(body)
	switch {
	case msg != "" && snippet != "":
		return fmt.Errorf("HTTP %s: %s (body: %s)", status, msg, snippet)
	case msg != "":
		return fmt.Errorf("HTTP %s: %s", status, msg)
	case snippet != "":
		return fmt.Errorf("HTTP %s: %s", status, snippet)
	default:
		return fmt.Errorf("HTTP %s: empty response body", status)
	}
}

// apiErrorMessage extracts the human message from common JSON error bodies:
// OpenAI's {"error":{"message":...}}, Anthropic's
// {"type":"error","error":{"type":...,"message":...}}, and {"error":"..."}.
func apiErrorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var env struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return ""
	}
	if raw := bytes.TrimSpace(env.Error); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			if s = strings.TrimSpace(s); s != "" {
				return s
			}
		}
		var obj struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(raw, &obj); err == nil {
			typ := strings.TrimSpace(obj.Type)
			msg := strings.TrimSpace(obj.Message)
			switch {
			case typ != "" && msg != "":
				return typ + ": " + msg
			case msg != "":
				return msg
			case typ != "":
				return typ
			}
		}
	}
	if msg := strings.TrimSpace(env.Message); msg != "" {
		return msg
	}
	return ""
}

// truncateText trims surrounding space and truncates s to at most max bytes,
// marking truncation and leaving valid UTF-8.
func truncateText(b []byte, max int) string {
	s := strings.TrimSpace(string(b))
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "") + "... (truncated)"
}

func isRetryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || (code >= 500 && code <= 599)
}

func isTimeoutError(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
