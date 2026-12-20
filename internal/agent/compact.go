package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

// Compaction bounds and synthetic text. The note and omission marker double
// as markers so an earlier compaction can be replaced rather than duplicated.
const (
	// compactMinChars is the smallest conversation worth compacting; a shorter
	// conversation has no meaningful history to omit.
	compactMinChars = 512

	// compactToolKeepRunes is how much of an oversized tool result survives
	// the first truncation pass.
	compactToolKeepRunes = 1000

	// compactNote is a synthetic user message inserted after the first user
	// message to tell the model that older history was omitted.
	compactNote = "[Earlier messages were compacted/omitted to fit the context window.]"

	// compactToolOmitMarker is appended as its own text part when a tool
	// result is truncated.
	compactToolOmitMarker = "[tool output omitted to fit the context window]"
)

// compactToolFallbackRunes are progressively smaller limits used when even
// keeping compactToolKeepRunes per tool result is too large for the budget.
var compactToolFallbackRunes = []int{500, 250, 100, 0}

// contextOverflowPatterns are lower-case fragments found in provider errors
// that mean the request did not fit the model's context window. Generic
// "too long" or "length" errors are deliberately absent to avoid false
// positives such as an output-limit or validation error.
var contextOverflowPatterns = []string{
	// Context-window / context-length phrasing (OpenAI, DeepSeek, compatible).
	"context length",
	"context-length",
	"context_length",
	"context window",
	"context-window",
	"context_window",
	"context limit",
	"context-limit",
	"context_limit",
	"context size",
	"context_size",
	"context overflow",
	"context_overflow",
	"maximum context",
	"maximum_context",
	"max context",
	"max_context",
	"reduce the length of the messages",
	"reduce the length of your messages",
	"reduce your prompt",
	"longer than the context",
	"exceeds the context",
	"exceeds context",
	"exceed the context",
	"exceed context",

	// Prompt/input length phrasing (Anthropic Messages and compatible).
	"prompt is too long",
	"prompt too long",
	"prompt length exceeds",
	"prompt token count",
	"maximum prompt length",
	"input is too long",
	"input too long",
	"input length too long",
	"input length exceeds",
	"input token count",

	// Generic token/capacity phrasing.
	"too many tokens",
	"too many input tokens",
	"token limit",
	"token_limit",
	"request too large",
	"request is too large",
	"request_too_large",
	"request entity too large",
	"payload too large",
	"body too large",
	"body exceeds",
	"conversation too long",
}

// isContextOverflow reports whether err is a provider error saying the request
// exceeded the model's context window or token limit.
func isContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, pattern := range contextOverflowPatterns {
		if strings.Contains(msg, pattern) {
			return true
		}
	}
	return false
}

// compactUnit is one indivisible piece of history: a user message on its own,
// or an assistant message together with the tool results that answer its tool
// calls. Keeping or dropping whole units can never leave a dangling tool call
// or an orphaned tool result.
type compactUnit struct {
	msgs   []llm.Message
	isUser bool
	size   int
}

// compactBuild is the unit-grouped form of a conversation. notes counts
// synthetic compaction notes, dropped counts malformed messages removed, and
// repaired counts synthetic tool results added for calls missing one.
type compactBuild struct {
	units    []compactUnit
	notes    int
	dropped  int
	repaired int
}

