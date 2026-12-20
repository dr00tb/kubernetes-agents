package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

func mcpTestSchema() map[string]any {
	return map[string]any{"type": "object"}
}

func mcpWriteConfig(t *testing.T, servers map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mcpToolByName(t *testing.T, tools []agentTool, name string) agentTool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found; have %v", name, mcpToolNames(tools))
	return agentTool{}
}

func mcpToolNames(tools []agentTool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}

func mcpCallTool(t *testing.T, tools []agentTool, name, args string) llm.ToolResult {
	t.Helper()
	res, err := mcpToolByName(t, tools, name).Call(context.Background(), json.RawMessage(args))
	if err != nil {
		t.Fatalf("calling %s: %v", name, err)
	}
	return res
}

func mcpCaptureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	out := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		out <- string(b)
	}()
	defer func() {
		os.Stderr = old
		_ = w.Close()
		_ = r.Close()
	}()
	fn()
	_ = w.Close()
	os.Stderr = old
	s := <-out
	_ = r.Close()
	return s
}

func TestMCPToolsAppServer(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "app", Version: "test"}, &mcp.ServerOptions{PageSize: 1})
	srv.AddTool(&mcp.Tool{
		Name:        "echo",
		Description: "echo text",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"text": map[string]any{"type": "string"}},
			"required":   []string{"text"},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo:" + in.Text}}}, nil
	})
	srv.AddTool(&mcp.Tool{Name: "fail", Description: "tool level failure", InputSchema: mcpTestSchema()},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "boom"}}}, nil
		})
	srv.AddTool(&mcp.Tool{Name: "explode", Description: "protocol level failure", InputSchema: mcpTestSchema()},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return nil, errors.New("protocol explosion")
		})
	imageBytes := []byte{0x89, 0x50, 0x4e, 0x47}
	blobBytes := []byte("blob-bytes")
	srv.AddTool(&mcp.Tool{Name: "rich", Description: "returns many content kinds", InputSchema: mcpTestSchema()},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.TextContent{Text: "hello"},
				&mcp.ImageContent{MIMEType: "image/png", Data: imageBytes},
				&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///note.txt", MIMEType: "text/plain", Text: "note body"}},
				&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///blob.bin", MIMEType: "application/octet-stream", Blob: blobBytes}},
				&mcp.ResourceLink{URI: "https://example.com/doc", Name: "doc", MIMEType: "text/html", Description: "the docs"},
				&mcp.AudioContent{MIMEType: "audio/wav", Data: []byte("wav")},
			}}, nil
		})
	srv.AddTool(&mcp.Tool{Name: "structured", Description: "structured only", InputSchema: mcpTestSchema()},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{StructuredContent: map[string]any{"answer": 42}}, nil
		})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	var requests, bad atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/mcp" || r.Header.Get("X-Task-Token") != "secret-token" {
			bad.Add(1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()

	e := &Env{App: "asre", URL: ts.URL, Token: "secret-token", Workspace: t.TempDir(), HTTP: ts.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tools, closeTools := e.mcpTools(ctx)
	defer closeTools()
	if bad.Load() != 0 {
		t.Fatalf("%d requests lacked the task token or path", bad.Load())
	}
	if requests.Load() == 0 {
		t.Fatal("no MCP requests arrived")
	}

	wantNames := []string{"mcp__asre__echo", "mcp__asre__explode", "mcp__asre__fail", "mcp__asre__rich", "mcp__asre__structured"}
	gotNames := mcpToolNames(tools)
	if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("tools = %v, want %v", gotNames, wantNames)
	}
	echo := mcpToolByName(t, tools, "mcp__asre__echo")
	if echo.Description != "echo text" {
		t.Errorf("echo description = %q", echo.Description)
	}
	if !json.Valid(echo.Schema) || !strings.Contains(string(echo.Schema), `"text"`) {
		t.Errorf("echo schema = %s", echo.Schema)
	}
	for _, tool := range tools {
		if !json.Valid(tool.Schema) {
			t.Errorf("%s has invalid schema %s", tool.Name, tool.Schema)
		}
	}

	res := mcpCallTool(t, tools, "mcp__asre__echo", `{"text":"hi"}`)
	if res.IsError || llm.Text(res.Content) != "echo:hi" {
		t.Errorf("echo result = %+v", res)
	}

	res = mcpCallTool(t, tools, "mcp__asre__fail", `{}`)
	if !res.IsError || llm.Text(res.Content) != "boom" {
		t.Errorf("fail result = %+v", res)
	}

	res = mcpCallTool(t, tools, "mcp__asre__explode", `{}`)
	if !res.IsError || !strings.Contains(llm.Text(res.Content), "protocol explosion") {
		t.Errorf("explode result = %+v", res)
	}

	res = mcpCallTool(t, tools, "mcp__asre__rich", `{}`)
	if res.IsError {
		t.Fatalf("rich result is error: %+v", res)
	}
	if len(res.Content) != 6 {
		t.Fatalf("rich parts = %d, want 6: %+v", len(res.Content), res.Content)
	}
	if p := res.Content[0]; p.Type != "text" || p.Text != "hello" {
		t.Errorf("part 0 = %+v", p)
	}
	if p := res.Content[1]; p.Type != "image" || p.MediaType != "image/png" || p.Data != base64.StdEncoding.EncodeToString(imageBytes) {
		t.Errorf("part 1 = %+v", p)
	}
	if p := res.Content[2]; p.Type != "text" || p.Text != "note body" {
		t.Errorf("part 2 = %+v", p)
	}
	blobText := res.Content[3].Text
	if !strings.Contains(blobText, "file:///blob.bin") || !strings.Contains(blobText, "application/octet-stream") ||
		!strings.Contains(blobText, base64.StdEncoding.EncodeToString(blobBytes)) {
		t.Errorf("part 3 = %q", blobText)
	}
	linkText := res.Content[4].Text
	for _, want := range []string{"doc", "https://example.com/doc", "the docs"} {
		if !strings.Contains(linkText, want) {
			t.Errorf("part 4 = %q, missing %q", linkText, want)
		}
	}
	audioText := res.Content[5].Text
	if !strings.HasPrefix(audioText, "{") || !strings.Contains(audioText, `"type":"audio"`) || !strings.Contains(audioText, `"mimeType":"audio/wav"`) {
		t.Errorf("part 5 (JSON fallback) = %q", audioText)
	}

	res = mcpCallTool(t, tools, "mcp__asre__structured", `{}`)
	if res.IsError {
		t.Fatalf("structured result is error: %+v", res)
	}
	var structured map[string]any
	if err := json.Unmarshal([]byte(llm.Text(res.Content)), &structured); err != nil || structured["answer"] != float64(42) {
		t.Errorf("structured content = %q (err %v)", llm.Text(res.Content), err)
	}

	for _, args := range []string{`[]`, `"text"`, `not-json`, ``, `null`} {
		res, err := echo.Call(context.Background(), json.RawMessage(args))
		if err != nil {
			t.Errorf("invalid args %q returned Go error %v", args, err)
			continue
		}
		if !res.IsError || !strings.Contains(llm.Text(res.Content), "JSON object") {
			t.Errorf("invalid args %q result = %+v", args, res)
		}
	}

	cancelled, cancelCall := context.WithCancel(context.Background())
	cancelCall()
	if _, err := echo.Call(cancelled, json.RawMessage(`{"text":"hi"}`)); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled call error = %v, want context.Canceled", err)
	}

	closeTools()
	closeTools()
	if res, err := echo.Call(context.Background(), json.RawMessage(`{"text":"after close"}`)); err != nil || !res.IsError {
		t.Errorf("call after close = %+v, %v; want IsError result", res, err)
	}
}

