package agent

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

// llmConfigFromEnv reads the model provider settings passed to the sandbox.
// LLM_PROVIDER is "openai" (any OpenAI Chat Completions compatible endpoint)
// or "anthropic" (any Anthropic Messages compatible endpoint).
func llmConfigFromEnv() (llm.Config, error) {
	cfg := llm.Config{
		Provider: strings.TrimSpace(os.Getenv("LLM_PROVIDER")),
		BaseURL:  strings.TrimSpace(os.Getenv("LLM_BASE_URL")),
		APIKey:   strings.TrimSpace(os.Getenv("LLM_API_KEY")),
		Model:    strings.TrimSpace(os.Getenv("LLM_MODEL")),
	}
	switch {
	case cfg.Provider == "":
		return cfg, fmt.Errorf("LLM_PROVIDER is required: openai or anthropic")
	case cfg.BaseURL == "":
		return cfg, fmt.Errorf("LLM_BASE_URL is required")
	case cfg.Model == "":
		return cfg, fmt.Errorf("LLM_MODEL is required")
	}
	if v := strings.TrimSpace(os.Getenv("LLM_MAX_TOKENS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return cfg, fmt.Errorf("LLM_MAX_TOKENS must be a positive integer, got %q", v)
		}
		cfg.MaxTokens = n
	}
	return cfg, nil
}
