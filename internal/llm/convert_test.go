package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNormalizeToolArgs(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "nil", raw: "", want: `{}`},
		{name: "whitespace", raw: " \n\t ", want: `{}`},
		{name: "empty object", raw: `{}`, want: `{}`},
		{name: "object", raw: `{"cmd":"ls"}`, want: `{"cmd":"ls"}`},
		{name: "object with spaces", raw: ` {"a": 1} `, want: `{"a": 1}`},
		{name: "nested object", raw: `{"a":{"b":[1,2]}}`, want: `{"a":{"b":[1,2]}}`},
		{name: "malformed", raw: `{bad`, want: `{"__invalid_json__":"{bad"}`},
		{name: "array", raw: `[1,2]`, want: `{"__invalid_json__":"[1,2]"}`},
		{name: "null", raw: `null`, want: `{"__invalid_json__":"null"}`},
		{name: "string", raw: `"hi"`, want: `{"__invalid_json__":"\"hi\""}`},
		{name: "number", raw: `42`, want: `{"__invalid_json__":"42"}`},
		{name: "bool", raw: `true`, want: `{"__invalid_json__":"true"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeToolArgs(json.RawMessage(tc.raw))
			if !json.Valid(got) {
				t.Fatalf("normalized arguments are not valid JSON: %s", got)
			}
			if string(got) != tc.want {
				t.Fatalf("normalizeToolArgs(%q) = %s, want %s", tc.raw, got, tc.want)
			}
			var obj map[string]any
			if err := json.Unmarshal(got, &obj); err != nil || obj == nil {
				t.Fatalf("normalized arguments are not a JSON object: %s (%v)", got, err)
			}
		})
	}
}

func TestNormalizeToolArgsPreservesRawText(t *testing.T) {
	raw := "{ this is not json: \"quoted\" }"
	got := normalizeToolArgs(json.RawMessage(raw))
	var obj map[string]string
	if err := json.Unmarshal(got, &obj); err != nil {
		t.Fatalf("unmarshaling %s: %v", got, err)
	}
	if len(obj) != 1 || obj[invalidToolArgsKey] != raw {
		t.Fatalf("wrapped text = %q, want the original raw text %q", obj[invalidToolArgsKey], raw)
	}
}

func TestObjectArgs(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "nil", raw: "", want: `{}`},
		{name: "whitespace", raw: "  ", want: `{}`},
		{name: "object", raw: `{"a":1}`, want: `{"a":1}`},
		{name: "object with spaces", raw: ` {"a": 1} `, want: `{"a": 1}`},
		{name: "array", raw: `[1,2]`, want: `{}`},
		{name: "string", raw: `"hi"`, want: `{}`},
		{name: "number", raw: `3`, want: `{}`},
		{name: "null", raw: `null`, want: `{}`},
		{name: "malformed", raw: `{bad`, want: `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := objectArgs(json.RawMessage(tc.raw))
			if string(got) != tc.want {
				t.Fatalf("objectArgs(%q) = %s, want %s", tc.raw, got, tc.want)
			}
		})
	}
}

func TestAssignCallIDs(t *testing.T) {
	t.Run("generates deterministic unique ids", func(t *testing.T) {
		calls := []ToolCall{{Name: "bash"}, {Name: "read"}, {Name: "write"}}
		first := assignCallIDs(calls)
		second := assignCallIDs(calls)
		seen := map[string]bool{}
		for i := range first {
			if first[i].ID == "" {
				t.Fatalf("call %d has an empty id", i)
			}
			if strings.Contains(first[i].ID, " ") {
				t.Fatalf("call %d has a whitespace id %q", i, first[i].ID)
			}
			if seen[first[i].ID] {
				t.Fatalf("duplicate generated id %q", first[i].ID)
			}
			seen[first[i].ID] = true
			if first[i].ID != second[i].ID {
				t.Fatalf("call %d id is not deterministic: %q vs %q", i, first[i].ID, second[i].ID)
			}
		}
		if calls[0].ID != "" {
			t.Fatal("assignCallIDs mutated its input")
		}
	})

	t.Run("keeps provider ids and avoids collisions", func(t *testing.T) {
		calls := []ToolCall{
			{Name: "missing"},
			{ID: "call_0", Name: "given"},
			{ID: "server-id", Name: "given2"},
		}
		got := assignCallIDs(calls)
		if got[0].ID == "" {
			t.Fatal("missing id was not filled in")
		}
		if got[0].ID == "call_0" {
			t.Fatal("generated id collided with a provider-supplied id")
		}
		if got[1].ID != "call_0" || got[2].ID != "server-id" {
			t.Fatalf("provider ids changed: %q, %q", got[1].ID, got[2].ID)
		}
	})

	t.Run("empty slice", func(t *testing.T) {
		if got := assignCallIDs(nil); got != nil {
			t.Fatalf("assignCallIDs(nil) = %v, want nil", got)
		}
	})
}
