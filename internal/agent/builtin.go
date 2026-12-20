package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
	"github.com/ledongthuc/pdf"
)

const (
	bashDefaultTimeout = 120 * time.Second
	bashMaxTimeout     = 600 * time.Second
	bashMaxOutput      = 60_000 // bytes of combined stdout and stderr kept

	readMaxLines      = 2000
	readMaxBytes      = 256 << 10
	readSampleBytes   = 8192
	readMaxImageBytes = 5 << 20
	readMaxPDFBytes   = 64 << 20
	readMaxPDFText    = 8 << 20

	maxGlobResults     = 500
	maxBraceExpansions = 256

	grepMaxFileBytes = 5 << 20
	grepDefaultLimit = 250
	grepMaxLimit     = 5000
	grepMaxContext   = 50
	grepMaxOutput    = 60 << 10
	grepMaxLineBytes = 2000

	writeDefaultMode = 0o644
	editMaxFileBytes = 64 << 20
)

// builtinTools returns the coding tools that run in workspace: a shell plus
// file read, write, edit, glob and grep. Their names and argument shapes follow
// Claude Code's coding tools, so instructions written for it still make sense.
func builtinTools(workspace string) []agentTool {
	if abs, err := filepath.Abs(workspace); err == nil {
		workspace = filepath.Clean(abs)
	} else {
		workspace = filepath.Clean(workspace)
	}
	return []agentTool{
		bashTool(workspace),
		readTool(workspace),
		writeTool(workspace),
		editTool(workspace),
		globTool(workspace),
		grepTool(workspace),
	}
}

// ------------------------------------------------------------------ arguments

// decodeArgs decodes tool call arguments into v. Unknown fields are ignored so
// models that send extra Claude Code parameters still work.
func decodeArgs(raw json.RawMessage, tool string, v any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s: invalid arguments: %v", tool, err)
	}
	return nil
}

// integerValue checks that f is an integer and returns it, clamping to the
// range of int64.
func integerValue(f float64, name string) (int64, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, fmt.Errorf("%s must be an integer", name)
	}
	if f > float64(math.MaxInt64) {
		return math.MaxInt64, nil
	}
	if f < float64(math.MinInt64) {
		return math.MinInt64, nil
	}
	return int64(f), nil
}

// numberArg validates an optional integer argument. A nil pointer means absent.
func numberArg(v *float64, name string, def, min, max int64) (int64, error) {
	if v == nil {
		return def, nil
	}
	n, err := integerValue(*v, name)
	if err != nil {
		return 0, err
	}
	if n < min || n > max {
		switch {
		case min == 1 && max == math.MaxInt32:
			return 0, fmt.Errorf("%s must be at least 1", name)
		case max == math.MaxInt32:
			return 0, fmt.Errorf("%s must be at least %d", name, min)
		default:
			return 0, fmt.Errorf("%s must be between %d and %d", name, min, max)
		}
	}
	return n, nil
}

// resolvePath resolves p against workspace. Absolute paths are kept as given.
func resolvePath(workspace, p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("a path is required")
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	return filepath.Clean(filepath.Join(workspace, p)), nil
}

// relativeToWorkspace returns abs relative to workspace when it is inside it,
// and abs itself otherwise.
func relativeToWorkspace(workspace, abs string) string {
	rel, err := filepath.Rel(workspace, abs)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(abs)
}

// pathError describes a filesystem error for a tool result.
func pathError(prefix, path string, err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Sprintf("%s: %s does not exist", prefix, path)
	case errors.Is(err, os.ErrPermission):
		return fmt.Sprintf("%s: permission denied: %s", prefix, path)
	default:
		return fmt.Sprintf("%s: %s: %v", prefix, path, err)
	}
}

// ------------------------------------------------------------------ Bash

