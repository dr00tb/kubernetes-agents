package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

func builtinToolByName(t *testing.T, tools []agentTool, name string) agentTool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("no builtin tool named %q", name)
	return agentTool{}
}

func callBuiltin(t *testing.T, tools []agentTool, name string, args any) llm.ToolResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args for %s: %v", name, err)
	}
	res, err := builtinToolByName(t, tools, name).Call(context.Background(), raw)
	if err != nil {
		t.Fatalf("%s returned a Go error: %v", name, err)
	}
	return res
}

func callBuiltinRaw(t *testing.T, tool agentTool, args string) llm.ToolResult {
	t.Helper()
	res, err := tool.Call(context.Background(), json.RawMessage(args))
	if err != nil {
		t.Fatalf("%s returned a Go error for args %s: %v", tool.Name, args, err)
	}
	return res
}

func builtinResultText(t *testing.T, res llm.ToolResult) string {
	t.Helper()
	var b strings.Builder
	for _, p := range res.Content {
		if p.Type != "text" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p.Text)
	}
	return b.String()
}

func builtinWriteFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func builtinLines(text string) []string {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func TestBuiltinToolDefinitions(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	want := []struct {
		name     string
		required []string
		props    []string
	}{
		{"Bash", []string{"command"}, []string{"command", "description", "timeout"}},
		{"Read", []string{"file_path"}, []string{"file_path", "offset", "limit"}},
		{"Write", []string{"file_path", "content"}, []string{"file_path", "content"}},
		{"Edit", []string{"file_path", "old_string", "new_string"}, []string{"file_path", "old_string", "new_string", "replace_all"}},
		{"Glob", []string{"pattern"}, []string{"pattern", "path"}},
		{"Grep", []string{"pattern"}, []string{"pattern", "path", "glob", "output_mode", "case_insensitive", "head_limit", "context"}},
	}
	if len(tools) != len(want) {
		t.Fatalf("got %d builtin tools, want %d", len(tools), len(want))
	}
	for i, w := range want {
		tool := tools[i]
		if tool.Name != w.name {
			t.Fatalf("tool %d is named %q, want %q", i, tool.Name, w.name)
		}
		if strings.TrimSpace(tool.Description) == "" {
			t.Errorf("%s has an empty description", w.name)
		}
		if tool.Call == nil {
			t.Errorf("%s has no Call function", w.name)
		}
		var schema struct {
			Type       string `json:"type"`
			Properties map[string]struct {
				Type        string `json:"type"`
				Description string `json:"description"`
			} `json:"properties"`
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(tool.Schema, &schema); err != nil {
			t.Errorf("%s schema is not valid JSON: %v", w.name, err)
			continue
		}
		if schema.Type != "object" {
			t.Errorf("%s schema type is %q, want object", w.name, schema.Type)
		}
		for _, p := range w.props {
			prop, ok := schema.Properties[p]
			if !ok {
				t.Errorf("%s schema is missing property %q", w.name, p)
				continue
			}
			if prop.Type == "" {
				t.Errorf("%s property %q has no type", w.name, p)
			}
			if strings.TrimSpace(prop.Description) == "" {
				t.Errorf("%s property %q has no description", w.name, p)
			}
		}
		for _, r := range w.required {
			if !slices.Contains(schema.Required, r) {
				t.Errorf("%s schema does not require %q", w.name, r)
			}
		}
	}
}

func TestBuiltinBashBasics(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	builtinWriteFile(t, filepath.Join(ws, "marker.txt"), "hi\n", 0o644)

	res := callBuiltin(t, tools, "Bash", map[string]any{"command": "cat marker.txt"})
	if res.IsError {
		t.Fatalf("cat failed: %s", builtinResultText(t, res))
	}
	out := builtinResultText(t, res)
	if out != "hi\n[exit code: 0]\n" {
		t.Fatalf("unexpected output %q", out)
	}

	res = callBuiltin(t, tools, "Bash", map[string]any{"command": "echo out; echo err >&2; exit 3"})
	if !res.IsError {
		t.Fatalf("non-zero exit must be an error result, got %q", builtinResultText(t, res))
	}
	out = builtinResultText(t, res)
	for _, want := range []string{"out\n", "err\n", "[exit code: 3]\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q does not contain %q", out, want)
		}
	}

	res = callBuiltin(t, tools, "Bash", map[string]any{"command": "printf 'abc\n' | tr a-z A-Z"})
	if res.IsError || builtinResultText(t, res) != "ABC\n[exit code: 0]\n" {
		t.Fatalf("pipeline output = %q (isError=%v)", builtinResultText(t, res), res.IsError)
	}

	// The workspace bin directory comes first on PATH, and inherited
	// environment variables and PWD are visible to the command.
	binDir := filepath.Join(ws, "bin")
	builtinWriteFile(t, filepath.Join(binDir, "builtin-tool-probe"), "#!/bin/sh\necho from-workspace-bin\n", 0o755)
	t.Setenv("BUILTIN_TEST_ENV", "inherited-value")
	res = callBuiltin(t, tools, "Bash", map[string]any{"command": "builtin-tool-probe && printf '%s\\n' \"$BUILTIN_TEST_ENV\" && printf '%s\\n' \"$PWD\""})
	if res.IsError {
		t.Fatalf("PATH/env command failed: %s", builtinResultText(t, res))
	}
	out = builtinResultText(t, res)
	for _, want := range []string{"from-workspace-bin\n", "inherited-value\n", ws + "\n", "[exit code: 0]\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q does not contain %q", out, want)
		}
	}
}

