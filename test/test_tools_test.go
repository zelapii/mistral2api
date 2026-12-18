package test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	. "mistral2api/internal/gateway"
)

func TestToolInstructions(t *testing.T) {
	tools := []ToolDef{{Type: "function", Function: struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	}{Name: "get_weather", Description: "Weather lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	instr := ToolInstructions(tools, json.RawMessage(`"required"`))
	for _, want := range []string{"[Function call formatting]", "get_weather", "Weather lookup", `{"type":"object"}`, "must call at least one"} {
		if !strings.Contains(instr, want) {
			t.Fatalf("instructions missing %q:\n%s", want, instr)
		}
	}
	if ToolInstructions(tools, json.RawMessage(`"none"`)) != "" {
		t.Fatal("tool_choice none must disable instructions")
	}
	if ToolInstructions(nil, nil) != "" {
		t.Fatal("no tools must produce no instructions")
	}
}

func TestParseToolCalls(t *testing.T) {
	text := `Saya cek dulu. <tool_call>{"name":"get_weather","arguments":{"city":"Jakarta"}}</tool_call> lalu <tool_call>{"name":"get_time","arguments":{}}</tool_call> selesai.`
	calls, rest := ParseToolCalls(text)
	if len(calls) != 2 {
		t.Fatalf("calls = %d (%#v)", len(calls), calls)
	}
	if calls[0].Function.Name != "get_weather" || !strings.Contains(calls[0].Function.Arguments, "Jakarta") {
		t.Fatalf("call 0 = %#v", calls[0])
	}
	if calls[0].ID == "" || calls[0].Type != "function" || calls[0].ID == calls[1].ID {
		t.Fatalf("bad ids: %#v", calls)
	}
	if rest != "Saya cek dulu.  lalu  selesai." {
		t.Fatalf("rest = %q", rest)
	}

	if calls, rest := ParseToolCalls(`nothing here`); len(calls) != 0 || rest != "nothing here" {
		t.Fatalf("plain text: %#v %q", calls, rest)
	}
	if calls, rest := ParseToolCalls(`<tool_call>not json</tool_call>`); len(calls) != 0 || rest != `<tool_call>not json</tool_call>` {
		t.Fatalf("malformed block must be preserved: %#v %q", calls, rest)
	}
	fenced := "```json\n{\"name\":\"f\",\"arguments\":\"{\\\"a\\\":1}\"}\n```"
	if calls, _ := ParseToolCalls(fenced); len(calls) != 1 || calls[0].Function.Arguments != `{"a":1}` {
		t.Fatalf("fenced fallback = %#v", calls)
	}
}

func TestToolStreamParser(t *testing.T) {
	p := NewToolStreamParser()
	var text strings.Builder
	var calls []ToolCall
	for _, d := range []string{"Halo ", "<tool_", "call>{\"name\":\"f\",", "\"arguments\":{\"a\":1}}", "</tool_call>", " dunia"} {
		txt, cs := p.Feed(d)
		text.WriteString(txt)
		calls = append(calls, cs...)
	}
	txt, cs := p.Flush()
	text.WriteString(txt)
	calls = append(calls, cs...)
	if text.String() != "Halo  dunia" {
		t.Fatalf("text = %q", text.String())
	}
	if len(calls) != 1 || calls[0].Function.Name != "f" || calls[0].Function.Arguments != `{"a":1}` {
		t.Fatalf("calls = %#v", calls)
	}

	p2 := NewToolStreamParser()
	if txt, _ := p2.Feed("<tool_call>{\"name\":\"x\""); txt != "" {
		t.Fatalf("partial call must be held, got %q", txt)
	}
	if txt, cs := p2.Flush(); len(cs) != 0 || !strings.Contains(txt, "<tool_call>") {
		t.Fatalf("flush should return the raw partial block, got %q %#v", txt, cs)
	}
}

func TestChatToolCallsNonStream(t *testing.T) {
	up := &fakeUpstream{events: []Event{{Kind: "delta", Text: `Saya cek. <tool_call>{"name":"get_weather","arguments":{"city":"Jakarta"}}</tool_call>`}}}
	_, ts, _ := newTestServer(t, up, 1)
	resp := postChat(t, ts, "testkey", `{"model":"mistral-small-latest","tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"cuaca jakarta?"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	var out struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   any `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	ch := out.Choices[0]
	if ch.FinishReason != "tool_calls" || len(ch.Message.ToolCalls) != 1 {
		t.Fatalf("choice = %#v", ch)
	}
	if ch.Message.ToolCalls[0].Function.Name != "get_weather" || !strings.Contains(ch.Message.ToolCalls[0].Function.Arguments, "Jakarta") {
		t.Fatalf("tool call = %#v", ch.Message.ToolCalls[0])
	}
	if ch.Message.Content != "Saya cek." {
		t.Fatalf("content should keep the text outside the tool call, got %#v", ch.Message.Content)
	}
	if !strings.Contains(up.last.Prompt, "[Function call formatting]") || !strings.Contains(up.last.Prompt, "get_weather") {
		t.Fatalf("tool instructions missing from the prompt: %q", up.last.Prompt)
	}
}

func TestChatToolCallsStream(t *testing.T) {
	up := &fakeUpstream{events: []Event{
		{Kind: "delta", Text: `Saya cek dulu. <tool_call>{"name":"get_weather","arguments":{"city":`},
		{Kind: "delta", Text: `"Jakarta"}}</tool_call>`},
	}}
	_, ts, _ := newTestServer(t, up, 1)
	resp := postChat(t, ts, "testkey", `{"stream":true,"model":"mistral-small-latest","tools":[{"type":"function","function":{"name":"get_weather"}}],"messages":[{"role":"user","content":"cuaca?"}]}`)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	text := string(body)
	if !strings.Contains(text, `"tool_calls"`) || !strings.Contains(text, `"name":"get_weather"`) {
		t.Fatalf("stream missing tool call:\n%s", text)
	}
	if !strings.Contains(text, `"finish_reason":"tool_calls"`) {
		t.Fatalf("stream finish reason:\n%s", text)
	}
	if !strings.Contains(text, `"content":"Saya cek dulu. "`) {
		t.Fatalf("visible text missing:\n%s", text)
	}
}

func TestChatMessageTextToolHistory(t *testing.T) {
	msg := ChatMessage{Role: "tool", Name: "get_weather", Content: json.RawMessage(`"25C"`)}
	if got := ChatMessageText(msg); got != "[Tool result: get_weather]\n25C" {
		t.Fatalf("tool text = %q", got)
	}
	asst := ChatMessage{Role: "assistant", ToolCalls: json.RawMessage(`[{"function":{"name":"f","arguments":"{}"}}]`)}
	if got := ChatMessageText(asst); got != "[Called tool f({})]" {
		t.Fatalf("assistant text = %q", got)
	}
}