func bashTool(workspace string) agentTool {
	return agentTool{
		Name: "Bash",
		Description: "Run a shell command with /bin/sh -c in the workspace, with <workspace>/bin first on PATH. " +
			"Returns combined stdout and stderr followed by the exit code; output over about 60 kB is truncated, keeping the beginning and end. " +
			"Non-zero exits and timeouts are returned as failed results that still include the output and exit code. " +
			"Use it for commands, tests, builds and inspecting the system.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "command": {
      "type": "string",
      "description": "The command to run with /bin/sh -c in the workspace directory."
    },
    "description": {
      "type": "string",
      "description": "A short description of what the command does (5-10 words), for progress updates."
    },
    "timeout": {
      "type": "number",
      "description": "Timeout in milliseconds. Default 120000 (2 minutes), capped at 600000 (10 minutes). When it expires the whole process group is killed."
    }
  },
  "required": ["command"]
}`),
		Call: func(ctx context.Context, args json.RawMessage) (llm.ToolResult, error) {
			var in struct {
				Command     string   `json:"command"`
				Description string   `json:"description"`
				Timeout     *float64 `json:"timeout"`
			}
			if err := decodeArgs(args, "Bash", &in); err != nil {
				return errorResult(err.Error()), nil
			}
			if strings.TrimSpace(in.Command) == "" {
				return errorResult("Bash: command is required and must not be empty"), nil
			}
			timeout := bashDefaultTimeout
			if in.Timeout != nil {
				ms, err := integerValue(*in.Timeout, "timeout")
				if err != nil {
					return errorResult("Bash: " + err.Error()), nil
				}
				if ms < 1 {
					return errorResult("Bash: timeout must be at least 1 millisecond"), nil
				}
				if ms > bashMaxTimeout.Milliseconds() {
					ms = bashMaxTimeout.Milliseconds()
				}
				timeout = time.Duration(ms) * time.Millisecond
			}
			return runBash(ctx, workspace, in.Command, timeout)
		},
	}
}

// bashEnv returns the environment for Bash: the inherited environment, with
// PATH prefixed by the workspace's bin directory and PWD set to the workspace.
// The model provider's API key is not passed to shell commands.
func bashEnv(workspace string) []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") || strings.HasPrefix(kv, "PWD=") || strings.HasPrefix(kv, "LLM_API_KEY=") {
			continue
		}
		out = append(out, kv)
	}
	pathValue := filepath.Join(workspace, "bin")
	if old := os.Getenv("PATH"); old != "" {
		pathValue += string(os.PathListSeparator) + old
	}
	out = append(out, "PWD="+workspace, "PATH="+pathValue)
	return out
}

// captureWriter keeps the first headLimit bytes and the last tailLimit bytes
// of everything written to it, without growing with the total output.
type captureWriter struct {
	mu        sync.Mutex
	head      []byte
	headLimit int
	tail      []byte // ring buffer of capacity tailLimit
	tailPos   int
	tailLen   int
	tailLimit int
	total     int64
}

func (w *captureWriter) Write(p []byte) (int, error) {
	n := len(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.total += int64(n)
	if w.headLimit > 0 && len(w.head) < w.headLimit {
		take := w.headLimit - len(w.head)
		if take > len(p) {
			take = len(p)
		}
		w.head = append(w.head, p[:take]...)
		p = p[take:]
	}
	if w.tailLimit <= 0 || len(p) == 0 {
		return n, nil
	}
	if w.tail == nil {
		w.tail = make([]byte, w.tailLimit)
	}
	if len(p) >= w.tailLimit {
		copy(w.tail, p[len(p)-w.tailLimit:])
		w.tailPos = 0
		w.tailLen = w.tailLimit
		return n, nil
	}
	for len(p) > 0 {
		k := copy(w.tail[w.tailPos:], p)
		w.tailPos = (w.tailPos + k) % w.tailLimit
		if w.tailLen+k > w.tailLimit {
			w.tailLen = w.tailLimit
		} else {
			w.tailLen += k
		}
		p = p[k:]
	}
	return n, nil
}

func (w *captureWriter) tailBytesLocked() []byte {
	if w.tailLen == 0 {
		return nil
	}
	out := make([]byte, w.tailLen)
	if w.tailLen < len(w.tail) || w.tailPos == 0 {
		copy(out, w.tail[:w.tailLen])
		return out
	}
	n := copy(out, w.tail[w.tailPos:])
	copy(out[n:], w.tail[:w.tailPos])
	return out
}

// String returns the captured output, with a clear note in the middle when
// bytes were omitted.
func (w *captureWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	head := append([]byte(nil), w.head...)
	tail := w.tailBytesLocked()
	if w.total <= int64(len(head))+int64(len(tail)) {
		return strings.ToValidUTF8(string(append(head, tail...)), "\uFFFD")
	}
	omitted := w.total - int64(len(head)) - int64(len(tail))
	var b strings.Builder
	b.WriteString(strings.ToValidUTF8(string(head), "\uFFFD"))
	if len(head) > 0 && head[len(head)-1] != '\n' {
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "... [output truncated: %d bytes omitted from the middle; showing the first %d and last %d bytes] ...\n", omitted, len(head), len(tail))
	b.WriteString(strings.ToValidUTF8(string(tail), "\uFFFD"))
	return b.String()
}

// runBash runs command with /bin/sh -c in workspace as its own process group.
// Timeout and parent cancellation kill the whole group.
func runBash(ctx context.Context, workspace, command string, timeout time.Duration) (llm.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return llm.ToolResult{}, err
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	out := &captureWriter{headLimit: bashMaxOutput / 2, tailLimit: bashMaxOutput - bashMaxOutput/2}
	cmd := exec.CommandContext(timeoutCtx, "/bin/sh", "-c", command)
	cmd.Dir = workspace
	cmd.Env = bashEnv(workspace)
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == nil || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	runErr := cmd.Run()
	state := cmd.ProcessState

	// The parent context being done cancels the turn: report it as an error so
	// the loop stops, after Cancel has killed the process group.
	if err := ctx.Err(); err != nil {
		return llm.ToolResult{}, err
	}
	timedOut := timeoutCtx.Err() != nil
	if state == nil {
		if timedOut {
			return errorResult("Bash: command timed out before it could start"), nil
		}
		return errorResult(fmt.Sprintf("Bash: failed to start /bin/sh: %v", runErr)), nil
	}
	code, sig, signaled := processExit(state)
	if code == 0 && !signaled && (runErr == nil || errors.Is(runErr, exec.ErrWaitDelay)) {
		return textResult(formatBashOutput(out, code, sig, signaled, "")), nil
	}
	if timedOut {
		note := fmt.Sprintf("command timed out after %s; killed process group", timeout)
		return errorResult(formatBashOutput(out, code, sig, signaled, note)), nil
	}
	if signaled {
		return errorResult(formatBashOutput(out, code, sig, signaled, "")), nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return errorResult(formatBashOutput(out, code, sig, signaled, "")), nil
	}
	if runErr != nil {
		return errorResult(formatBashOutput(out, code, sig, signaled, "command failed: "+runErr.Error())), nil
	}
	return errorResult(formatBashOutput(out, code, sig, signaled, "")), nil
}

// processExit turns a process state into an exit code and, when the process
// died from a signal, the conventional 128+signal code and the signal.
func processExit(state *os.ProcessState) (int, syscall.Signal, bool) {
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		sig := ws.Signal()
		return 128 + int(sig), sig, true
	}
	code := state.ExitCode()
	if code < 0 {
		code = 1
	}
	return code, 0, false
}

func formatBashOutput(out *captureWriter, code int, sig syscall.Signal, signaled bool, note string) string {
	body := out.String()
	var b strings.Builder
	b.WriteString(body)
	if body != "" && !strings.HasSuffix(body, "\n") {
		b.WriteByte('\n')
	}
	if note != "" {
		fmt.Fprintf(&b, "[%s]\n", note)
	}
	if signaled {
		fmt.Fprintf(&b, "[exit code: %d (signal: %s)]\n", code, sig)
	} else {
		fmt.Fprintf(&b, "[exit code: %d]\n", code)
	}
	return b.String()
}

// ------------------------------------------------------------------ Read

func readTool(workspace string) agentTool {
	return agentTool{
		Name: "Read",
		Description: "Read a file from the workspace or filesystem. Text files return numbered lines (line number, tab, content), " +
			"supporting offset and limit and capping output at about 2000 lines or 256 KiB with a truncation note. " +
			"Images (PNG, JPEG, GIF, WebP; up to 5 MiB) are returned as image content for you to view, and PDFs have their text extracted. " +
			"Binary files are rejected with an explanation. Relative paths are resolved against the workspace.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "file_path": {
      "type": "string",
      "description": "Path to the file. Relative paths are resolved against the workspace; absolute paths are allowed."
    },
    "offset": {
      "type": "number",
      "description": "For text and PDF content, the 1-based line number to start reading from (default 1)."
    },
    "limit": {
      "type": "number",
      "description": "For text and PDF content, the maximum number of lines to return (default and maximum 2000)."
    }
  },
  "required": ["file_path"]
}`),
		Call: func(ctx context.Context, args json.RawMessage) (llm.ToolResult, error) {
			var in struct {
				FilePath string   `json:"file_path"`
				Offset   *float64 `json:"offset"`
				Limit    *float64 `json:"limit"`
			}
			if err := decodeArgs(args, "Read", &in); err != nil {
				return errorResult(err.Error()), nil
			}
			if strings.TrimSpace(in.FilePath) == "" {
				return errorResult("Read: file_path is required and must not be empty"), nil
			}
			offset64, err := numberArg(in.Offset, "offset", 1, 1, math.MaxInt32)
			if err != nil {
				return errorResult("Read: " + err.Error()), nil
			}
			limit64, err := numberArg(in.Limit, "limit", readMaxLines, 1, math.MaxInt32)
			if err != nil {
				return errorResult("Read: " + err.Error()), nil
			}
			limit := int(limit64)
			if limit > readMaxLines {
				limit = readMaxLines
			}
			path, err := resolvePath(workspace, in.FilePath)
			if err != nil {
				return errorResult("Read: " + err.Error()), nil
			}
			return readFile(ctx, path, int(offset64), limit)
		},
	}
}

// readFile classifies and reads one file for the Read tool.
func readFile(ctx context.Context, path string, offset, limit int) (llm.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return llm.ToolResult{}, err
	}
	// Stat before opening: opening a FIFO blocks until a writer appears, and
	// devices and sockets should be rejected too. os.Stat follows symlinks, so
	// a symlink to a regular file works while a symlink to a FIFO is refused.
	info, err := os.Stat(path)
	if err != nil {
		return errorResult(pathError("Read", path, err)), nil
	}
	if info.IsDir() {
		return errorResult(fmt.Sprintf("Read: %s is a directory, not a file; use Glob or Grep to find files", path)), nil
	}
	if !info.Mode().IsRegular() {
		return errorResult(fmt.Sprintf("Read: %s is not a regular file", path)), nil
	}
	f, err := os.Open(path)
	if err != nil {
		return errorResult(pathError("Read", path, err)), nil
	}
	defer f.Close()
	// Re-check the opened descriptor in case the path changed between stat and
	// open.
	if openedInfo, statErr := f.Stat(); statErr == nil {
		info = openedInfo
		if info.IsDir() {
			return errorResult(fmt.Sprintf("Read: %s is a directory, not a file; use Glob or Grep to find files", path)), nil
		}
		if !info.Mode().IsRegular() {
			return errorResult(fmt.Sprintf("Read: %s is not a regular file", path)), nil
		}
	}
	sampleBuf := make([]byte, readSampleBytes)
	n, err := io.ReadFull(f, sampleBuf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return errorResult(fmt.Sprintf("Read: reading %s: %v", path, err)), nil
	}
	sample := sampleBuf[:n]
	ext := strings.ToLower(filepath.Ext(path))
	pdfHeader := bytes.HasPrefix(sample, []byte("%PDF-"))
	if ext == ".pdf" || pdfHeader {
		if !pdfHeader {
			return errorResult(fmt.Sprintf("Read: %s has a .pdf extension but does not look like a PDF file", path)), nil
		}
		return readPDF(ctx, f, path, info.Size(), offset, limit)
	}
	imgType := detectImageType(sample)
	imgExt := imageExts[ext]
	if imgType != "" || imgExt != "" {
		if imgType == "" {
			return errorResult(fmt.Sprintf("Read: %s has image extension %s but its content is not a supported image (PNG, JPEG, GIF or WebP)", path, ext)), nil
		}
		return readImage(ctx, f, path, info.Size(), imgType)
	}
	if reason := binaryReason(sample); reason != "" {
		return errorResult(fmt.Sprintf("Read: %s appears to be a binary file (%s); Read supports UTF-8 text, images (PNG, JPEG, GIF, WebP) and PDFs", path, reason)), nil
	}
	return readTextFile(ctx, f, sample, path, offset, limit)
}

