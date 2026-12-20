package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestNewProviderAliasesAndNames(t *testing.T) {
	cases := []struct {
		provider string
		model    string
		want     string
	}{
		{provider: "openai", model: "gpt-x", want: "openai:gpt-x"},
		{provider: "openai-compatible", model: "gpt-x", want: "openai:gpt-x"},
		{provider: "chat-completions", model: "gpt-x", want: "openai:gpt-x"},
		{provider: " OpenAI ", model: "gpt-x", want: "openai:gpt-x"},
		{provider: "anthropic", model: "claude-x", want: "anthropic:claude-x"},
		{provider: "anthropic-compatible", model: "claude-x", want: "anthropic:claude-x"},
		{provider: "messages", model: "claude-x", want: "anthropic:claude-x"},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			p, err := New(Config{Provider: tc.provider, BaseURL: "https://example.com/v1", Model: tc.model})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := p.Name(); got != tc.want {
				t.Fatalf("Name() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNewProviderValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{name: "missing model", cfg: Config{Provider: "openai", BaseURL: "https://example.com"}, want: "model is required"},
		{name: "missing base URL", cfg: Config{Provider: "openai", Model: "m"}, want: "base URL is required"},
		{name: "missing provider", cfg: Config{BaseURL: "https://example.com", Model: "m"}, want: "provider is required"},
		{name: "unknown provider", cfg: Config{Provider: "gemini", BaseURL: "https://example.com", Model: "m"}, want: "unknown provider"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestProvidersRespectCanceledContext(t *testing.T) {
	for _, cfg := range []Config{
		{Provider: "openai", BaseURL: "http://example.invalid/v1", Model: "m"},
		{Provider: "anthropic", BaseURL: "http://example.invalid", Model: "m"},
	} {
		t.Run(cfg.Provider, func(t *testing.T) {
			p, err := New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_, err = p.Complete(ctx, Request{Messages: []Message{{Role: "user", Content: []Part{TextPart("hi")}}}})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
		})
	}
}
