package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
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

type sentOut struct {
	Sent bool `json:"sent"`
}

// mcpServer has the tools notify and ask, propose_<name> for every action, and
// the application's tools for the task's agent.
func (s *Server) mcpServer(task string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: s.App, Version: s.Version}, nil)
	text := func(t string, isError bool) *mcp.CallToolResult {
		return &mcp.CallToolResult{IsError: isError, Content: []mcp.Content{&mcp.TextContent{Text: t}}}
	}
	for _, t := range s.H.Tools(task) {
		srv.AddTool(&mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.Schema},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				result, err := s.H.CallTool(ctx, task, t.Name, req.Params.Arguments)
				if err != nil {
					// a tool error, which the agent can read and fix
					return text(err.Error(), true), nil
				}
				return text(result, false), nil
			})
	}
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
	for _, a := range s.H.Actions() {
		srv.AddTool(&mcp.Tool{
			Name:        "propose_" + a.Name,
			Description: a.Description + " The owner gets your message with the action attached; if they approve, it is carried out and you are told the result.",
			InputSchema: proposeSchema(a.Schema),
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var in struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(req.Params.Arguments, &in)
			// the action ignores the text among its parameters
			if err := s.H.Propose(ctx, task, a.Name, req.Params.Arguments, in.Text); err != nil {
				// a tool error, which the agent can read and fix
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"sent":true}`}}}, nil
		})
	}
	return srv
}

// proposeSchema is an action's parameters plus the message that goes with a proposal.
func proposeSchema(params *jsonschema.Schema) *jsonschema.Schema {
	s := *params
	s.Properties = maps.Clone(params.Properties)
	if s.Properties == nil {
		s.Properties = map[string]*jsonschema.Schema{}
	}
	s.Properties["text"] = &jsonschema.Schema{Type: "string", Description: "what is wrong and why this fixes it, in the Proposal shape"}
	s.Required = append(slices.Clone(params.Required), "text")
	return &s
}