func readImage(ctx context.Context, f *os.File, path string, size int64, mediaType string) (llm.ToolResult, error) {
	if size > readMaxImageBytes {
		return errorResult(fmt.Sprintf("Read: image %s is %.1f MiB, exceeding the %d MiB image limit; downscale or convert it first", path, float64(size)/(1<<20), readMaxImageBytes>>20)), nil
	}
	if size == 0 {
		return errorResult(fmt.Sprintf("Read: %s is an empty image file", path)), nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return errorResult(fmt.Sprintf("Read: reading %s: %v", path, err)), nil
	}
	data, err := io.ReadAll(io.LimitReader(f, readMaxImageBytes+1))
	if err != nil {
		return errorResult(fmt.Sprintf("Read: reading %s: %v", path, err)), nil
	}
	if len(data) > readMaxImageBytes {
		return errorResult(fmt.Sprintf("Read: image %s exceeds the %d MiB image limit; downscale or convert it first", path, readMaxImageBytes>>20)), nil
	}
	if err := ctx.Err(); err != nil {
		return llm.ToolResult{}, err
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	note := fmt.Sprintf("Read image %s (%s, %d bytes).", path, mediaType, len(data))
	return llm.ToolResult{Content: []llm.Part{llm.TextPart(note), llm.ImagePart(mediaType, encoded)}}, nil
}

func readPDF(ctx context.Context, f *os.File, path string, size int64, offset, limit int) (llm.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return llm.ToolResult{}, err
	}
	if size > readMaxPDFBytes {
		return errorResult(fmt.Sprintf("Read: PDF %s is %.1f MiB, exceeding the %d MiB PDF limit", path, float64(size)/(1<<20), readMaxPDFBytes>>20)), nil
	}
	text, pages, truncated, err := extractPDF(f, size)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return llm.ToolResult{}, ctxErr
		}
		msg := strings.ToLower(err.Error())
		switch {
		case strings.Contains(msg, "password"):
			return errorResult(fmt.Sprintf("Read: PDF %s is password-protected and cannot be read", path)), nil
		case strings.Contains(msg, "encrypt"):
			return errorResult(fmt.Sprintf("Read: PDF %s is encrypted and cannot be read", path)), nil
		case strings.Contains(msg, "not a pdf"):
			return errorResult(fmt.Sprintf("Read: %s is not a valid PDF file: %v", path, err)), nil
		default:
			return errorResult(fmt.Sprintf("Read: could not extract text from PDF %s: %v", path, err)), nil
		}
	}
	if err := ctx.Err(); err != nil {
		return llm.ToolResult{}, err
	}
	text = strings.Trim(text, "\r\n")
	lines := splitTextLines(text)
	if strings.TrimSpace(text) == "" || len(lines) == 0 {
		return textResult(fmt.Sprintf("PDF %s has %d page(s), but no extractable text was found (it may contain scanned images).", path, pages)), nil
	}
	if offset > len(lines) {
		return errorResult(fmt.Sprintf("Read: offset %d is past the end of the text extracted from %s (the PDF has %d lines of text)", offset, path, len(lines))), nil
	}
	end := offset - 1 + limit
	if end > len(lines) {
		end = len(lines)
	}
	more := end < len(lines)
	out := formatNumbered(lines[offset-1:end], offset, more, false, readMaxBytes)
	if truncated {
		out += fmt.Sprintf("[PDF text truncated at %d MiB]\n", readMaxPDFText>>20)
	}
	return textResult(out), nil
}

// extractPDF returns a PDF's text and page count. The pure-Go package recovers
// its own panics on malformed input; this wrapper recovers any that slip out.
func extractPDF(f *os.File, size int64) (text string, pages int, truncated bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			text, pages, truncated, err = "", 0, false, fmt.Errorf("malformed PDF: %v", r)
		}
	}()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", 0, false, err
	}
	reader, err := pdf.NewReader(f, size)
	if err != nil {
		return "", 0, false, err
	}
	pages = reader.NumPage()
	plain, err := reader.GetPlainText()
	if err != nil {
		return "", 0, false, err
	}
	data, err := io.ReadAll(io.LimitReader(plain, readMaxPDFText+1))
	if err != nil {
		return "", 0, false, err
	}
	if len(data) > readMaxPDFText {
		truncated = true
		data = data[:readMaxPDFText]
	}
	return string(data), pages, truncated, nil
}

// readTextFile streams lines from f (whose first bytes are sample) so a huge
// file does not have to be held in memory.
func readTextFile(ctx context.Context, f *os.File, sample []byte, path string, offset, limit int) (llm.ToolResult, error) {
	r := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(sample), f), 64*1024)
	for i := 1; i < offset; i++ {
		if err := ctx.Err(); err != nil {
			return llm.ToolResult{}, err
		}
		_, got, _, err := readLine(ctx, r, 0)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return llm.ToolResult{}, ctxErr
			}
			return errorResult(fmt.Sprintf("Read: reading %s: %v", path, err)), nil
		}
		if !got {
			return errorResult(fmt.Sprintf("Read: offset %d is past the end of %s (the file has %d lines)", offset, path, i-1)), nil
		}
	}
	rawBudget := readMaxBytes
	used := 0
	var lines []string
	more := false
	cutLine := false
	for len(lines) < limit {
		if err := ctx.Err(); err != nil {
			return llm.ToolResult{}, err
		}
		if used >= rawBudget-1024 {
			more = peekHasData(r)
			break
		}
		line, got, truncated, err := readLine(ctx, r, rawBudget-used)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return llm.ToolResult{}, ctxErr
			}
			return errorResult(fmt.Sprintf("Read: reading %s: %v", path, err)), nil
		}
		if !got {
			break
		}
		if bytes.IndexByte(line, 0) >= 0 {
			return errorResult(fmt.Sprintf("Read: %s appears to be a binary file (contains NUL bytes); Read supports UTF-8 text, images (PNG, JPEG, GIF, WebP) and PDFs", path)), nil
		}
		lines = append(lines, string(line))
		used += len(line)
		if truncated {
			cutLine = true
			more = peekHasData(r)
			break
		}
	}
	if len(lines) == 0 {
		if offset > 1 {
			return errorResult(fmt.Sprintf("Read: offset %d is past the end of %s (the file has %d lines)", offset, path, offset-1)), nil
		}
		return textResult(""), nil
	}
	if !cutLine && len(lines) == limit {
		more = peekHasData(r)
	}
	return textResult(formatNumbered(lines, offset, more, cutLine, readMaxBytes)), nil
}

