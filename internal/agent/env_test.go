package agent

import (
	"strings"
	"testing"
)

func TestProviderKeyNotPassedToChildren(t *testing.T) {
	t.Setenv("LLM_API_KEY", "very-secret")
	ws := t.TempDir()
	for _, env := range [][]string{bashEnv(ws), (&Env{Workspace: ws}).mcpStdioEnv(nil)} {
		for _, kv := range env {
			if strings.HasPrefix(kv, "LLM_API_KEY=") {
				t.Fatalf("provider key leaked into child environment: %q", kv)
			}
		}
	}
	// An MCP server configured to receive the key explicitly still gets it.
	env := (&Env{Workspace: ws}).mcpStdioEnv(map[string]string{"LLM_API_KEY": "explicit"})
	found := false
	for _, kv := range env {
		if kv == "LLM_API_KEY=explicit" {
			found = true
		}
	}
	if !found {
		t.Fatal("configured MCP env was dropped")
	}
}