func TestMCPWorkspaceConfigHTTP(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "workspace", Version: "test"}, nil)
	srv.AddTool(&mcp.Tool{Name: "lookup", Description: "look something up", InputSchema: mcpTestSchema()},
		func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "found by workspace server"}}}, nil
		})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	var authed, bad atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp/workspace" || r.Header.Get("X-Workspace-Key") != "wkey" || r.Header.Get("X-Task-Token") != "" {
			bad.Add(1)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		authed.Add(1)
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()
	dead := httptest.NewServer(http.NotFoundHandler())
	defer dead.Close()

	path := mcpWriteConfig(t, map[string]any{
		"work space.v2": map[string]any{
			"url":     ts.URL + "/mcp/workspace",
			"headers": map[string]string{"X-Workspace-Key": "wkey"},
		},
		"explicit": map[string]any{
			"type":    "streamable-http",
			"url":     ts.URL + "/mcp/workspace",
			"headers": map[string]string{"X-Workspace-Key": "wkey"},
		},
		"dead":       map[string]any{"type": "http", "url": dead.URL + "/mcp"},
		"badtype":    map[string]any{"type": "ftp", "url": "http://127.0.0.1:1"},
		"missingurl": map[string]any{"type": "http"},
		"empty":      map[string]any{},
		"badentry":   42,
	})
	t.Setenv("AX_MCP_CONFIG_FILE", path)

	e := &Env{App: "asre", Workspace: t.TempDir()}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tools, closeTools := e.mcpTools(ctx)
	defer closeTools()
	if bad.Load() != 0 {
		t.Fatalf("%d config server requests had a missing or wrong header", bad.Load())
	}
	wantNames := []string{"mcp__explicit__lookup", "mcp__work_space_v2__lookup"}
	if got := mcpToolNames(tools); strings.Join(got, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("tools = %v, want %v", got, wantNames)
	}
	for _, name := range wantNames {
		res := mcpCallTool(t, tools, name, `{"query":"x"}`)
		if res.IsError || llm.Text(res.Content) != "found by workspace server" {
			t.Errorf("%s result = %+v", name, res)
		}
	}
	if authed.Load() == 0 {
		t.Fatal("workspace server never received an authenticated request")
	}
	closeTools()
	closeTools()
}