func TestBuiltinBashErrors(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	bash := builtinToolByName(t, tools, "Bash")
	for _, raw := range []string{`{}`, `{"command":""}`, `{"command":"   "}`, `{"command":123}`, `{bad`, `{"command":"echo hi","timeout":-1}`, `{"command":"echo hi","timeout":0}`, `{"command":"echo hi","timeout":1.5}`} {
		res := callBuiltinRaw(t, bash, raw)
		if !res.IsError {
			t.Errorf("args %s: expected an error result, got %q", raw, builtinResultText(t, res))
		}
	}
	// A very large timeout is capped rather than rejected.
	res := callBuiltinRaw(t, bash, `{"command":"echo ok","timeout":999999999}`)
	if res.IsError || !strings.Contains(builtinResultText(t, res), "ok") {
		t.Fatalf("large timeout: %q (isError=%v)", builtinResultText(t, res), res.IsError)
	}
	// A workspace that disappeared makes starting the shell fail cleanly.
	gone := t.TempDir()
	goneTools := builtinTools(gone)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	res = callBuiltin(t, goneTools, "Bash", map[string]any{"command": "echo hi"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "failed to start") {
		t.Fatalf("start failure: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}
}

func TestBuiltinBashTimeoutAndProcessGroup(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	marker := filepath.Join(ws, "child-alive")
	command := fmt.Sprintf("(sleep 0.6; echo alive > %q) & echo $! > child.pid; wait", marker)
	start := time.Now()
	res := callBuiltin(t, tools, "Bash", map[string]any{"command": command, "timeout": 200})
	elapsed := time.Since(start)
	if !res.IsError {
		t.Fatalf("timeout must be an error result: %q", builtinResultText(t, res))
	}
	out := builtinResultText(t, res)
	if !strings.Contains(out, "timed out") || !strings.Contains(out, "killed process group") {
		t.Fatalf("timeout note missing from %q", out)
	}
	if !strings.Contains(out, "[exit code: 137") {
		t.Errorf("timeout result does not report the killed exit status: %q", out)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout returned after %v", elapsed)
	}
	if pid, err := os.ReadFile(filepath.Join(ws, "child.pid")); err != nil || strings.TrimSpace(string(pid)) == "" {
		t.Fatalf("background child pid was not recorded: %v (%q)", err, pid)
	}
	time.Sleep(700 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("background child survived the timeout and wrote %s", marker)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat marker: %v", err)
	}
}

func TestBuiltinBashCancellation(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	bash := builtinToolByName(t, tools, "Bash")
	marker := filepath.Join(ws, "cancel-marker")
	command := fmt.Sprintf("(sleep 0.6; echo alive > %q) & wait", marker)
	raw, err := json.Marshal(map[string]any{"command": command, "timeout": 30000})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, callErr := bash.Call(ctx, raw)
	elapsed := time.Since(start)
	if !errors.Is(callErr, context.Canceled) {
		t.Fatalf("cancellation error = %v, want context.Canceled", callErr)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("cancellation returned after %v", elapsed)
	}
	time.Sleep(650 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("process group survived context cancellation")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat marker: %v", err)
	}
	// An already-canceled context returns promptly without running the command.
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	start = time.Now()
	if _, err := bash.Call(canceled, json.RawMessage(`{"command":"sleep 5"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled context error = %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("pre-canceled call was slow: %v", time.Since(start))
	}
}

func TestBuiltinBashTruncation(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	command := `i=0; while [ $i -lt 4000 ]; do printf 'line-%04d-abcdefghij\n' "$i"; i=$((i+1)); done`
	res := callBuiltin(t, tools, "Bash", map[string]any{"command": command})
	if res.IsError {
		t.Fatalf("command failed: %s", builtinResultText(t, res))
	}
	out := builtinResultText(t, res)
	first := strings.Index(out, "line-0000-abcdefghij")
	note := strings.Index(out, "output truncated")
	last := strings.Index(out, "line-3999-abcdefghij")
	if first < 0 || last < 0 || note < 0 {
		t.Fatalf("truncated output lost head, tail or note:\n%s", out[:min(len(out), 500)])
	}
	if !(first < note && note < last) {
		t.Fatalf("expected head before note before tail (first=%d note=%d last=%d)", first, note, last)
	}
	if !strings.Contains(out, "bytes omitted from the middle") {
		t.Errorf("truncation note does not say what was omitted: %q", out[note:min(len(out), note+160)])
	}
	if len(out) > bashMaxOutput+2000 {
		t.Fatalf("output is too large: %d bytes", len(out))
	}
	if !strings.HasSuffix(out, "[exit code: 0]\n") {
		t.Fatalf("output does not end with the exit code: %q", out[len(out)-40:])
	}
}

func TestBuiltinWriteReadRoundtrip(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	content := "alpha\nbeta\ngamma\n"

	res := callBuiltin(t, tools, "Write", map[string]any{"file_path": "dir/sub/hello.txt", "content": content})
	if res.IsError {
		t.Fatalf("Write failed: %s", builtinResultText(t, res))
	}
	out := builtinResultText(t, res)
	if !strings.Contains(out, "17 bytes") || !strings.Contains(out, filepath.Join(ws, "dir/sub/hello.txt")) {
		t.Fatalf("Write result = %q", out)
	}
	path := filepath.Join(ws, "dir/sub/hello.txt")
	if data, err := os.ReadFile(path); err != nil || string(data) != content {
		t.Fatalf("file on disk = %q, %v", data, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("new file mode = %v, %v; want 0644", info.Mode().Perm(), err)
	}

	want := "1\talpha\n2\tbeta\n3\tgamma\n"
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "dir/sub/hello.txt"})
	if res.IsError || builtinResultText(t, res) != want {
		t.Fatalf("relative Read = %q (isError=%v), want %q", builtinResultText(t, res), res.IsError, want)
	}
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": path})
	if res.IsError || builtinResultText(t, res) != want {
		t.Fatalf("absolute Read = %q (isError=%v), want %q", builtinResultText(t, res), res.IsError, want)
	}

	// Overwriting preserves the existing mode.
	executable := filepath.Join(ws, "run.sh")
	builtinWriteFile(t, executable, "old\n", 0o755)
	res = callBuiltin(t, tools, "Write", map[string]any{"file_path": "run.sh", "content": "#!/bin/sh\necho ok\n"})
	if res.IsError {
		t.Fatalf("overwrite failed: %s", builtinResultText(t, res))
	}
	if info, err := os.Stat(executable); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("overwritten mode = %v, %v; want 0755", info.Mode().Perm(), err)
	}

	// Empty content is allowed and truncates the file.
	res = callBuiltin(t, tools, "Write", map[string]any{"file_path": "dir/sub/hello.txt", "content": ""})
	if res.IsError || !strings.Contains(builtinResultText(t, res), "0 bytes") {
		t.Fatalf("empty Write = %q (isError=%v)", builtinResultText(t, res), res.IsError)
	}
	if data, err := os.ReadFile(path); err != nil || len(data) != 0 {
		t.Fatalf("empty write left %q, %v", data, err)
	}
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "dir/sub/hello.txt"})
	if res.IsError || builtinResultText(t, res) != "" {
		t.Fatalf("Read of empty file = %q (isError=%v)", builtinResultText(t, res), res.IsError)
	}

	// Write errors are readable error results.
	res = callBuiltinRaw(t, writeTool(ws), `{"file_path":"x"}`)
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "content is required") {
		t.Fatalf("missing content: %q", builtinResultText(t, res))
	}
	res = callBuiltin(t, tools, "Write", map[string]any{"file_path": "dir", "content": "x"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "directory") {
		t.Fatalf("write to directory: %q", builtinResultText(t, res))
	}
	res = callBuiltinRaw(t, writeTool(ws), `{"file_path":"","content":"x"}`)
	if !res.IsError {
		t.Fatal("empty file_path should be an error")
	}
}

func TestBuiltinReadLineNumbersOffsetLimit(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	var ten strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&ten, "line%d\n", i)
	}
	builtinWriteFile(t, filepath.Join(ws, "ten.txt"), ten.String(), 0o644)

	res := callBuiltin(t, tools, "Read", map[string]any{"file_path": "ten.txt"})
	if res.IsError {
		t.Fatalf("Read failed: %s", builtinResultText(t, res))
	}
	var wantFull strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&wantFull, "%2d\tline%d\n", i, i)
	}
	if got := builtinResultText(t, res); got != wantFull.String() {
		t.Fatalf("full read:\n%q\nwant:\n%q", got, wantFull.String())
	}

	// With more lines remaining, an explicit limit still gets a truncation
	// note pointing at the next line.
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "ten.txt", "offset": 3, "limit": 2})
	wantWindow := "3\tline3\n4\tline4\n[truncated: showing lines 3-4; more lines remain. Pass offset=5 to read the next lines]\n"
	if res.IsError || builtinResultText(t, res) != wantWindow {
		t.Fatalf("offset/limit read = %q (isError=%v), want %q", builtinResultText(t, res), res.IsError, wantWindow)
	}
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "ten.txt", "offset": 10, "limit": 5})
	if res.IsError || builtinResultText(t, res) != "10\tline10\n" {
		t.Fatalf("tail read = %q (isError=%v)", builtinResultText(t, res), res.IsError)
	}

	// Limit with more lines remaining adds a truncation note suggesting offset.
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "ten.txt", "limit": 3})
	out := builtinResultText(t, res)
	if res.IsError {
		t.Fatalf("limited read failed: %s", out)
	}
	if !strings.HasPrefix(out, "1\tline1\n2\tline2\n3\tline3\n") {
		t.Fatalf("limited read starts %q", out)
	}
	if !strings.Contains(out, "more lines remain") || !strings.Contains(out, "offset=4") {
		t.Fatalf("limited read missing truncation note: %q", out)
	}

	// CRLF and a missing final newline are handled.
	builtinWriteFile(t, filepath.Join(ws, "crlf.txt"), "one\r\ntwo\r\n", 0o644)
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "crlf.txt"})
	if got := builtinResultText(t, res); res.IsError || got != "1\tone\n2\ttwo\n" {
		t.Fatalf("CRLF read = %q (isError=%v)", got, res.IsError)
	}
	builtinWriteFile(t, filepath.Join(ws, "tail.txt"), "a\nb", 0o644)
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "tail.txt"})
	if got := builtinResultText(t, res); res.IsError || got != "1\ta\n2\tb\n" {
		t.Fatalf("no-final-newline read = %q (isError=%v)", got, res.IsError)
	}

	// Offsets past the end report the line count.
	for _, tc := range []struct {
		offset int
		want   []string
	}{
		{11, []string{"offset 11", "10 lines"}},
		{99, []string{"offset 99", "10 lines"}},
	} {
		res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "ten.txt", "offset": tc.offset})
		msg := builtinResultText(t, res)
		if !res.IsError {
			t.Errorf("offset %d should be an error, got %q", tc.offset, msg)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(msg, w) {
				t.Errorf("offset %d error %q missing %q", tc.offset, msg, w)
			}
		}
	}

	// Empty files are readable, and an offset past the end of an empty file
	// says so.
	builtinWriteFile(t, filepath.Join(ws, "empty.txt"), "", 0o644)
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "empty.txt"})
	if res.IsError || builtinResultText(t, res) != "" {
		t.Fatalf("empty file read = %q (isError=%v)", builtinResultText(t, res), res.IsError)
	}
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "empty.txt", "offset": 2})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "0 lines") {
		t.Fatalf("offset past empty file: %q", builtinResultText(t, res))
	}

	// Bad arguments are error results, not Go errors.
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "ten.txt", "offset": 0})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "offset") {
		t.Fatalf("offset 0: %q", builtinResultText(t, res))
	}
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "ten.txt", "limit": 0})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "limit") {
		t.Fatalf("limit 0: %q", builtinResultText(t, res))
	}
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "ten.txt", "offset": 2.5})
	if !res.IsError {
		t.Fatal("fractional offset should be an error")
	}
}

func TestBuiltinReadTruncation(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)

	// More than 2000 lines: the default read stops at 2000 and says so.
	var many strings.Builder
	for i := 1; i <= 2100; i++ {
		fmt.Fprintf(&many, "row %d\n", i)
	}
	builtinWriteFile(t, filepath.Join(ws, "many.txt"), many.String(), 0o644)
	res := callBuiltin(t, tools, "Read", map[string]any{"file_path": "many.txt"})
	if res.IsError {
		t.Fatalf("Read failed: %s", builtinResultText(t, res))
	}
	out := builtinResultText(t, res)
	if len(out) > readMaxBytes {
		t.Fatalf("read output is %d bytes, over the %d cap", len(out), readMaxBytes)
	}
	if !strings.HasPrefix(out, "   1\trow 1\n") {
		t.Fatalf("full read should right-align to width 4: %q", out[:min(len(out), 40)])
	}
	if !strings.Contains(out, "2000\trow 2000\n") || strings.Contains(out, "\trow 2001\n") {
		t.Fatalf("full read did not stop at line 2000")
	}
	if !strings.Contains(out, "more lines remain") || !strings.Contains(out, "offset=2001") {
		t.Fatalf("full read missing truncation note: %q", out[len(out)-160:])
	}

	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "many.txt", "offset": 2001})
	out = builtinResultText(t, res)
	if res.IsError {
		t.Fatalf("second read failed: %s", out)
	}
	if !strings.Contains(out, "2001\trow 2001\n") || !strings.Contains(out, "2100\trow 2100\n") {
		t.Fatalf("tail read did not include the remaining lines: %q", out)
	}
	if strings.Contains(out, "truncated") {
		t.Fatalf("tail read should not be truncated: %q", out[len(out)-160:])
	}

	// Byte cap: 150 lines of about 3000 bytes exceed 256 KiB.
	var big strings.Builder
	for i := 0; i < 150; i++ {
		fmt.Fprintf(&big, "%03d:%s\n", i, strings.Repeat("x", 2995))
	}
	builtinWriteFile(t, filepath.Join(ws, "big.txt"), big.String(), 0o644)
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "big.txt"})
	if res.IsError {
		t.Fatalf("big Read failed: %s", builtinResultText(t, res))
	}
	out = builtinResultText(t, res)
	if len(out) > readMaxBytes {
		t.Fatalf("byte-capped read is %d bytes, over %d", len(out), readMaxBytes)
	}
	if !utf8.ValidString(out) {
		t.Fatal("byte-capped read produced invalid UTF-8")
	}
	if !strings.Contains(out, "256 KiB") || !strings.Contains(out, "offset=") {
		t.Fatalf("byte-capped read missing note: %q", out[len(out)-200:])
	}

	// A single line longer than the byte cap is cut at a rune boundary and
	// points at the following line.
	builtinWriteFile(t, filepath.Join(ws, "long.txt"), strings.Repeat("é", 150000)+"\nsecond\n", 0o644)
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "long.txt"})
	if res.IsError {
		t.Fatalf("long-line Read failed: %s", builtinResultText(t, res))
	}
	out = builtinResultText(t, res)
	if len(out) > readMaxBytes {
		t.Fatalf("long-line read is %d bytes, over %d", len(out), readMaxBytes)
	}
	if !utf8.ValidString(out) {
		t.Fatal("long-line read produced invalid UTF-8")
	}
	if !strings.HasPrefix(out, "1\téé") {
		t.Fatalf("long-line read does not start with line 1 content: %q", out[:min(len(out), 40)])
	}
	if !strings.Contains(out, "line 1 is too long") || !strings.Contains(out, "offset=2") {
		t.Fatalf("long-line read missing note: %q", out[len(out)-200:])
	}
}

func TestBuiltinReadBinaryAndErrors(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)

	builtinWriteFile(t, filepath.Join(ws, "bin.dat"), "hello\x00world", 0o644)
	res := callBuiltin(t, tools, "Read", map[string]any{"file_path": "bin.dat"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "binary") {
		t.Fatalf("NUL binary: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}

	builtinWriteFile(t, filepath.Join(ws, "ctrl.dat"), string(bytes.Repeat([]byte{0x01, 0x02, 0x03}, 100)), 0o644)
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "ctrl.dat"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "binary") {
		t.Fatalf("control-char binary: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}

	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "nope.txt"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "does not exist") {
		t.Fatalf("missing file: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}

	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "."})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "directory") {
		t.Fatalf("directory read: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}

	// A FIFO must be rejected rather than blocking the read.
	fifo := filepath.Join(ws, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err == nil {
		res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "fifo"})
		if !res.IsError || !strings.Contains(builtinResultText(t, res), "not a regular file") {
			t.Fatalf("FIFO read: isError=%v out=%q", res.IsError, builtinResultText(t, res))
		}
		// A symlink to a FIFO is resolved by stat first and also rejected
		// without blocking on open.
		if err := os.Symlink("fifo", filepath.Join(ws, "fifo-link")); err == nil {
			res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "fifo-link"})
			if !res.IsError || !strings.Contains(builtinResultText(t, res), "not a regular file") {
				t.Fatalf("FIFO symlink read: isError=%v out=%q", res.IsError, builtinResultText(t, res))
			}
		}
	}

	// Symlinks to regular files and directories are followed.
	builtinWriteFile(t, filepath.Join(ws, "real.txt"), "linked\n", 0o644)
	if err := os.Symlink("real.txt", filepath.Join(ws, "link.txt")); err == nil {
		res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "link.txt"})
		if res.IsError || builtinResultText(t, res) != "1\tlinked\n" {
			t.Fatalf("symlink read: isError=%v out=%q", res.IsError, builtinResultText(t, res))
		}
	}
	if err := os.MkdirAll(filepath.Join(ws, "realdir"), 0o755); err == nil {
		if err := os.Symlink("realdir", filepath.Join(ws, "dirlink")); err == nil {
			res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "dirlink"})
			if !res.IsError || !strings.Contains(builtinResultText(t, res), "directory") {
				t.Fatalf("directory symlink read: isError=%v out=%q", res.IsError, builtinResultText(t, res))
			}
		}
	}

	// Invalid argument shapes return error results.
	read := builtinToolByName(t, tools, "Read")
	for _, raw := range []string{`{}`, `{"file_path":""}`, `{"file_path":42}`, `{"file_path":"x","offset":"2"}`, `[1,2]`, `not json`} {
		res := callBuiltinRaw(t, read, raw)
		if !res.IsError {
			t.Errorf("args %s: expected an error result, got %q", raw, builtinResultText(t, res))
		}
	}

	// An image extension with non-image content is a clear error.
	builtinWriteFile(t, filepath.Join(ws, "fake.png"), "not an image", 0o644)
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "fake.png"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "not a supported image") {
		t.Fatalf("fake png: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}

	// A .pdf extension with non-PDF content is rejected clearly.
	builtinWriteFile(t, filepath.Join(ws, "fake.pdf"), "plain text", 0o644)
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "fake.pdf"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "PDF") {
		t.Fatalf("fake pdf: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}
}

func TestBuiltinReadImage(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	if detectImageType(png) != "image/png" {
		t.Fatal("PNG fixture has no PNG magic")
	}
	observeImage := func(name, wantMedia string, wantData []byte) {
		t.Helper()
		res := callBuiltin(t, tools, "Read", map[string]any{"file_path": name})
		if res.IsError {
			t.Fatalf("Read %s failed: %s", name, builtinResultText(t, res))
		}
		var texts, images int
		for _, p := range res.Content {
			switch p.Type {
			case "text":
				texts++
				if !strings.Contains(p.Text, wantMedia) {
					t.Errorf("%s text note %q does not mention %s", name, p.Text, wantMedia)
				}
			case "image":
				images++
				if p.MediaType != wantMedia {
					t.Errorf("%s media type = %q, want %q", name, p.MediaType, wantMedia)
				}
				data, err := base64.StdEncoding.DecodeString(p.Data)
				if err != nil {
					t.Errorf("%s base64 data is invalid: %v", name, err)
					continue
				}
				if wantData != nil && !bytes.Equal(data, wantData) {
					t.Errorf("%s image data does not round-trip", name)
				}
			default:
				t.Errorf("%s returned unexpected part type %q", name, p.Type)
			}
		}
		if texts != 1 || images != 1 {
			t.Fatalf("%s returned %d text and %d image parts, want 1 and 1", name, texts, images)
		}
	}

	builtinWriteFile(t, filepath.Join(ws, "pixel.png"), string(png), 0o644)
	observeImage("pixel.png", "image/png", png)

	// Content sniffing works even with an unrelated extension.
	builtinWriteFile(t, filepath.Join(ws, "pixel.bin"), string(png), 0o644)
	observeImage("pixel.bin", "image/png", png)

	extra := []struct {
		name  string
		data  []byte
		media string
	}{
		{"a.gif", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), "image/gif"},
		{"a.jpg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}, "image/jpeg"},
		{"a.webp", []byte("RIFF\x1a\x00\x00\x00WEBPVP8 "), "image/webp"},
	}
	for _, tc := range extra {
		builtinWriteFile(t, filepath.Join(ws, tc.name), string(tc.data), 0o644)
		observeImage(tc.name, tc.media, tc.data)
	}

	// Images larger than 5 MiB are rejected without base64-encoding them.
	huge := append([]byte(nil), png...)
	huge = append(huge, make([]byte, readMaxImageBytes-len(huge)+1)...)
	builtinWriteFile(t, filepath.Join(ws, "huge.png"), string(huge), 0o644)
	res := callBuiltin(t, tools, "Read", map[string]any{"file_path": "huge.png"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "image limit") {
		t.Fatalf("oversized image: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}
}

// buildTestPDF builds a small one-page PDF with the given lines of text.
func buildTestPDF(lines []string) []byte {
	var content strings.Builder
	content.WriteString("BT\n/F1 12 Tf\n72 720 Td\n")
	escape := strings.NewReplacer("\\", "\\\\", "(", "\\(", ")", "\\)")
	for i, line := range lines {
		if i > 0 {
			content.WriteString("T*\n")
		}
		content.WriteString("(" + escape.Replace(line) + ") Tj\n")
	}
	content.WriteString("ET\n")
	stream := content.String()
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs)+1)
	for i, o := range objs {
		offsets[i+1] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n", len(objs)+1)
	b.WriteString("0000000000 65535 f \n")
	for _, off := range offsets[1:] {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return b.Bytes()
}

func TestBuiltinReadPDF(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	pdfData := buildTestPDF([]string{"Hello PDF", "second line 42"})
	builtinWriteFile(t, filepath.Join(ws, "doc.pdf"), string(pdfData), 0o644)

	res := callBuiltin(t, tools, "Read", map[string]any{"file_path": "doc.pdf"})
	if res.IsError {
		t.Fatalf("PDF read failed: %s", builtinResultText(t, res))
	}
	out := builtinResultText(t, res)
	for _, want := range []string{"1\tHello PDF\n", "2\tsecond line 42\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("PDF output %q missing %q", out, want)
		}
	}

	// Offset and limit work on extracted PDF lines too.
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "doc.pdf", "offset": 2})
	if res.IsError || !strings.Contains(builtinResultText(t, res), "second line 42") || strings.Contains(builtinResultText(t, res), "Hello PDF") {
		t.Fatalf("PDF offset read = %q (isError=%v)", builtinResultText(t, res), res.IsError)
	}
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "doc.pdf", "offset": 99})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "past the end") {
		t.Fatalf("PDF offset past end: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}

	// PDFs are detected by content, not only by extension.
	builtinWriteFile(t, filepath.Join(ws, "doc.bin"), string(pdfData), 0o644)
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "doc.bin"})
	if res.IsError || !strings.Contains(builtinResultText(t, res), "Hello PDF") {
		t.Fatalf("content-sniffed PDF: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}

	// A corrupt PDF is a readable error result; the agent process must not panic.
	builtinWriteFile(t, filepath.Join(ws, "bad.pdf"), "%PDF-1.4\nnot really a pdf\n", 0o644)
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "bad.pdf"})
	if !res.IsError {
		t.Fatalf("corrupt PDF should be an error: %q", builtinResultText(t, res))
	}
	if msg := builtinResultText(t, res); !strings.Contains(msg, "PDF") {
		t.Errorf("corrupt PDF error does not mention PDF: %q", msg)
	}

	// A PDF with no text explains that instead of returning an empty result.
	builtinWriteFile(t, filepath.Join(ws, "empty.pdf"), string(buildTestPDF(nil)), 0o644)
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "empty.pdf"})
	if res.IsError || !strings.Contains(builtinResultText(t, res), "no extractable text") {
		t.Fatalf("empty PDF: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}
}

func TestBuiltinEdit(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	path := filepath.Join(ws, "edit.txt")
	builtinWriteFile(t, path, "foo bar foo\n", 0o600)

	// Ambiguous match is refused with a count and a hint.
	res := callBuiltin(t, tools, "Edit", map[string]any{"file_path": "edit.txt", "old_string": "foo", "new_string": "baz"})
	if !res.IsError {
		t.Fatalf("ambiguous edit should fail, got %q", builtinResultText(t, res))
	}
	msg := builtinResultText(t, res)
	if !strings.Contains(msg, "2 times") || !strings.Contains(msg, "replace_all") {
		t.Fatalf("ambiguous edit error = %q", msg)
	}
	if data, _ := os.ReadFile(path); string(data) != "foo bar foo\n" {
		t.Fatalf("file changed after refused edit: %q", data)
	}

	res = callBuiltin(t, tools, "Edit", map[string]any{"file_path": "edit.txt", "old_string": "foo", "new_string": "baz", "replace_all": true})
	if res.IsError {
		t.Fatalf("replace_all failed: %s", builtinResultText(t, res))
	}
	if msg := builtinResultText(t, res); !strings.Contains(msg, "2 occurrences") {
		t.Fatalf("replace_all result = %q", msg)
	}
	if data, _ := os.ReadFile(path); string(data) != "baz bar baz\n" {
		t.Fatalf("file after replace_all = %q", data)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode after edit = %v, %v; want 0600", info.Mode().Perm(), err)
	}

	res = callBuiltin(t, tools, "Edit", map[string]any{"file_path": "edit.txt", "old_string": "bar", "new_string": "qux"})
	if res.IsError || !strings.Contains(builtinResultText(t, res), "1 occurrence") {
		t.Fatalf("unique edit: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}
	if data, _ := os.ReadFile(path); string(data) != "baz qux baz\n" {
		t.Fatalf("file after unique edit = %q", data)
	}

	// A missing old_string explains there is no match.
	res = callBuiltin(t, tools, "Edit", map[string]any{"file_path": "edit.txt", "old_string": "missing", "new_string": "x"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "not found") {
		t.Fatalf("missing old_string: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}

	// Empty old_string and missing new_string are refused.
	res = callBuiltin(t, tools, "Edit", map[string]any{"file_path": "edit.txt", "old_string": "", "new_string": "x"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "old_string") {
		t.Fatalf("empty old_string: %q", builtinResultText(t, res))
	}
	res = callBuiltinRaw(t, editTool(ws), `{"file_path":"edit.txt","old_string":"baz"}`)
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "new_string") {
		t.Fatalf("missing new_string: %q", builtinResultText(t, res))
	}

	// Empty new_string deletes the matched text.
	res = callBuiltin(t, tools, "Edit", map[string]any{"file_path": "edit.txt", "old_string": "qux ", "new_string": ""})
	if res.IsError {
		t.Fatalf("delete edit failed: %s", builtinResultText(t, res))
	}
	if data, _ := os.ReadFile(path); string(data) != "baz baz\n" {
		t.Fatalf("file after delete edit = %q", data)
	}

	// Executable permissions are preserved.
	exe := filepath.Join(ws, "run.sh")
	builtinWriteFile(t, exe, "#!/bin/sh\necho old\n", 0o755)
	res = callBuiltin(t, tools, "Edit", map[string]any{"file_path": "run.sh", "old_string": "old", "new_string": "new"})
	if res.IsError {
		t.Fatalf("executable edit failed: %s", builtinResultText(t, res))
	}
	if info, err := os.Stat(exe); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("mode after executable edit = %v, %v; want 0755", info.Mode().Perm(), err)
	}

	// Missing files, directories and bad types are readable errors.
	res = callBuiltin(t, tools, "Edit", map[string]any{"file_path": "nope.txt", "old_string": "a", "new_string": "b"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "does not exist") {
		t.Fatalf("missing file edit: %q", builtinResultText(t, res))
	}
	res = callBuiltin(t, tools, "Edit", map[string]any{"file_path": ".", "old_string": "a", "new_string": "b"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "directory") {
		t.Fatalf("directory edit: %q", builtinResultText(t, res))
	}
	res = callBuiltinRaw(t, editTool(ws), `{"file_path":"edit.txt","old_string":"baz","new_string":5}`)
	if !res.IsError {
		t.Fatal("non-string new_string should be an error")
	}
}

func TestBuiltinGlob(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	files := []string{
		"a.go", "b.txt", "docs/readme.md",
		"src/main.go", "src/util/helper.go", "src/util/helper_test.go",
		"src/nested/deep/x.go", "src/data.json",
		".git/config", ".git/objects/obj.go",
	}
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i, f := range files {
		p := filepath.Join(ws, filepath.FromSlash(f))
		builtinWriteFile(t, p, "x", 0o644)
		mt := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	glob := func(args map[string]any) string {
		t.Helper()
		res := callBuiltin(t, tools, "Glob", args)
		if res.IsError {
			t.Fatalf("Glob %v failed: %s", args, builtinResultText(t, res))
		}
		return builtinResultText(t, res)
	}
	check := func(name, got string, want []string) {
		t.Helper()
		if lines := builtinLines(got); !slices.Equal(lines, want) {
			t.Errorf("%s:\n got %q\nwant %q", name, lines, want)
		}
	}

	// ** matches recursively, skips .git, and sorts newest first.
	check("**/*.go", glob(map[string]any{"pattern": "**/*.go"}), []string{
		"src/nested/deep/x.go",
		"src/util/helper_test.go",
		"src/util/helper.go",
		"src/main.go",
		"a.go",
	})
	// Paths are relative to the search directory when path is given.
	check("path=src **/*.go", glob(map[string]any{"pattern": "**/*.go", "path": "src"}), []string{
		"nested/deep/x.go",
		"util/helper_test.go",
		"util/helper.go",
		"main.go",
	})
	check("absolute path", glob(map[string]any{"pattern": "*.go", "path": ws}), []string{"a.go"})
	check("*.go", glob(map[string]any{"pattern": "*.go"}), []string{"a.go"})
	check("src/**", glob(map[string]any{"pattern": "src/**"}), []string{
		"src/data.json",
		"src/nested/deep/x.go",
		"src/util/helper_test.go",
		"src/util/helper.go",
		"src/main.go",
	})
	check("**/util/*.go", glob(map[string]any{"pattern": "**/util/*.go"}), []string{
		"src/util/helper_test.go",
		"src/util/helper.go",
	})
	check("braces", glob(map[string]any{"pattern": "src/{main.go,util/*.go}"}), []string{
		"src/util/helper_test.go",
		"src/util/helper.go",
		"src/main.go",
	})
	check("braces extension", glob(map[string]any{"pattern": "**/*.{go,md}"}), []string{
		"src/nested/deep/x.go",
		"src/util/helper_test.go",
		"src/util/helper.go",
		"src/main.go",
		"docs/readme.md",
		"a.go",
	})
	check("char class", glob(map[string]any{"pattern": "src/util/helper_[a-z]*.go"}), []string{"src/util/helper_test.go"})
	check("negated class", glob(map[string]any{"pattern": "src/data.[!g]son"}), []string{"src/data.json"})
	check("question mark", glob(map[string]any{"pattern": "src/mai?.go"}), []string{"src/main.go"})
	check("class star", glob(map[string]any{"pattern": "src/[a-z]*.go"}), []string{"src/main.go"})
	check("dot-prefixed", glob(map[string]any{"pattern": "./src/*.go"}), []string{"src/main.go"})

	// Invalid patterns are errors.
	for _, pat := range []string{"[", "{a,b", "[z-a]", "/abs/*.go", "a//", "..", "../*.go", "a/./b", "src/*/", "{a,b}/"} {
		res := callBuiltin(t, tools, "Glob", map[string]any{"pattern": pat})
		if !res.IsError {
			t.Errorf("pattern %q should be an error, got %q", pat, builtinResultText(t, res))
		}
	}
	res := callBuiltin(t, tools, "Glob", map[string]any{"pattern": "*.zzz"})
	if res.IsError || !strings.Contains(builtinResultText(t, res), "No files match") {
		t.Fatalf("no-match Glob: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}
	res = callBuiltin(t, tools, "Glob", map[string]any{"pattern": "*", "path": "a.go"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "not a directory") {
		t.Fatalf("Glob on file path: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}
	res = callBuiltin(t, tools, "Glob", map[string]any{"pattern": "*", "path": "missing"})
	if !res.IsError || !strings.Contains(builtinResultText(t, res), "does not exist") {
		t.Fatalf("Glob on missing path: isError=%v out=%q", res.IsError, builtinResultText(t, res))
	}
	res = callBuiltinRaw(t, globTool(ws), `{"pattern":123}`)
	if !res.IsError {
		t.Fatal("non-string Glob pattern should be an error")
	}
}

func TestBuiltinGlobCap(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	for i := 0; i < 510; i++ {
		builtinWriteFile(t, filepath.Join(ws, fmt.Sprintf("f%03d.txt", i)), "", 0o644)
	}
	res := callBuiltin(t, tools, "Glob", map[string]any{"pattern": "*.txt"})
	if res.IsError {
		t.Fatalf("Glob failed: %s", builtinResultText(t, res))
	}
	out := builtinResultText(t, res)
	lines := builtinLines(out)
	count := 0
	for _, line := range lines {
		if strings.HasSuffix(line, ".txt") {
			count++
		}
	}
	if count != maxGlobResults {
		t.Fatalf("Glob returned %d files, want the cap %d", count, maxGlobResults)
	}
	if !strings.Contains(out, "showing the 500 newest of 510 matches") {
		t.Fatalf("Glob cap note missing: %q", out[len(out)-140:])
	}
}

func TestBuiltinGrep(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	write := func(rel, content string) {
		builtinWriteFile(t, filepath.Join(ws, filepath.FromSlash(rel)), content, 0o644)
	}
	write("a.go", "package main\nfunc hello() {}\nfunc HELLO() {}\n// TODO fix\n")
	write("b.txt", "hello world\nTODO: thing\n")
	write("sub/c.go", "package sub\nfunc Hello() {}\n")
	write("multi.txt", "match one\nmatch two\nmatch three\nnomatch\nmatch four\n")
	write(".git/config", "TODO\nhello\n")
	write("bin.dat", "\x00hello TODO\n")
	write("big.log", "hello big\n"+strings.Repeat("a", grepMaxFileBytes+10))

	grep := func(args map[string]any) (llm.ToolResult, string) {
		t.Helper()
		res := callBuiltin(t, tools, "Grep", args)
		return res, builtinResultText(t, res)
	}

	// Default content mode: only text files in scope, .git and binary files
	// and oversized files skipped.
	res, out := grep(map[string]any{"pattern": "hello"})
	if res.IsError {
		t.Fatalf("Grep failed: %s", out)
	}
	if want := "a.go:2:func hello() {}\nb.txt:1:hello world\n"; out != want {
		t.Fatalf("default Grep =\n%q\nwant\n%q", out, want)
	}

	res, out = grep(map[string]any{"pattern": "hello", "case_insensitive": true})
	want := "a.go:2:func hello() {}\na.go:3:func HELLO() {}\nb.txt:1:hello world\nsub/c.go:2:func Hello() {}\n"
	if res.IsError || out != want {
		t.Fatalf("case-insensitive Grep = %q (isError=%v), want %q", out, res.IsError, want)
	}

	res, out = grep(map[string]any{"pattern": `func\s+\w+\(\)`})
	want = "a.go:2:func hello() {}\na.go:3:func HELLO() {}\nsub/c.go:2:func Hello() {}\n"
	if res.IsError || out != want {
		t.Fatalf("regex Grep = %q (isError=%v), want %q", out, res.IsError, want)
	}

	res, out = grep(map[string]any{"pattern": "TODO"})
	if want := "a.go:4:// TODO fix\nb.txt:2:TODO: thing\n"; res.IsError || out != want {
		t.Fatalf("TODO Grep = %q (isError=%v), want %q", out, res.IsError, want)
	}

	// Output modes.
	res, out = grep(map[string]any{"pattern": "hello", "output_mode": "files_with_matches"})
	if want := "a.go\nb.txt\n"; res.IsError || out != want {
		t.Fatalf("files_with_matches = %q (isError=%v), want %q", out, res.IsError, want)
	}
	res, out = grep(map[string]any{"pattern": "hello", "output_mode": "files_with_matches", "case_insensitive": true})
	if want := "a.go\nb.txt\nsub/c.go\n"; res.IsError || out != want {
		t.Fatalf("files_with_matches ci = %q, want %q", out, want)
	}
	res, out = grep(map[string]any{"pattern": "hello", "output_mode": "count"})
	if want := "a.go:1\nb.txt:1\n"; res.IsError || out != want {
		t.Fatalf("count = %q, want %q", out, want)
	}
	res, out = grep(map[string]any{"pattern": "^match", "path": "multi.txt", "output_mode": "count"})
	if want := "multi.txt:4\n"; res.IsError || out != want {
		t.Fatalf("count on file = %q (isError=%v), want %q", out, res.IsError, want)
	}

	// Glob filters.
	res, out = grep(map[string]any{"pattern": "hello", "glob": "*.go"})
	if want := "a.go:2:func hello() {}\n"; res.IsError || out != want {
		t.Fatalf("glob *.go = %q, want %q", out, want)
	}
	res, out = grep(map[string]any{"pattern": "hello", "glob": "*.go", "case_insensitive": true})
	if want := "a.go:2:func hello() {}\na.go:3:func HELLO() {}\nsub/c.go:2:func Hello() {}\n"; res.IsError || out != want {
		t.Fatalf("glob *.go ci = %q, want %q", out, want)
	}
	res, out = grep(map[string]any{"pattern": "hello", "glob": "*.{go,txt}"})
	if want := "a.go:2:func hello() {}\nb.txt:1:hello world\n"; res.IsError || out != want {
		t.Fatalf("glob braces = %q, want %q", out, want)
	}
	res, out = grep(map[string]any{"pattern": "hello", "path": "sub", "glob": "**/*.go", "case_insensitive": true})
	if want := "sub/c.go:2:func Hello() {}\n"; res.IsError || out != want {
		t.Fatalf("glob relative to search dir = %q, want %q", out, want)
	}
	res, out = grep(map[string]any{"pattern": "hello", "path": "b.txt", "glob": "*.go"})
	if res.IsError || !strings.Contains(out, "No matches found") {
		t.Fatalf("glob excluding explicit file: isError=%v out=%q", res.IsError, out)
	}

	// Explicit file paths.
	res, out = grep(map[string]any{"pattern": "hello", "path": "b.txt"})
	if want := "b.txt:1:hello world\n"; res.IsError || out != want {
		t.Fatalf("explicit file Grep = %q (isError=%v), want %q", out, res.IsError, want)
	}
	res, out = grep(map[string]any{"pattern": "hello", "path": "bin.dat"})
	if !res.IsError || !strings.Contains(out, "binary") {
		t.Fatalf("explicit binary file: isError=%v out=%q", res.IsError, out)
	}
	res, out = grep(map[string]any{"pattern": "hello", "path": "big.log"})
	if !res.IsError || !strings.Contains(out, "search limit") {
		t.Fatalf("explicit oversized file: isError=%v out=%q", res.IsError, out)
	}

	// No matches is a normal result, with a note about skipped files.
	res, out = grep(map[string]any{"pattern": "nothing-here"})
	if res.IsError || !strings.Contains(out, "No matches found") {
		t.Fatalf("no matches: isError=%v out=%q", res.IsError, out)
	}
	if !strings.Contains(out, "Skipped") || !strings.Contains(out, "binary") || !strings.Contains(out, "MiB") {
		t.Fatalf("no-match result does not mention skipped files: %q", out)
	}

	// Readable errors for bad paths and arguments.
	res, out = grep(map[string]any{"pattern": "x", "path": "missing"})
	if !res.IsError || !strings.Contains(out, "does not exist") {
		t.Fatalf("missing path: isError=%v out=%q", res.IsError, out)
	}
	bad := []map[string]any{
		{"pattern": ""},
		{"pattern": "("},
		{"pattern": "x", "output_mode": "bogus"},
		{"pattern": "x", "glob": "["},
		{"pattern": "x", "context": -1},
		{"pattern": "x", "context": 100},
		{"pattern": "x", "head_limit": -1},
	}
	for _, args := range bad {
		res, out := grep(args)
		if !res.IsError {
			t.Errorf("Grep %v should be an error, got %q", args, out)
		}
	}
	res = callBuiltinRaw(t, grepTool(ws), `{"pattern":123}`)
	if !res.IsError {
		t.Fatal("non-string Grep pattern should be an error")
	}
}

func TestBuiltinGrepContextAndLimits(t *testing.T) {
	ws := t.TempDir()
	tools := builtinTools(ws)
	var nums strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&nums, "line%d\n", i)
	}
	builtinWriteFile(t, filepath.Join(ws, "nums.txt"), nums.String(), 0o644)

	res := callBuiltin(t, tools, "Grep", map[string]any{"pattern": `line(4|9)`, "path": "nums.txt", "context": 1})
	if res.IsError {
		t.Fatalf("context Grep failed: %s", builtinResultText(t, res))
	}
	want := "nums.txt-3-line3\nnums.txt:4:line4\nnums.txt-5-line5\nnums.txt-8-line8\nnums.txt:9:line9\nnums.txt-10-line10\n"
	if got := builtinResultText(t, res); got != want {
		t.Fatalf("context output:\n%q\nwant:\n%q", got, want)
	}
	// Adjacent matches merge into one context span.
	res = callBuiltin(t, tools, "Grep", map[string]any{"pattern": `line(4|5)`, "path": "nums.txt", "context": 1})
	want = "nums.txt-3-line3\nnums.txt:4:line4\nnums.txt:5:line5\nnums.txt-6-line6\n"
	if got := builtinResultText(t, res); res.IsError || got != want {
		t.Fatalf("merged context output:\n%q\nwant:\n%q", got, want)
	}

	// head_limit caps content lines and notes when more results exist.
	res = callBuiltin(t, tools, "Grep", map[string]any{"pattern": "line", "path": "nums.txt", "head_limit": 3})
	want = "nums.txt:1:line1\nnums.txt:2:line2\nnums.txt:3:line3\n[truncated: showing the first 3 results; narrow the search or raise head_limit]\n"
	if got := builtinResultText(t, res); res.IsError || got != want {
		t.Fatalf("head_limit output:\n%q\nwant:\n%q", got, want)
	}
	// When the limit matches the number of results exactly there is no note.
	res = callBuiltin(t, tools, "Grep", map[string]any{"pattern": `^line(1|2)$`, "path": "nums.txt", "head_limit": 2})
	if got := builtinResultText(t, res); res.IsError || got != "nums.txt:1:line1\nnums.txt:2:line2\n" {
		t.Fatalf("exact head_limit output = %q", got)
	}

	// head_limit and truncation note for files_with_matches and count.
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		builtinWriteFile(t, filepath.Join(ws, "hits", name), "hit\n", 0o644)
	}
	res = callBuiltin(t, tools, "Grep", map[string]any{"pattern": "hit", "path": "hits", "output_mode": "files_with_matches", "head_limit": 2})
	want = "hits/a.txt\nhits/b.txt\n[truncated: showing the first 2 results; narrow the search or raise head_limit]\n"
	if got := builtinResultText(t, res); res.IsError || got != want {
		t.Fatalf("files_with_matches head_limit:\n%q\nwant:\n%q", got, want)
	}
	res = callBuiltin(t, tools, "Grep", map[string]any{"pattern": "hit", "path": "hits", "output_mode": "count", "head_limit": 2})
	want = "hits/a.txt:1\nhits/b.txt:1\n[truncated: showing the first 2 results; narrow the search or raise head_limit]\n"
	if got := builtinResultText(t, res); res.IsError || got != want {
		t.Fatalf("count head_limit:\n%q\nwant:\n%q", got, want)
	}

	// The output-size cap kicks in on long matching lines with a note.
	longLine := "match " + strings.Repeat("z", 2500)
	var bigBody strings.Builder
	for i := 0; i < 100; i++ {
		bigBody.WriteString(longLine)
		bigBody.WriteByte('\n')
	}
	builtinWriteFile(t, filepath.Join(ws, "big.txt"), bigBody.String(), 0o644)
	res = callBuiltin(t, tools, "Grep", map[string]any{"pattern": "match", "path": "big.txt"})
	if res.IsError {
		t.Fatalf("big Grep failed: %s", builtinResultText(t, res))
	}
	out := builtinResultText(t, res)
	if len(out) > grepMaxOutput {
		t.Fatalf("Grep output is %d bytes, over the %d cap", len(out), grepMaxOutput)
	}
	if !utf8.ValidString(out) {
		t.Fatal("Grep output is not valid UTF-8")
	}
	if !strings.Contains(out, "line truncated") {
		t.Errorf("long lines were not marked as truncated")
	}
	if !strings.Contains(out, "output truncated at the 60 KiB limit") {
		t.Fatalf("size-cap note missing: %q", out[len(out)-140:])
	}

	// The default head_limit is 250.
	var many strings.Builder
	for i := 0; i < 260; i++ {
		fmt.Fprintf(&many, "hit %d\n", i)
	}
	builtinWriteFile(t, filepath.Join(ws, "many.txt"), many.String(), 0o644)
	res = callBuiltin(t, tools, "Grep", map[string]any{"pattern": "hit", "path": "many.txt"})
	out = builtinResultText(t, res)
	if res.IsError {
		t.Fatalf("default-limit Grep failed: %s", out)
	}
	if !strings.Contains(out, "showing the first 250 results") {
		t.Fatalf("default limit note missing: %q", out[len(out)-140:])
	}
	if lines := builtinLines(out); len(lines) != 251 {
		t.Fatalf("default limit produced %d lines, want 250 results + note", len(lines))
	}
}

func TestBuiltinPathResolution(t *testing.T) {
	outer := t.TempDir()
	ws := filepath.Join(outer, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	tools := builtinTools(ws)

	// Relative paths resolve against the workspace, not the test process cwd.
	res := callBuiltin(t, tools, "Write", map[string]any{"file_path": "sub/rel.txt", "content": "rel\n"})
	if res.IsError {
		t.Fatalf("relative Write failed: %s", builtinResultText(t, res))
	}
	if _, err := os.Stat(filepath.Join(ws, "sub/rel.txt")); err != nil {
		t.Fatalf("relative Write did not land in the workspace: %v", err)
	}

	// Absolute paths outside the workspace are allowed.
	outside := filepath.Join(outer, "other", "abs.txt")
	res = callBuiltin(t, tools, "Write", map[string]any{"file_path": outside, "content": "abs\n"})
	if res.IsError {
		t.Fatalf("absolute Write failed: %s", builtinResultText(t, res))
	}
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": outside})
	if res.IsError || builtinResultText(t, res) != "1\tabs\n" {
		t.Fatalf("absolute Read = %q (isError=%v)", builtinResultText(t, res), res.IsError)
	}
	res = callBuiltin(t, tools, "Read", map[string]any{"file_path": "abs.txt"})
	if !res.IsError {
		t.Fatalf("relative Read unexpectedly found a file outside the workspace: %q", builtinResultText(t, res))
	}

	// Grep outside the workspace reports absolute paths.
	otherFile := filepath.Join(outer, "other", "search.txt")
	builtinWriteFile(t, otherFile, "needle\n", 0o644)
	res = callBuiltin(t, tools, "Grep", map[string]any{"pattern": "needle", "path": otherFile})
	if res.IsError || builtinResultText(t, res) != otherFile+":1:needle\n" {
		t.Fatalf("outside Grep = %q (isError=%v)", builtinResultText(t, res), res.IsError)
	}

	// Glob resolves its path argument against the workspace and keeps paths
	// relative to the search directory.
	builtinWriteFile(t, filepath.Join(ws, "sub", "a.md"), "x", 0o644)
	res = callBuiltin(t, tools, "Glob", map[string]any{"pattern": "*.md", "path": "sub"})
	if res.IsError || builtinResultText(t, res) != "a.md\n" {
		t.Fatalf("relative Glob = %q (isError=%v)", builtinResultText(t, res), res.IsError)
	}

	// Bash runs in the workspace even though the test process cwd differs.
	res = callBuiltin(t, tools, "Bash", map[string]any{"command": "pwd -P"})
	if res.IsError {
		t.Fatalf("Bash pwd failed: %s", builtinResultText(t, res))
	}
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	if out := builtinResultText(t, res); !strings.HasPrefix(out, realWS+"\n") {
		t.Fatalf("Bash pwd output = %q, want prefix %q", out, realWS+"\n")
	}

	// Writing through a symlink updates the target atomically and keeps the
	// symlink and the target's mode.
	realTarget := filepath.Join(ws, "real-write.txt")
	builtinWriteFile(t, realTarget, "before\n", 0o640)
	if err := os.Symlink("real-write.txt", filepath.Join(ws, "link-write.txt")); err == nil {
		res = callBuiltin(t, tools, "Write", map[string]any{"file_path": "link-write.txt", "content": "after\n"})
		if res.IsError {
			t.Fatalf("write through symlink failed: %s", builtinResultText(t, res))
		}
		if info, err := os.Lstat(filepath.Join(ws, "link-write.txt")); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("write replaced the symlink: %v, %v", info, err)
		}
		if data, err := os.ReadFile(realTarget); err != nil || string(data) != "after\n" {
			t.Fatalf("symlink target = %q, %v", data, err)
		}
		if info, err := os.Stat(realTarget); err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("symlink target mode = %v, %v; want 0640", info.Mode().Perm(), err)
		}
	}
}
