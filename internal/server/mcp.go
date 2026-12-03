package server

import (
	"context"
	"net/http"

	"github.com/dr00tb/asre/internal/kube"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type taskKey struct{}

// mcpHandler serves the agent's tools over MCP (streamable HTTP) at /mcp.
// The task token is checked before a session starts, and each session's tools
// act for that task only.
func (s *Server) mcpHandler() http.Handler {
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		name, _ := r.Context().Value(taskKey{}).(string)
		return s.mcpServer(name)
	}, nil)
	return s.task(func(w http.ResponseWriter, r *http.Request, name string) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), taskKey{}, name)))
	})
}

type messageIn struct {
	Text string `json:"text" jsonschema:"the message, in the shape AGENTS.md describes"`
}

type restartIn struct {
	Namespace string `json:"namespace" jsonschema:"namespace of the workload"`
	Kind      string `json:"kind" jsonschema:"deployment, statefulset or daemonset"`
	Name      string `json:"name" jsonschema:"name of the workload"`
	Text      string `json:"text" jsonschema:"what is wrong and why a restart fixes it, in the Proposal shape"`
}

type sentOut struct {
	Sent bool `json:"sent"`
}

func (s *Server) mcpServer(task string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "asre", Version: s.Version}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "notify",
		Description: "Send the owner a Signal message that needs no answer, such as a report or a result. Ends with your turn: send one message per turn.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in messageIn) (*mcp.CallToolResult, sentOut, error) {
		return nil, sentOut{true}, s.H.Notify(ctx, task, in.Text, false)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ask",
		Description: "Send the owner a Signal message that needs an answer. The task is suspended after your turn; the reply arrives as your next message, possibly hours later.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in messageIn) (*mcp.CallToolResult, sentOut, error) {
		return nil, sentOut{true}, s.H.Notify(ctx, task, in.Text, true)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "propose_restart",
		Description: "Propose restarting a workload. The owner gets your message with the action attached; if they approve, it is carried out and you are told the result.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in restartIn) (*mcp.CallToolResult, sentOut, error) {
		a := kube.Action{Type: "restart", Kind: in.Kind, Namespace: in.Namespace, Name: in.Name}
		return nil, sentOut{true}, s.H.Propose(ctx, task, a, in.Text)
	})
	return srv
}