// compactSession shortens s.Messages in place after a provider rejects the
// request for context length. It preserves the first user message (the goal),
// the most recent user turn and the newest work, replacing omitted history
// with one synthetic user note. It returns false when there is nothing useful
// to compact or when the result would not be shorter.
//
// The result is valid for both provider adapters: messages start with a user
// message, every assistant tool call is immediately followed by matching tool
// results, and no orphan tool messages remain. Tool call IDs and arguments are
// never rewritten. The caller is responsible for saving the session.
func compactSession(s *session) bool {
	if s == nil || len(s.Messages) <= 2 {
		return false
	}
	oldTotal := messagesChars(s.Messages)
	if oldTotal <= compactMinChars {
		return false
	}

	build := buildCompactUnits(s.Messages)
	anchorIdx, lastUserIdx := -1, -1
	for i := range build.units {
		if !build.units[i].isUser {
			continue
		}
		if anchorIdx < 0 {
			anchorIdx = i
		}
		lastUserIdx = i
	}
	if anchorIdx < 0 {
		// There is no user message to anchor the compacted conversation on.
		return false
	}

	// Units before the anchor are malformed history. Dropping them also makes
	// sure the compacted conversation starts with a user message.
	leadingDropped := anchorIdx > 0
	anchor := build.units[anchorIdx]

	// The last user message and everything after it belong to the current
	// turn and are kept. Units between the anchor and that user message are
	// the middle history, of which only the newest suffix is kept.
	var middle, current []compactUnit
	if lastUserIdx > anchorIdx {
		middle = build.units[anchorIdx+1 : lastUserIdx]
		current = build.units[lastUserIdx:]
	} else {
		// Single-turn conversation: everything after the anchor is current work.
		current = build.units[anchorIdx+1:]
	}

	// Aim for about half of the prior text, reserving room for the note that
	// announces the omission.
	targetContent := oldTotal/2 - utf8.RuneCountInString(compactNote)
	if targetContent < 0 {
		targetContent = 0
	}

	used := anchor.size + unitsChars(current)
	middleStart := len(middle)
	for i := len(middle) - 1; i >= 0; i-- {
		if used+middle[i].size > targetContent {
			break
		}
		used += middle[i].size
		middleStart = i
	}

	kept := make([]compactUnit, 0, 1+len(middle)-middleStart+len(current))
	kept = append(kept, anchor)
	kept = append(kept, middle[middleStart:]...)
	kept = append(kept, current...)

	contentSize := unitsChars(kept)
	truncated := false
	if contentSize > targetContent {
		truncated = truncateKeptUnits(kept, contentSize, targetContent)
	}

	omitted := leadingDropped || middleStart > 0 || build.dropped > 0
	includeNote := omitted || truncated || build.notes > 0

	out := make([]llm.Message, 0, len(s.Messages))
	out = append(out, cloneMessages(kept[0].msgs)...)
	if includeNote {
		out = append(out, llm.Message{
			Role:    "user",
			Content: []llm.Part{llm.TextPart(compactNote)},
		})
	}
	for i := 1; i < len(kept); i++ {
		out = append(out, cloneMessages(kept[i].msgs)...)
	}

	if reflect.DeepEqual(out, s.Messages) {
		return false
	}
	// Compaction must shorten the conversation unless it only repaired
	// genuinely broken history (a dangling tool call).
	if messagesChars(out) >= oldTotal && build.repaired == 0 {
		return false
	}
	s.Messages = out
	return true
}

// buildCompactUnits groups messages into atomic units. It never changes tool
// call IDs or existing tool results; it only drops malformed leftovers and
// adds error results for assistant tool calls that have none, so any unit
// taken from the result is wire-valid on its own.
func buildCompactUnits(messages []llm.Message) compactBuild {
	var build compactBuild
	for i := 0; i < len(messages); {
		m := messages[i]
		switch m.Role {
		case "user":
			i++
			if isCompactNote(m) {
				build.notes++
				continue
			}
			msgs := []llm.Message{cloneMessage(m)}
			build.units = append(build.units, compactUnit{
				msgs:   msgs,
				isUser: true,
				size:   messagesChars(msgs),
			})
		case "assistant":
			i++
			unitMsgs := []llm.Message{cloneMessage(m)}
			if len(m.ToolCalls) > 0 {
				matched := make([]bool, len(m.ToolCalls))
				for i < len(messages) && messages[i].Role == "tool" {
					tm := messages[i]
					i++
					callIdx := -1
					for ci, tc := range m.ToolCalls {
						if !matched[ci] && tc.ID != "" && tc.ID == tm.ToolCallID {
							callIdx = ci
							break
						}
					}
					if callIdx < 0 {
						// Orphan result, duplicate result or blank ID.
						build.dropped++
						continue
					}
					matched[callIdx] = true
					unitMsgs = append(unitMsgs, cloneMessage(tm))
				}
				for ci, tc := range m.ToolCalls {
					if matched[ci] {
						continue
					}
					build.repaired++
					unitMsgs = append(unitMsgs, llm.Message{
						Role:       "tool",
						ToolCallID: tc.ID,
						ToolName:   tc.Name,
						IsError:    true,
						Content:    []llm.Part{llm.TextPart("The turn was interrupted before this tool call returned a result.")},
					})
				}
			}
			build.units = append(build.units, compactUnit{
				msgs: unitMsgs,
				size: messagesChars(unitMsgs),
			})
		case "tool":
			// A tool result with no preceding assistant tool call is an orphan.
			build.dropped++
			i++
		default:
			// The session format only defines user, assistant and tool roles.
			build.dropped++
			i++
		}
	}
	return build
}

func isCompactNote(m llm.Message) bool {
	return m.Role == "user" && llm.Text(m.Content) == compactNote
}

