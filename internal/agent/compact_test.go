package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

func TestIsContextOverflow(t *testing.T) {
	base := errors.New("HTTP 400 Bad Request: This model's maximum context length is 8192 tokens. However, your messages resulted in 9000 tokens. Please reduce the length of the messages.")
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "empty", err: errors.New(""), want: false},
		{name: "openai context_length_exceeded", err: errors.New("HTTP 400 Bad Request: context_length_exceeded: This model's maximum context length is 128000 tokens. However, you requested 140000 tokens"), want: true},
		{name: "openai wrapped", err: fmt.Errorf("openai: %w", base), want: true},
		{name: "openai reduce length of messages", err: errors.New("please reduce the length of the messages"), want: true},
		{name: "deepseek maximum context length", err: errors.New("This model's maximum context length is 65536 tokens. However, you requested 80000 tokens"), want: true},
		{name: "anthropic prompt is too long", err: errors.New("HTTP 400 Bad Request: invalid_request_error: prompt is too long: 213456 tokens > 200000 maximum"), want: true},
		{name: "anthropic input length and max_tokens", err: errors.New("input length and max_tokens exceed context limit: 190000 + 8192 > 200000"), want: true},
		{name: "uppercase context window", err: errors.New("CONTEXT WINDOW EXCEEDED"), want: true},
		{name: "generic token limit", err: errors.New("request rejected: token limit exceeded"), want: true},
		{name: "too many tokens", err: errors.New("too many tokens in request"), want: true},
		{name: "too many input tokens", err: errors.New("too many input tokens"), want: true},
		{name: "prompt too long", err: errors.New("prompt too long for this model"), want: true},
		{name: "input too long", err: errors.New("input too long"), want: true},
		{name: "input is too long", err: errors.New("input is too long for the model"), want: true},
		{name: "exceeds the context window", err: errors.New("request exceeds the context window"), want: true},
		{name: "exceeds context", err: errors.New("request exceeds context"), want: true},
		{name: "request too large", err: errors.New("request too large"), want: true},
		{name: "request_too_large", err: errors.New("request_too_large"), want: true},
		{name: "context_limit_exceeded", err: errors.New("context_limit_exceeded"), want: true},
		{name: "max context", err: errors.New("prompt exceeds max context"), want: true},
		{name: "conversation too long", err: errors.New("conversation too long"), want: true},
		{name: "context deadline", err: errors.New("context deadline exceeded"), want: false},
		{name: "context canceled", err: errors.New("context canceled"), want: false},
		{name: "rate limit", err: errors.New("rate limit exceeded"), want: false},
		{name: "output too long", err: errors.New("the output was too long"), want: false},
		{name: "tool output too long", err: errors.New("tool output too long"), want: false},
		{name: "length alone", err: errors.New("invalid length"), want: false},
		{name: "too long alone", err: errors.New("value too long"), want: false},
		{name: "max_tokens alone", err: errors.New("max_tokens is too large for this model"), want: false},
		{name: "payload too large", err: errors.New("HTTP 413: payload too large"), want: true},
		{name: "request entity too large", err: errors.New("HTTP 413 Request Entity Too Large"), want: true},
		{name: "connection error", err: errors.New("dial tcp: connection refused"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isContextOverflow(tc.err); got != tc.want {
				t.Fatalf("isContextOverflow(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestCompactMultiTurnSession(t *testing.T) {
	goal := "GOAL: keep the deployment healthy"
	oldBody := "OLD-HISTORY-CONTENT " + strings.Repeat("old-data ", 80)
	recentUser := "RECENT-USER: inspect the service logs"
	recentResultA := "RECENT-RESULT-A " + strings.Repeat("log-line ", 120)
	recentResultB := "RECENT-RESULT-B " + strings.Repeat("event ", 90)

	oldResultWithImage := llm.Message{
		Role: "tool", ToolCallID: "old-1", ToolName: "Bash",
		Content: []llm.Part{llm.TextPart(oldBody), llm.ImagePart("image/png", "old-image")},
	}
	messages := []llm.Message{
		{Role: "user", Content: []llm.Part{llm.TextPart(goal), llm.ImagePart("image/png", "goal-image")}},
		compactTestAssistant("old step 1", compactTestCall("old-1", "Bash", `{"command":"old-one"}`)),
		oldResultWithImage,
		compactTestAssistant("old step 2", compactTestCall("old-2", "Read", `{"file_path":"old-two"}`)),
		compactTestToolResult("old-2", "Read", oldBody),
		compactTestAssistant("old step 3", compactTestCall("old-3", "Bash", `{"command":"old-three"}`)),
		compactTestToolResult("old-3", "Bash", oldBody),
		compactTestUser(recentUser),
		compactTestAssistant("recent step",
			compactTestCall("recent-a", "Logs", `{"service":"web"}`),
			compactTestCall("recent-b", "Describe", `{"service":"web"}`),
		),
		{
			Role: "tool", ToolCallID: "recent-a", ToolName: "Logs",
			Content: []llm.Part{llm.TextPart(recentResultA), llm.ImagePart("image/png", "recent-image-a")},
		},
		compactTestToolResult("recent-b", "Describe", recentResultB),
	}
	s := &session{Version: sessionVersion, Messages: messages}
	oldTotal := messagesChars(s.Messages)

	if !compactSession(s) {
		t.Fatal("compactSession returned false for a large multi-turn session")
	}
	assertCompactValid(t, s.Messages)

	newTotal := messagesChars(s.Messages)
	if newTotal >= oldTotal {
		t.Fatalf("size did not shrink: before=%d after=%d", oldTotal, newTotal)
	}
	if newTotal > oldTotal/2 {
		t.Fatalf("size %d exceeds half of prior %d", newTotal, oldTotal/2)
	}

	// The first user message (the task goal) is preserved as the anchor, with
	// its image part intact.
	if s.Messages[0].Role != "user" {
		t.Fatalf("first message role = %q, want user", s.Messages[0].Role)
	}
	if text := llm.Text(s.Messages[0].Content); text != goal {
		t.Fatalf("first user message = %q, want %q", text, goal)
	}
	if !hasImagePart(s.Messages[0], "goal-image") {
		t.Fatal("anchor image part was dropped")
	}

	// Exactly one synthetic note follows the anchor, naming the reason.
	if got := compactNoteCount(s.Messages); got != 1 {
		t.Fatalf("compaction notes = %d, want 1", got)
	}
	note := llm.Text(s.Messages[1].Content)
	if s.Messages[1].Role != "user" || !isCompactNote(s.Messages[1]) {
		t.Fatalf("second message is not the compaction note: %+v", s.Messages[1])
	}
	for _, want := range []string{"compacted", "omitted", "context window"} {
		if !strings.Contains(note, want) {
			t.Fatalf("note %q does not mention %q", note, want)
		}
	}

	// All old middle history and its images and tool IDs are gone.
	all := compactAllText(s.Messages)
	if strings.Contains(all, "OLD-HISTORY-CONTENT") {
		t.Fatalf("old content survived compaction:\n%s", all)
	}
	for _, id := range []string{"old-1", "old-2", "old-3"} {
		if compactHasID(s.Messages, id) {
			t.Fatalf("old tool id %q survived compaction", id)
		}
	}
	if compactHasImage(s.Messages, "old-image") {
		t.Fatal("old image part survived compaction")
	}

	// The recent user turn and both recent tool calls/results are kept.
	if !compactHasUserText(s.Messages, recentUser) {
		t.Fatalf("recent user message %q was dropped", recentUser)
	}
	if !strings.Contains(all, recentResultA) || !strings.Contains(all, recentResultB) {
		t.Fatalf("recent tool results were dropped:\n%s", all)
	}
	if !compactHasImage(s.Messages, "recent-image-a") {
		t.Fatal("recent image part was dropped")
	}
	if !compactHasCall(s.Messages, "recent-a", "Logs") || !compactHasCall(s.Messages, "recent-b", "Describe") {
		t.Fatal("recent tool calls were lost or renamed")
	}
	if !compactHasToolResult(s.Messages, "recent-a", "Logs", recentResultA) {
		t.Fatal("recent tool result a does not match its call")
	}
	if !compactHasToolResult(s.Messages, "recent-b", "Describe", recentResultB) {
		t.Fatal("recent tool result b does not match its call")
	}
}

func TestCompactKeepsNewestMiddleUnitsAndPairing(t *testing.T) {
	old1 := "OLD-ONE " + strings.Repeat("one ", 500)
	old2 := "OLD-TWO " + strings.Repeat("two ", 500)
	middleToolText := "MIDDLE-TOOL " + strings.Repeat("middle-output ", 20)
	messages := []llm.Message{
		compactTestUser("GOAL"),
		compactTestAssistant("old one", compactTestCall("call-old-1", "Bash", `{"command":"old1"}`)),
		compactTestToolResult("call-old-1", "Bash", old1),
		compactTestAssistant("old two", compactTestCall("call-old-2", "Bash", `{"command":"old2"}`)),
		compactTestToolResult("call-old-2", "Bash", old2),
		compactTestAssistant("middle step", compactTestCall("call-middle", "Read", `{"file_path":"m.txt"}`)),
		compactTestToolResult("call-middle", "Read", middleToolText),
		compactTestUser("RECENT USER"),
		compactTestAssistant("recent step", compactTestCall("call-recent", "Bash", `{"command":"recent"}`)),
		compactTestToolResult("call-recent", "Bash", "RECENT RESULT"),
	}
	s := &session{Version: sessionVersion, Messages: messages}
	oldTotal := messagesChars(s.Messages)

	if !compactSession(s) {
		t.Fatal("compactSession returned false")
	}
	assertCompactValid(t, s.Messages)

	all := compactAllText(s.Messages)
	if strings.Contains(all, "OLD-ONE") || strings.Contains(all, "OLD-TWO") {
		t.Fatalf("old middle units survived:\n%s", all)
	}
	if compactHasID(s.Messages, "call-old-1") || compactHasID(s.Messages, "call-old-2") {
		t.Fatal("old middle tool ids survived")
	}
	// The newest middle unit fits the budget and must remain a paired group.
	if !compactHasCall(s.Messages, "call-middle", "Read") || !compactHasToolResult(s.Messages, "call-middle", "Read", middleToolText) {
		t.Fatal("newest middle unit was not kept intact")
	}
	if !compactHasUserText(s.Messages, "RECENT USER") || !compactHasToolResult(s.Messages, "call-recent", "Bash", "RECENT RESULT") {
		t.Fatal("recent turn was not kept")
	}
	if compactNoteCount(s.Messages) != 1 {
		t.Fatalf("notes = %d, want 1", compactNoteCount(s.Messages))
	}
	if newTotal := messagesChars(s.Messages); newTotal >= oldTotal {
		t.Fatalf("size did not shrink: before=%d after=%d", oldTotal, newTotal)
	}
}

func TestCompactSingleHugeTurnTruncatesToolOutputs(t *testing.T) {
	first := strings.Repeat("A", 5000)
	second := strings.Repeat("B", 5000)
	messages := []llm.Message{
		compactTestUser("GOAL: inspect the cluster"),
		compactTestAssistant("calling tools",
			compactTestCall("call-a", "Bash", `{"command":"echo a"}`),
			compactTestCall("call-b", "Bash", `{"command":"echo b"}`),
		),
		{
			Role: "tool", ToolCallID: "call-a", ToolName: "Bash",
			Content: []llm.Part{llm.TextPart(first), llm.ImagePart("image/png", "tool-a-image")},
		},
		compactTestToolResult("call-b", "Bash", second),
		compactTestAssistant("done"),
	}
	s := &session{Version: sessionVersion, Messages: messages}
	oldTotal := messagesChars(s.Messages)

	if !compactSession(s) {
		t.Fatal("compactSession returned false for a single huge turn")
	}
	assertCompactValid(t, s.Messages)

	newTotal := messagesChars(s.Messages)
	if newTotal >= oldTotal {
		t.Fatalf("size did not shrink: before=%d after=%d", oldTotal, newTotal)
	}
	if newTotal > oldTotal/2 {
		t.Fatalf("size %d exceeds half of prior %d", newTotal, oldTotal/2)
	}
	if compactNoteCount(s.Messages) != 1 {
		t.Fatalf("notes = %d, want 1", compactNoteCount(s.Messages))
	}
	if !compactHasUserText(s.Messages, "GOAL: inspect the cluster") {
		t.Fatal("goal was dropped")
	}
	if !compactHasAssistantText(s.Messages, "done") {
		t.Fatal("final assistant message was dropped")
	}
	if !compactHasCall(s.Messages, "call-a", "Bash") || !compactHasCall(s.Messages, "call-b", "Bash") {
		t.Fatal("tool calls were lost or renamed")
	}

	findTool := func(id string) llm.Message {
		t.Helper()
		for _, m := range s.Messages {
			if m.Role == "tool" && m.ToolCallID == id {
				return m
			}
		}
		t.Fatalf("tool result %q missing", id)
		return llm.Message{}
	}
	textA := llm.Text(findTool("call-a").Content)
	if !strings.HasPrefix(textA, first[:1000]) {
		t.Fatalf("tool result a lost its prefix (len %d)", utf8.RuneCountInString(textA))
	}
	if !strings.Contains(textA, compactToolOmitMarker) {
		t.Fatalf("tool result a has no omission marker: %q", textA)
	}
	if strings.Contains(textA, first[:1001]) {
		t.Fatalf("tool result a was not truncated (len %d)", utf8.RuneCountInString(textA))
	}
	if n := utf8.RuneCountInString(textA); n > 1100 {
		t.Fatalf("tool result a is not small enough: %d runes", n)
	}
	if !hasImagePart(findTool("call-a"), "tool-a-image") {
		t.Fatal("image in truncated tool result was dropped")
	}

	textB := llm.Text(findTool("call-b").Content)
	if !strings.HasPrefix(textB, second[:1000]) || !strings.Contains(textB, compactToolOmitMarker) {
		t.Fatalf("tool result b was not truncated correctly: %q", textB)
	}
	if strings.Contains(textB, second[:1001]) {
		t.Fatal("tool result b was not truncated")
	}
}

func TestCompactSingleHugeToolResultUnicode(t *testing.T) {
	huge := strings.Repeat("é", 5000)
	s := &session{Version: sessionVersion, Messages: []llm.Message{
		compactTestUser("goal"),
		compactTestAssistant("", compactTestCall("call-1", "Read", `{"file_path":"big.txt"}`)),
		compactTestToolResult("call-1", "Read", huge),
	}}
	oldTotal := messagesChars(s.Messages)
	if !compactSession(s) {
		t.Fatal("compactSession returned false")
	}
	assertCompactValid(t, s.Messages)

	var result *llm.Message
	for i := range s.Messages {
		if s.Messages[i].Role == "tool" && s.Messages[i].ToolCallID == "call-1" {
			result = &s.Messages[i]
		}
	}
	if result == nil {
		t.Fatal("tool result missing")
	}
	text := llm.Text(result.Content)
	if !utf8.ValidString(text) {
		t.Fatal("truncated tool result is not valid UTF-8")
	}
	hugeRunes := []rune(huge)
	if !strings.HasPrefix(text, string(hugeRunes[:compactToolKeepRunes])) {
		t.Fatalf("expected first %d runes to survive", compactToolKeepRunes)
	}
	if strings.Contains(text, string(hugeRunes[:compactToolKeepRunes+1])) {
		t.Fatal("tool result was not truncated at the rune boundary")
	}
	if !strings.Contains(text, compactToolOmitMarker) {
		t.Fatalf("missing omission marker: %q", text)
	}
	if newTotal := messagesChars(s.Messages); newTotal >= oldTotal || newTotal > oldTotal/2 {
		t.Fatalf("size not reduced enough: before=%d after=%d", oldTotal, newTotal)
	}
}

func TestCompactRepairsDanglingAndDropsOrphans(t *testing.T) {
	messages := []llm.Message{
		compactTestUser("GOAL"),
		{Role: "tool", ToolCallID: "ghost", ToolName: "Bash", Content: []llm.Part{llm.TextPart("ORPHAN-RESULT")}},
		compactTestUser("RECENT"),
		compactTestAssistant("calls",
			compactTestCall("keep-a", "Bash", `{"command":"a"}`),
			compactTestCall("keep-b", "Read", `{"file_path":"b"}`),
		),
		compactTestToolResult("keep-a", "Bash", strings.Repeat("a", 4000)),
	}
	s := &session{Version: sessionVersion, Messages: messages}
	oldTotal := messagesChars(s.Messages)
	if !compactSession(s) {
		t.Fatal("compactSession returned false")
	}
	assertCompactValid(t, s.Messages)

	all := compactAllText(s.Messages)
	if strings.Contains(all, "ORPHAN-RESULT") || compactHasID(s.Messages, "ghost") {
		t.Fatal("orphan tool result survived")
	}
	if compactNoteCount(s.Messages) != 1 {
		t.Fatalf("notes = %d, want 1", compactNoteCount(s.Messages))
	}

	// Existing call IDs and names are untouched; the missing result is filled
	// with an error result for the exact missing call. Nothing is duplicated.
	toolCount := 0
	var repaired *llm.Message
	for i := range s.Messages {
		m := s.Messages[i]
		if m.Role == "tool" {
			toolCount++
			if m.ToolCallID == "keep-b" {
				repaired = &s.Messages[i]
			}
		}
	}
	if toolCount != 2 {
		t.Fatalf("tool results = %d, want 2 (no duplicates)", toolCount)
	}
	if repaired == nil || repaired.ToolName != "Read" || !repaired.IsError {
		t.Fatalf("missing result was not repaired for keep-b: %+v", repaired)
	}
	if !compactHasCall(s.Messages, "keep-a", "Bash") || !compactHasCall(s.Messages, "keep-b", "Read") {
		t.Fatal("existing call ids or names changed")
	}
	if newTotal := messagesChars(s.Messages); newTotal >= oldTotal {
		t.Fatalf("size did not shrink: before=%d after=%d", oldTotal, newTotal)
	}
}

func TestCompactNoOp(t *testing.T) {
	cases := []struct {
		name string
		sess *session
	}{
		{name: "nil session", sess: nil},
		{name: "empty", sess: &session{Version: sessionVersion}},
		{name: "one message", sess: &session{Version: sessionVersion, Messages: []llm.Message{compactTestUser("hi")}}},
		{name: "two huge messages", sess: &session{Version: sessionVersion, Messages: []llm.Message{
			compactTestUser(strings.Repeat("u", 5000)),
			compactTestAssistant(strings.Repeat("a", 5000)),
		}}},
		{name: "tiny conversation", sess: &session{Version: sessionVersion, Messages: []llm.Message{
			compactTestUser("hi"),
			compactTestAssistant("hello"),
			compactTestUser("thanks"),
			compactTestAssistant("you are welcome"),
		}}},
		{name: "nothing droppable or shrinkable", sess: &session{Version: sessionVersion, Messages: []llm.Message{
			compactTestUser("goal"),
			compactTestAssistant("reply one"),
			compactTestAssistant(strings.Repeat("x", 2000)),
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var before []llm.Message
			if tc.sess != nil {
				before = cloneMessages(tc.sess.Messages)
			}
			if compactSession(tc.sess) {
				t.Fatalf("compactSession unexpectedly mutated the session")
			}
			if tc.sess != nil && !reflect.DeepEqual(tc.sess.Messages, before) {
				t.Fatalf("session changed even though compactSession returned false")
			}
		})
	}
}

func TestCompactSecondCallAndNoAliasing(t *testing.T) {
	goal := "ANCHOR GOAL"
	old := strings.Repeat("old-history ", 150)
	big := strings.Repeat("recent-tool-output ", 300)
	originalMessages := []llm.Message{
		compactTestUser(goal),
		compactTestAssistant("old step", compactTestCall("old-call", "Bash", `{"command":"old"}`)),
		compactTestToolResult("old-call", "Bash", old),
		compactTestUser("RECENT USER"),
		compactTestAssistant("recent tools",
			compactTestCall("call-a", "Bash", `{"command":"a"}`),
			compactTestCall("call-b", "Read", `{"file_path":"b"}`),
		),
		compactTestToolResult("call-a", "Bash", big),
		compactTestToolResult("call-b", "Read", "recent short result"),
	}
	s := &session{Version: sessionVersion, Messages: originalMessages}
	snapshot := cloneMessages(originalMessages)

	if !compactSession(s) {
		t.Fatal("first compactSession returned false")
	}
	assertCompactValid(t, s.Messages)
	if !reflect.DeepEqual(originalMessages, snapshot) {
		t.Fatal("compaction mutated the caller's original messages in place")
	}
	if compactNoteCount(s.Messages) != 1 {
		t.Fatalf("notes = %d, want 1", compactNoteCount(s.Messages))
	}

	// Output messages and their parts must not alias the original slices.
	if len(originalMessages) > 0 && len(s.Messages) > 0 {
		if &s.Messages[0] == &originalMessages[0] {
			t.Fatal("output slice aliases the original message slice")
		}
		origGoal := originalMessages[0].Content[0].Text
		s.Messages[0].Content[0].Text = "MUTATED"
		if originalMessages[0].Content[0].Text != origGoal {
			t.Fatal("output content aliases original content")
		}
		s.Messages[0].Content[0].Text = origGoal
	}
	// Tool call argument bytes must be independent as well.
	var origArgs, outArgs []byte
	for _, m := range originalMessages {
		for _, tc := range m.ToolCalls {
			if tc.ID == "call-a" {
				origArgs = tc.Arguments
			}
		}
	}
	for _, m := range s.Messages {
		for _, tc := range m.ToolCalls {
			if tc.ID == "call-a" {
				outArgs = tc.Arguments
			}
		}
	}
	if origArgs == nil || outArgs == nil {
		t.Fatalf("call-a arguments missing: orig=%v out=%v", origArgs, outArgs)
	}
	if len(outArgs) > 0 {
		outBytes := append([]byte(nil), outArgs...)
		outArgs[0] = 'X'
		if !reflect.DeepEqual(origArgs, []byte(`{"command":"a"}`)) {
			t.Fatal("output tool arguments alias original arguments")
		}
		copy(outArgs, outBytes)
	}

	// Further compaction must stay valid, keep a single note and the anchor,
	// and either do nothing or reduce size. It must terminate.
	lastTotal := messagesChars(s.Messages)
	terminated := false
	for i := 0; i < 10; i++ {
		prev := cloneMessages(s.Messages)
		prevTotal := messagesChars(prev)
		changed := compactSession(s)
		assertCompactValid(t, s.Messages)
		if got := compactNoteCount(s.Messages); got != 1 {
			t.Fatalf("iteration %d: notes = %d, want 1", i, got)
		}
		if text := llm.Text(s.Messages[0].Content); text != goal {
			t.Fatalf("iteration %d: anchor goal = %q, want %q", i, text, goal)
		}
		if changed {
			now := messagesChars(s.Messages)
			if now >= prevTotal {
				t.Fatalf("iteration %d: changed but did not shrink: before=%d after=%d", i, prevTotal, now)
			}
			lastTotal = now
			continue
		}
		if !reflect.DeepEqual(s.Messages, prev) {
			t.Fatalf("iteration %d: returned false after mutating messages", i)
		}
		terminated = true
		break
	}
	if !terminated {
		t.Fatal("repeated compactSession did not converge to a no-op")
	}
	if messagesChars(s.Messages) > lastTotal {
		t.Fatalf("size grew after convergence: %d > %d", messagesChars(s.Messages), lastTotal)
	}
}

func compactTestUser(text string) llm.Message {
	return llm.Message{Role: "user", Content: []llm.Part{llm.TextPart(text)}}
}

func compactTestAssistant(text string, calls ...llm.ToolCall) llm.Message {
	m := llm.Message{Role: "assistant", ToolCalls: calls}
	if text != "" {
		m.Content = []llm.Part{llm.TextPart(text)}
	}
	return m
}

func compactTestToolResult(id, name, text string) llm.Message {
	return llm.Message{
		Role: "tool", ToolCallID: id, ToolName: name,
		Content: []llm.Part{llm.TextPart(text)},
	}
}

func compactTestCall(id, name, args string) llm.ToolCall {
	return llm.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(args)}
}

func compactNoteCount(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		if isCompactNote(m) {
			n++
		}
	}
	return n
}

func compactAllText(msgs []llm.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(llm.Text(m.Content))
		b.WriteByte('\n')
	}
	return b.String()
}

func compactHasUserText(msgs []llm.Message, want string) bool {
	for _, m := range msgs {
		if m.Role == "user" && llm.Text(m.Content) == want {
			return true
		}
	}
	return false
}

func compactHasAssistantText(msgs []llm.Message, want string) bool {
	for _, m := range msgs {
		if m.Role == "assistant" && llm.Text(m.Content) == want {
			return true
		}
	}
	return false
}

func compactHasCall(msgs []llm.Message, id, name string) bool {
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if tc.ID == id && tc.Name == name {
				return true
			}
		}
	}
	return false
}

