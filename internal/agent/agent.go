// Package agent is `asre agent` and `ard agent`: the commands an agent runs
// inside its sandbox to talk to the server, and the loop that runs the agent
// itself.
package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const usage = `usage: APP agent <command>

  notify "<message>"                       message the owner; nothing to decide
  ask "<message>"                          message the owner; needs an answer
  propose <action> '<json>' "<message>"    propose an action the owner can approve, e.g.
                                           propose restart '{"namespace":"shop","kind":"deployment","name":"api"}' "..."
  tool <name> '<json>'                     call one of the server's other tools
  repo                                     fresh copy of the repository in /workspace/repo
  pull-request "<title>" "<description>"   open or update this task's pull request
  build <image> [<directory>]              build the directory's Dockerfile and push the image
                                           (where the server builds images)
  loop                                     run the agent (the task's command)
`

// Env holds what the server passes to every task.
type Env struct {
	App                          string // "asre" or "ard"
	URL, Token, Owner, Workspace string
	Kubeconfig                   string        // where to write a kubeconfig for the server's Kubernetes proxy, if anywhere
	TurnTimeout                  time.Duration // how long one turn of the agent may take
	HTTP                         *http.Client
}

func envFromOS(app string) *Env {
	p := strings.ToUpper(app) + "_"
	ws := os.Getenv(p + "WORKSPACE")
	if ws == "" {
		ws = "/workspace"
	}
	turn, err := time.ParseDuration(os.Getenv(p + "TURN_TIMEOUT"))
	if err != nil || turn <= 0 {
		turn = 30 * time.Minute
	}
	return &Env{
		App:         app,
		TurnTimeout: turn,
		URL:         os.Getenv(p + "URL"),
		Token:       os.Getenv(p + "TASK_TOKEN"),
		Owner:       os.Getenv(p + "OWNER"),
		Kubeconfig:  os.Getenv(p + "KUBECONFIG"),
		Workspace:   ws,
		HTTP:        &http.Client{Timeout: 120 * time.Second},
	}
}

// Main runs `<app> agent <args>` and returns the exit code.
func Main(app, version string, args []string) int {
	usage := strings.ReplaceAll(usage, "APP", app)
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	e := envFromOS(app)
	if e.URL == "" || e.Token == "" {
		p := strings.ToUpper(app)
		fmt.Fprintf(os.Stderr, "%s_URL and %s_TASK_TOKEN must be set; %s agent runs inside a task\n", p, p, app)
		return 2
	}
	var err error
	switch cmd, rest := args[0], args[1:]; cmd {
	case "notify", "ask":
		if len(rest) == 0 {
			err = errUsage
			break
		}
		err = e.message(cmd, map[string]any{"text": strings.Join(rest, " ")})
	case "propose":
		if len(rest) < 3 {
			err = errUsage
			break
		}
		body := map[string]any{}
		if json.Unmarshal([]byte(rest[1]), &body) != nil {
			err = fmt.Errorf("the parameters must be a JSON object, got %q", rest[1])
			break
		}
		body["action"], body["text"] = rest[0], strings.Join(rest[2:], " ")
		err = e.message("propose", body)
	case "tool":
		if len(rest) < 1 || len(rest) > 2 {
			err = errUsage
			break
		}
		err = e.tool(rest[0], append(rest[1:], "{}")[0])
	case "build":
		if len(rest) < 1 || len(rest) > 2 {
			err = errUsage
			break
		}
		err = e.build(context.Background(), rest[0], append(rest[1:], ".")[0])
	case "repo":
		err = e.repo()
	case "pull-request":
		if len(rest) < 2 {
			err = errUsage
			break
		}
		err = e.pullRequest(rest[0], strings.Join(rest[1:], " "))
	case "loop":
		e.update(version)
		err = e.loop(context.Background())
	default:
		err = errUsage
	}
	if errors.Is(err, errUsage) {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

var errUsage = errors.New("usage")

// call POSTs body (or GETs without one) to /task/<endpoint> and decodes the JSON reply into out.
func (e *Env) call(method, endpoint string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.URL+"/task/"+endpoint, r)
	if err != nil {
		return err
	}
	req.Header.Set("X-Task-Token", e.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var msg struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &msg) == nil && msg.Error != "" {
			return fmt.Errorf("failed (HTTP %d): %s", resp.StatusCode, msg.Error)
		}
		return fmt.Errorf("failed (HTTP %d): %s", resp.StatusCode, bytes.TrimSpace(data))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (e *Env) message(endpoint string, body map[string]any) error {
	if err := e.call(http.MethodPost, endpoint, body, nil); err != nil {
		return err
	}
	fmt.Println("sent")
	return nil
}

// ------------------------------------------------------------------ repo

// update replaces this binary with the server's when they differ, and starts
// over as it. A workspace gets the binary when it is built, but a task lives
// across upgrades of the server: resumed days later, it would speak an older
// protocol than the server expects (and not know of, say, attachments).
// Failing to update is not fatal: the loop goes on as it is.
func (e *Env) update(version string) {
	guard := strings.ToUpper(e.App) + "_UPDATED"
	if os.Getenv(guard) != "" {
		return
	}
	var server struct {
		Version string `json:"version"`
	}
	resp, err := e.HTTP.Get(e.URL + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "update:", err)
		return
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&server)
	resp.Body.Close()
	if err != nil || server.Version == "" || server.Version == version {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "update:", err)
		return
	}
	next := exe + ".next"
	if err := e.fetch(e.URL+"/bin/"+e.App+"?v="+url.QueryEscape(server.Version), next); err != nil {
		fmt.Fprintln(os.Stderr, "update:", err)
		return
	}
	if err := os.Chmod(next, 0o755); err == nil {
		err = os.Rename(next, exe)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "update:", err)
		return
	}
	fmt.Fprintf(os.Stderr, "updated %s from %s to %s\n", e.App, version, server.Version)
	if err := syscall.Exec(exe, os.Args, append(os.Environ(), guard+"=1")); err != nil {
		fmt.Fprintln(os.Stderr, "update:", err)
	}
}