func TestMCPConfigErrors(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		t.Setenv("AX_MCP_CONFIG_FILE", filepath.Join(t.TempDir(), "missing.json"))
		var tools []agentTool
		var closeFn func()
		out := mcpCaptureStderr(t, func() {
			tools, closeFn = (&Env{Workspace: t.TempDir()}).mcpTools(context.Background())
		})
		if len(tools) != 0 {
			t.Errorf("tools = %v", mcpToolNames(tools))
		}
		if !strings.Contains(out, "mcp:") || !strings.Contains(out, "reading") {
			t.Errorf("stderr = %q, want a reading error", out)
		}
		if closeFn == nil {
			t.Fatal("close is nil")
		}
		closeFn()
		closeFn()
	})

	malformed := []struct {
		name string
		body string
		want string
	}{
		{"not json", `{not json`, "parsing"},
		{"wrong root", `[]`, "parsing"},
		{"no servers", `{}`, "no mcpServers"},
	}
	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AX_MCP_CONFIG_FILE", path)
			var tools []agentTool
			var closeFn func()
			out := mcpCaptureStderr(t, func() {
				tools, closeFn = (&Env{Workspace: t.TempDir()}).mcpTools(context.Background())
			})
			if len(tools) != 0 {
				t.Errorf("tools = %v", mcpToolNames(tools))
			}
			if !strings.Contains(out, "mcp:") || !strings.Contains(out, tc.want) {
				t.Errorf("stderr = %q, want %q", out, tc.want)
			}
			if closeFn == nil {
				t.Fatal("close is nil")
			}
			closeFn()
			closeFn()
		})
	}
}

func TestMCPSSE(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "sse", Version: "test"}, nil)
	srv.AddTool(&mcp.Tool{Name: "ping", Description: "say pong", InputSchema: mcpTestSchema()},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil
		})
	handler := mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	var authed, bad atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-SSE-Key") != "skey" {
			bad.Add(1)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		authed.Add(1)
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()

	path := mcpWriteConfig(t, map[string]any{
		"sse-server": map[string]any{
			"type":    "sse",
			"url":     ts.URL,
			"headers": map[string]string{"X-SSE-Key": "skey"},
		},
	})
	t.Setenv("AX_MCP_CONFIG_FILE", path)
	e := &Env{Workspace: t.TempDir()}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tools, closeTools := e.mcpTools(ctx)
	defer closeTools()
	if bad.Load() != 0 {
		t.Fatalf("%d SSE requests lacked the configured header", bad.Load())
	}
	wantNames := []string{"mcp__sse-server__ping"}
	if got := mcpToolNames(tools); strings.Join(got, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("tools = %v, want %v", got, wantNames)
	}
	res := mcpCallTool(t, tools, "mcp__sse-server__ping", `{}`)
	if res.IsError || llm.Text(res.Content) != "pong" {
		t.Errorf("ping result = %+v", res)
	}
	if authed.Load() == 0 {
		t.Fatal("SSE server never received an authenticated request")
	}
	closeTools()
	closeTools()
}

func TestMCPStdioHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_HELPER") != "1" {
		return
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "stdio-helper", Version: "test"}, nil)
	srv.AddTool(&mcp.Tool{Name: "inspect", Description: "report process details", InputSchema: mcpTestSchema()},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			wd, _ := os.Getwd()
			info := map[string]any{
				"args":   os.Args,
				"cwd":    wd,
				"token":  os.Getenv("MCP_TEST_TOKEN"),
				"parent": os.Getenv("MCP_PARENT_ENV"),
				"extra":  os.Getenv("MCP_TEST_EXTRA"),
				"path":   os.Getenv("PATH"),
			}
			b, err := json.Marshal(info)
			if err != nil {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil
		})
	err := srv.Run(context.Background(), &mcp.StdioTransport{})
	if marker := os.Getenv("MCP_TEST_CLOSE_MARKER"); marker != "" {
		msg := "closed"
		if err != nil {
			msg = "error: " + err.Error()
		}
		_ = os.WriteFile(marker, []byte(msg), 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "stdio helper:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestMCPStdio(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	marker := filepath.Join(ws, "closed.txt")
	t.Setenv("MCP_PARENT_ENV", "from-parent")
	t.Setenv("MCP_TEST_TOKEN", "from-parent")
	t.Setenv("PATH", "/parent/bin")

	path := mcpWriteConfig(t, map[string]any{
		"stdio-helper": map[string]any{
			"type":    "stdio",
			"command": exe,
			"args":    []string{"-test.run=TestMCPStdioHelperProcess", "--", "arg-one", "arg-two"},
			"env": map[string]string{
				"GO_WANT_MCP_HELPER":    "1",
				"MCP_TEST_TOKEN":        "token-from-env",
				"MCP_TEST_EXTRA":        "extra-value",
				"MCP_TEST_CLOSE_MARKER": marker,
				"PATH":                  "/extra/bin",
			},
		},
	})
	t.Setenv("AX_MCP_CONFIG_FILE", path)

	e := &Env{App: "asre", Workspace: ws}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tools, closeTools := e.mcpTools(ctx)
	defer closeTools()
	wantName := "mcp__stdio-helper__inspect"
	if got := mcpToolNames(tools); len(got) != 1 || got[0] != wantName {
		t.Fatalf("tools = %v, want [%s]", got, wantName)
	}

	res := mcpCallTool(t, tools, wantName, `{}`)
	if res.IsError {
		t.Fatalf("inspect result is error: %+v", res)
	}
	var info struct {
		Args   []string `json:"args"`
		CWD    string   `json:"cwd"`
		Token  string   `json:"token"`
		Parent string   `json:"parent"`
		Extra  string   `json:"extra"`
		Path   string   `json:"path"`
	}
	if err := json.Unmarshal([]byte(llm.Text(res.Content)), &info); err != nil {
		t.Fatalf("inspect result %q: %v", llm.Text(res.Content), err)
	}
	joinedArgs := " " + strings.Join(info.Args, " ") + " "
	for _, want := range []string{" arg-one ", " arg-two "} {
		if !strings.Contains(joinedArgs, want) {
			t.Errorf("args = %v, missing %q", info.Args, strings.TrimSpace(want))
		}
	}
	if strings.Index(joinedArgs, " arg-one ") > strings.Index(joinedArgs, " arg-two ") {
		t.Errorf("args out of order: %v", info.Args)
	}
	gotCWD, wantCWD := info.CWD, ws
	if resolved, err := filepath.EvalSymlinks(gotCWD); err == nil {
		gotCWD = resolved
	}
	if resolved, err := filepath.EvalSymlinks(wantCWD); err == nil {
		wantCWD = resolved
	}
	if gotCWD != wantCWD {
		t.Errorf("cwd = %q, want %q", gotCWD, wantCWD)
	}
	if info.Token != "token-from-env" {
		t.Errorf("token = %q, want configured env to override parent", info.Token)
	}
	if info.Parent != "from-parent" {
		t.Errorf("parent env = %q, want inherited", info.Parent)
	}
	if info.Extra != "extra-value" {
		t.Errorf("extra env = %q", info.Extra)
	}
	wantPath := strings.Join([]string{filepath.Join(ws, "bin"), "/extra/bin", "/parent/bin"}, string(os.PathListSeparator))
	if info.Path != wantPath {
		t.Errorf("PATH = %q, want %q", info.Path, wantPath)
	}

	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			closeTools()
		}()
	}
	wg.Wait()
	closeTools()
	markerBytes, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("reading close marker: %v", err)
	}
	if string(markerBytes) != "closed" {
		t.Fatalf("close marker = %q, want %q", markerBytes, "closed")
	}
	if res, err := mcpToolByName(t, tools, wantName).Call(context.Background(), json.RawMessage(`{}`)); err != nil || !res.IsError {
		t.Errorf("call after close = %+v, %v; want IsError result", res, err)
	}
}

var mcpTestNameRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func TestMCPSanitizeName(t *testing.T) {
	cases := map[string]string{
		"asre":         "asre",
		"my server.v2": "my_server_v2",
		"a/b:c":        "a_b_c",
		"srv-ü":        "srv-_",
		"ok_1-A":       "ok_1-A",
		"a  b":         "a__b",
		"":             "",
	}
	for in, want := range cases {
		if got := sanitizeMCPName(in); got != want {
			t.Errorf("sanitizeMCPName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMCPToolNames(t *testing.T) {
	t.Run("convention", func(t *testing.T) {
		ids := []mcpToolIdentity{
			{Server: "asre", Tool: "notify"},
			{Server: "my server.v2", Tool: "read.file/foo"},
			{Server: "", Tool: ""},
		}
		got := assignMCPToolNames(ids)
		want := []string{"mcp__asre__notify", "mcp__my_server_v2__read_file_foo", "mcp__server__tool"}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("name[%d] = %q, want %q", i, got[i], want[i])
			}
		}
		if got := assignMCPToolNames(nil); len(got) != 0 {
			t.Errorf("no identities gave %v", got)
		}
	})

	t.Run("collisions and length", func(t *testing.T) {
		longServer := strings.Repeat("s", 60)
		longTool1 := strings.Repeat("t", 60) + "-one"
		longTool2 := strings.Repeat("t", 60) + "-two"
		boundaryServer := strings.Repeat("b", 20)
		boundaryTool := strings.Repeat("x", 37) // 5 + 20 + 2 + 37 = 64
		ids := []mcpToolIdentity{
			{Server: "a.b", Tool: "x"},
			{Server: "a_b", Tool: "x"},
			{Server: "s", Tool: "read.file"},
			{Server: "s", Tool: "read_file"},
			{Server: longServer, Tool: longTool1},
			{Server: longServer, Tool: longTool2},
			{Server: "s", Tool: strings.Repeat("z", 100)},
			{Server: boundaryServer, Tool: boundaryTool},
			{Server: "dup", Tool: "same"},
			{Server: "dup", Tool: "same"},
		}
		got := assignMCPToolNames(ids)
		if len(got) != len(ids) {
			t.Fatalf("got %d names, want %d", len(got), len(ids))
		}
		seen := map[string]bool{}
		for i, name := range got {
			if name == "" || len(name) > mcpToolMaxLen || !mcpTestNameRE.MatchString(name) {
				t.Errorf("name[%d] = %q is invalid", i, name)
			}
			if seen[name] {
				t.Errorf("name[%d] = %q is a duplicate", i, name)
			}
			seen[name] = true
		}
		if got[0] == got[1] || got[2] == got[3] || got[4] == got[5] || got[8] == got[9] {
			t.Errorf("colliding identities got the same name: %v", got)
		}
		if want := "mcp__" + boundaryServer + "__" + boundaryTool; got[7] != want {
			t.Errorf("boundary name = %q, want unchanged %q", got[7], want)
		}
		hashSuffix := regexp.MustCompile(`_[0-9a-f]{8}$`)
		for _, i := range []int{0, 1, 2, 3, 4, 5, 6, 8, 9} {
			if !hashSuffix.MatchString(got[i]) {
				t.Errorf("name[%d] = %q, want a hash suffix", i, got[i])
			}
		}
	})

	t.Run("deterministic and order independent", func(t *testing.T) {
		longServer := strings.Repeat("s", 60)
		longTool := strings.Repeat("t", 60) + "-one"
		ids := []mcpToolIdentity{
			{Server: "a.b", Tool: "x"},
			{Server: "a_b", Tool: "x"},
			{Server: longServer, Tool: longTool},
			{Server: "s", Tool: "read.file"},
			{Server: "s", Tool: "read_file"},
		}
		first := assignMCPToolNames(ids)
		second := assignMCPToolNames(ids)
		rev := make([]mcpToolIdentity, len(ids))
		for i := range ids {
			rev[i] = ids[len(ids)-1-i]
		}
		reversed := assignMCPToolNames(rev)
		for i := range ids {
			if first[i] != second[i] {
				t.Errorf("name[%d] changed between calls: %q vs %q", i, first[i], second[i])
			}
			if first[i] != reversed[len(ids)-1-i] {
				t.Errorf("name[%d] depends on input order: %q vs %q", i, first[i], reversed[len(ids)-1-i])
			}
		}
	})
}

func TestMCPConfigKind(t *testing.T) {
	cases := []struct {
		name    string
		cfg     mcpConfigServer
		want    string
		wantErr bool
	}{
		{"http", mcpConfigServer{Type: "http", URL: "http://x"}, "http", false},
		{"streamable-http", mcpConfigServer{Type: "streamable-http", URL: "http://x"}, "http", false},
		{"type case and spaces", mcpConfigServer{Type: " HTTP ", URL: "http://x"}, "http", false},
		{"sse", mcpConfigServer{Type: "sse", URL: "http://x"}, "sse", false},
		{"stdio", mcpConfigServer{Type: "stdio", Command: "cmd"}, "stdio", false},
		{"infer stdio", mcpConfigServer{Command: "cmd"}, "stdio", false},
		{"infer http", mcpConfigServer{URL: "http://x"}, "http", false},
		{"infer command first", mcpConfigServer{Command: "cmd", URL: "http://x"}, "stdio", false},
		{"unknown type", mcpConfigServer{Type: "ws", URL: "http://x"}, "", true},
		{"sse without url", mcpConfigServer{Type: "sse"}, "", true},
		{"http without url", mcpConfigServer{Type: "http"}, "", true},
		{"stdio without command", mcpConfigServer{Type: "stdio"}, "", true},
		{"empty", mcpConfigServer{}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mcpConfigKind(tc.cfg)
			if tc.wantErr {
				if err == nil {
					t.Errorf("kind = %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("kind = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMCPToolSchema(t *testing.T) {
	const object = `{"type":"object"}`
	if got := string(mcpToolSchema(nil)); got != object {
		t.Errorf("nil tool schema = %s, want %s", got, object)
	}
	if got := string(mcpToolSchema(&mcp.Tool{})); got != object {
		t.Errorf("missing schema = %s, want %s", got, object)
	}
	schema := map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}}
	got := mcpToolSchema(&mcp.Tool{InputSchema: schema})
	if !json.Valid(got) || !strings.Contains(string(got), `"a"`) {
		t.Errorf("kept schema = %s", got)
	}
}

func TestMCPContentConversion(t *testing.T) {
	imageData := []byte{1, 2, 3}
	res := mcpCallResult(&mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: "t1"},
		&mcp.ImageContent{MIMEType: "image/webp", Data: imageData},
		&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///a", MIMEType: "text/plain", Text: "embedded text"}},
		&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///b", MIMEType: "image/png", Blob: []byte("raw")}},
		&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///empty"}},
		&mcp.EmbeddedResource{},
		&mcp.ResourceLink{URI: "https://e/x", Name: "x", Title: "title", MIMEType: "text/plain", Description: "desc"},
		&mcp.AudioContent{MIMEType: "audio/mpeg", Data: []byte("audio")},
		(*mcp.TextContent)(nil),
		nil,
	}})
	if res.IsError {
		t.Fatalf("result is error: %+v", res)
	}
	if len(res.Content) != 10 {
		t.Fatalf("parts = %d, want 10: %+v", len(res.Content), res.Content)
	}
	if p := res.Content[0]; p.Type != "text" || p.Text != "t1" {
		t.Errorf("part 0 = %+v", p)
	}
	if p := res.Content[1]; p.Type != "image" || p.MediaType != "image/webp" || p.Data != base64.StdEncoding.EncodeToString(imageData) {
		t.Errorf("part 1 = %+v", p)
	}
	if p := res.Content[2]; p.Type != "text" || p.Text != "embedded text" {
		t.Errorf("part 2 = %+v", p)
	}
	if p := res.Content[3]; p.Type != "text" || !strings.Contains(p.Text, "file:///b") ||
		!strings.Contains(p.Text, "image/png") || !strings.Contains(p.Text, base64.StdEncoding.EncodeToString([]byte("raw"))) {
		t.Errorf("part 3 = %+v", p)
	}
	if p := res.Content[4]; p.Type != "text" || !strings.Contains(p.Text, "file:///empty") {
		t.Errorf("part 4 = %+v", p)
	}
	if p := res.Content[5]; p.Type != "text" || !json.Valid([]byte(p.Text)) || !strings.Contains(p.Text, `"type":"resource"`) {
		t.Errorf("part 5 = %+v", p)
	}
	link := res.Content[6]
	for _, want := range []string{"x", "https://e/x", "text/plain", "desc"} {
		if link.Type != "text" || !strings.Contains(link.Text, want) {
			t.Errorf("part 6 = %+v, missing %q", link, want)
		}
	}
	if p := res.Content[7]; p.Type != "text" || !strings.Contains(p.Text, `"type":"audio"`) ||
		!strings.Contains(p.Text, base64.StdEncoding.EncodeToString([]byte("audio"))) {
		t.Errorf("part 7 = %+v", p)
	}
	for i := 8; i <= 9; i++ {
		if p := res.Content[i]; p.Type != "text" || p.Text != "null" {
			t.Errorf("part %d = %+v", i, p)
		}
	}

	errRes := mcpCallResult(&mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "bad"}}})
	if !errRes.IsError || llm.Text(errRes.Content) != "bad" {
		t.Errorf("error result = %+v", errRes)
	}
	if nilRes := mcpCallResult(nil); !nilRes.IsError {
		t.Errorf("nil result = %+v, want IsError", nilRes)
	}
	structured := mcpCallResult(&mcp.CallToolResult{StructuredContent: map[string]any{"k": "v"}})
	if llm.Text(structured.Content) != `{"k":"v"}` {
		t.Errorf("structured only content = %q", llm.Text(structured.Content))
	}
	both := mcpCallResult(&mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "text"}}, StructuredContent: map[string]any{"k": "v"}})
	if llm.Text(both.Content) != "text" {
		t.Errorf("content plus structured = %q, want content only", llm.Text(both.Content))
	}
}

