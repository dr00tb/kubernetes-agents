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

const openAIOKResponse = `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7}}`

func rawObject(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("arguments %s are not a JSON object: %v", raw, err)
	}
	return m
}

func TestOpenAIEndpointNormalization(t *testing.T) {
	cases := []struct {
		base string
		want string
	}{
		{base: "https://api.openai.com/v1", want: "https://api.openai.com/v1/chat/completions"},
		{base: "https://api.openai.com/v1/", want: "https://api.openai.com/v1/chat/completions"},
		{base: "https://api.openai.com/v1/chat/completions", want: "https://api.openai.com/v1/chat/completions"},
		{base: "https://api.openai.com/v1/chat/completions/", want: "https://api.openai.com/v1/chat/completions"},
		{base: "https://api.deepseek.com", want: "https://api.deepseek.com/chat/completions"},
		{base: "https://api.deepseek.com/", want: "https://api.deepseek.com/chat/completions"},
		{base: "https://proxy.example/openai", want: "https://proxy.example/openai/chat/completions"},
		{base: "https://proxy.example/openai/v1?api-version=2024", want: "https://proxy.example/openai/v1/chat/completions?api-version=2024"},
		{base: "  https://api.openai.com/v1  ", want: "https://api.openai.com/v1/chat/completions"},
	}
	for _, tc := range cases {
		if got := openAIEndpoint(tc.base); got != tc.want {
			t.Errorf("openAIEndpoint(%q) = %q, want %q", tc.base, got, tc.want)
		}
	}
}