// attachments downloads what the owner has attached and the workspace does
// not have yet.
func (e *Env) attachments() error {
	var list struct {
		Files []struct {
			Name string `json:"name"`
		} `json:"files"`
	}
	if err := e.call(http.MethodGet, "attachments", nil, &list); err != nil {
		return err
	}
	dir := filepath.Join(e.Workspace, "attachments")
	for _, f := range list.Files {
		name := filepath.Base(f.Name)
		dst := filepath.Join(dir, name)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := e.download("attachments/"+url.PathEscape(name), dst); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// download saves what a task endpoint returns as dst, or nothing if it fails.
func (e *Env) download(endpoint, dst string) error {
	return e.fetch(e.URL+"/task/"+endpoint, dst)
}

func (e *Env) fetch(from, dst string) error {
	req, err := http.NewRequest(http.MethodGet, from, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Task-Token", e.Token)
	// e.HTTP gives up after a time that suits its small calls
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		return fmt.Errorf("failed (HTTP %d): %s", resp.StatusCode, bytes.TrimSpace(b))
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".part-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

func (e *Env) repoDir() string { return filepath.Join(e.Workspace, "repo") }

func (e *Env) repo() error {
	req, err := http.NewRequest(http.MethodGet, e.URL+"/task/repo", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Task-Token", e.Token)
	resp, err := e.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		return fmt.Errorf("failed (HTTP %d): %s", resp.StatusCode, bytes.TrimSpace(b))
	}
	sha := resp.Header.Get("X-Base-Sha")
	dir := e.repoDir()
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := extract(resp.Body, dir); err != nil {
		return fmt.Errorf("extracting: %w", err)
	}
	if err := git(dir, "init", "-q"); err != nil {
		return err
	}
	if err := git(dir, "add", "-A"); err != nil {
		return err
	}
	if err := git(dir, "-c", "user.name="+e.App, "-c", "user.email="+e.App+"@localhost", "commit", "-qm", "base "+sha); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "base-sha"), []byte(sha), 0o644); err != nil {
		return err
	}
	fmt.Printf("the repository at %s is in %s\n", sha, dir)
	return nil
}

// extract unpacks a GitHub tarball into dir, dropping its top-level directory.
func extract(r io.Reader, dir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		_, rel, _ := strings.Cut(h.Name, "/")
		if rel == "" {
			continue
		}
		dst := filepath.Join(dir, rel)
		if !strings.HasPrefix(dst, filepath.Clean(dir)+string(os.PathSeparator)) {
			return fmt.Errorf("unsafe path in archive: %s", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)&0o755|0o644)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			f.Close()
			if err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(h.Linkname, dst); err != nil {
				return err
			}
		}
	}
}

func git(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %v: %s", args[0], err, bytes.TrimSpace(out))
	}
	return nil
}

