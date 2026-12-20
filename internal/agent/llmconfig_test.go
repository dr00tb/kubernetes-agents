package agent

import "testing"

func TestLLMConfigFromEnv(t *testing.T) {
	t.Setenv("LLM_PROVIDER", "openai")
	t.Setenv("LLM_BASE_URL", "https://api.deepseek.com")
	t.Setenv("LLM_API_KEY", "key")
	t.Setenv("LLM_MODEL", "model")
	t.Setenv("LLM_MAX_TOKENS", "1234")
	cfg, err := llmConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "openai" || cfg.BaseURL != "https://api.deepseek.com" || cfg.APIKey != "key" || cfg.Model != "model" || cfg.MaxTokens != 1234 {
		t.Fatalf("cfg: %+v", cfg)
	}
	t.Setenv("LLM_MAX_TOKENS", "0")
	if _, err := llmConfigFromEnv(); err == nil {
		t.Fatal("zero max tokens accepted")
	}
	t.Setenv("LLM_MAX_TOKENS", "")
	t.Setenv("LLM_MODEL", "")
	if _, err := llmConfigFromEnv(); err == nil {
		t.Fatal("empty model accepted")
	}
}