func TestOpenAIRequestBasics(t *testing.T) {
	srv, log := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{
			Header: map[string]string{"Content-Type": "application/json"},
			Body:   openAIOKResponse,
		}
	})
	provider := mustProvider(t, Config{
		Provider: "openai", BaseURL: srv.URL + "/v1", APIKey: "sk-test", Model: "gpt-test", MaxTokens: 123,
	})
	if got := provider.Name(); got != "openai:gpt-test" {
		t.Fatalf("Name() = %q", got)
	}

	resp, err := provider.Complete(context.Background(), Request{
		System: "be brief",
		Tools: []Tool{{
			Name:        "bash",
			Description: "run shell",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"}}}`),
		}},
		Messages: []Message{
			{Role: "user", Content: []Part{TextPart("hi"), TextPart("there")}},
			{Role: "assistant", Content: []Part{TextPart("running")}, ToolCalls: []ToolCall{
				{ID: "call_1", Name: "bash", Arguments: json.RawMessage(`{"cmd":"ls"}`)},
				{ID: "call_2", Name: "oops", Arguments: json.RawMessage(`not json`)},
			}},
			{Role: "tool", ToolCallID: "call_1", ToolName: "bash", Content: []Part{TextPart("file1")}},
			{Role: "tool", ToolCallID: "call_2", ToolName: "oops", Content: []Part{TextPart("bad args")}, IsError: true},
			{Role: "user", Content: []Part{TextPart("thanks")}},
		},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(resp.Content) != 1 || resp.Content[0] != TextPart("ok") {
		t.Fatalf("Content = %+v", resp.Content)
	}
	if len(resp.ToolCalls) != 0 {
		t.Fatalf("ToolCalls = %+v", resp.ToolCalls)
	}
	if resp.Usage != (Usage{InputTokens: 11, OutputTokens: 7}) {
		t.Fatalf("Usage = %+v", resp.Usage)
	}
	if resp.StopReason != "stop" {
		t.Fatalf("StopReason = %q", resp.StopReason)
	}

	rec := log.last(t)
	if rec.Method != http.MethodPost {
		t.Fatalf("method = %q", rec.Method)
	}
	if rec.Path != "/v1/chat/completions" || rec.RawQuery != "" {
		t.Fatalf("url path = %q, query = %q", rec.Path, rec.RawQuery)
	}
	if got := rec.Header.Get("Authorization"); got != "Bearer sk-test" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := rec.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type = %q", got)
	}

	body := rec.jsonBody(t)
	if got := jsonString(t, body["model"]); got != "gpt-test" {
		t.Fatalf("model = %q", got)
	}
	if got := jsonFloat(t, body["max_tokens"]); got != 123 {
		t.Fatalf("max_tokens = %v, want 123", got)
	}
	if _, ok := body["stream"]; ok {
		t.Fatal("request must not force streaming")
	}

	tools := jsonList(t, body["tools"])
	if len(tools) != 1 {
		t.Fatalf("tools = %+v", tools)
	}
	tool := jsonMap(t, tools[0])
	if got := jsonString(t, tool["type"]); got != "function" {
		t.Fatalf("tool type = %q", got)
	}
	fn := jsonMap(t, tool["function"])
	if got := jsonString(t, fn["name"]); got != "bash" {
		t.Fatalf("tool function name = %q", got)
	}
	if got := jsonString(t, fn["description"]); got != "run shell" {
		t.Fatalf("tool description = %q", got)
	}
	params := jsonMap(t, fn["parameters"])
	if got := jsonString(t, params["type"]); got != "object" {
		t.Fatalf("tool parameters.type = %q", got)
	}

	msgs := jsonList(t, body["messages"])
	if len(msgs) != 6 {
		t.Fatalf("messages has %d entries, want 6: %+v", len(msgs), msgs)
	}
	roles := make([]string, len(msgs))
	for i, m := range msgs {
		roles[i] = jsonString(t, jsonMap(t, m)["role"])
	}
	if strings.Join(roles, ",") != "system,user,assistant,tool,tool,user" {
		t.Fatalf("roles = %v", roles)
	}
	if got := jsonString(t, jsonMap(t, msgs[0])["content"]); got != "be brief" {
		t.Fatalf("system content = %q", got)
	}
	if got := jsonString(t, jsonMap(t, msgs[1])["content"]); got != "hi\nthere" {
		t.Fatalf("user content = %q", got)
	}

	assistant := jsonMap(t, msgs[2])
	if got := jsonString(t, assistant["content"]); got != "running" {
		t.Fatalf("assistant content = %q", got)
	}
	calls := jsonList(t, assistant["tool_calls"])
	if len(calls) != 2 {
		t.Fatalf("tool_calls = %+v", calls)
	}
	call0 := jsonMap(t, calls[0])
	call1 := jsonMap(t, calls[1])
	if got := jsonString(t, call0["id"]); got != "call_1" {
		t.Fatalf("call0 id = %q", got)
	}
	if got := jsonString(t, call0["type"]); got != "function" {
		t.Fatalf("call0 type = %q", got)
	}
	fn0 := jsonMap(t, call0["function"])
	if got := jsonString(t, fn0["name"]); got != "bash" {
		t.Fatalf("call0 name = %q", got)
	}
	args0 := jsonString(t, fn0["arguments"])
	if a := rawObject(t, json.RawMessage(args0)); a["cmd"] != "ls" {
		t.Fatalf("call0 arguments = %q", args0)
	}
	fn1 := jsonMap(t, call1["function"])
	args1 := jsonString(t, fn1["arguments"])
	a1 := rawObject(t, json.RawMessage(args1))
	if a1[invalidToolArgsKey] != "not json" {
		t.Fatalf("call1 arguments = %q", args1)
	}

	tool0 := jsonMap(t, msgs[3])
	if got := jsonString(t, tool0["tool_call_id"]); got != "call_1" {
		t.Fatalf("tool0 tool_call_id = %q", got)
	}
	if got := jsonString(t, tool0["name"]); got != "bash" {
		t.Fatalf("tool0 name = %q", got)
	}
	if got := jsonString(t, tool0["content"]); got != "file1" {
		t.Fatalf("tool0 content = %q", got)
	}
	tool1 := jsonMap(t, msgs[4])
	if got := jsonString(t, tool1["tool_call_id"]); got != "call_2" {
		t.Fatalf("tool1 tool_call_id = %q", got)
	}
	if got := jsonString(t, tool1["content"]); got != "bad args" {
		t.Fatalf("tool1 content = %q", got)
	}
	if got := jsonString(t, jsonMap(t, msgs[5])["content"]); got != "thanks" {
		t.Fatalf("last user content = %q", got)
	}
}