type mcpRecordingRoundTripper struct {
	mu  sync.Mutex
	req *http.Request
}

func (r *mcpRecordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.req = req
	r.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("ok")),
		Request:    req,
	}, nil
}

func TestMCPHeaderTransport(t *testing.T) {
	rec := &mcpRecordingRoundTripper{}
	rt := &mcpHeaderTransport{base: rec, headers: map[string]string{"X-Task-Token": "tok", "Authorization": "Bearer x"}}
	client := &http.Client{Transport: rt}
	req, err := http.NewRequest(http.MethodGet, "http://example.invalid/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Task-Token", "old")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := req.Header.Get("X-Task-Token"); got != "old" {
		t.Errorf("original request header mutated to %q", got)
	}
	if got := req.Header.Get("Authorization"); got != "" {
		t.Errorf("original request gained Authorization %q", got)
	}
	rec.mu.Lock()
	got := rec.req
	rec.mu.Unlock()
	if got == nil {
		t.Fatal("no request recorded")
	}
	if got == req {
		t.Error("RoundTrip received the original request, want a clone")
	}
	for k, want := range map[string]string{
		"X-Task-Token":  "tok",
		"Authorization": "Bearer x",
		"Accept":        "application/json",
	} {
		if v := got.Header.Get(k); v != want {
			t.Errorf("clone header %s = %q, want %q", k, v, want)
		}
	}
}