// truncateKeptUnits shrinks tool results inside already-kept units until the
// content fits target, oldest first so the most recent work retains the most.
// If truncating to compactToolKeepRunes runes per result is still too large,
// progressively smaller fallback limits are used. It keeps tool call/result
// pairing intact and reports whether anything changed.
func truncateKeptUnits(kept []compactUnit, contentSize, target int) bool {
	truncated := false
	run := func(keep int) {
		for ui := range kept {
			if contentSize <= target {
				return
			}
			for mi := range kept[ui].msgs {
				if contentSize <= target {
					return
				}
				msg := kept[ui].msgs[mi]
				if msg.Role != "tool" {
					continue
				}
				shrunk, changed := shrinkToolResultMessage(msg, keep)
				if !changed {
					continue
				}
				delta := messageChars(shrunk) - messageChars(msg)
				if delta >= 0 {
					continue
				}
				kept[ui].msgs[mi] = shrunk
				kept[ui].size += delta
				contentSize += delta
				truncated = true
			}
		}
	}

	run(compactToolKeepRunes)
	for _, keep := range compactToolFallbackRunes {
		if contentSize <= target {
			break
		}
		run(keep)
	}
	return truncated
}

// shrinkToolResultMessage keeps the first keepRunes runes of a tool result's
// text and appends compactToolOmitMarker as a separate text part. Image parts
// are preserved, and an earlier omission marker is replaced rather than
// duplicated, so repeated compactions remain idempotent.
func shrinkToolResultMessage(m llm.Message, keepRunes int) (llm.Message, bool) {
	if m.Role != "tool" {
		return m, false
	}
	coreRunes := 0
	for _, p := range m.Content {
		if p.Type == "text" && p.Text != compactToolOmitMarker {
			coreRunes += utf8.RuneCountInString(p.Text)
		}
	}
	if coreRunes <= keepRunes {
		return m, false
	}

	parts := make([]llm.Part, 0, len(m.Content)+1)
	remaining := keepRunes
	for _, p := range m.Content {
		if p.Type != "text" {
			parts = append(parts, p)
			continue
		}
		if p.Text == compactToolOmitMarker || remaining <= 0 {
			continue
		}
		runes := []rune(p.Text)
		if len(runes) <= remaining {
			parts = append(parts, p)
			remaining -= len(runes)
			continue
		}
		truncatedPart := p
		truncatedPart.Text = string(runes[:remaining])
		parts = append(parts, truncatedPart)
		remaining = 0
	}
	parts = append(parts, llm.TextPart(compactToolOmitMarker))

	out := m
	out.Content = parts
	if messageChars(out) >= messageChars(m) {
		// A marker costs runes; do not grow a result just to mark it.
		return m, false
	}
	return out, true
}

// messageChars estimates how much context a message consumes: text runes,
// tool-call argument runes and image data bytes. Images are kept as-is, but
// counting them lets a conversation made large by images still be compacted.
func messageChars(m llm.Message) int {
	n := 0
	for _, p := range m.Content {
		if p.Type == "text" {
			n += utf8.RuneCountInString(p.Text)
		} else if p.Type == "image" {
			n += len(p.Data)
		}
	}
	for _, tc := range m.ToolCalls {
		n += utf8.RuneCount(tc.Arguments)
	}
	return n
}

func messagesChars(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		n += messageChars(m)
	}
	return n
}

func unitsChars(units []compactUnit) int {
	n := 0
	for i := range units {
		n += units[i].size
	}
	return n
}

// cloneMessage copies a message so compaction never mutates slices shared
// with the session snapshot or the caller.
func cloneMessage(m llm.Message) llm.Message {
	if m.Content != nil {
		content := make([]llm.Part, len(m.Content))
		copy(content, m.Content)
		m.Content = content
	}
	if m.ToolCalls != nil {
		calls := make([]llm.ToolCall, len(m.ToolCalls))
		copy(calls, m.ToolCalls)
		for i := range calls {
			if calls[i].Arguments != nil {
				args := make(json.RawMessage, len(calls[i].Arguments))
				copy(args, calls[i].Arguments)
				calls[i].Arguments = args
			}
		}
		m.ToolCalls = calls
	}
	return m
}

func cloneMessages(msgs []llm.Message) []llm.Message {
	if msgs == nil {
		return nil
	}
	out := make([]llm.Message, len(msgs))
	for i, m := range msgs {
		out[i] = cloneMessage(m)
	}
	return out
}