func TestOpenAIUserAndToolImages(t *testing.T) {
	srv, log := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{Body: openAIOKResponse}
	})
	provider := mustProvider(t, Config{Provider: "openai", BaseURL: srv.URL, Model: "gpt-vision"})
	resp, err := provider.Complete(context.Background(), Request{
		Messages: []Message{
			{Role: "user", Content: []Part{TextPart("look"), ImagePart("image/png", "PNGDATA"), TextPart("now")}},
			{Role: "assistant", ToolCalls: []ToolCall{
				{ID: "a", Name: "shot", Arguments: json.RawMessage(`{}`)},
				{ID: "b", Name: "shot2", Arguments: json.RawMessage(`{}`)},
			}},
			{Role: "tool", ToolCallID: "a", ToolName: "shot", Content: []Part{TextPart("first"), ImagePart("image/png", "IMG1")}},
			{Role: "tool", ToolCallID: "b", ToolName: "shot2", Content: []Part{ImagePart("image/jpeg", "IMG2")}, IsError: true},
			{Role: "assistant", Content: []Part{TextPart("done")}},
		},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got := Text(resp.Content); got != "ok" {
		t.Fatalf("response content = %q", got)
	}

	rec := log.last(t)
	if rec.Path != "/chat/completions" {
		t.Fatalf("path = %q, want /chat/completions", rec.Path)
	}
	if got := rec.Header.Get("Authorization"); got != "" {
		t.Fatalf("Authorization = %q, want none without an API key", got)
	}
	body := rec.jsonBody(t)
	for _, key := range []string{"tools", "max_tokens", "stream"} {
		if _, ok := body[key]; ok {
			t.Fatalf("body unexpectedly has %q: %+v", key, body)
		}
	}
	msgs := jsonList(t, body["messages"])
	if len(msgs) != 6 {
		t.Fatalf("messages len = %d, want 6: %+v", len(msgs), msgs)
	}

	// user text and image become an array of content parts.
	user0 := jsonMap(t, msgs[0])
	blocks := jsonList(t, user0["content"])
	if len(blocks) != 3 {
		t.Fatalf("user content blocks = %+v", blocks)
	}
	b0 := jsonMap(t, blocks[0])
	if jsonString(t, b0["type"]) != "text" || jsonString(t, b0["text"]) != "look" {
		t.Fatalf("block 0 = %+v", b0)
	}
	b1 := jsonMap(t, blocks[1])
	if jsonString(t, b1["type"]) != "image_url" {
		t.Fatalf("block 1 = %+v", b1)
	}
	if got := jsonString(t, jsonMap(t, b1["image_url"])["url"]); got != "data:image/png;base64,PNGDATA" {
		t.Fatalf("image data URL = %q", got)
	}
	b2 := jsonMap(t, blocks[2])
	if jsonString(t, b2["type"]) != "text" || jsonString(t, b2["text"]) != "now" {
		t.Fatalf("block 2 = %+v", b2)
	}

	// A tool-call-only assistant keeps an empty content string and its calls.
	assistant := jsonMap(t, msgs[1])
	if got := jsonString(t, assistant["content"]); got != "" {
		t.Fatalf("assistant content = %q, want empty string", got)
	}
	if calls := jsonList(t, assistant["tool_calls"]); len(calls) != 2 {
		t.Fatalf("assistant tool_calls = %+v", calls)
	}

	// Tool messages carry text plus an image note, and no images themselves.
	tool0 := jsonMap(t, msgs[2])
	text0 := jsonString(t, tool0["content"])
	if !strings.Contains(text0, "first") || !strings.Contains(strings.ToLower(text0), "image") {
		t.Fatalf("tool0 content = %q", text0)
	}
	if jsonString(t, tool0["tool_call_id"]) != "a" || jsonString(t, tool0["name"]) != "shot" {
		t.Fatalf("tool0 = %+v", tool0)
	}
	tool1 := jsonMap(t, msgs[3])
	text1 := jsonString(t, tool1["content"])
	if text1 == "" || !strings.Contains(strings.ToLower(text1), "image") {
		t.Fatalf("tool1 content = %q", text1)
	}
	if jsonString(t, tool1["tool_call_id"]) != "b" || jsonString(t, tool1["name"]) != "shot2" {
		t.Fatalf("tool1 = %+v", tool1)
	}

	// One user message after both tool messages carries both images in order.
	followUp := jsonMap(t, msgs[4])
	if got := jsonString(t, followUp["role"]); got != "user" {
		t.Fatalf("follow-up role = %q", got)
	}
	images := jsonList(t, followUp["content"])
	if len(images) != 2 {
		t.Fatalf("follow-up images = %+v", images)
	}
	wantURLs := []string{"data:image/png;base64,IMG1", "data:image/jpeg;base64,IMG2"}
	for i, want := range wantURLs {
		img := jsonMap(t, images[i])
		if jsonString(t, img["type"]) != "image_url" {
			t.Fatalf("follow-up block %d = %+v", i, img)
		}
		if got := jsonString(t, jsonMap(t, img["image_url"])["url"]); got != want {
			t.Fatalf("follow-up image %d = %q, want %q", i, got, want)
		}
	}
	if got := jsonString(t, jsonMap(t, msgs[5])["content"]); got != "done" {
		t.Fatalf("assistant after tools = %q", got)
	}
}

func TestOpenAIOmitOptionalFields(t *testing.T) {
	for _, tc := range []struct {
		name      string
		maxTokens int
	}{
		{name: "zero", maxTokens: 0},
		{name: "negative", maxTokens: -5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, log := newTestServer(t, func(recordedRequest) responseSpec {
				return responseSpec{Body: openAIOKResponse}
			})
			p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m", MaxTokens: tc.maxTokens})
			if _, err := p.Complete(context.Background(), Request{
				Messages: []Message{{Role: "user", Content: []Part{TextPart("hi")}}},
			}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			rec := log.last(t)
			if got := rec.Header.Get("Authorization"); got != "" {
				t.Fatalf("Authorization = %q, want none", got)
			}
			body := rec.jsonBody(t)
			for _, key := range []string{"max_tokens", "tools", "stream"} {
				if _, ok := body[key]; ok {
					t.Fatalf("body unexpectedly has %q: %+v", key, body)
				}
			}
			msgs := jsonList(t, body["messages"])
			if len(msgs) != 1 {
				t.Fatalf("messages = %+v, want only the user message", msgs)
			}
			if jsonString(t, jsonMap(t, msgs[0])["role"]) != "user" {
				t.Fatalf("message = %+v", msgs[0])
			}
		})
	}
}

func TestOpenAIResponseParsing(t *testing.T) {
	cases := []struct {
		name string
		body string
		want func(t *testing.T, resp *Response)
	}{
		{
			name: "string content and usage",
			body: `{"choices":[{"message":{"content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":34}}`,
			want: func(t *testing.T, resp *Response) {
				if len(resp.Content) != 1 || resp.Content[0] != TextPart("hello") {
					t.Fatalf("Content = %+v", resp.Content)
				}
				if resp.Usage != (Usage{InputTokens: 12, OutputTokens: 34}) {
					t.Fatalf("Usage = %+v", resp.Usage)
				}
				if resp.StopReason != "stop" {
					t.Fatalf("StopReason = %q", resp.StopReason)
				}
				if len(resp.ToolCalls) != 0 {
					t.Fatalf("ToolCalls = %+v", resp.ToolCalls)
				}
			},
		},
		{
			name: "content array with text parts",
			body: `{"choices":[{"message":{"content":[{"type":"text","text":"first"},{"type":"refusal","refusal":"no"},{"type":"text","text":"second"}]}}]}`,
			want: func(t *testing.T, resp *Response) {
				if len(resp.Content) != 2 || resp.Content[0] != TextPart("first") || resp.Content[1] != TextPart("second") {
					t.Fatalf("Content = %+v", resp.Content)
				}
				if resp.Usage != (Usage{}) || resp.StopReason != "" {
					t.Fatalf("Usage = %+v, StopReason = %q", resp.Usage, resp.StopReason)
				}
			},
		},
		{
			name: "content null",
			body: `{"choices":[{"message":{"content":null,"tool_calls":[]}}]}`,
			want: func(t *testing.T, resp *Response) {
				if len(resp.Content) != 0 || len(resp.ToolCalls) != 0 {
					t.Fatalf("resp = %+v", resp)
				}
			},
		},
		{
			name: "arguments object tolerated",
			body: `{"choices":[{"message":{"content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":{"cmd":"pwd"}}}]}}]}`,
			want: func(t *testing.T, resp *Response) {
				if len(resp.ToolCalls) != 1 {
					t.Fatalf("ToolCalls = %+v", resp.ToolCalls)
				}
				tc := resp.ToolCalls[0]
				if tc.ID != "c1" || tc.Name != "bash" {
					t.Fatalf("ToolCall = %+v", tc)
				}
				if args := rawObject(t, tc.Arguments); args["cmd"] != "pwd" {
					t.Fatalf("Arguments = %s", tc.Arguments)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newTestServer(t, func(recordedRequest) responseSpec {
				return responseSpec{Body: tc.body}
			})
			p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
			resp, err := p.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: []Part{TextPart("hi")}}}})
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			tc.want(t, resp)
		})
	}
}