func peekHasData(r *bufio.Reader) bool {
	_, err := r.Peek(1)
	return err == nil
}

// readLine reads one line, keeping at most maxKeep bytes of its content. It
// strips the newline and a trailing carriage return. got is true when a line
// was read, including an empty one; truncated reports dropped content.
func readLine(ctx context.Context, r *bufio.Reader, maxKeep int) (line []byte, got, truncated bool, err error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, false, err
		}
		frag, e := r.ReadSlice('\n')
		ended := len(frag) > 0 && frag[len(frag)-1] == '\n'
		if len(frag) > 0 {
			got = true
			if ended {
				frag = frag[:len(frag)-1]
			}
			if len(frag) > 0 && maxKeep > 0 {
				if len(line) < maxKeep {
					take := maxKeep - len(line)
					if take > len(frag) {
						take = len(frag)
					}
					line = append(line, frag[:take]...)
					if take < len(frag) {
						truncated = true
					}
				} else {
					truncated = true
				}
			}
			if ended {
				if len(line) > 0 && line[len(line)-1] == '\r' {
					line = line[:len(line)-1]
				}
				return line, got, truncated, nil
			}
		}
		if e != nil {
			if e == bufio.ErrBufferFull {
				continue
			}
			if e == io.EOF {
				if !got {
					return nil, false, false, nil
				}
				if len(line) > 0 && line[len(line)-1] == '\r' {
					line = line[:len(line)-1]
				}
				return line, got, truncated, nil
			}
			return nil, got, truncated, e
		}
	}
}

var imageExts = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
}

// detectImageType identifies supported images by their magic bytes.
func detectImageType(b []byte) string {
	switch {
	case len(b) >= 8 && bytes.Equal(b[:8], []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return "image/jpeg"
	case len(b) >= 6 && (string(b[:6]) == "GIF87a" || string(b[:6]) == "GIF89a"):
		return "image/gif"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// binaryReason returns why sample looks like binary data, or "" for text.
func binaryReason(sample []byte) string {
	if len(sample) == 0 {
		return ""
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return "contains NUL bytes"
	}
	invalid, controls := 0, 0
	for i := 0; i < len(sample); {
		b := sample[i]
		if b < utf8.RuneSelf {
			if b < 0x20 && b != '\t' && b != '\n' && b != '\r' && b != '\f' && b != '\b' && b != '\v' && b != 0x1b {
				controls++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(sample[i:])
		if r == utf8.RuneError && size == 1 {
			invalid++
			i++
			continue
		}
		if unicode.IsControl(r) {
			controls++
		}
		i += size
	}
	if invalid*10 > len(sample) {
		return "is not valid UTF-8 text"
	}
	if controls*10 > len(sample) {
		return "contains binary control characters"
	}
	return ""
}

// isBinaryData checks a complete file for binary content.
func isBinaryData(data []byte) bool {
	if bytes.IndexByte(data, 0) >= 0 {
		return true
	}
	n := len(data)
	if n > readSampleBytes {
		n = readSampleBytes
	}
	return binaryReason(data[:n]) != ""
}

// splitTextLines splits text into lines, dropping one trailing newline and
// stripping carriage returns from CRLF files. "" has no lines.
func splitTextLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines
}

func sanitizeTextLine(s string) string {
	s = strings.TrimSuffix(s, "\r")
	return strings.ToValidUTF8(s, "\uFFFD")
}

// trimUTF8Bytes returns at most n bytes of s without cutting a UTF-8 rune.
func trimUTF8Bytes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	cut := n
	for back := 0; cut > 0 && back < utf8.UTFMax && !utf8.RuneStart(s[cut]); back++ {
		cut--
	}
	return s[:cut]
}

// formatNumbered renders lines with right-aligned line numbers and a tab,
// enforcing maxBytes for the whole result including any truncation note.
func formatNumbered(lines []string, start int, more, cutLine bool, maxBytes int) string {
	if len(lines) == 0 {
		return ""
	}
	const noteReserve = 240
	width := len(strconv.Itoa(start + len(lines) - 1))
	budget := maxBytes - noteReserve
	if budget < 0 {
		budget = 0
	}
	var b strings.Builder
	shown := 0
	cutAt := 0
	dropped := false
	for i, raw := range lines {
		line := sanitizeTextLine(raw)
		prefix := fmt.Sprintf("%*d\t", width, start+i)
		if b.Len()+len(prefix)+len(line)+1 <= budget {
			b.WriteString(prefix)
			b.WriteString(line)
			b.WriteByte('\n')
			shown++
			continue
		}
		if shown == 0 {
			room := budget - len(prefix) - 1
			b.WriteString(prefix)
			b.WriteString(trimUTF8Bytes(line, room))
			b.WriteByte('\n')
			shown = 1
			cutAt = start + i
			cutLine = true
			if i+1 < len(lines) {
				more = true
			}
		} else {
			dropped = true
			cutLine = false
			more = true
		}
		break
	}
	var note string
	last := start + shown - 1
	switch {
	case cutAt != 0:
		if more {
			note = fmt.Sprintf("[truncated: line %d is too long and was cut off; pass offset=%d to continue after it]", cutAt, cutAt+1)
		} else {
			note = fmt.Sprintf("[truncated: line %d is too long and was cut off at the %d KiB output limit]", cutAt, maxBytes>>10)
		}
	case cutLine:
		last = start + len(lines) - 1
		if more {
			note = fmt.Sprintf("[truncated: line %d is too long and was cut off; pass offset=%d to continue after it]", last, last+1)
		} else {
			note = fmt.Sprintf("[truncated: line %d is too long and was cut off at the %d KiB output limit]", last, maxBytes>>10)
		}
	case dropped:
		note = fmt.Sprintf("[truncated: output reached the %d KiB limit after line %d; more lines remain. Pass offset=%d to continue]", maxBytes>>10, last, last+1)
	case more:
		note = fmt.Sprintf("[truncated: showing lines %d-%d; more lines remain. Pass offset=%d to read the next lines]", start, last, last+1)
	}
	if note != "" {
		b.WriteString(note)
		b.WriteByte('\n')
	}
	return b.String()
}

// ------------------------------------------------------------------ Write

func writeTool(workspace string) agentTool {
	return agentTool{
		Name: "Write",
		Description: "Create or overwrite a file with the given content. Parent directories are created as needed, the write is atomic " +
			"(temporary file and rename), and an existing file's permissions are preserved (new files are created with mode 0644). " +
			"Returns the number of bytes written. Use Edit rather than Write to change part of an existing file.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "file_path": {
      "type": "string",
      "description": "Path of the file to create or overwrite. Relative paths are resolved against the workspace; absolute paths are allowed."
    },
    "content": {
      "type": "string",
      "description": "The complete new content of the file. Use an empty string to create or truncate an empty file."
    }
  },
  "required": ["file_path", "content"]
}`),
		Call: func(ctx context.Context, args json.RawMessage) (llm.ToolResult, error) {
			var in struct {
				FilePath string  `json:"file_path"`
				Content  *string `json:"content"`
			}
			if err := decodeArgs(args, "Write", &in); err != nil {
				return errorResult(err.Error()), nil
			}
			if strings.TrimSpace(in.FilePath) == "" {
				return errorResult("Write: file_path is required and must not be empty"), nil
			}
			if in.Content == nil {
				return errorResult("Write: content is required (use an empty string for an empty file)"), nil
			}
			if err := ctx.Err(); err != nil {
				return llm.ToolResult{}, err
			}
			path, err := resolvePath(workspace, in.FilePath)
			if err != nil {
				return errorResult("Write: " + err.Error()), nil
			}
			n, err := writeFileAtomic(path, []byte(*in.Content))
			if err != nil {
				return errorResult("Write: " + err.Error()), nil
			}
			return textResult(fmt.Sprintf("Wrote %d bytes to %s", n, path)), nil
		},
	}
}

// writeFileAtomic writes data to path via a temporary file in the same
// directory and a rename, preserving an existing file's mode (or 0644 for new
// files). A symlink to a regular file is followed so its target is updated.
func writeFileAtomic(path string, data []byte) (int, error) {
	target := path
	mode := os.FileMode(writeDefaultMode)
	info, err := os.Stat(target)
	if err == nil {
		if info.IsDir() {
			return 0, fmt.Errorf("%s is a directory, not a file", target)
		}
		if !info.Mode().IsRegular() {
			return 0, fmt.Errorf("%s is not a regular file", target)
		}
		mode = info.Mode().Perm()
		if li, lerr := os.Lstat(target); lerr == nil && li.Mode()&os.ModeSymlink != 0 {
			if resolved, rerr := filepath.EvalSymlinks(target); rerr == nil {
				target = resolved
				if ti, terr := os.Stat(target); terr == nil && ti.Mode().IsRegular() {
					mode = ti.Mode().Perm()
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("cannot inspect %s: %v", path, err)
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, fmt.Errorf("cannot create directory %s: %v", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return 0, fmt.Errorf("cannot create a temporary file in %s: %v", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return 0, fmt.Errorf("cannot write %s: %v", path, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return 0, fmt.Errorf("cannot set mode on %s: %v", path, err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("cannot close the temporary file for %s: %v", path, err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return 0, fmt.Errorf("cannot replace %s: %v", target, err)
	}
	return len(data), nil
}

// ------------------------------------------------------------------ Edit

func editTool(workspace string) agentTool {
	return agentTool{
		Name: "Edit",
		Description: "Replace an exact string in an existing file. By default old_string must occur exactly once, so include enough surrounding " +
			"context to make the match unique; set replace_all to true to replace every occurrence. Preserves the file's permissions and " +
			"returns the number of replacements. Use Read first to see the exact text.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "file_path": {
      "type": "string",
      "description": "Path of the file to edit. Relative paths are resolved against the workspace; absolute paths are allowed."
    },
    "old_string": {
      "type": "string",
      "description": "The exact literal text to replace. It must match byte for byte, including whitespace and line endings, and must not be empty."
    },
    "new_string": {
      "type": "string",
      "description": "The exact replacement text. Use an empty string to delete old_string."
    },
    "replace_all": {
      "type": "boolean",
      "description": "Replace every occurrence of old_string. Defaults to false, in which case old_string must occur exactly once."
    }
  },
  "required": ["file_path", "old_string", "new_string"]
}`),
		Call: func(ctx context.Context, args json.RawMessage) (llm.ToolResult, error) {
			var in struct {
				FilePath   string  `json:"file_path"`
				OldString  string  `json:"old_string"`
				NewString  *string `json:"new_string"`
				ReplaceAll bool    `json:"replace_all"`
			}
			if err := decodeArgs(args, "Edit", &in); err != nil {
				return errorResult(err.Error()), nil
			}
			if strings.TrimSpace(in.FilePath) == "" {
				return errorResult("Edit: file_path is required and must not be empty"), nil
			}
			if in.OldString == "" {
				return errorResult("Edit: old_string is required and must not be empty"), nil
			}
			if in.NewString == nil {
				return errorResult("Edit: new_string is required (use an empty string to delete text)"), nil
			}
			if err := ctx.Err(); err != nil {
				return llm.ToolResult{}, err
			}
			path, err := resolvePath(workspace, in.FilePath)
			if err != nil {
				return errorResult("Edit: " + err.Error()), nil
			}
			info, err := os.Stat(path)
			if err != nil {
				return errorResult(pathError("Edit", path, err)), nil
			}
			if info.IsDir() {
				return errorResult(fmt.Sprintf("Edit: %s is a directory, not a file", path)), nil
			}
			if !info.Mode().IsRegular() {
				return errorResult(fmt.Sprintf("Edit: %s is not a regular file", path)), nil
			}
			if info.Size() > editMaxFileBytes {
				return errorResult(fmt.Sprintf("Edit: %s is %.1f MiB; files larger than %d MiB are too large to edit", path, float64(info.Size())/(1<<20), editMaxFileBytes>>20)), nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return errorResult(pathError("Edit", path, err)), nil
			}
			content := string(data)
			count := strings.Count(content, in.OldString)
			if count == 0 {
				return errorResult(fmt.Sprintf("Edit: old_string was not found in %s. It must match the file exactly, including whitespace and line endings; read the file again to check.", path)), nil
			}
			if count > 1 && !in.ReplaceAll {
				return errorResult(fmt.Sprintf("Edit: old_string appears %d times in %s; it must be unique unless replace_all is true. Include more surrounding context to make it unique, or set replace_all to true.", count, path)), nil
			}
			replaced := count
			var updated string
			if in.ReplaceAll {
				updated = strings.ReplaceAll(content, in.OldString, *in.NewString)
			} else {
				updated = strings.Replace(content, in.OldString, *in.NewString, 1)
				replaced = 1
			}
			if err := ctx.Err(); err != nil {
				return llm.ToolResult{}, err
			}
			if _, err := writeFileAtomic(path, []byte(updated)); err != nil {
				return errorResult("Edit: " + err.Error()), nil
			}
			if replaced == 1 {
				return textResult(fmt.Sprintf("Edited %s: replaced 1 occurrence.", path)), nil
			}
			return textResult(fmt.Sprintf("Edited %s: replaced %d occurrences.", path, replaced)), nil
		},
	}
}