func compactHasToolResult(msgs []llm.Message, id, name, text string) bool {
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == id && m.ToolName == name && llm.Text(m.Content) == text {
			return true
		}
	}
	return false
}

func compactHasID(msgs []llm.Message, id string) bool {
	for _, m := range msgs {
		if m.ToolCallID == id {
			return true
		}
		for _, tc := range m.ToolCalls {
			if tc.ID == id {
				return true
			}
		}
	}
	return false
}

func hasImagePart(m llm.Message, data string) bool {
	for _, p := range m.Content {
		if p.Type == "image" && p.Data == data {
			return true
		}
	}
	return false
}

func compactHasImage(msgs []llm.Message, data string) bool {
	for _, m := range msgs {
		if hasImagePart(m, data) {
			return true
		}
	}
	return false
}

// assertCompactValid checks the invariants both wire adapters need: the
// conversation starts with a user message, every assistant tool call is
// immediately followed by a matching tool result before any other role, and no
// tool result is orphaned or duplicated.
func assertCompactValid(t *testing.T, msgs []llm.Message) {
	t.Helper()
	if len(msgs) == 0 {
		t.Fatal("compacted conversation is empty")
	}
	if msgs[0].Role != "user" {
		t.Fatalf("conversation starts with role %q, want user", msgs[0].Role)
	}
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		switch m.Role {
		case "user":
			// Handled by the loop.
		case "assistant":
			if len(m.ToolCalls) == 0 {
				continue
			}
			pending := make(map[string]bool, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				if tc.ID == "" {
					t.Fatalf("assistant at %d has a tool call without an id", i)
				}
				if pending[tc.ID] {
					t.Fatalf("assistant at %d has duplicate tool call id %q", i, tc.ID)
				}
				pending[tc.ID] = true
			}
			j := i + 1
			for ; j < len(msgs) && msgs[j].Role == "tool"; j++ {
				tm := msgs[j]
				if tm.ToolCallID == "" {
					t.Fatalf("tool result at %d has no tool_call_id", j)
				}
				if !pending[tm.ToolCallID] {
					t.Fatalf("orphan or duplicate tool result %q at %d", tm.ToolCallID, j)
				}
				if tm.ToolName == "" {
					t.Fatalf("tool result at %d has no tool name", j)
				}
				if len(tm.Content) == 0 {
					t.Fatalf("tool result at %d has empty content", j)
				}
				delete(pending, tm.ToolCallID)
			}
			if len(pending) != 0 {
				t.Fatalf("assistant at %d has dangling tool calls: %v", i, pending)
			}
			i = j - 1
		case "tool":
			t.Fatalf("orphan tool message at %d (id %q)", i, m.ToolCallID)
		default:
			t.Fatalf("message %d has unsupported role %q", i, m.Role)
		}
	}
}
