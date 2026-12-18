package test

import (
	"encoding/json"
	. "mistral2api/internal/gateway"
	"testing"
)

func TestContentText(t *testing.T) {
	if got := ContentText(json.RawMessage(`"hello"`)); got != "hello" {
		t.Fatalf("string content = %q", got)
	}
	parts := json.RawMessage(`[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"x"}},{"type":"input_text","text":"b"}]`)
	if got := ContentText(parts); got != "a\n[image]\nb" {
		t.Fatalf("parts content = %q", got)
	}
}

func TestBuildPrompt(t *testing.T) {
	single := BuildPrompt([]PromptMessage{{Role: "user", Content: "ping"}})
	if single != "ping" {
		t.Fatalf("single user should pass through, got %q", single)
	}
	multi := BuildPrompt([]PromptMessage{
		{Role: "system", Content: "be nice"},
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "hello"},
		{Role: "user", Content: "again"},
	})
	want := "[System]\nbe nice\n\nUser: hi\n\nAssistant: hello\n\nUser: again"
	if multi != want {
		t.Fatalf("multi prompt = %q, want %q", multi, want)
	}
}

func TestResolveModel(t *testing.T) {
	if got := ResolveModel("gpt-4o"); got != "mistral-large-latest" {
		t.Fatalf("alias = %q", got)
	}
	if got := ResolveModel("Mistral-Small-Latest"); got != "mistral-small-latest" {
		t.Fatalf("passthrough = %q", got)
	}
	if got := ResolveModel(""); got != "mistral-large-latest" {
		t.Fatalf("default = %q", got)
	}
}

func TestEstimateTokens(t *testing.T) {
	if n := EstimateTokens("你好世界"); n != 4 {
		t.Fatalf("cjk tokens = %d", n)
	}
	if n := EstimateTokens("abcdefgh"); n != 2 {
		t.Fatalf("ascii tokens = %d", n)
	}
}