// ------------------------------------------------------------------ Glob

func globTool(workspace string) agentTool {
	return agentTool{
		Name: "Glob",
		Description: "Find files matching a glob pattern. Supports *, ?, character classes, {a,b} alternation and ** for recursive matching. " +
			"Skips .git directories, returns paths relative to the search directory sorted newest first, and caps results at 500 with a note. " +
			"Patterns must be relative to the search directory.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {
      "type": "string",
      "description": "Glob pattern relative to the search directory, for example \"**/*.go\" or \"src/{app,lib}/*.ts\". Supports *, ?, [a-z] character classes (negated with ^ or !), {a,b} alternation, and ** for recursive directories."
    },
    "path": {
      "type": "string",
      "description": "Directory to search (defaults to the workspace). Relative paths are resolved against the workspace; absolute paths are allowed."
    }
  },
  "required": ["pattern"]
}`),
		Call: func(ctx context.Context, args json.RawMessage) (llm.ToolResult, error) {
			var in struct {
				Pattern string `json:"pattern"`
				Path    string `json:"path"`
			}
			if err := decodeArgs(args, "Glob", &in); err != nil {
				return errorResult(err.Error()), nil
			}
			if in.Pattern == "" {
				return errorResult("Glob: pattern is required and must not be empty"), nil
			}
			gp, err := compileGlob(in.Pattern)
			if err != nil {
				return errorResult("Glob: " + err.Error()), nil
			}
			root := workspace
			if strings.TrimSpace(in.Path) != "" {
				root, err = resolvePath(workspace, in.Path)
				if err != nil {
					return errorResult("Glob: " + err.Error()), nil
				}
			}
			info, err := os.Stat(root)
			if err != nil {
				return errorResult(pathError("Glob", root, err)), nil
			}
			if !info.IsDir() {
				return errorResult(fmt.Sprintf("Glob: %s is not a directory; pass a directory as path", root)), nil
			}
			if resolved, rerr := filepath.EvalSymlinks(root); rerr == nil {
				root = resolved
			}
			return runGlob(ctx, gp, in.Pattern, root)
		},
	}
}

// globPattern is a compiled glob: one or more alternatives from brace
// expansion, each a list of path segments.
type globPattern struct {
	alternatives [][]globSegment
}

type globSegment struct {
	globstar bool
	re       *regexp.Regexp
}

func compileGlob(pattern string) (*globPattern, error) {
	p, err := normalizeGlobPattern(pattern)
	if err != nil {
		return nil, err
	}
	expanded, err := expandBraces(p, maxBraceExpansions)
	if err != nil {
		return nil, err
	}
	if len(expanded) == 0 {
		return nil, fmt.Errorf("invalid glob pattern %q: no alternatives", pattern)
	}
	gp := &globPattern{}
	for _, e := range expanded {
		e, err = normalizeGlobPattern(e)
		if err != nil {
			return nil, err
		}
		rawSegs := strings.Split(e, "/")
		segs := make([]globSegment, 0, len(rawSegs))
		for _, s := range rawSegs {
			if s == "" || s == "." || s == ".." {
				return nil, fmt.Errorf("invalid glob pattern %q: empty, '.' and '..' path segments are not allowed", pattern)
			}
			if s == "**" {
				segs = append(segs, globSegment{globstar: true})
				continue
			}
			re, err := globSegmentRegexp(s)
			if err != nil {
				return nil, fmt.Errorf("invalid glob pattern %q: %v", pattern, err)
			}
			segs = append(segs, globSegment{re: re})
		}
		gp.alternatives = append(gp.alternatives, segs)
	}
	return gp, nil
}

func normalizeGlobPattern(pattern string) (string, error) {
	if pattern == "" {
		return "", errors.New("invalid glob pattern: pattern must not be empty")
	}
	if strings.ContainsRune(pattern, 0) {
		return "", errors.New("invalid glob pattern: NUL byte")
	}
	if strings.HasPrefix(pattern, "/") {
		return "", errors.New("invalid glob pattern: pattern must be relative to the search directory; use path for the directory")
	}
	p := filepath.ToSlash(pattern)
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	if p == "" || p == "." {
		return "", errors.New("invalid glob pattern: pattern must name files, not the search directory itself")
	}
	if strings.HasSuffix(p, "/") {
		return "", errors.New("invalid glob pattern: pattern must not end with '/' (globs match files)")
	}
	return p, nil
}

func expandBraces(pattern string, limit int) ([]string, error) {
	out, err := expandBracesRec(pattern, limit)
	if err != nil {
		return nil, err
	}
	if len(out) > limit {
		return nil, fmt.Errorf("invalid glob pattern: too many brace alternatives (limit %d)", limit)
	}
	return out, nil
}

func expandBracesRec(pattern string, limit int) ([]string, error) {
	open := -1
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '\\' {
			i++
			continue
		}
		if pattern[i] == '{' {
			open = i
			break
		}
	}
	if open < 0 {
		return []string{pattern}, nil
	}
	depth := 0
	closeIdx := -1
	for i := open; i < len(pattern); i++ {
		if pattern[i] == '\\' {
			i++
			continue
		}
		switch pattern[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return nil, errors.New("invalid glob pattern: unmatched '{'")
	}
	prefix := pattern[:open]
	body := pattern[open+1 : closeIdx]
	suffix := pattern[closeIdx+1:]
	var out []string
	for _, alt := range splitBraceAlternatives(body) {
		expanded, err := expandBracesRec(alt+suffix, limit)
		if err != nil {
			return nil, err
		}
		for _, e := range expanded {
			out = append(out, prefix+e)
			if len(out) > limit {
				return nil, fmt.Errorf("invalid glob pattern: too many brace alternatives (limit %d)", limit)
			}
		}
	}
	return out, nil
}

func splitBraceAlternatives(body string) []string {
	var alts []string
	depth, start := 0, 0
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' {
			i++
			continue
		}
		switch body[i] {
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				alts = append(alts, body[start:i])
				start = i + 1
			}
		}
	}
	return append(alts, body[start:])
}

func globSegmentRegexp(seg string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("(?s)^")
	for i := 0; i < len(seg); {
		c := seg[i]
		switch c {
		case '*':
			for i < len(seg) && seg[i] == '*' {
				i++
			}
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
			i++
		case '[':
			cls, next, err := globClassRegexp(seg, i)
			if err != nil {
				return nil, err
			}
			b.WriteString(cls)
			i = next
		case '\\':
			if i+1 >= len(seg) {
				return nil, errors.New("trailing '\\'")
			}
			r, size := utf8.DecodeRuneInString(seg[i+1:])
			if r == utf8.RuneError && size == 1 {
				return nil, errors.New("invalid UTF-8 after '\\'")
			}
			b.WriteString(regexp.QuoteMeta(string(r)))
			i += 1 + size
		default:
			r, size := utf8.DecodeRuneInString(seg[i:])
			if r == utf8.RuneError && size == 1 {
				return nil, errors.New("invalid UTF-8")
			}
			b.WriteString(regexp.QuoteMeta(string(r)))
			i += size
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, err
	}
	return re, nil
}

func globClassRegexp(pat string, start int) (string, int, error) {
	i := start + 1
	if i >= len(pat) {
		return "", 0, errors.New("unterminated character class '['")
	}
	var b strings.Builder
	b.WriteString("[")
	if pat[i] == '^' || pat[i] == '!' {
		b.WriteString("^")
		i++
	}
	first := true
	for i < len(pat) {
		if pat[i] == ']' && !first {
			b.WriteString("]")
			return b.String(), i + 1, nil
		}
		lo, next, err := globClassRune(pat, i)
		if err != nil {
			return "", 0, err
		}
		i = next
		if i < len(pat) && pat[i] == '-' && i+1 < len(pat) && pat[i+1] != ']' {
			i++
			hi, next2, err := globClassRune(pat, i)
			if err != nil {
				return "", 0, err
			}
			if hi < lo {
				return "", 0, fmt.Errorf("invalid character range %q-%q", lo, hi)
			}
			b.WriteString(escapeClassRune(lo))
			b.WriteString("-")
			b.WriteString(escapeClassRune(hi))
			i = next2
		} else {
			b.WriteString(escapeClassRune(lo))
		}
		first = false
	}
	return "", 0, errors.New("unterminated character class '['")
}

func globClassRune(pat string, i int) (rune, int, error) {
	if i >= len(pat) {
		return 0, 0, errors.New("unterminated character class '['")
	}
	if pat[i] == '\\' {
		if i+1 >= len(pat) {
			return 0, 0, errors.New("trailing '\\' in character class")
		}
		r, size := utf8.DecodeRuneInString(pat[i+1:])
		if r == utf8.RuneError && size == 1 {
			return 0, 0, errors.New("invalid UTF-8 in character class")
		}
		return r, i + 1 + size, nil
	}
	r, size := utf8.DecodeRuneInString(pat[i:])
	if r == utf8.RuneError && size == 1 {
		return 0, 0, errors.New("invalid UTF-8 in character class")
	}
	return r, i + size, nil
}

func escapeClassRune(r rune) string {
	switch r {
	case '\\', ']', '[', '^', '-':
		return "\\" + string(r)
	default:
		return string(r)
	}
}

// match reports whether the slash-separated relative path matches any
// alternative of the pattern.
func (g *globPattern) match(rel string) bool {
	parts := strings.Split(rel, "/")
	for _, alt := range g.alternatives {
		if matchGlobSegments(alt, parts) {
			return true
		}
	}
	return false
}

func matchGlobSegments(pat []globSegment, parts []string) bool {
	type key struct{ i, j int }
	memo := make(map[key]bool, len(pat)*len(parts)+1)
	var rec func(i, j int) bool
	rec = func(i, j int) bool {
		k := key{i, j}
		if v, ok := memo[k]; ok {
			return v
		}
		var ok bool
		switch {
		case i == len(pat):
			ok = j == len(parts)
		case pat[i].globstar:
			ok = rec(i+1, j) || (j < len(parts) && parts[j] != "" && rec(i, j+1))
		case j < len(parts) && parts[j] != "" && pat[i].re.MatchString(parts[j]):
			ok = rec(i+1, j+1)
		}
		memo[k] = ok
		return ok
	}
	return rec(0, 0)
}

type globHit struct {
	rel string
	mod time.Time
}

func runGlob(ctx context.Context, gp *globPattern, pattern, root string) (llm.ToolResult, error) {
	var hits []globHit
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p == root {
				return walkErr
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if info, err := os.Stat(p); err == nil && info.IsDir() {
				return nil
			}
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if !gp.match(rel) {
			return nil
		}
		var mod time.Time
		if info, err := d.Info(); err == nil {
			mod = info.ModTime()
		}
		hits = append(hits, globHit{rel: rel, mod: mod})
		return nil
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return llm.ToolResult{}, ctxErr
		}
		return errorResult(pathError("Glob", root, err)), nil
	}
	sort.Slice(hits, func(i, j int) bool {
		if !hits[i].mod.Equal(hits[j].mod) {
			return hits[i].mod.After(hits[j].mod)
		}
		return hits[i].rel < hits[j].rel
	})
	total := len(hits)
	if total == 0 {
		return textResult(fmt.Sprintf("No files match pattern %q in %s.", pattern, root)), nil
	}
	if len(hits) > maxGlobResults {
		hits = hits[:maxGlobResults]
	}
	var b strings.Builder
	for _, h := range hits {
		b.WriteString(h.rel)
		b.WriteByte('\n')
	}
	if total > maxGlobResults {
		fmt.Fprintf(&b, "[truncated: showing the %d newest of %d matches; narrow the pattern or path to see more]\n", maxGlobResults, total)
	}
	return textResult(b.String()), nil
}

// ------------------------------------------------------------------ Grep

func grepTool(workspace string) agentTool {
	return agentTool{
		Name: "Grep",
		Description: "Search files for a Go regular expression, line by line. Recursively searches text files under path, skipping .git directories, " +
			"binary files and files larger than 5 MiB. By default returns matching lines as path:line:text; output_mode selects files_with_matches " +
			"or count instead. Paths are relative to the workspace when inside it, otherwise absolute. Results are capped (default 250) and output " +
			"size is capped at about 60 KiB, with a truncation note. Use Read to inspect a specific file.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {
      "type": "string",
      "description": "Go regular expression to search for, matched against each line."
    },
    "path": {
      "type": "string",
      "description": "File or directory to search (defaults to the workspace). Relative paths are resolved against the workspace; absolute paths are allowed."
    },
    "glob": {
      "type": "string",
      "description": "Optional filename filter, for example \"*.go\" or \"*.{ts,tsx}\". Patterns containing '/' match paths relative to the search directory; others match basenames."
    },
    "output_mode": {
      "type": "string",
      "enum": ["content", "files_with_matches", "count"],
      "description": "What to return: \"content\" (default) prints path:line:text for matches and path-line-text for context lines; \"files_with_matches\" lists matching files; \"count\" prints path:count of matching lines per file."
    },
    "case_insensitive": {
      "type": "boolean",
      "description": "Match case-insensitively. Defaults to false."
    },
    "head_limit": {
      "type": "number",
      "description": "Maximum number of results to return: output lines in content mode, files in the other modes. Default 250 (0 also means default); capped at 5000."
    },
    "context": {
      "type": "number",
      "description": "In content mode, number of lines to show before and after each match (0 to 50; default 0). Context lines use '-' instead of ':' after the line number."
    }
  },
  "required": ["pattern"]
}`),
		Call: func(ctx context.Context, args json.RawMessage) (llm.ToolResult, error) {
			var in struct {
				Pattern         string   `json:"pattern"`
				Path            string   `json:"path"`
				Glob            string   `json:"glob"`
				OutputMode      string   `json:"output_mode"`
				CaseInsensitive bool     `json:"case_insensitive"`
				HeadLimit       *float64 `json:"head_limit"`
				Context         *float64 `json:"context"`
			}
			if err := decodeArgs(args, "Grep", &in); err != nil {
				return errorResult(err.Error()), nil
			}
			if in.Pattern == "" {
				return errorResult("Grep: pattern is required and must not be empty"), nil
			}
			mode := in.OutputMode
			if mode == "" {
				mode = "content"
			}
			switch mode {
			case "content", "files_with_matches", "count":
			default:
				return errorResult(fmt.Sprintf("Grep: unknown output_mode %q; use \"content\", \"files_with_matches\" or \"count\"", in.OutputMode)), nil
			}
			reExpr := in.Pattern
			if in.CaseInsensitive {
				reExpr = "(?i)" + reExpr
			}
			re, err := regexp.Compile(reExpr)
			if err != nil {
				return errorResult(fmt.Sprintf("Grep: invalid regular expression %q: %v", in.Pattern, err)), nil
			}
			headLimit := grepDefaultLimit
			if in.HeadLimit != nil {
				n, err := integerValue(*in.HeadLimit, "head_limit")
				if err != nil {
					return errorResult("Grep: " + err.Error()), nil
				}
				if n < 0 {
					return errorResult("Grep: head_limit must be 0 or greater"), nil
				}
				if n > 0 {
					if n > grepMaxLimit {
						n = grepMaxLimit
					}
					headLimit = int(n)
				}
			}
			contextLines := 0
			if in.Context != nil {
				n, err := numberArg(in.Context, "context", 0, 0, grepMaxContext)
				if err != nil {
					return errorResult("Grep: " + err.Error()), nil
				}
				contextLines = int(n)
			}
			var gp *globPattern
			globPath := false
			if in.Glob != "" {
				gp, err = compileGlob(in.Glob)
				if err != nil {
					return errorResult("Grep: " + err.Error()), nil
				}
				globPath = strings.Contains(in.Glob, "/")
			}
			target := workspace
			if strings.TrimSpace(in.Path) != "" {
				target, err = resolvePath(workspace, in.Path)
				if err != nil {
					return errorResult("Grep: " + err.Error()), nil
				}
			}
			info, err := os.Stat(target)
			if err != nil {
				return errorResult(pathError("Grep", target, err)), nil
			}
			opts := grepOptions{re: re, mode: mode, context: contextLines}
			out := newGrepOutput(headLimit)
			skippedBinary, skippedLarge := 0, 0
			if !info.IsDir() {
				if !info.Mode().IsRegular() {
					return errorResult(fmt.Sprintf("Grep: %s is not a regular file or directory", target)), nil
				}
				if gp != nil && !grepMatchesFile(gp, globPath, target, relativeToWorkspace(workspace, target)) {
					return textResult(fmt.Sprintf("No matches found for %q in %s.", in.Pattern, target)), nil
				}
				data, binary, tooLarge, rerr := readGrepData(target)
				if rerr != nil {
					return errorResult(fmt.Sprintf("Grep: cannot read %s: %v", target, rerr)), nil
				}
				if tooLarge {
					return errorResult(fmt.Sprintf("Grep: %s is larger than the %d MiB search limit; narrow the search or use Bash with grep", target, grepMaxFileBytes>>20)), nil
				}
				if binary {
					return errorResult(fmt.Sprintf("Grep: %s appears to be a binary file and cannot be searched", target)), nil
				}
				if err := grepSearchData(ctx, data, relativeToWorkspace(workspace, target), opts, out); err != nil {
					return llm.ToolResult{}, err
				}
			} else {
				if resolved, rerr := filepath.EvalSymlinks(target); rerr == nil {
					target = resolved
				}
				var files []grepFile
				walkErr := filepath.WalkDir(target, func(p string, d os.DirEntry, werr error) error {
					if werr != nil {
						if p == target {
							return werr
						}
						if d != nil && d.IsDir() {
							return filepath.SkipDir
						}
						return nil
					}
					if err := ctx.Err(); err != nil {
						return err
					}
					if d.IsDir() {
						if p != target && d.Name() == ".git" {
							return filepath.SkipDir
						}
						return nil
					}
					fi, ierr := os.Stat(p)
					if ierr != nil || !fi.Mode().IsRegular() {
						return nil
					}
					if fi.Size() > grepMaxFileBytes {
						skippedLarge++
						return nil
					}
					relRoot, rerr := filepath.Rel(target, p)
					if rerr != nil {
						relRoot = filepath.Base(p)
					}
					relRoot = filepath.ToSlash(relRoot)
					if gp != nil && !grepMatchesFile(gp, globPath, p, relRoot) {
						return nil
					}
					files = append(files, grepFile{abs: p, display: relativeToWorkspace(workspace, p)})
					return nil
				})
				if walkErr != nil {
					if ctxErr := ctx.Err(); ctxErr != nil {
						return llm.ToolResult{}, ctxErr
					}
					return errorResult(pathError("Grep", target, walkErr)), nil
				}
				sort.Slice(files, func(i, j int) bool { return files[i].display < files[j].display })
				for _, file := range files {
					if err := ctx.Err(); err != nil {
						return llm.ToolResult{}, err
					}
					data, binary, tooLarge, rerr := readGrepData(file.abs)
					if rerr != nil {
						continue
					}
					if tooLarge {
						skippedLarge++
						continue
					}
					if binary {
						skippedBinary++
						continue
					}
					if err := grepSearchData(ctx, data, file.display, opts, out); err != nil {
						return llm.ToolResult{}, err
					}
					if out.stop {
						break
					}
				}
			}
			if out.count == 0 {
				msg := fmt.Sprintf("No matches found for %q in %s.", in.Pattern, target)
				var skipped []string
				if skippedBinary > 0 {
					skipped = append(skipped, fmt.Sprintf("%d binary file(s)", skippedBinary))
				}
				if skippedLarge > 0 {
					skipped = append(skipped, fmt.Sprintf("%d file(s) larger than %d MiB", skippedLarge, grepMaxFileBytes>>20))
				}
				if len(skipped) > 0 {
					msg += " Skipped " + strings.Join(skipped, " and ") + "."
				}
				return textResult(msg), nil
			}
			return textResult(out.render()), nil
		},
	}
}

