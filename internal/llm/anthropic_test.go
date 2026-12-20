package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const anthropicOKResponse = `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`

func anthropicComplete(t *testing.T, response string) (*Response, error) {
	t.Helper()
	srv, _ := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{Body: response}
	})
	p := newAnthropic(Config{BaseURL: srv.URL, Model: "claude-test"})
	return p.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: []Part{TextPart("hi")}}}})
}

func TestAnthropicEndpointNormalization(t *testing.T) {
	cases := []struct {
		base string
		want string
	}{
		{base: "https://api.anthropic.com", want: "https://api.anthropic.com/v1/messages"},
		{base: "https://api.anthropic.com/", want: "https://api.anthropic.com/v1/messages"},
		{base: "https://api.anthropic.com/v1", want: "https://api.anthropic.com/v1/messages"},
		{base: "https://api.anthropic.com/v1/", want: "https://api.anthropic.com/v1/messages"},
		{base: "https://api.anthropic.com/v1/messages", want: "https://api.anthropic.com/v1/messages"},
		{base: "https://api.anthropic.com/v1/messages/", want: "https://api.anthropic.com/v1/messages"},
		{base: "https://proxy.example/anthropic", want: "https://proxy.example/anthropic/v1/messages"},
		{base: "https://proxy.example/anthropic/v1/messages", want: "https://proxy.example/anthropic/v1/messages"},
		{base: "https://proxy.example/messages", want: "https://proxy.example/messages"},
		{base: "https://proxy.example/v1?beta=true", want: "https://proxy.example/v1/messages?beta=true"},
		{base: "  https://api.anthropic.com  ", want: "https://api.anthropic.com/v1/messages"},
	}
	for _, tc := range cases {
		if got := anthropicEndpoint(tc.base); got != tc.want {
			t.Errorf("anthropicEndpoint(%q) = %q, want %q", tc.base, got, tc.want)
		}
	}
}