func (e *Env) pullRequest(title, body string) error {
	dir := e.repoDir()
	base, err := os.ReadFile(filepath.Join(dir, ".git", "base-sha"))
	if err != nil {
		// a repository fetched by asre 0.3 or earlier
		base, err = os.ReadFile(filepath.Join(dir, ".git", "asre-base"))
	}
	if err != nil {
		return fmt.Errorf("run `%s agent repo` first", e.App)
	}
	if err := git(dir, "add", "-A"); err != nil {
		return err
	}
	// -z: NUL-separated status and path pairs, with paths as they are on disk
	cmd := exec.Command("git", "diff", "--cached", "--name-status", "--no-renames", "-z", "HEAD")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("git diff: %w", err)
	}
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	files := map[string]*string{}
	for i := 0; i+1 < len(fields); i += 2 {
		status, path := fields[i], fields[i+1]
		if status == "D" {
			files[path] = nil
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			return err
		}
		// the change travels as JSON, which would silently mangle anything else
		if !utf8.Valid(b) {
			return fmt.Errorf("%s is not UTF-8 text; pull requests cannot carry binary files", path)
		}
		s := string(b)
		files[path] = &s
	}
	if len(files) == 0 {
		return fmt.Errorf("no changes in %s", dir)
	}
	var res struct {
		URL string `json:"url"`
	}
	err = e.call(http.MethodPost, "pull-request", map[string]any{
		"title": title, "body": body, "base_sha": strings.TrimSpace(string(base)), "files": files,
	}, &res)
	if err != nil {
		return err
	}
	fmt.Println(res.URL)
	return nil
}