type grepOptions struct {
	re      *regexp.Regexp
	mode    string
	context int
}

type grepFile struct {
	abs     string
	display string
}

// grepMatchesFile applies an optional glob filter. Patterns with a slash match
// rel; others match the file's basename.
func grepMatchesFile(gp *globPattern, globPath bool, abs, rel string) bool {
	if gp == nil {
		return true
	}
	if globPath {
		return gp.match(rel)
	}
	return gp.match(filepath.Base(abs))
}

// readGrepData reads a file up to the Grep size limit and classifies binary
// content.
func readGrepData(path string) (data []byte, binary, tooLarge bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, false, fmt.Errorf("not a regular file")
	}
	if info.Size() > grepMaxFileBytes {
		return nil, false, true, nil
	}
	data, err = io.ReadAll(io.LimitReader(f, grepMaxFileBytes+1))
	if err != nil {
		return nil, false, false, err
	}
	if len(data) > grepMaxFileBytes {
		return nil, false, true, nil
	}
	if isBinaryData(data) {
		return data, true, false, nil
	}
	return data, false, false, nil
}

func grepSearchData(ctx context.Context, data []byte, display string, opts grepOptions, out *grepOutput) error {
	content := strings.ToValidUTF8(string(data), "\uFFFD")
	lines := splitTextLines(content)
	switch opts.mode {
	case "files_with_matches":
		for i, line := range lines {
			if i%1024 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if opts.re.MatchString(line) {
				out.add(display)
				return nil
			}
		}
	case "count":
		n := 0
		for i, line := range lines {
			if i%1024 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if opts.re.MatchString(line) {
				n++
			}
		}
		if n > 0 {
			out.add(fmt.Sprintf("%s:%d", display, n))
		}
	default:
		var matchIdxs []int
		for i, line := range lines {
			if i%1024 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if opts.re.MatchString(line) {
				matchIdxs = append(matchIdxs, i)
			}
		}
		if len(matchIdxs) == 0 {
			return nil
		}
		grepEmitContent(out, display, lines, matchIdxs, opts.context)
	}
	return nil
}