func TestOpenAIResponseToolCalls(t *testing.T) {
	const response = `{
		"choices": [{
			"message": {
				"content": null,
				"tool_calls": [
					{"id": "given-id", "type": "function", "function": {"name": "bash", "arguments": "{\"cmd\": \"ls\"}"}},
					{"type": "function", "function": {"name": "read", "arguments": "{bad"}},
					{"type": "function", "function": {"name": "arr", "arguments": "[1,2]"}}
				]
			},
			"finish_reason": "tool_calls"
		}],
		"usage": {"prompt_tokens": 5, "completion_tokens": 6}
	}`
	srv, log := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{Body: response}
	})
	p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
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
	if len(first.Content) != 0 {
		t.Fatalf("Content = %+v", first.Content)
	}
	if first.StopReason != "tool_calls" {
		t.Fatalf("StopReason = %q", first.StopReason)
	}
	if first.Usage != (Usage{InputTokens: 5, OutputTokens: 6}) {
		t.Fatalf("Usage = %+v", first.Usage)
	}
	if len(first.ToolCalls) != 3 {
		t.Fatalf("ToolCalls = %+v", first.ToolCalls)
	}
	if first.ToolCalls[0].ID != "given-id" || first.ToolCalls[0].Name != "bash" {
		t.Fatalf("call 0 = %+v", first.ToolCalls[0])
	}
	if args := rawObject(t, first.ToolCalls[0].Arguments); args["cmd"] != "ls" {
		t.Fatalf("call 0 arguments = %s", first.ToolCalls[0].Arguments)
	}
	if args := rawObject(t, first.ToolCalls[1].Arguments); args[invalidToolArgsKey] != "{bad" {
		t.Fatalf("call 1 arguments = %s", first.ToolCalls[1].Arguments)
	}
	if args := rawObject(t, first.ToolCalls[2].Arguments); args[invalidToolArgsKey] != "[1,2]" {
		t.Fatalf("call 2 arguments = %s", first.ToolCalls[2].Arguments)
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
	if first.ToolCalls[0].ID != "given-id" {
		t.Fatal("a provider-supplied id was replaced")
	}
}

func TestOpenAIResponseErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{name: "no choices", body: `{"choices":[]}`, want: []string{"openai:", "no choices"}},
		{name: "null choices", body: `{"choices":null}`, want: []string{"no choices"}},
		{name: "no choices with API error", body: `{"error":{"type":"insufficient_quota","message":"quota exceeded"}}`, want: []string{"no choices", "insufficient_quota: quota exceeded"}},
		{name: "malformed JSON", body: `not json`, want: []string{"decoding response", "not json"}},
		{name: "unexpected content", body: `{"choices":[{"message":{"content":42}}]}`, want: []string{"unexpected message content"}},
		{name: "malformed content parts", body: `{"choices":[{"message":{"content":[{"type":"text","text":7}]}}]}`, want: []string{"decoding response content"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newTestServer(t, func(recordedRequest) responseSpec {
				return responseSpec{Body: tc.body}
			})
			p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
			_, err := p.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: []Part{TextPart("hi")}}}})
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

func TestOpenAIHTTPErrorsAndRetries(t *testing.T) {
	withRetryBaseDelay(t, time.Millisecond)
	minimalRequest := Request{Messages: []Message{{Role: "user", Content: []Part{TextPart("hi")}}}}

	t.Run("non-retryable 400", func(t *testing.T) {
		srv, log := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{
				Status: http.StatusBadRequest,
				Body:   `{"error":{"type":"invalid_request_error","message":"model not found"}}`,
			}
		})
		p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
		_, err := p.Complete(context.Background(), minimalRequest)
		if err == nil {
			t.Fatal("expected an error")
		}
		for _, want := range []string{"openai:", "400", "invalid_request_error: model not found", `"message":"model not found"`} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not contain %q", err, want)
			}
		}
		if got := log.count(); got != 1 {
			t.Fatalf("requests = %d, want 1", got)
		}
	})

	t.Run("401 is not retried", func(t *testing.T) {
		srv, log := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{Status: http.StatusUnauthorized, Body: `{"error":{"message":"invalid api key"}}`}
		})
		p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
		_, err := p.Complete(context.Background(), minimalRequest)
		if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "invalid api key") {
			t.Fatalf("error = %v", err)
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
				return responseSpec{Status: http.StatusInternalServerError, Body: `{"error":{"message":"boom"}}`}
			case 2:
				return responseSpec{Status: http.StatusServiceUnavailable, Body: "upstream down"}
			default:
				return responseSpec{Body: openAIOKResponse}
			}
		})
		p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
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
				return responseSpec{Status: http.StatusTooManyRequests, Header: map[string]string{"Retry-After": "0"}, Body: "slow down"}
			}
			return responseSpec{Body: openAIOKResponse}
		})
		p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
		if _, err := p.Complete(context.Background(), minimalRequest); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})

	t.Run("retry exhaustion reports status and body", func(t *testing.T) {
		srv, log := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{Status: http.StatusServiceUnavailable, Body: "service unavailable detail"}
		})
		p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
		_, err := p.Complete(context.Background(), minimalRequest)
		if err == nil {
			t.Fatal("expected an error")
		}
		for _, want := range []string{"503", "service unavailable detail"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not contain %q", err, want)
			}
		}
		if got := log.count(); got != 3 {
			t.Fatalf("requests = %d, want 3", got)
		}
	})

	t.Run("oversized response", func(t *testing.T) {
		withMaxResponseBytes(t, 16)
		srv, log := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{Body: openAIOKResponse}
		})
		p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
		_, err := p.Complete(context.Background(), minimalRequest)
		if err == nil || !strings.Contains(err.Error(), "exceeds limit") || !strings.Contains(err.Error(), "16") {
			t.Fatalf("error = %v", err)
		}
		if got := log.count(); got != 1 {
			t.Fatalf("requests = %d, want 1", got)
		}
	})
}

