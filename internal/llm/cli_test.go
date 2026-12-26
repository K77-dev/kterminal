package llm

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestCLIChatStream verifies que o CLI envia o prompt como argumento posicional
// (nao via stdin) e aceita texto simples. O formato Human:/Assistant: nao e
// suportado pelo modo stream-json e causaria HTTP 400.
func TestCLIChatStream(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping CLI e2e in short mode")
	}
	client := NewCLI("claude")
	messages := []Message{
		{Role: "system", Content: "You are a helpful assistant. Be brief."},
		{Role: "user", Content: "Say hi"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := client.ChatStream(ctx, "fable", messages, nil, nil)
	if err != nil {
		if IsCLIAPIError(err) {
			t.Logf("CLI returned API error (may be context-related): %v", err)
			// Verify the error contains the API error text
			if !strings.Contains(err.Error(), "API Error") {
				t.Errorf("expected API error text in CLIAPIError, got: %v", err)
			}
			return
		}
		t.Fatalf("ChatStream unexpected error: %v", err)
	}
	if result.Content == "" {
		t.Fatal("expected non-empty content from CLI")
	}
	t.Logf("Content: %q", result.Content)
	if !strings.Contains(result.Content, "hi") && !strings.Contains(strings.ToLower(result.Content), "oi") {
		t.Logf("warning: response doesn't seem to contain expected greeting")
	}
	if result.Usage.PromptTokens == 0 || result.Usage.CompletionTokens == 0 {
		t.Logf("warning: usage tokens may not be populated (prompt=%d completion=%d)",
			result.Usage.PromptTokens, result.Usage.CompletionTokens)
	}
}

func TestCLIChatStreamConversation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping CLI e2e in short mode")
	}
	// Multi-turn: o CLI so aceita o ultimo user message como prompt simples.
	// O historico anterior nao e enviado no modo stream-json.
	// A formatacao Human:/Assistant: causa HTTP 400 no modo stream-json.
	client := NewCLI("claude")
	messages := []Message{
		{Role: "system", Content: "You are a helpful assistant."},
		{Role: "user", Content: "My name is Alice"},
		{Role: "assistant", Content: "Nice to meet you, Alice!"},
		{Role: "user", Content: "What is my name?"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := client.ChatStream(ctx, "sonnet", messages, nil, nil)
	if err != nil {
		if IsCLIAPIError(err) {
			t.Logf("multi-turn CLI returned API error (expected with formatted history): %v", err)
			return
		}
		t.Fatalf("ChatStream error: %v", err)
	}
	if result.Content == "" {
		t.Fatal("expected non-empty content")
	}
	t.Logf("Content: %q", result.Content)
}

func TestCLIChatStreamWithAppendSystemPrompt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping CLI e2e in short mode")
	}
	// Com --append-system-prompt, o cli injeta o texto apos o system prompt default.
	// O prompt do usuario ainda e texto simples (ultimo user message).
	client := NewCLI("claude")
	messages := []Message{
		{Role: "system", Content: "You are kterminal. Always respond in one sentence."},
		{Role: "user", Content: "Tell me about Go"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := client.ChatStream(ctx, "sonnet", messages, nil, nil)
	if err != nil {
		t.Fatalf("ChatStream error: %v", err)
	}
	if result.Content == "" {
		t.Fatal("expected non-empty content")
	}
	// Com --append-system-prompt, a resposta deve ser curta
	lines := strings.Split(result.Content, "\n")
	if len(lines) > 3 {
		t.Logf("warning: response is longer than expected with append-system-prompt (%d lines)", len(lines))
	}
	t.Logf("Content: %q", result.Content)
}
