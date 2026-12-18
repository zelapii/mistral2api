package test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	. "mistral2api/internal/gateway"
)

func hasFeature(features []string, want string) bool {
	for _, f := range features {
		if f == want {
			return true
		}
	}
	return false
}

func TestReasoningEffortEnablesThink(t *testing.T) {
	up := &fakeUpstream{events: []Event{
		{Kind: "reasoning", Text: "hmm "},
		{Kind: "reasoning", Text: "done"},
		{Kind: "delta", Text: "Jawaban"},
	}}
	_, ts, _ := newTestServer(t, up, 1)
	resp := postChat(t, ts, "testkey", `{"model":"mistral-small-latest","reasoning_effort":"high","messages":[{"role":"user","content":"2+2?"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	if !hasFeature(up.last.Features, "beta-reasoning") {
		t.Fatalf("beta-reasoning not enabled: %#v", up.last.Features)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	msg := out.Choices[0].Message
	if msg.Content != "Jawaban" || msg.ReasoningContent != "hmm done" {
		t.Fatalf("message = %#v", msg)
	}
}

func TestReasoningFastByDefault(t *testing.T) {
	up := &fakeUpstream{events: []Event{{Kind: "delta", Text: "ok"}}}
	_, ts, _ := newTestServer(t, up, 1)
	resp := postChat(t, ts, "testkey", `{"model":"mistral-small-latest","messages":[{"role":"user","content":"hi"}]}`)
	resp.Body.Close()
	if hasFeature(up.last.Features, "beta-reasoning") {
		t.Fatal("reasoning must be off without a think request")
	}
}

func TestReasoningThinkingField(t *testing.T) {
	up := &fakeUpstream{events: []Event{{Kind: "delta", Text: "ok"}}}
	_, ts, _ := newTestServer(t, up, 1)
	resp := postChat(t, ts, "testkey", `{"model":"mistral-small-latest","thinking":true,"messages":[{"role":"user","content":"hi"}]}`)
	resp.Body.Close()
	if !hasFeature(up.last.Features, "beta-reasoning") {
		t.Fatalf("thinking:true should enable beta-reasoning: %#v", up.last.Features)
	}
}

func TestReasoningStreamChunks(t *testing.T) {
	up := &fakeUpstream{events: []Event{
		{Kind: "reasoning", Text: "think"},
		{Kind: "delta", Text: "answer"},
	}}
	_, ts, _ := newTestServer(t, up, 1)
	resp := postChat(t, ts, "testkey", `{"stream":true,"reasoning_effort":"medium","model":"mistral-small-latest","messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	text := string(body)
	if !strings.Contains(text, `"reasoning_content":"think"`) {
		t.Fatalf("reasoning chunk missing:\n%s", text)
	}
	if !strings.Contains(text, `"content":"answer"`) {
		t.Fatalf("content chunk missing:\n%s", text)
	}
}