// ------------------------------------------------------------------ loop

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// loop is the task's command. It runs on every start of the sandbox,
// including each resume after a suspend: the first run starts a Claude Code
// session on the goal, later runs continue that session with the replies
// that arrived, until there are none left.
func (e *Env) loop(ctx context.Context) error {
	dir := filepath.Join(e.Workspace, ".agent")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := e.writeKubeconfig(); err != nil {
		return err
	}
	sessionFile := filepath.Join(dir, "session")
	if _, err := os.Stat(sessionFile); errors.Is(err, os.ErrNotExist) {
		goal, err := os.ReadFile(os.Getenv("AX_GOAL_FILE"))
		if err != nil {
			return fmt.Errorf("reading the goal: %w", err)
		}
		id := sessionID()
		if err := os.WriteFile(sessionFile, []byte(id), 0o644); err != nil {
			return err
		}
		e.turn(ctx, string(goal), "--session-id", id)
	}
	id, err := os.ReadFile(sessionFile)
	if err != nil {
		return err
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
			e.turn(ctx, strings.Join(inbox.Messages, "\n\n"), "--resume", strings.TrimSpace(string(id)))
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

// sessionID is AX's session id for the task when it is a UUID (Claude Code
// requires one), otherwise a new one.
func sessionID() string {
	if f := os.Getenv("AX_SESSION_FILE"); f != "" {
		if b, err := os.ReadFile(f); err == nil && uuidRE.MatchString(strings.TrimSpace(string(b))) {
			return strings.TrimSpace(string(b))
		}
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// writeKubeconfig points kubectl at the server's Kubernetes proxy for this
// task. The task's token is part of the address: kubectl sends no credentials
// over plain HTTP, and the sandbox's egress gateway is what carries it.
func (e *Env) writeKubeconfig() error {
	if e.Kubeconfig == "" {
		return nil
	}
	// Without a namespace kubectl uses "default", where the agent may do
	// nothing. A server that names none leaves it at that.
	var kube struct {
		Namespace string `json:"namespace"`
	}
	if err := e.call(http.MethodGet, "kube", nil, &kube); err != nil {
		fmt.Fprintln(os.Stderr, "kubeconfig: no namespace:", err)
	}
	namespace := ""
	if kube.Namespace != "" {
		namespace = "\n    namespace: " + kube.Namespace
	}
	cfg := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: %s/kube/%s
contexts:
- name: cluster
  context:
    cluster: cluster%s
current-context: cluster
`, e.URL, e.Token, namespace)
	if err := os.MkdirAll(filepath.Dir(e.Kubeconfig), 0o755); err != nil {
		return err
	}
	return os.WriteFile(e.Kubeconfig, []byte(cfg), 0o600)
}

// turn runs one Claude Code turn. The owner must always hear something, so if
// the agent neither sent a message nor handed its work on, its output or
// error is sent for it.
func (e *Env) turn(ctx context.Context, prompt, sessionFlag, session string) {
	dir := filepath.Join(e.Workspace, ".agent")
	if err := e.call(http.MethodPost, "turn-start", map[string]any{}, nil); err != nil {
		fmt.Fprintln(os.Stderr, "turn-start:", err)
	}
	if err := e.attachments(); err != nil {
		fmt.Fprintln(os.Stderr, "attachments:", err)
		prompt += "\n\n(automatic) Fetching the attachments failed: " + err.Error()
	}
	ctx, cancel := context.WithTimeout(ctx, e.TurnTimeout)
	defer cancel()
	// the event stream, not only the final words: follow reports from it
	args := []string{"-p", prompt, sessionFlag, session, "--dangerously-skip-permissions", "--output-format", "stream-json", "--verbose"}
	if cfgs := e.mcpConfigs(dir); len(cfgs) > 0 {
		args = append(args, "--mcp-config")
		args = append(args, cfgs...)
	}
	cmd := exec.CommandContext(ctx, "claude", args...)
	cmd.Dir = e.Workspace
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(e.Workspace, "bin")+":"+os.Getenv("PATH"))
	errLog, _ := os.OpenFile(filepath.Join(dir, "errors.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if errLog != nil {
		cmd.Stderr = errLog
		defer errLog.Close()
	}
	var final string
	stream, runErr := cmd.StdoutPipe()
	if runErr == nil {
		runErr = cmd.Start()
	}
	if runErr == nil {
		transcript, _ := os.OpenFile(filepath.Join(dir, "transcript.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		var log io.Writer
		if transcript != nil {
			log = transcript
		}
		final = e.follow(stream, log)
		if transcript != nil {
			transcript.Close()
		}
		runErr = cmd.Wait()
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
		tail, _ := os.ReadFile(filepath.Join(dir, "errors.log"))
		if len(tail) > 250 {
			tail = tail[len(tail)-250:]
		}
		text = fmt.Sprintf("**What** The agent stopped with an error (%v).\n**Why** %s", runErr, bytes.TrimSpace(bytes.ToValidUTF8(tail, nil)))
	}
	if err := e.message("notify", map[string]any{"text": text, "fallback": true}); err != nil {
		fmt.Fprintln(os.Stderr, "fallback notify failed:", err)
	}
}

// mcpConfigs returns the MCP config files for Claude Code: the server's tools,
// authenticated with this task's token (a Workspace's MCP servers cannot carry
// per-task headers), and the Workspace's MCP servers, which AX writes to
// AX_MCP_CONFIG_FILE.
func (e *Env) mcpConfigs(dir string) []string {
	var files []string
	own, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		e.App: map[string]any{"type": "http", "url": e.URL + "/mcp", "headers": map[string]string{"X-Task-Token": e.Token}},
	}})
	f := filepath.Join(dir, e.App+"-mcp.json")
	if err := os.WriteFile(f, own, 0o600); err == nil {
		files = append(files, f)
	}
	if ws := os.Getenv("AX_MCP_CONFIG_FILE"); ws != "" {
		var cfg struct {
			Servers map[string]any `json:"mcpServers"`
		}
		if b, err := os.ReadFile(ws); err == nil && json.Unmarshal(b, &cfg) == nil && len(cfg.Servers) > 0 {
			files = append(files, ws)
		}
	}
	return files
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func appendFile(path string, data []byte) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(data)
}

// tool calls one of the server's tools and prints its result.
func (e *Env) tool(name, params string) error {
	if !json.Valid([]byte(params)) {
		return fmt.Errorf("the parameters must be a JSON object, got %q", params)
	}
	var res struct {
		Result string `json:"result"`
	}
	if err := e.call(http.MethodPost, "tool/"+name, json.RawMessage(params), &res); err != nil {
		return err
	}
	fmt.Println(res.Result)
	return nil
}

// build sends dir to the server as a build context, waits for the image to be
// built and pushed, and prints its reference.
func (e *Env) build(ctx context.Context, image, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, "Dockerfile")); err != nil {
		return fmt.Errorf("%s has no Dockerfile", dir)
	}
	var buf bytes.Buffer
	if err := archive(&buf, dir); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.URL+"/task/build?image="+url.QueryEscape(image), &buf)
	if err != nil {
		return err
	}
	req.Header.Set("X-Task-Token", e.Token)
	req.Header.Set("Content-Type", "application/gzip")
	resp, err := e.HTTP.Do(req)
	if err != nil {
		return err
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	var started struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &started)
	if resp.StatusCode != http.StatusOK || started.ID == "" {
		return fmt.Errorf("failed (HTTP %d): %s", resp.StatusCode, cmp(started.Error, string(bytes.TrimSpace(data))))
	}
	fmt.Fprintln(os.Stderr, "building; this takes a few minutes")
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
		var st struct {
			Done  bool   `json:"done"`
			OK    bool   `json:"ok"`
			Image string `json:"image"`
			Log   string `json:"log"`
		}
		if err := e.call(http.MethodGet, "build/"+started.ID, nil, &st); err != nil {
			return err
		}
		if !st.Done {
			continue
		}
		if !st.OK {
			return fmt.Errorf("the build failed:\n%s", st.Log)
		}
		fmt.Println(st.Image)
		return nil
	}
}

func cmp(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// archive writes dir as a gzipped tarball, without its .git directory.
func archive(w io.Writer, dir string) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&os.ModeSymlink != 0 {
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		} else if !info.Mode().IsRegular() && !info.IsDir() {
			return nil
		}
		h, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}
