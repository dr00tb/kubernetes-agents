package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

const invalidToolArgsKey = "__invalid_json__"

// normalizeToolArgs turns raw tool arguments into a JSON object. Valid objects
// pass through; empty arguments become {}; malformed or non-object values are
// preserved as a string under "__invalid_json__" so the result is always a
// valid JSON object.
func normalizeToolArgs(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err == nil && obj != nil {
		return json.RawMessage(trimmed)
	}
	wrapped, _ := json.Marshal(map[string]string{invalidToolArgsKey: string(raw)})
	return json.RawMessage(wrapped)
}

// objectArgs returns raw when it is a JSON object, and {} otherwise. It is
// used where the wire schema requires an object and has no place for the raw
// text (Anthropic tool input and tool schemas).
func objectArgs(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err == nil && obj != nil {
		return json.RawMessage(trimmed)
	}
	return json.RawMessage(`{}`)
}

// imageSupported reports whether a neutral image part can be sent on the wire.
// Both protocols accept only non-empty base64 data with a common image type;
// unsupported images become text placeholders rather than poisoning the
// conversation.
func imageSupported(p Part) bool {
	if p.Data == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(p.MediaType)) {
	case "image/jpeg", "image/jpg", "image/png", "image/gif", "image/webp":
		return true
	}
	return false
}

func imagePlaceholder(p Part) string {
	mt := strings.TrimSpace(p.MediaType)
	if mt == "" {
		mt = "unknown"
	}
	return fmt.Sprintf("[image omitted: unsupported image type %q or empty image data]", mt)
}

// assignCallIDs gives every tool call a non-empty ID. Provider IDs are kept
// as-is; missing IDs become deterministic call_<index> values that do not
// collide with an ID the provider did supply.
func assignCallIDs(calls []ToolCall) []ToolCall {
	if len(calls) == 0 {
		return calls
	}
	out := make([]ToolCall, len(calls))
	copy(out, calls)
	used := make(map[string]bool, len(out))
	for _, c := range out {
		if strings.TrimSpace(c.ID) != "" {
			used[c.ID] = true
		}
	}
	for i := range out {
		if strings.TrimSpace(out[i].ID) != "" {
			continue
		}
		base := fmt.Sprintf("call_%d", i)
		id := base
		for n := 2; used[id]; n++ {
			id = fmt.Sprintf("%s_%d", base, n)
		}
		out[i].ID = id
		used[id] = true
	}
	return out
}

// endpointURL trims trailing slashes from base's path and passes the path to
// adjust. Query parameters and fragments, if any, are preserved.
func endpointURL(base string, adjust func(path string) string) string {
	base = strings.TrimSpace(base)
	if u, err := url.Parse(base); err == nil {
		u.Path = adjust(strings.TrimRight(u.Path, "/"))
		u.RawPath = ""
		return u.String()
	}
	return adjust(strings.TrimRight(base, "/"))
}

// openAIEndpoint returns the Chat Completions URL for a configured base.
func openAIEndpoint(base string) string {
	return endpointURL(base, func(path string) string {
		if strings.HasSuffix(path, "/chat/completions") {
			return path
		}
		return path + "/chat/completions"
	})
}

// anthropicEndpoint returns the Messages URL for a configured base.
func anthropicEndpoint(base string) string {
	return endpointURL(base, func(path string) string {
		switch {
		case strings.HasSuffix(path, "/messages"):
			return path
		case strings.HasSuffix(path, "/v1"):
			return path + "/messages"
		default:
			return path + "/v1/messages"
		}
	})
}