func TestOpenAIToolSchemaNormalization(t *testing.T) {
	tools := openAITools([]Tool{
		{Name: "empty"},
		{Name: "invalid", InputSchema: json.RawMessage(`[]`)},
		{Name: "valid", InputSchema: json.RawMessage(`{"type":"object"}`)},
	})
	if len(tools) != 3 {
		t.Fatalf("tools = %+v", tools)
	}
	for i, tool := range tools {
		if !json.Valid(tool.Function.Parameters) {
			t.Fatalf("tool %d parameters are not valid JSON: %s", i, tool.Function.Parameters)
		}
		if params := rawObject(t, tool.Function.Parameters); i < 2 && len(params) != 0 {
			t.Fatalf("tool %d parameters = %+v, want {}", i, params)
		}
	}
	if params := rawObject(t, tools[2].Function.Parameters); params["type"] != "object" {
		t.Fatalf("valid parameters changed: %s", tools[2].Function.Parameters)
	}
	if got := openAITools(nil); got != nil {
		t.Fatalf("openAITools(nil) = %+v, want nil", got)
	}
}

func TestOpenAIEmptyAssistantSkippedAndUnsupportedRole(t *testing.T) {
	t.Run("empty assistant skipped", func(t *testing.T) {
		srv, log := newTestServer(t, func(recordedRequest) responseSpec {
			return responseSpec{Body: openAIOKResponse}
		})
		p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
		_, err := p.Complete(context.Background(), Request{Messages: []Message{
			{Role: "user", Content: []Part{TextPart("one")}},
			{Role: "assistant"},
			{Role: "user", Content: []Part{TextPart("two")}},
		}})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		msgs := jsonList(t, log.last(t).jsonBody(t)["messages"])
		if len(msgs) != 2 {
			t.Fatalf("messages = %+v, want the two user messages", msgs)
		}
		for i, m := range msgs {
			if got := jsonString(t, jsonMap(t, m)["role"]); got != "user" {
				t.Fatalf("message %d role = %q, want user", i, got)
			}
		}
	})

	t.Run("unsupported role", func(t *testing.T) {
		p := newOpenAI(Config{BaseURL: "http://example.invalid/v1", Model: "m"})
		_, err := p.Complete(context.Background(), Request{Messages: []Message{
			{Role: "wizard", Content: []Part{TextPart("hi")}},
		}})
		if err == nil || !strings.Contains(err.Error(), "unsupported role") {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestOpenAIUserImageOnly(t *testing.T) {
	srv, log := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{Body: openAIOKResponse}
	})
	p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
	if _, err := p.Complete(context.Background(), Request{Messages: []Message{
		{Role: "user", Content: []Part{ImagePart("image/webp", "ONLY")}},
	}}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	msgs := jsonList(t, log.last(t).jsonBody(t)["messages"])
	if len(msgs) != 1 {
		t.Fatalf("messages = %+v", msgs)
	}
	blocks := jsonList(t, jsonMap(t, msgs[0])["content"])
	if len(blocks) != 1 {
		t.Fatalf("blocks = %+v", blocks)
	}
	b := jsonMap(t, blocks[0])
	if jsonString(t, b["type"]) != "image_url" {
		t.Fatalf("block = %+v", b)
	}
	if got := jsonString(t, jsonMap(t, b["image_url"])["url"]); got != "data:image/webp;base64,ONLY" {
		t.Fatalf("url = %q", got)
	}
}

func TestOpenAIResponseMissingArguments(t *testing.T) {
	const response = `{"choices":[{"message":{"content":null,"tool_calls":[
		{"function":{"name":"noargs"}},
		{"id":"empty-args","type":"function","function":{"name":"empty","arguments":""}},
		{"id":"null-args","type":"function","function":{"name":"null","arguments":null}}
	]}}]}`
	srv, _ := newTestServer(t, func(recordedRequest) responseSpec {
		return responseSpec{Body: response}
	})
	p := newOpenAI(Config{BaseURL: srv.URL + "/v1", Model: "m"})
	resp, err := p.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: []Part{TextPart("go")}}}})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(resp.ToolCalls) != 3 {
		t.Fatalf("ToolCalls = %+v", resp.ToolCalls)
	}
	if resp.ToolCalls[0].ID == "" {
		t.Fatal("missing id was not generated")
	}
	if resp.ToolCalls[1].ID != "empty-args" || resp.ToolCalls[2].ID != "null-args" {
		t.Fatalf("provider ids changed: %+v", resp.ToolCalls)
	}
	for i, tc := range resp.ToolCalls {
		if args := rawObject(t, tc.Arguments); len(args) != 0 {
			t.Fatalf("call %d arguments = %s, want {}", i, tc.Arguments)
		}
	}
}