func TestAnthropicRequestConversion(t *testing.T) {
	srv, log := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{
			Header: map[string]string{"Content-Type": "application/json"},
			Body:   anthropicOKResponse,
		}
	})
	provider := mustProvider(t, Config{
		Provider: "anthropic", BaseURL: srv.URL, APIKey: "sk-ant", Model: "claude-test",
	})
	if got := provider.Name(); got != "anthropic:claude-test" {
		t.Fatalf("Name() = %q", got)
	}

	resp, err := provider.Complete(context.Background(), Request{
		System: "system prompt",
		Tools: []Tool{
			{
				Name:        "bash",
				Description: "run a command",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}`),
			},
			{Name: "bad_schema", InputSchema: json.RawMessage(`[]`)},
		},
		Messages: []Message{
			{Role: "user", Content: []Part{TextPart("look"), ImagePart("image/png", "PNG"), TextPart("please")}},
			{Role: "assistant", Content: []Part{TextPart("calling")}, ToolCalls: []ToolCall{
				{ID: "toolu_1", Name: "bash", Arguments: json.RawMessage(`{"cmd":"ls"}`)},
				{ID: "toolu_2", Name: "bad", Arguments: json.RawMessage(`not-json`)},
			}},
			{Role: "tool", ToolCallID: "toolu_1", ToolName: "bash", Content: []Part{TextPart("listed"), ImagePart("image/jpeg", "JPEG")}},
			{Role: "tool", ToolCallID: "toolu_2", ToolName: "bad", Content: []Part{TextPart("failed")}, IsError: true},
			{Role: "user", Content: []Part{TextPart("next")}},
		},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(resp.Content) != 1 || resp.Content[0] != TextPart("ok") {
		t.Fatalf("Content = %+v", resp.Content)
	}
	if resp.Usage != (Usage{InputTokens: 1, OutputTokens: 2}) {
		t.Fatalf("Usage = %+v", resp.Usage)
	}
	if resp.StopReason != "end_turn" {
		t.Fatalf("StopReason = %q", resp.StopReason)
	}
	if len(resp.ToolCalls) != 0 {
		t.Fatalf("ToolCalls = %+v", resp.ToolCalls)
	}

	rec := log.last(t)
	if rec.Method != http.MethodPost {
		t.Fatalf("method = %q", rec.Method)
	}
	if rec.Path != "/v1/messages" || rec.RawQuery != "" {
		t.Fatalf("url path = %q, query = %q", rec.Path, rec.RawQuery)
	}
	if got := rec.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := rec.Header.Get("anthropic-version"); got != "2023-06-01" {
		t.Fatalf("anthropic-version = %q", got)
	}
	if got := rec.Header.Get("x-api-key"); got != "sk-ant" {
		t.Fatalf("x-api-key = %q", got)
	}
	if got := rec.Header.Get("Authorization"); got != "" {
		t.Fatalf("Authorization = %q, want none for Anthropic", got)
	}
	if count := strings.Count(string(rec.Body), "system prompt"); count != 1 {
		t.Fatalf("system prompt appears %d times in the request, want only top-level system", count)
	}

	body := rec.jsonBody(t)
	if got := jsonString(t, body["model"]); got != "claude-test" {
		t.Fatalf("model = %q", got)
	}
	if got := jsonFloat(t, body["max_tokens"]); got != 8192 {
		t.Fatalf("max_tokens = %v, want default 8192", got)
	}
	if got := jsonString(t, body["system"]); got != "system prompt" {
		t.Fatalf("system = %q", got)
	}

	tools := jsonList(t, body["tools"])
	if len(tools) != 2 {
		t.Fatalf("tools = %+v", tools)
	}
	tool0 := jsonMap(t, tools[0])
	if jsonString(t, tool0["name"]) != "bash" || jsonString(t, tool0["description"]) != "run a command" {
		t.Fatalf("tool0 = %+v", tool0)
	}
	schema0 := jsonMap(t, tool0["input_schema"])
	if jsonString(t, schema0["type"]) != "object" {
		t.Fatalf("tool0 schema = %+v", schema0)
	}
	if req := jsonList(t, schema0["required"]); len(req) != 1 || req[0] != "cmd" {
		t.Fatalf("tool0 required = %+v", schema0["required"])
	}
	tool1 := jsonMap(t, tools[1])
	if jsonString(t, tool1["name"]) != "bad_schema" {
		t.Fatalf("tool1 = %+v", tool1)
	}
	if schema1 := jsonMap(t, tool1["input_schema"]); len(schema1) != 0 {
		t.Fatalf("tool1 schema = %+v, want an empty JSON object", schema1)
	}

	msgs := jsonList(t, body["messages"])
	if len(msgs) != 3 {
		t.Fatalf("messages has %d entries, want 3: %+v", len(msgs), msgs)
	}
	roles := make([]string, len(msgs))
	for i, m := range msgs {
		roles[i] = jsonString(t, jsonMap(t, m)["role"])
	}
	if strings.Join(roles, ",") != "user,assistant,user" {
		t.Fatalf("roles = %v", roles)
	}

	// User text and image become text and base64 image blocks.
	user0 := jsonList(t, jsonMap(t, msgs[0])["content"])
	if len(user0) != 3 {
		t.Fatalf("user0 blocks = %+v", user0)
	}
	if b := jsonMap(t, user0[0]); jsonString(t, b["type"]) != "text" || jsonString(t, b["text"]) != "look" {
		t.Fatalf("user0 block 0 = %+v", b)
	}
	img := jsonMap(t, user0[1])
	if jsonString(t, img["type"]) != "image" {
		t.Fatalf("user0 block 1 = %+v", img)
	}
	src := jsonMap(t, img["source"])
	if jsonString(t, src["type"]) != "base64" || jsonString(t, src["media_type"]) != "image/png" || jsonString(t, src["data"]) != "PNG" {
		t.Fatalf("user0 image source = %+v", src)
	}
	if b := jsonMap(t, user0[2]); jsonString(t, b["type"]) != "text" || jsonString(t, b["text"]) != "please" {
		t.Fatalf("user0 block 2 = %+v", b)
	}

	// Assistant text comes first, then each tool call as a tool_use block.
	assistant := jsonList(t, jsonMap(t, msgs[1])["content"])
	if len(assistant) != 3 {
		t.Fatalf("assistant blocks = %+v", assistant)
	}
	if b := jsonMap(t, assistant[0]); jsonString(t, b["type"]) != "text" || jsonString(t, b["text"]) != "calling" {
		t.Fatalf("assistant block 0 = %+v", b)
	}
	tu1 := jsonMap(t, assistant[1])
	if jsonString(t, tu1["type"]) != "tool_use" || jsonString(t, tu1["id"]) != "toolu_1" || jsonString(t, tu1["name"]) != "bash" {
		t.Fatalf("assistant block 1 = %+v", tu1)
	}
	if input := jsonMap(t, tu1["input"]); input["cmd"] != "ls" {
		t.Fatalf("tool_use 1 input = %+v", input)
	}
	tu2 := jsonMap(t, assistant[2])
	if jsonString(t, tu2["type"]) != "tool_use" || jsonString(t, tu2["id"]) != "toolu_2" || jsonString(t, tu2["name"]) != "bad" {
		t.Fatalf("assistant block 2 = %+v", tu2)
	}
	if input := jsonMap(t, tu2["input"]); len(input) != 0 {
		t.Fatalf("tool_use 2 input = %+v, want {}", input)
	}

	// Two consecutive tool results become one user message, and the next user
	// message joins it.
	user1 := jsonList(t, jsonMap(t, msgs[2])["content"])
	if len(user1) != 3 {
		t.Fatalf("user1 blocks = %+v", user1)
	}
	tr1 := jsonMap(t, user1[0])
	if jsonString(t, tr1["type"]) != "tool_result" || jsonString(t, tr1["tool_use_id"]) != "toolu_1" {
		t.Fatalf("tool_result 1 = %+v", tr1)
	}
	if errVal, ok := tr1["is_error"]; ok && errVal != false {
		t.Fatalf("tool_result 1 is_error = %v, want false/omitted", errVal)
	}
	tr1Content := jsonList(t, tr1["content"])
	if len(tr1Content) != 2 {
		t.Fatalf("tool_result 1 content = %+v", tr1Content)
	}
	if b := jsonMap(t, tr1Content[0]); jsonString(t, b["type"]) != "text" || jsonString(t, b["text"]) != "listed" {
		t.Fatalf("tool_result 1 text = %+v", b)
	}
	tr1Img := jsonMap(t, tr1Content[1])
	if jsonString(t, tr1Img["type"]) != "image" {
		t.Fatalf("tool_result 1 image = %+v", tr1Img)
	}
	tr1Src := jsonMap(t, tr1Img["source"])
	if jsonString(t, tr1Src["type"]) != "base64" || jsonString(t, tr1Src["media_type"]) != "image/jpeg" || jsonString(t, tr1Src["data"]) != "JPEG" {
		t.Fatalf("tool_result 1 image source = %+v", tr1Src)
	}
	tr2 := jsonMap(t, user1[1])
	if jsonString(t, tr2["type"]) != "tool_result" || jsonString(t, tr2["tool_use_id"]) != "toolu_2" {
		t.Fatalf("tool_result 2 = %+v", tr2)
	}
	if errVal, ok := tr2["is_error"]; !ok || errVal != true {
		t.Fatalf("tool_result 2 is_error = %v (present %v), want true", errVal, ok)
	}
	tr2Content := jsonList(t, tr2["content"])
	if len(tr2Content) != 1 || jsonString(t, jsonMap(t, tr2Content[0])["text"]) != "failed" {
		t.Fatalf("tool_result 2 content = %+v", tr2Content)
	}
	if b := jsonMap(t, user1[2]); jsonString(t, b["type"]) != "text" || jsonString(t, b["text"]) != "next" {
		t.Fatalf("merged user text = %+v", b)
	}
}

func TestAnthropicRoleMergingAndEmptyMessages(t *testing.T) {
	srv, log := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{Body: anthropicOKResponse}
	})
	p := newAnthropic(Config{BaseURL: srv.URL, Model: "claude-test"})
	_, err := p.Complete(context.Background(), Request{Messages: []Message{
		{Role: "user", Content: []Part{TextPart("u1")}},
		{Role: "assistant"}, // empty: must be ignored
		{Role: "user", Content: []Part{TextPart("u2")}},
		{Role: "assistant", Content: []Part{TextPart("")}, ToolCalls: []ToolCall{
			{ID: "t1", Name: "bash", Arguments: json.RawMessage(`{}`)},
			{ID: "t2", Name: "read", Arguments: json.RawMessage(`{"path":"x"}`)},
		}},
		{Role: "tool", ToolCallID: "t1", ToolName: "bash", Content: []Part{TextPart("r1")}},
		{Role: "tool", ToolCallID: "t2", ToolName: "read", Content: []Part{TextPart("r2")}},
		{Role: "user", Content: []Part{TextPart("follow-up")}},
		{Role: "assistant", Content: []Part{TextPart("a1")}},
		{Role: "assistant", Content: []Part{TextPart("a2")}},
	}})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	body := log.last(t).jsonBody(t)
	msgs := jsonList(t, body["messages"])
	if len(msgs) != 4 {
		t.Fatalf("messages has %d entries, want 4: %+v", len(msgs), msgs)
	}
	roles := make([]string, len(msgs))
	for i, m := range msgs {
		roles[i] = jsonString(t, jsonMap(t, m)["role"])
		if i > 0 && roles[i] == roles[i-1] {
			t.Fatalf("consecutive %q messages were not merged: %v", roles[i], roles)
		}
	}
	if strings.Join(roles, ",") != "user,assistant,user,assistant" {
		t.Fatalf("roles = %v", roles)
	}

	// u1 and u2 merged across the ignored empty assistant message.
	u0 := jsonList(t, jsonMap(t, msgs[0])["content"])
	if len(u0) != 2 || jsonString(t, jsonMap(t, u0[0])["text"]) != "u1" || jsonString(t, jsonMap(t, u0[1])["text"]) != "u2" {
		t.Fatalf("first user message = %+v", u0)
	}

	// The tool_use-only assistant survived, and its empty text part was dropped.
	a0 := jsonList(t, jsonMap(t, msgs[1])["content"])
	if len(a0) != 2 {
		t.Fatalf("tool_use-only assistant blocks = %+v", a0)
	}
	for i, wantID := range []string{"t1", "t2"} {
		b := jsonMap(t, a0[i])
		if jsonString(t, b["type"]) != "tool_use" || jsonString(t, b["id"]) != wantID {
			t.Fatalf("assistant block %d = %+v", i, b)
		}
	}

	// Both tool results and the following user text share one user message.
	u1 := jsonList(t, jsonMap(t, msgs[2])["content"])
	if len(u1) != 3 {
		t.Fatalf("grouped tool results / user message = %+v", u1)
	}
	for i, wantID := range []string{"t1", "t2"} {
		b := jsonMap(t, u1[i])
		if jsonString(t, b["type"]) != "tool_result" || jsonString(t, b["tool_use_id"]) != wantID {
			t.Fatalf("tool_result block %d = %+v", i, b)
		}
		content := jsonList(t, b["content"])
		if len(content) != 1 {
			t.Fatalf("tool_result block %d content = %+v", i, content)
		}
	}
	if b := jsonMap(t, u1[2]); jsonString(t, b["type"]) != "text" || jsonString(t, b["text"]) != "follow-up" {
		t.Fatalf("user text after tool results = %+v", b)
	}

	// Consecutive assistant messages were merged.
	a1 := jsonList(t, jsonMap(t, msgs[3])["content"])
	if len(a1) != 2 || jsonString(t, jsonMap(t, a1[0])["text"]) != "a1" || jsonString(t, jsonMap(t, a1[1])["text"]) != "a2" {
		t.Fatalf("merged assistant message = %+v", a1)
	}
}

func TestAnthropicMaxTokensAndOmissions(t *testing.T) {
	cases := []struct {
		name          string
		maxTokens     int
		apiKey        string
		wantMaxTokens float64
	}{
		{name: "default", maxTokens: 0, apiKey: "", wantMaxTokens: 8192},
		{name: "negative defaults", maxTokens: -5, apiKey: "", wantMaxTokens: 8192},
		{name: "configured", maxTokens: 1024, apiKey: "sk-ant", wantMaxTokens: 1024},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, log := newTestServer(t, func(recordedRequest) responseSpec {
				return responseSpec{Body: anthropicOKResponse}
			})
			p := newAnthropic(Config{BaseURL: srv.URL, Model: "claude-test", APIKey: tc.apiKey, MaxTokens: tc.maxTokens})
			if _, err := p.Complete(context.Background(), Request{
				Messages: []Message{{Role: "user", Content: []Part{TextPart("hi")}}},
			}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			rec := log.last(t)
			if got := rec.Header.Get("x-api-key"); got != tc.apiKey {
				t.Fatalf("x-api-key = %q, want %q", got, tc.apiKey)
			}
			if got := rec.Header.Get("Authorization"); got != "" {
				t.Fatalf("Authorization = %q, want none", got)
			}
			if got := rec.Header.Get("anthropic-version"); got != "2023-06-01" {
				t.Fatalf("anthropic-version = %q", got)
			}
			body := rec.jsonBody(t)
			if got := jsonFloat(t, body["max_tokens"]); got != tc.wantMaxTokens {
				t.Fatalf("max_tokens = %v, want %v", got, tc.wantMaxTokens)
			}
			for _, key := range []string{"system", "tools", "stream"} {
				if _, ok := body[key]; ok {
					t.Fatalf("body unexpectedly has %q: %+v", key, body)
				}
			}
		})
	}
}

func TestAnthropicResponseParsing(t *testing.T) {
	t.Run("text, tool_use, usage, stop reason and ignored blocks", func(t *testing.T) {
		resp, err := anthropicComplete(t, `{
			"id": "msg_1",
			"type": "message",
			"role": "assistant",
			"content": [
				{"type": "thinking", "thinking": "hmm", "signature": "sig"},
				{"type": "redacted_thinking", "data": "xyz"},
				{"type": "text", "text": "hello"},
				{"type": "tool_use", "id": "toolu_1", "name": "bash", "input": {"cmd": "ls"}},
				{"type": "text", "text": "world"},
				{"type": "tool_use", "id": "toolu_2", "name": "read", "input": {"path": "a.txt"}},
				{"type": "server_tool_use", "id": "srv", "name": "x", "input": {}},
				{"type": "web_search_tool_result", "tool_use_id": "srv", "content": []}
			],
			"stop_reason": "tool_use",
			"usage": {"input_tokens": 10, "cache_creation_input_tokens": 4, "cache_read_input_tokens": 6, "output_tokens": 20}
		}`)
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if len(resp.Content) != 2 || resp.Content[0] != TextPart("hello") || resp.Content[1] != TextPart("world") {
			t.Fatalf("Content = %+v", resp.Content)
		}
		if len(resp.ToolCalls) != 2 {
			t.Fatalf("ToolCalls = %+v", resp.ToolCalls)
		}
		if tc := resp.ToolCalls[0]; tc.ID != "toolu_1" || tc.Name != "bash" {
			t.Fatalf("ToolCall 0 = %+v", tc)
		}
		if args := rawObject(t, resp.ToolCalls[0].Arguments); args["cmd"] != "ls" {
			t.Fatalf("ToolCall 0 arguments = %s", resp.ToolCalls[0].Arguments)
		}
		if tc := resp.ToolCalls[1]; tc.ID != "toolu_2" || tc.Name != "read" {
			t.Fatalf("ToolCall 1 = %+v", tc)
		}
		if args := rawObject(t, resp.ToolCalls[1].Arguments); args["path"] != "a.txt" {
			t.Fatalf("ToolCall 1 arguments = %s", resp.ToolCalls[1].Arguments)
		}
		if resp.Usage != (Usage{InputTokens: 20, OutputTokens: 20}) {
			t.Fatalf("Usage = %+v, want input 10+4+6 and output 20", resp.Usage)
		}
		if resp.StopReason != "tool_use" {
			t.Fatalf("StopReason = %q", resp.StopReason)
		}
	})

	t.Run("only ignored blocks", func(t *testing.T) {
		resp, err := anthropicComplete(t, `{"type":"message","content":[{"type":"thinking","thinking":"only"},{"type":"mystery","value":1}]}`)
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if len(resp.Content) != 0 || len(resp.ToolCalls) != 0 {
			t.Fatalf("resp = %+v", resp)
		}
	})
}

func TestAnthropicResponseToolCallsMissingIDs(t *testing.T) {
	const response = `{
		"type": "message",
		"content": [
			{"type": "tool_use", "id": "", "name": "bash", "input": {"cmd": "pwd"}},
			{"type": "tool_use", "name": "noinput"},
			{"type": "tool_use", "name": "badinput", "input": [1,2]}
		],
		"stop_reason": "tool_use"
	}`
	srv, log := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{Body: response}
	})
	p := newAnthropic(Config{BaseURL: srv.URL, Model: "claude-test"})
	request := Request{Messages: []Message{{Role: "user", Content: []Part{TextPart("go")}}}}
	first, err := p.Complete(context.Background(), request)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	second, err := p.Complete(context.Background(), request)
	if err != nil {
		t.Fatalf("Complete (second): %v", err)
	}
	if log.count() != 2 {
		t.Fatalf("requests = %d, want 2", log.count())
	}
	if len(first.ToolCalls) != 3 {
		t.Fatalf("ToolCalls = %+v", first.ToolCalls)
	}
	if first.StopReason != "tool_use" {
		t.Fatalf("StopReason = %q", first.StopReason)
	}
	if args := rawObject(t, first.ToolCalls[0].Arguments); args["cmd"] != "pwd" {
		t.Fatalf("call 0 arguments = %s", first.ToolCalls[0].Arguments)
	}
	if args := rawObject(t, first.ToolCalls[1].Arguments); len(args) != 0 {
		t.Fatalf("call 1 arguments = %s, want {}", first.ToolCalls[1].Arguments)
	}
	if args := rawObject(t, first.ToolCalls[2].Arguments); len(args) != 0 {
		t.Fatalf("call 2 arguments = %s, want {}", first.ToolCalls[2].Arguments)
	}
	seen := map[string]bool{}
	for i, tc := range first.ToolCalls {
		if tc.ID == "" {
			t.Fatalf("call %d has an empty id", i)
		}
		if seen[tc.ID] {
			t.Fatalf("duplicate id %q", tc.ID)
		}
		seen[tc.ID] = true
		if second.ToolCalls[i].ID != tc.ID {
			t.Fatalf("call %d id is not deterministic: %q vs %q", i, tc.ID, second.ToolCalls[i].ID)
		}
	}
}

func TestAnthropicResponseErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{name: "200 error body with type", body: `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, want: []string{"anthropic:", "overloaded_error: Overloaded"}},
		{name: "200 error body without type", body: `{"error":{"type":"api_error","message":"something broke"}}`, want: []string{"api_error: something broke"}},
		{name: "malformed JSON", body: `not json`, want: []string{"decoding response", "not json"}},
		{name: "malformed content block", body: `{"type":"message","content":[{"type":"text","text":7}]}`, want: []string{"decoding response"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := anthropicComplete(t, tc.body)
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestAnthropicHTTPErrorsAndRetries(t *testing.T) {
	withRetryBaseDelay(t, time.Millisecond)
	minimalRequest := Request{Messages: []Message{{Role: "user", Content: []Part{TextPart("hi")}}}}

	t.Run("non-retryable 400", func(t *testing.T) {
		srv, log := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{
				Status: http.StatusBadRequest,
				Body:   `{"type":"error","error":{"type":"invalid_request_error","message":"messages: roles must alternate"}}`,
			}
		})
		p := newAnthropic(Config{BaseURL: srv.URL, Model: "claude-test"})
		_, err := p.Complete(context.Background(), minimalRequest)
		if err == nil {
			t.Fatal("expected an error")
		}
		for _, want := range []string{"anthropic:", "400", "invalid_request_error: messages: roles must alternate", `"message":"messages: roles must alternate"`} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not contain %q", err, want)
			}
		}
		if got := log.count(); got != 1 {
			t.Fatalf("requests = %d, want 1", got)
		}
	})

	t.Run("retries 5xx then succeeds", func(t *testing.T) {
		var calls atomic.Int32
		srv, _ := newTestServer(t, func(recordedRequest) responseSpec {
			switch calls.Add(1) {
			case 1:
				return responseSpec{Status: http.StatusInternalServerError, Body: `{"type":"error","error":{"type":"api_error","message":"boom"}}`}
			case 2:
				return responseSpec{Status: 529, Body: `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`}
			default:
				return responseSpec{Body: anthropicOKResponse}
			}
		})
		p := newAnthropic(Config{BaseURL: srv.URL, Model: "claude-test"})
		resp, err := p.Complete(context.Background(), minimalRequest)
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got := Text(resp.Content); got != "ok" {
			t.Fatalf("content = %q", got)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
	})

	t.Run("retries 429 then succeeds", func(t *testing.T) {
		var calls atomic.Int32
		srv, _ := newTestServer(t, func(recordedRequest) responseSpec {
			if calls.Add(1) == 1 {
				return responseSpec{Status: http.StatusTooManyRequests, Header: map[string]string{"Retry-After": "0"}, Body: `{"type":"error","error":{"type":"rate_limit_error","message":"slow"}}`}
			}
			return responseSpec{Body: anthropicOKResponse}
		})
		p := newAnthropic(Config{BaseURL: srv.URL, Model: "claude-test"})
		if _, err := p.Complete(context.Background(), minimalRequest); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})

	t.Run("retry exhaustion reports status and body", func(t *testing.T) {
		srv, log := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{
				Status: http.StatusInternalServerError,
				Body:   `{"type":"error","error":{"type":"api_error","message":"upstream exploded"}}`,
			}
		})
		p := newAnthropic(Config{BaseURL: srv.URL, Model: "claude-test"})
		_, err := p.Complete(context.Background(), minimalRequest)
		if err == nil {
			t.Fatal("expected an error")
		}
		for _, want := range []string{"500", "api_error: upstream exploded"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not contain %q", err, want)
			}
		}
		if got := log.count(); got != 3 {
			t.Fatalf("requests = %d, want 3", got)
		}
	})
}

