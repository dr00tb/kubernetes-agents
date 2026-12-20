package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

const (
	mcpToolPrefix     = "mcp__"
	mcpToolMaxLen     = 64
	mcpConnectTimeout = 30 * time.Second
	mcpConfigEnvVar   = "AX_MCP_CONFIG_FILE"
)

// mcpServerSpec is one MCP server to connect to: the application server, or
// one configured in the file AX_MCP_CONFIG_FILE names.
type mcpServerSpec struct {
	name    string // the server key used in tool names
	kind    string // "http", "sse" or "stdio"
	url     string
	headers map[string]string
	command string
	args    []string
	env     map[string]string
}

// mcpTools connects best-effort to the application server MCP endpoint and
// to every MCP server in AX_MCP_CONFIG_FILE, and returns their tools as
// agentTools. Servers that cannot be reached, or whose tools cannot be
// listed, are logged to stderr and skipped; the remaining servers still work.
// The returned close function closes every session and stdio child; it is
// idempotent and never nil.
func (e *Env) mcpTools(ctx context.Context) (tools []agentTool, close func()) {
	type serverConn struct {
		spec    mcpServerSpec
		session *mcp.ClientSession
		tools   []*mcp.Tool
	}
	var conns []serverConn
	if e != nil {
		for _, spec := range e.mcpServerSpecs() {
			if err := ctx.Err(); err != nil {
				fmt.Fprintln(os.Stderr, "mcp: "+spec.name+":", err)
				break
			}
			list, session, err := e.connectMCP(ctx, spec)
			if err != nil {
				fmt.Fprintln(os.Stderr, "mcp: "+spec.name+":", err)
				continue
			}
			if len(list) == 0 {
				// Nothing can call tools on this server; do not keep an idle
				// session or child process around.
				if err := session.Close(); err != nil {
					fmt.Fprintln(os.Stderr, "mcp: closing "+spec.name+":", err)
				}
				continue
			}
			conns = append(conns, serverConn{spec: spec, session: session, tools: list})
		}
	}

	var closeOnce sync.Once
	close = func() {
		closeOnce.Do(func() {
			for i := len(conns) - 1; i >= 0; i-- {
				c := conns[i]
				if c.session == nil {
					continue
				}
				if err := c.session.Close(); err != nil {
					fmt.Fprintln(os.Stderr, "mcp: closing "+c.spec.name+":", err)
				}
			}
		})
	}

	// Rank tools deterministically so name collisions always resolve the same
	// way, regardless of map order or the order tools/list returned them in.
	type namedTool struct {
		conn serverConn
		tool *mcp.Tool
	}
	var ordered []namedTool
	for _, c := range conns {
		list := append([]*mcp.Tool(nil), c.tools...)
		sort.SliceStable(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		for _, t := range list {
			ordered = append(ordered, namedTool{conn: c, tool: t})
		}
	}
	identities := make([]mcpToolIdentity, len(ordered))
	for i, ot := range ordered {
		identities[i] = mcpToolIdentity{Server: ot.conn.spec.name, Tool: ot.tool.Name}
	}
	names := assignMCPToolNames(identities)
	tools = make([]agentTool, 0, len(ordered))
	for i, ot := range ordered {
		session := ot.conn.session
		remoteName := ot.tool.Name
		providerName := names[i]
		tools = append(tools, agentTool{
			Name:        providerName,
			Description: ot.tool.Description,
			Schema:      mcpToolSchema(ot.tool),
			Call: func(ctx context.Context, args json.RawMessage) (llm.ToolResult, error) {
				return callMCPTool(ctx, session, remoteName, providerName, args)
			},
		})
	}
	return tools, close
}

// mcpServerSpecs lists the servers to try: the application server first, then
// the Workspace configured servers in sorted key order.
func (e *Env) mcpServerSpecs() []mcpServerSpec {
	var specs []mcpServerSpec
	if e != nil {
		if u := strings.TrimRight(strings.TrimSpace(e.URL), "/"); u != "" {
			specs = append(specs, mcpServerSpec{
				name:    e.App,
				kind:    "http",
				url:     u + "/mcp",
				headers: map[string]string{"X-Task-Token": e.Token},
			})
		}
	}
	return append(specs, mcpConfigServerSpecs()...)
}

// mcpConfigServer is one server entry in the Claude Code MCP configuration
// format read from AX_MCP_CONFIG_FILE.
type mcpConfigServer struct {
	Type    string            `json:"type"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

// mcpConfigServerSpecs parses AX_MCP_CONFIG_FILE. A missing or malformed file
// is reported to stderr and otherwise ignored; one bad server entry does not
// prevent the others from being used.
func mcpConfigServerSpecs() []mcpServerSpec {
	path := os.Getenv(mcpConfigEnvVar)
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcp: reading "+path+":", err)
		return nil
	}
	var root struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		fmt.Fprintln(os.Stderr, "mcp: parsing "+path+":", err)
		return nil
	}
	if root.Servers == nil {
		fmt.Fprintln(os.Stderr, "mcp: "+path+" has no mcpServers")
		return nil
	}
	keys := make([]string, 0, len(root.Servers))
	for name := range root.Servers {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	var specs []mcpServerSpec
	for _, name := range keys {
		var cfg mcpConfigServer
		if err := json.Unmarshal(root.Servers[name], &cfg); err != nil {
			fmt.Fprintln(os.Stderr, "mcp: "+path+": server "+strconv.Quote(name)+":", err)
			continue
		}
		kind, err := mcpConfigKind(cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, "mcp: "+path+": server "+strconv.Quote(name)+":", err)
			continue
		}
		specs = append(specs, mcpServerSpec{
			name:    name,
			kind:    kind,
			url:     strings.TrimSpace(cfg.URL),
			headers: cfg.Headers,
			command: strings.TrimSpace(cfg.Command),
			args:    cfg.Args,
			env:     cfg.Env,
		})
	}
	return specs
}

// mcpConfigKind resolves a server transport from its type, inferring it from
// the fields when the type is absent (command => stdio, url => http).
func mcpConfigKind(cfg mcpConfigServer) (string, error) {
	switch typ := strings.ToLower(strings.TrimSpace(cfg.Type)); typ {
	case "":
		switch {
		case strings.TrimSpace(cfg.Command) != "":
			return "stdio", nil
		case strings.TrimSpace(cfg.URL) != "":
			return "http", nil
		default:
			return "", errors.New("neither command nor url is set")
		}
	case "http", "streamable-http", "streamablehttp", "streamable_http":
		if strings.TrimSpace(cfg.URL) == "" {
			return "", errors.New("url is required for an HTTP MCP server")
		}
		return "http", nil
	case "sse":
		if strings.TrimSpace(cfg.URL) == "" {
			return "", errors.New("url is required for an SSE MCP server")
		}
		return "sse", nil
	case "stdio":
		if strings.TrimSpace(cfg.Command) == "" {
			return "", errors.New("command is required for a stdio MCP server")
		}
		return "stdio", nil
	default:
		return "", fmt.Errorf("unsupported MCP server type %q", cfg.Type)
	}
}

// connectMCP connects to one server and lists its tools. The connection and
// listing share a timeout derived from ctx; the session itself is detached
// from that timeout and lives until close is called.
func (e *Env) connectMCP(ctx context.Context, spec mcpServerSpec) ([]*mcp.Tool, *mcp.ClientSession, error) {
	serverCtx, cancel := context.WithTimeout(ctx, mcpConnectTimeout)
	defer cancel()
	transport, err := e.mcpTransport(spec)
	if err != nil {
		return nil, nil, err
	}
	client := mcp.NewClient(&mcp.Implementation{Name: e.mcpClientName(), Version: "1"}, nil)
	session, err := client.Connect(serverCtx, transport, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("connect: %w", err)
	}
	list, err := mcpListAllTools(serverCtx, session)
	if err != nil {
		_ = session.Close()
		return nil, nil, fmt.Errorf("list tools: %w", err)
	}
	return list, session, nil
}

func (e *Env) mcpClientName() string {
	if e != nil && e.App != "" {
		return e.App + "-agent"
	}
	return "kubernetes-agents-agent"
}

func (e *Env) mcpTransport(spec mcpServerSpec) (mcp.Transport, error) {
	switch spec.kind {
	case "http":
		return &mcp.StreamableClientTransport{
			Endpoint:             spec.url,
			HTTPClient:           e.mcpHTTPClient(spec.headers),
			DisableStandaloneSSE: true,
		}, nil
	case "sse":
		return &mcp.SSEClientTransport{
			Endpoint:   spec.url,
			HTTPClient: e.mcpHTTPClient(spec.headers),
		}, nil
	case "stdio":
		cmd, err := e.mcpStdioCommand(spec)
		if err != nil {
			return nil, err
		}
		return &mcp.CommandTransport{Command: cmd}, nil
	default:
		return nil, fmt.Errorf("unsupported MCP transport %q", spec.kind)
	}
}

// mcpHTTPClient wraps the transport used for HTTP MCP requests with headers.
// It deliberately carries no overall Timeout: MCP sessions are long-lived, so
// the request context and the connection timeout bound each operation instead.
func (e *Env) mcpHTTPClient(headers map[string]string) *http.Client {
	base := http.DefaultTransport
	var jar http.CookieJar
	var checkRedirect func(*http.Request, []*http.Request) error
	if e != nil && e.HTTP != nil {
		if e.HTTP.Transport != nil {
			base = e.HTTP.Transport
		}
		jar = e.HTTP.Jar
		checkRedirect = e.HTTP.CheckRedirect
	}
	return &http.Client{
		Transport:     &mcpHeaderTransport{base: base, headers: headers},
		Jar:           jar,
		CheckRedirect: checkRedirect,
	}
}

// mcpHeaderTransport adds configured headers to a clone of each request, never
// mutating the request it was handed (or any shared header map).
type mcpHeaderTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t *mcpHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if clone.Header == nil {
		clone.Header = make(http.Header)
	}
	for k, v := range t.headers {
		clone.Header.Set(k, v)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

// mcpStdioCommand builds the child command for a stdio MCP server, with its
// working directory in the Workspace and PATH starting with <workspace>/bin.
func (e *Env) mcpStdioCommand(spec mcpServerSpec) (*exec.Cmd, error) {
	if strings.TrimSpace(spec.command) == "" {
		return nil, errors.New("stdio MCP server has no command")
	}
	env := e.mcpStdioEnv(spec.env)
	command := spec.command
	if resolved, ok := mcpFindCommand(command, mcpEnvValue(env, "PATH"), e.workspace()); ok {
		command = resolved
	}
	cmd := exec.Command(command, spec.args...)
	cmd.Dir = e.workspace()
	cmd.Env = env
	cmd.Stderr = os.Stderr
	return cmd, nil
}

func (e *Env) workspace() string {
	if e == nil {
		return ""
	}
	return e.Workspace
}

// mcpStdioEnv is the parent environment plus configured env, with PATH built so
// that <workspace>/bin comes first (then any configured PATH, then the
// parent PATH).
func (e *Env) mcpStdioEnv(extra map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		// The model provider's key is the agent loop's credential, not the
		// MCP server's; a server that needs it can still set it in its own env.
		if strings.HasPrefix(kv, "LLM_API_KEY=") {
			continue
		}
		env = append(env, kv)
	}
	var pathParts []string
	if ws := e.workspace(); ws != "" {
		pathParts = append(pathParts, filepath.Join(ws, "bin"))
	}
	if p := extra["PATH"]; p != "" {
		pathParts = append(pathParts, p)
	}
	if p := os.Getenv("PATH"); p != "" {
		pathParts = append(pathParts, p)
	}
	env = append(env, "PATH="+strings.Join(pathParts, string(os.PathListSeparator)))
	keys := make([]string, 0, len(extra))
	for k := range extra {
		if k == "PATH" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+extra[k])
	}
	return env
}

// mcpEnvValue returns the last value set for key in env, as os/exec uses the
// last duplicate key.
func mcpEnvValue(env []string, key string) string {
	prefix := key + "="
	value := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			value = kv[len(prefix):]
		}
	}
	return value
}

// mcpFindCommand resolves a bare command name against the child PATH, which
// may not match the parent one (because <workspace>/bin is prepended and env
// may add directories). Relative commands and relative PATH entries are
// relative to the child working directory, the Workspace.
func mcpFindCommand(command, pathEnv, workspace string) (string, bool) {
	if command == "" {
		return command, false
	}
	if strings.ContainsRune(command, os.PathSeparator) {
		if filepath.IsAbs(command) || workspace == "" {
			return command, false
		}
		candidate := filepath.Join(workspace, command)
		if mcpExecutable(candidate) {
			return candidate, true
		}
		return command, false
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		if !filepath.IsAbs(dir) && workspace != "" {
			dir = filepath.Join(workspace, dir)
		}
		candidate := filepath.Join(dir, command)
		if mcpExecutable(candidate) {
			return candidate, true
		}
	}
	return command, false
}

func mcpExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0
}

// mcpListAllTools lists every tool a server exposes, following pagination.
func mcpListAllTools(ctx context.Context, session *mcp.ClientSession) ([]*mcp.Tool, error) {
	var tools []*mcp.Tool
	cursor := ""
	seen := map[string]bool{}
	for {
		res, err := session.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		if res == nil {
			return tools, nil
		}
		for _, t := range res.Tools {
			if t != nil {
				tools = append(tools, t)
			}
		}
		next := res.NextCursor
		if next == "" || next == cursor || seen[next] {
			return tools, nil
		}
		seen[next] = true
		cursor = next
	}
}

func mcpToolSchema(t *mcp.Tool) json.RawMessage {
	if t != nil && t.InputSchema != nil {
		if b, err := json.Marshal(t.InputSchema); err == nil && len(b) > 0 && string(b) != "null" {
			return json.RawMessage(b)
		}
	}
	return json.RawMessage(`{"type":"object"}`)
}

// ------------------------------------------------------------------ names

type mcpToolIdentity struct {
	Server string
	Tool   string
}

// sanitizeMCPName makes a server or tool name safe for a provider-facing tool
// name: ASCII letters, digits, underscore and hyphen are kept; everything else
// becomes an underscore. The mapping is deterministic and preserves length in
// bytes.
func sanitizeMCPName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func mcpBaseToolName(server, tool string) (base, cleanServer, cleanTool string) {
	cleanServer = sanitizeMCPName(server)
	if cleanServer == "" {
		cleanServer = "server"
	}
	cleanTool = sanitizeMCPName(tool)
	if cleanTool == "" {
		cleanTool = "tool"
	}
	return mcpToolPrefix + cleanServer + "__" + cleanTool, cleanServer, cleanTool
}

// assignMCPToolNames gives each tool a unique provider-facing name following
// the Claude Code mcp__<server>__<tool> convention. Names are at most 64
// characters from [A-Za-z0-9_-] and independent of the order identities are
// passed in: names that are already unique and fit are kept as-is; names that
// collide after sanitization or need truncating get a short hash suffix of
// their original server and tool names.
func assignMCPToolNames(ids []mcpToolIdentity) []string {
	type candidate struct {
		id                     mcpToolIdentity
		cleanServer, cleanTool string
		base                   string
	}
	cands := make([]candidate, len(ids))
	counts := make(map[string]int, len(ids))
	for i, id := range ids {
		base, cs, ct := mcpBaseToolName(id.Server, id.Tool)
		cands[i] = candidate{id: id, cleanServer: cs, cleanTool: ct, base: base}
		counts[base]++
	}
	order := make([]int, len(ids))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ia, ib := cands[order[a]].id, cands[order[b]].id
		if ia.Server != ib.Server {
			return ia.Server < ib.Server
		}
		return ia.Tool < ib.Tool
	})
	names := make([]string, len(ids))
	used := make(map[string]bool, len(ids))
	for _, idx := range order {
		c := cands[idx]
		if len(c.base) <= mcpToolMaxLen && counts[c.base] == 1 {
			names[idx] = c.base
			used[c.base] = true
		}
	}
	for _, idx := range order {
		if names[idx] != "" {
			continue
		}
		c := cands[idx]
		name := uniqueMCPHashedName(c.cleanServer, c.cleanTool, c.id, used)
		names[idx] = name
		used[name] = true
	}
	return names
}

func uniqueMCPHashedName(cleanServer, cleanTool string, id mcpToolIdentity, used map[string]bool) string {
	for salt := 0; ; salt++ {
		suffix := "_" + mcpToolHash(id, salt)
		budget := mcpToolMaxLen - len(mcpToolPrefix) - len("__") - len(suffix)
		server, tool := fitMCPToolParts(cleanServer, cleanTool, budget)
		name := mcpToolPrefix + server + "__" + tool + suffix
		if !used[name] {
			return name
		}
	}
}

func mcpToolHash(id mcpToolIdentity, salt int) string {
	h := sha256.New()
	h.Write([]byte(id.Server))
	h.Write([]byte{0})
	h.Write([]byte(id.Tool))
	if salt > 0 {
		h.Write([]byte{0})
		h.Write([]byte(strconv.Itoa(salt)))
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:4])
}

// fitMCPToolParts truncates server and tool so they fit budget bytes together,
// keeping the whole tool name when possible and otherwise reserving roughly a
// third of the space for the server name.
func fitMCPToolParts(server, tool string, budget int) (string, string) {
	if budget < 2 {
		budget = 2
	}
	if len(server)+len(tool) <= budget {
		return server, tool
	}
	serverCap := budget / 3
	if serverCap < 1 {
		serverCap = 1
	}
	if serverCap > len(server) {
		serverCap = len(server)
	}
	toolCap := budget - serverCap
	if len(tool) < toolCap {
		serverCap = budget - len(tool)
		if serverCap > len(server) {
			serverCap = len(server)
		}
	}
	if len(server) > serverCap {
		server = server[:serverCap]
	}
	if len(tool) > toolCap {
		tool = tool[:toolCap]
	}
	return server, tool
}

// ------------------------------------------------------------------ calls

func callMCPTool(ctx context.Context, session *mcp.ClientSession, remoteName, providerName string, args json.RawMessage) (llm.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return llm.ToolResult{}, err
	}
	if session == nil {
		return errorResult(fmt.Sprintf("MCP tool %s is not connected", providerName)), nil
	}
	raw, err := parseMCPToolArguments(args)
	if err != nil {
		return errorResult(fmt.Sprintf("%s: %v", providerName, err)), nil
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: remoteName, Arguments: raw})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return llm.ToolResult{}, ctxErr
		}
		return errorResult(fmt.Sprintf("MCP tool %s failed: %v", providerName, err)), nil
	}
	return mcpCallResult(res), nil
}

// parseMCPToolArguments checks that args is a JSON object and returns it in a
// form that marshals as raw JSON (not base64, as a plain []byte would).
func parseMCPToolArguments(args json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 {
		return nil, errors.New("arguments must be a JSON object")
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("arguments must be a JSON object, got %s", mcpArgsPreview(trimmed))
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("arguments must be a JSON object: %v", err)
	}
	if obj == nil {
		return nil, errors.New("arguments must be a JSON object, got null")
	}
	out := make(json.RawMessage, len(trimmed))
	copy(out, trimmed)
	return out, nil
}

func mcpArgsPreview(b []byte) string {
	const limit = 80
	if len(b) > limit {
		b = b[:limit]
	}
	return strconv.Quote(string(b))
}

// mcpCallResult converts an MCP tool result to the provider-neutral form.
func mcpCallResult(res *mcp.CallToolResult) llm.ToolResult {
	if res == nil {
		return errorResult("MCP tool returned no result")
	}
	parts := make([]llm.Part, 0, len(res.Content))
	for _, c := range res.Content {
		parts = append(parts, mcpContentParts(c)...)
	}
	if len(parts) == 0 && res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			parts = append(parts, llm.TextPart(string(b)))
		}
	}
	return llm.ToolResult{Content: parts, IsError: res.IsError}
}

// mcpContentParts converts one MCP content block. MCP images carry raw bytes on
// the wire; llm.Part expects base64 data, so the bytes are encoded here.
func mcpContentParts(c mcp.Content) []llm.Part {
	switch v := c.(type) {
	case *mcp.TextContent:
		if v != nil {
			return []llm.Part{llm.TextPart(v.Text)}
		}
	case *mcp.ImageContent:
		if v != nil {
			if len(v.Data) > 0 && mcpSupportedImageType(v.MIMEType) {
				return []llm.Part{llm.ImagePart(v.MIMEType, base64.StdEncoding.EncodeToString(v.Data))}
			}
			return []llm.Part{llm.TextPart(fmt.Sprintf("[image omitted: unsupported image type %q or empty image data]", v.MIMEType))}
		}
	case *mcp.EmbeddedResource:
		if v != nil {
			return []llm.Part{llm.TextPart(embeddedResourceText(v))}
		}
	case *mcp.ResourceLink:
		if v != nil {
			return []llm.Part{llm.TextPart(resourceLinkText(v))}
		}
	}
	return []llm.Part{llm.TextPart(mcpContentJSON(c))}
}

func mcpSupportedImageType(mediaType string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/jpeg", "image/jpg", "image/png", "image/gif", "image/webp":
		return true
	}
	return false
}

func mcpContentJSON(c mcp.Content) string {
	b, err := json.Marshal(c)
	if err != nil {
		return fmt.Sprintf("%v", c)
	}
	return string(b)
}

// embeddedResourceText turns an embedded resource into text: its text for a
// text resource, or base64 for a blob resource (with its URI and MIME type).
func embeddedResourceText(v *mcp.EmbeddedResource) string {
	if v == nil || v.Resource == nil {
		return mcpContentJSON(v)
	}
	r := v.Resource
	if r.Blob != nil {
		data := base64.StdEncoding.EncodeToString(r.Blob)
		if r.URI == "" && r.MIMEType == "" {
			return data
		}
		mime := r.MIMEType
		if mime == "" {
			mime = "application/octet-stream"
		}
		if r.URI == "" {
			return fmt.Sprintf("[embedded resource (%s), base64]\n%s", mime, data)
		}
		return fmt.Sprintf("[embedded resource %s (%s), base64]\n%s", r.URI, mime, data)
	}
	if r.Text == "" && r.URI != "" {
		return fmt.Sprintf("[embedded resource %s]", r.URI)
	}
	return r.Text
}

func resourceLinkText(v *mcp.ResourceLink) string {
	if v == nil {
		return mcpContentJSON(v)
	}
	var b strings.Builder
	b.WriteString("[resource link")
	name := v.Name
	if name == "" {
		name = v.Title
	}
	if name != "" {
		b.WriteString(": ")
		b.WriteString(name)
	}
	if v.URI != "" {
		b.WriteString(" ")
		b.WriteString(v.URI)
	}
	if v.MIMEType != "" {
		b.WriteString(" (")
		b.WriteString(v.MIMEType)
		b.WriteString(")")
	}
	if v.Description != "" {
		b.WriteString(" - ")
		b.WriteString(v.Description)
	}
	b.WriteString("]")
	return b.String()
}
