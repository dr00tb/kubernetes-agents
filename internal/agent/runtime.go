package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

// maxToolText bounds how much text one tool result can add to the context.
const maxToolText = 300_000

// toolRegistry maps the names models call to their tools.
type toolRegistry struct {
	list   []agentTool
	byName map[string]agentTool
}

func newToolRegistry(tools []agentTool) *toolRegistry {
	r := &toolRegistry{byName: map[string]agentTool{}}
	for _, t := range tools {
		if t.Name == "" {
			continue
		}
		if _, ok := r.byName[t.Name]; ok {
			continue
		}
		r.byName[t.Name] = t
		r.list = append(r.list, t)
	}
	return r
}

func (r *toolRegistry) specs() []llm.Tool {
	out := make([]llm.Tool, 0, len(r.list))
	for _, t := range r.list {
		schema := t.Schema
		if len(schema) == 0 || !json.Valid(schema) {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		out = append(out, llm.Tool{Name: t.Name, Description: t.Description, InputSchema: schema})
	}
	return out
}

// loop is the task's command. It runs on every start of the sandbox, including
// each resume after a suspend: the first run starts a conversation on the
// goal, later runs continue that conversation with the replies that arrived,
// until there are none left.
func (e *Env) loop(ctx context.Context) error {
	dir := filepath.Join(e.Workspace, ".agent")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := e.writeKubeconfig(); err != nil {
		return err
	}
	path := filepath.Join(dir, "conversation.json")
	sess, existed, err := loadSession(path)
	if err != nil {
		// Keep the unreadable file for inspection and start a fresh
		// conversation instead of leaving the task wedged on every resume.
		fmt.Fprintln(os.Stderr, "conversation:", err)
		backup := path + ".corrupt"
		if rerr := os.Rename(path, backup); rerr != nil {
			return fmt.Errorf("reading the conversation (%v) and moving it to %s: %w", err, backup, rerr)
		}
		sess, existed = &session{Version: sessionVersion}, false
		recovered := fmt.Sprintf("(automatic) The saved conversation could not be read (%v). It was moved aside to %s, and this conversation starts fresh; earlier history is unavailable.", err, filepath.Base(backup))
		goal, gerr := os.ReadFile(os.Getenv("AX_GOAL_FILE"))
		if gerr != nil {
			_ = e.message("notify", map[string]any{
				"text":     "**What** The agent's saved conversation could not be read and the task goal is unavailable (" + gerr.Error() + ").\n**Needs** Cancel this task and start it again.",
				"fallback": true,
			})
			return fmt.Errorf("reading the goal after the conversation was moved aside: %w", gerr)
		}
		e.turn(ctx, sess, path, string(goal)+"\n\n"+recovered)
		existed = true
	}
	if !existed {
		goal, err := os.ReadFile(os.Getenv("AX_GOAL_FILE"))
		if err != nil {
			return fmt.Errorf("reading the goal: %w", err)
		}
		e.turn(ctx, sess, path, string(goal))
	}
	for {
		var inbox struct {
			Messages []string `json:"messages"`
		}
		if err := e.call(http.MethodGet, "inbox", nil, &inbox); err != nil {
			return err
		}
		if len(inbox.Messages) > 0 {
			// each message says who it is from
			e.turn(ctx, sess, path, strings.Join(inbox.Messages, "\n\n"))
			continue
		}
		var done struct {
			Continue bool `json:"continue"`
		}
		if err := e.call(http.MethodPost, "turn-done", nil, &done); err != nil {
			return err
		}
		if !done.Continue {
			return nil
		}
	}
}

// turn runs one turn of the agent. The owner must always hear something, so if
// the agent neither sent a message nor handed its work on, its output or
// error is sent for it.
func (e *Env) turn(ctx context.Context, sess *session, path, prompt string) {
	dir := filepath.Join(e.Workspace, ".agent")
	if err := e.call(http.MethodPost, "turn-start", map[string]any{}, nil); err != nil {
		fmt.Fprintln(os.Stderr, "turn-start:", err)
	}
	if err := e.attachments(); err != nil {
		fmt.Fprintln(os.Stderr, "attachments:", err)
		prompt += "\n\n(automatic) Fetching the attachments failed: " + err.Error()
	}
	turnCtx, cancel := context.WithTimeout(ctx, e.TurnTimeout)
	defer cancel()

	p := newProgress()
	stopProgress := e.startProgressReports(p)
	defer stopProgress()

	errLog, _ := os.OpenFile(filepath.Join(dir, "errors.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if errLog != nil {
		defer errLog.Close()
	}
	transcript, _ := os.OpenFile(filepath.Join(dir, "transcript.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if transcript != nil {
		defer transcript.Close()
	}
	var log io.Writer
	if transcript != nil {
		log = transcript
	}

	var final string
	var runErr error
	cfg, err := llmConfigFromEnv()
	if err != nil {
		runErr = err
	} else if provider, err := llm.New(cfg); err != nil {
		runErr = err
	} else {
		// A previous turn may have stopped mid-tool-call (timeout or cancel).
		// Give those calls error results before the next request.
		sess.repair()
		sess.user(prompt)
		if err := sess.save(path); err != nil {
			runErr = err
		} else {
			logEvent(log, "user", map[string]any{"text": prompt})
			final, runErr = e.runTurn(turnCtx, sess, path, provider, p, log)
			if runErr != nil {
				logEvent(log, "error", map[string]any{"error": runErr.Error()})
			}
		}
	}

	stopProgress()
	e.reportProgress(p, true)

	var tail []byte
	if runErr != nil {
		if errLog != nil {
			_, _ = fmt.Fprintf(errLog, "%s\n", runErr)
		}
		tail, _ = os.ReadFile(filepath.Join(dir, "errors.log"))
		if len(tail) > 250 {
			tail = tail[len(tail)-250:]
		}
	}

	var turn struct {
		Sent bool `json:"sent"`
	}
	if err := e.call(http.MethodGet, "turn", nil, &turn); err == nil && turn.Sent {
		return
	}
	// the server shortens a fallback to its message limit
	text := truncate(strings.TrimSpace(final), 4000)
	if runErr != nil {
		text = fmt.Sprintf("**What** The agent stopped with an error (%v).\n**Why** %s", runErr, bytes.TrimSpace(bytes.ToValidUTF8(tail, nil)))
	}
	if err := e.message("notify", map[string]any{"text": text, "fallback": true}); err != nil {
		fmt.Fprintln(os.Stderr, "fallback notify failed:", err)
	}
}

// runTurn asks the model for actions until it answers without a tool call.
func (e *Env) runTurn(ctx context.Context, sess *session, path string, provider llm.Provider, p *progress, log io.Writer) (string, error) {
	mcpTools, closeTools := e.mcpTools(ctx)
	if closeTools != nil {
		defer closeTools()
	}
	reg := newToolRegistry(append(builtinTools(e.Workspace), mcpTools...))
	specs := reg.specs()
	compactions := 0
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		resp, err := provider.Complete(ctx, llm.Request{
			System:   systemPrompt(e.Workspace),
			Messages: sess.Messages,
			Tools:    specs,
		})
		if err != nil {
			// A long conversation can outgrow the model's context window.
			// Shorten it locally and retry a couple of times before giving up.
			if compactions < 2 && isContextOverflow(err) && compactSession(sess) {
				compactions++
				if saveErr := sess.save(path); saveErr != nil {
					return "", saveErr
				}
				logEvent(log, "compacted", map[string]any{"attempt": compactions})
				continue
			}
			return "", err
		}
		p.usage(resp.Usage)
		if text := llm.Text(resp.Content); strings.TrimSpace(text) != "" {
			p.text(text)
		}
		resp.ToolCalls = sess.normalizeNewToolCalls(resp.ToolCalls)
		if outputLimitStop(resp.StopReason) {
			return "", fmt.Errorf("the model stopped at its output limit (%s); raise LLM_MAX_TOKENS or split the work into smaller steps", resp.StopReason)
		}
		if len(resp.ToolCalls) == 0 && len(resp.Content) == 0 {
			return "", fmt.Errorf("the model %s returned an empty response", provider.Name())
		}
		sess.assistant(resp)
		if err := sess.save(path); err != nil {
			return "", err
		}
		logEvent(log, "assistant", map[string]any{
			"content": loggableParts(resp.Content), "tool_calls": resp.ToolCalls,
		})
		if len(resp.ToolCalls) == 0 {
			final := llm.Text(resp.Content)
			logEvent(log, "result", map[string]any{"result": final})
			return final, nil
		}
		for _, tc := range resp.ToolCalls {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			p.step(tc.Name, tc.Arguments)
			tool, ok := reg.byName[tc.Name]
			var result llm.ToolResult
			if !ok {
				result = errorResult(fmt.Sprintf("there is no tool named %q", tc.Name))
			} else if r, callErr := tool.Call(ctx, tc.Arguments); callErr != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				result = errorResult(callErr.Error())
			} else {
				result = r
			}
			result = limitToolResult(result)
			sess.toolResult(tc, result)
			if err := sess.save(path); err != nil {
				return "", err
			}
			logEvent(log, "tool", map[string]any{
				"tool_call_id": tc.ID, "tool_name": tc.Name,
				"is_error": result.IsError, "content": loggableParts(result.Content),
			})
		}
	}
}

// outputLimitStop reports whether a provider stop reason means the reply was
// cut off at the output token limit rather than finishing on its own.
func outputLimitStop(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "length", "max_tokens", "max_output_tokens", "model_length":
		return true
	}
	return false
}

func limitToolResult(r llm.ToolResult) llm.ToolResult {
	left := maxToolText
	out := make([]llm.Part, 0, len(r.Content))
	for _, p := range r.Content {
		if p.Type != "text" {
			out = append(out, p)
			continue
		}
		runes := []rune(p.Text)
		if left <= 0 {
			continue
		}
		if len(runes) > left {
			p.Text = string(runes[:left]) + "\n\n(output truncated)"
		}
		left -= len([]rune(p.Text))
		out = append(out, p)
	}
	r.Content = out
	return r
}

func loggableParts(parts []llm.Part) []map[string]any {
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		if p.Type == "image" {
			out = append(out, map[string]any{"type": "image", "media_type": p.MediaType, "bytes": len(p.Data)})
			continue
		}
		out = append(out, map[string]any{"type": p.Type, "text": p.Text})
	}
	return out
}

func logEvent(w io.Writer, typ string, fields map[string]any) {
	if w == nil {
		return
	}
	if fields == nil {
		fields = map[string]any{}
	}
	fields["type"] = typ
	b, err := json.Marshal(fields)
	if err != nil {
		return
	}
	_, _ = w.Write(append(b, '\n'))
}