func grepEmitContent(out *grepOutput, display string, lines []string, matchIdxs []int, contextLines int) {
	type span struct{ lo, hi int }
	var spans []span
	for _, m := range matchIdxs {
		lo := m - contextLines
		if lo < 0 {
			lo = 0
		}
		hi := m + contextLines
		if hi >= len(lines) {
			hi = len(lines) - 1
		}
		if len(spans) > 0 && lo <= spans[len(spans)-1].hi+1 {
			if hi > spans[len(spans)-1].hi {
				spans[len(spans)-1].hi = hi
			}
		} else {
			spans = append(spans, span{lo, hi})
		}
	}
	isMatch := make(map[int]bool, len(matchIdxs))
	for _, m := range matchIdxs {
		isMatch[m] = true
	}
	for _, sp := range spans {
		for i := sp.lo; i <= sp.hi; i++ {
			sep := byte('-')
			if isMatch[i] {
				sep = ':'
			}
			entry := fmt.Sprintf("%s%c%d%c%s", display, sep, i+1, sep, truncateGrepLine(lines[i]))
			if !out.add(entry) {
				return
			}
		}
	}
}

func truncateGrepLine(s string) string {
	const suffix = " ... [line truncated]"
	if len(s) <= grepMaxLineBytes {
		return s
	}
	return trimUTF8Bytes(s, grepMaxLineBytes) + suffix
}