func TestMCPStdioEnv(t *testing.T) {
	t.Setenv("PATH", "/parent/bin")
	t.Setenv("MCP_STDIO_PARENT_VAR", "parent")
	ws := t.TempDir()
	env := (&Env{Workspace: ws}).mcpStdioEnv(map[string]string{
		"PATH":                "/extra/bin",
		"MCP_STDIO_CHILD_VAR": "child",
	})
	wantPath := strings.Join([]string{filepath.Join(ws, "bin"), "/extra/bin", "/parent/bin"}, string(os.PathListSeparator))
	if got := mcpEnvValue(env, "PATH"); got != wantPath {
		t.Errorf("PATH = %q, want %q", got, wantPath)
	}
	if got := mcpEnvValue(env, "MCP_STDIO_PARENT_VAR"); got != "parent" {
		t.Errorf("parent var = %q", got)
	}
	if got := mcpEnvValue(env, "MCP_STDIO_CHILD_VAR"); got != "child" {
		t.Errorf("child var = %q", got)
	}
}

func TestMCPFindCommand(t *testing.T) {
	ws := t.TempDir()
	binDir := filepath.Join(ws, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(binDir, "my-mcp")
	if err := os.WriteFile(helper, []byte("#!/bin/sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	notExec := filepath.Join(binDir, "not-exec")
	if err := os.WriteFile(notExec, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	relDir := filepath.Join(ws, "tools")
	if err := os.MkdirAll(relDir, 0o755); err != nil {
		t.Fatal(err)
	}
	relHelper := filepath.Join(relDir, "rel-mcp")
	if err := os.WriteFile(relHelper, []byte("#!/bin/sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	pathEnv := strings.Join([]string{binDir, "/usr/bin"}, string(os.PathListSeparator))
	cases := []struct {
		name, command, path, workspace string
		want                           string
		wantOK                         bool
	}{
		{"bare in workspace bin", "my-mcp", pathEnv, ws, helper, true},
		{"relative path entry", "my-mcp", "bin:/usr/bin", ws, helper, true},
		{"bare not found", "absent", pathEnv, ws, "absent", false},
		{"not executable", "not-exec", pathEnv, ws, "not-exec", false},
		{"relative command", "tools/rel-mcp", "", ws, relHelper, true},
		{"relative command missing", "tools/nope", "", ws, "tools/nope", false},
		{"relative path env entry", "rel-mcp", "tools", ws, relHelper, true},
		{"absolute unchanged", helper, "", ws, helper, false},
		{"empty path", "my-mcp", "", ws, "my-mcp", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := mcpFindCommand(tc.command, tc.path, tc.workspace)
			if got != tc.want || ok != tc.wantOK {
				t.Errorf("mcpFindCommand(%q) = %q, %v; want %q, %v", tc.command, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestMCPToolsNoServers(t *testing.T) {
	t.Setenv("AX_MCP_CONFIG_FILE", "")
	var nilEnv *Env
	tools, closeFn := nilEnv.mcpTools(context.Background())
	if len(tools) != 0 {
		t.Errorf("nil env tools = %v", mcpToolNames(tools))
	}
	if closeFn == nil {
		t.Fatal("nil env returned a nil close")
	}
	closeFn()
	closeFn()

	tools, closeFn = (&Env{Workspace: t.TempDir()}).mcpTools(context.Background())
	if len(tools) != 0 || closeFn == nil {
		t.Fatalf("no servers: tools=%v closeNil=%v", mcpToolNames(tools), closeFn == nil)
	}
	closeFn()
	closeFn()
}

func TestMCPToolsCancelledContext(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "cancel", Version: "test"}, nil)
	srv.AddTool(&mcp.Tool{Name: "ping", Description: "ping", InputSchema: mcpTestSchema()},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil
		})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()
	path := mcpWriteConfig(t, map[string]any{
		"cancel-server": map[string]any{"url": ts.URL + "/mcp"},
	})
	t.Setenv("AX_MCP_CONFIG_FILE", path)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var tools []agentTool
	var closeFn func()
	out := mcpCaptureStderr(t, func() {
		tools, closeFn = (&Env{Workspace: t.TempDir()}).mcpTools(ctx)
	})
	if len(tools) != 0 {
		t.Errorf("tools = %v, want none", mcpToolNames(tools))
	}
	if requests.Load() != 0 {
		t.Errorf("server received %d requests with a cancelled context", requests.Load())
	}
	if !strings.Contains(out, "context canceled") {
		t.Errorf("stderr = %q, want context canceled log", out)
	}
	if closeFn == nil {
		t.Fatal("close is nil")
	}
	closeFn()
	closeFn()
}

func TestMCPToolsConnectTimeout(t *testing.T) {
	block := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var msg struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &msg)
		if strings.HasPrefix(msg.Method, "notifications/") {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer ts.Close()
	defer close(block)
	t.Setenv("AX_MCP_CONFIG_FILE", "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	var tools []agentTool
	var closeFn func()
	mcpCaptureStderr(t, func() {
		tools, closeFn = (&Env{App: "asre", URL: ts.URL, Token: "tok", Workspace: t.TempDir()}).mcpTools(ctx)
	})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("mcpTools took %v with a 200ms context", elapsed)
	}
	if len(tools) != 0 {
		t.Errorf("tools = %v, want none", mcpToolNames(tools))
	}
	if closeFn == nil {
		t.Fatal("close is nil")
	}
	closeFn()
	closeFn()
}