func TestAnthropicSystemRoleHoistingAndUnsupportedRole(t *testing.T) {
	t.Run("system role hoisted", func(t *testing.T) {
		srv, log := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{Body: anthropicOKResponse}
		})
		p := newAnthropic(Config{BaseURL: srv.URL, Model: "claude-test"})
		if _, err := p.Complete(context.Background(), Request{
			System: "top",
			Messages: []Message{
				{Role: "system", Content: []Part{TextPart("extra")}},
				{Role: "user", Content: []Part{TextPart("hi")}},
			},
		}); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		body := log.last(t).jsonBody(t)
		if got := jsonString(t, body["system"]); got != "top\n\nextra" {
			t.Fatalf("system = %q, want hoisted system message", got)
		}
		msgs := jsonList(t, body["messages"])
		if len(msgs) != 1 || jsonString(t, jsonMap(t, msgs[0])["role"]) != "user" {
			t.Fatalf("messages = %+v, want only the user message", msgs)
		}
	})

	t.Run("unsupported role", func(t *testing.T) {
		p := newAnthropic(Config{BaseURL: "http://example.invalid", Model: "claude-test"})
		_, err := p.Complete(context.Background(), Request{Messages: []Message{
			{Role: "wizard", Content: []Part{TextPart("hi")}},
		}})
		if err == nil || !strings.Contains(err.Error(), "unsupported role") {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestAnthropicEmptyToolResult(t *testing.T) {
	srv, log := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{Body: anthropicOKResponse}
	})
	p := newAnthropic(Config{BaseURL: srv.URL, Model: "claude-test"})
	if _, err := p.Complete(context.Background(), Request{Messages: []Message{
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "t1", Name: "bash", Arguments: json.RawMessage(`{}`)}}},
		{Role: "tool", ToolCallID: "t1", ToolName: "bash"},
	}}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	msgs := jsonList(t, log.last(t).jsonBody(t)["messages"])
	if len(msgs) != 2 {
		t.Fatalf("messages = %+v", msgs)
	}
	blocks := jsonList(t, jsonMap(t, msgs[1])["content"])
	if len(blocks) != 1 {
		t.Fatalf("tool result blocks = %+v", blocks)
	}
	tr := jsonMap(t, blocks[0])
	if jsonString(t, tr["type"]) != "tool_result" || jsonString(t, tr["tool_use_id"]) != "t1" {
		t.Fatalf("tool_result = %+v", tr)
	}
	content, ok := tr["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("tool_result content = %#v, want one (no output) text block", tr["content"])
	}
	if block := jsonMap(t, content[0]); jsonString(t, block["type"]) != "text" || jsonString(t, block["text"]) != "(no output)" {
		t.Fatalf("tool_result content block = %#v", block)
	}
	if _, ok := tr["is_error"]; ok {
		t.Fatalf("is_error unexpectedly present: %+v", tr)
	}
}