// grepOutput accumulates results and enforces head_limit and the output-size
// cap. add is called with each candidate result; it returns false once the
// output is full (and sets truncated when there was at least one result beyond
// the limit).
type grepOutput struct {
	headLimit int
	budget    int
	b         strings.Builder
	count     int
	stop      bool
	truncated bool
	sizeHit   bool
}

func newGrepOutput(headLimit int) *grepOutput {
	return &grepOutput{headLimit: headLimit, budget: grepMaxOutput - 240}
}

func (o *grepOutput) add(entry string) bool {
	if o.stop {
		return false
	}
	if o.count >= o.headLimit {
		o.stop = true
		o.truncated = true
		return false
	}
	if o.b.Len()+len(entry)+1 > o.budget {
		if o.count == 0 {
			room := o.budget - 1
			if room < 0 {
				room = 0
			}
			o.b.WriteString(trimUTF8Bytes(entry, room))
			o.b.WriteByte('\n')
			o.count++
			o.stop = true
			o.truncated = true
			o.sizeHit = true
			return false
		}
		o.stop = true
		o.truncated = true
		o.sizeHit = true
		return false
	}
	o.b.WriteString(entry)
	o.b.WriteByte('\n')
	o.count++
	return true
}

func (o *grepOutput) render() string {
	var b strings.Builder
	b.WriteString(o.b.String())
	if o.truncated {
		if o.sizeHit {
			fmt.Fprintf(&b, "[output truncated at the %d KiB limit; narrow the search or lower head_limit]\n", grepMaxOutput>>10)
		} else {
			fmt.Fprintf(&b, "[truncated: showing the first %d results; narrow the search or raise head_limit]\n", o.headLimit)
		}
	}
	return b.String()
}
