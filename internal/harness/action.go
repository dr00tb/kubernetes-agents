package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// Action is something an agent can propose and the owner approve: the one
// way a task changes anything outside its sandbox. It is carried out here,
// with credentials the sandbox never sees. Make one with NewAction.
type Action struct {
	// Name identifies the action, e.g. "restart": the agent's tool is
	// propose_restart.
	Name string
	// Description tells the agent what proposing it does, as a sentence.
	Description string
	// Schema describes the action's parameters, a JSON object.
	Schema *jsonschema.Schema

	prepare func(params json.RawMessage) (normalized json.RawMessage, summary string, err error)
	run     func(ctx context.Context, params json.RawMessage) (string, error)
}

// NewAction defines an action whose parameters are a P; `json` tags name
// them and `jsonschema` tags describe them to the agent.
//
// prepare is called when an agent proposes the action. It validates p, may
// normalise it, and returns the summary the owner is asked to approve, e.g.
// "restart deployment `shop/api`"; an error is the agent's mistake and is
// shown to it. run carries out an approved proposal, with p as prepare left
// it, and returns the outcome for the agent.
func NewAction[P any](name, description string, prepare func(p *P) (summary string, err error), run func(ctx context.Context, p P) (string, error)) Action {
	schema, err := jsonschema.For[P](nil)
	if err != nil {
		panic(fmt.Sprintf("action %s: %v", name, err))
	}
	return Action{
		Name: name, Description: description, Schema: schema,
		prepare: func(params json.RawMessage) (json.RawMessage, string, error) {
			var p P
			if err := json.Unmarshal(params, &p); err != nil {
				return nil, "", fmt.Errorf("invalid parameters: %w", err)
			}
			summary, err := prepare(&p)
			if err != nil {
				return nil, "", err
			}
			normalized, err := json.Marshal(p)
			return normalized, summary, err
		},
		run: func(ctx context.Context, params json.RawMessage) (string, error) {
			var p P
			if err := json.Unmarshal(params, &p); err != nil {
				return "", err
			}
			return run(ctx, p)
		},
	}
}

// Proposal is an action an agent proposed, waiting for the owner's answer.
type Proposal struct {
	Action  string          `json:"action"`
	Params  json.RawMessage `json:"params"`
	Summary string          `json:"summary"`
}

// Actions returns the actions agents can propose, by name.
func (h *Harness) Actions() []Action {
	out := make([]Action, 0, len(h.actions))
	for _, a := range h.actions {
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b Action) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Propose sends the agent's message with an action the owner can approve.
func (h *Harness) Propose(ctx context.Context, name, action string, params json.RawMessage, text string) error {
	a, ok := h.actions[action]
	if !ok {
		return &UserError{fmt.Sprintf("there is no action %q to propose", action)}
	}
	params, summary, err := a.prepare(params)
	if err != nil {
		return &UserError{err.Error()}
	}
	text = strings.TrimSpace(text)
	if err := h.checkLength(text); err != nil {
		return err
	}
	msg := fmt.Sprintf("%s\n**Proposed** %s\nReply **yes** to run it, or say what to do instead.", text, summary)
	if err := h.TaskSend(ctx, name, msg); err != nil {
		return err
	}
	h.update(name, func(t *Task) {
		t.Proposal, t.Asked = &Proposal{Action: action, Params: params, Summary: summary}, true
	})
	return nil
}

// carryOut runs an approved proposal.
func (h *Harness) carryOut(ctx context.Context, p *Proposal) (string, error) {
	a, ok := h.actions[p.Action]
	if !ok {
		return "", fmt.Errorf("the action %q no longer exists", p.Action)
	}
	return a.run(ctx, p.Params)
}
