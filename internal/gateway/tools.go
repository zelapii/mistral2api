package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	toolOpenMarker  = "<tool_call>"
	toolCloseMarker = "</tool_call>"
)

type toolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type ToolDef struct {
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
}

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func newToolCall(name, arguments string) ToolCall {
	var tc ToolCall
	tc.ID = "call_" + randHex(8)
	tc.Type = "function"
	tc.Function.Name = name
	tc.Function.Arguments = arguments
	return tc
}

// toolChoiceMode returns "auto", "none", "required" or "specific" (plus the
// function name for "specific").
func toolChoiceMode(choice json.RawMessage) (mode, name string) {
	if len(choice) == 0 {
		return "auto", ""
	}
	var s string
	if json.Unmarshal(choice, &s) == nil {
		switch s {
		case "none", "required", "auto":
			return s, ""
		}
		return "auto", ""
	}
	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(choice, &obj) == nil && obj.Type == "function" {
		return "specific", obj.Function.Name
	}
	return "auto", ""
}

// ToolInstructions is the prompt block that teaches the model the tool
// protocol (the web app has no way to receive client-side tool definitions).
func ToolInstructions(tools []ToolDef, choice json.RawMessage) string {
	if len(tools) == 0 {
		return ""
	}
	mode, name := toolChoiceMode(choice)
	if mode == "none" {
		return ""
	}
	var b strings.Builder
	b.WriteString("[Function call formatting]\n")
	b.WriteString("The API client provides the functions below. You do not run them yourself; you only write a call request, the client executes it and returns the result in the next message.\n")
	b.WriteString("When the request needs one of these functions, reply with a block exactly like:\n")
	b.WriteString(toolOpenMarker + `{"name": "<function name>", "arguments": {<arguments as JSON>}}` + toolCloseMarker + "\n")
	b.WriteString("This is a text format the client parses - the functions do not need to appear in your own toolset.\n")
	b.WriteString("Example:\nuser: What is the weather in Paris?\nassistant: " + toolOpenMarker + `{"name": "get_weather", "arguments": {"city": "Paris"}}` + toolCloseMarker + "\n")
	b.WriteString("You may output several blocks. Put any normal answer text outside the blocks.\n")
	b.WriteString("Available functions:\n")
	for _, tl := range tools {
		fmt.Fprintf(&b, "- %s", tl.Function.Name)
		if tl.Function.Description != "" {
			fmt.Fprintf(&b, ": %s", tl.Function.Description)
		}
		b.WriteString("\n")
		if len(tl.Function.Parameters) > 0 {
			fmt.Fprintf(&b, "  parameters: %s\n", tl.Function.Parameters)
		}
	}
	b.WriteString("Rules: use only the functions above, arguments must be valid JSON matching the schema, never invent tool results, and wait for the tool result before continuing.\n")
	switch mode {
	case "required":
		b.WriteString("You must call at least one function.\n")
	case "specific":
		fmt.Fprintf(&b, "You must call the function %q.\n", name)
	}
	return b.String()
}

func parseToolCallJSON(raw string) (ToolCall, bool) {
	var obj map[string]any
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return ToolCall{}, false
	}
	name, _ := obj["name"].(string)
	if fn, ok := obj["function"].(map[string]any); ok {
		if name == "" {
			name, _ = fn["name"].(string)
		}
		if _, ok := obj["arguments"]; !ok {
			obj = fn
		}
	}
	if name == "" {
		return ToolCall{}, false
	}
	args := "{}"
	if a, ok := obj["arguments"]; ok {
		switch v := a.(type) {
		case string:
			if v != "" {
				args = v
			}
		default:
			if b, err := json.Marshal(v); err == nil {
				args = string(b)
			}
		}
	}
	return newToolCall(name, args), true
}

// ParseToolCalls extracts tool call blocks from a complete reply and returns
// them plus the remaining visible text.
func ParseToolCalls(text string) ([]ToolCall, string) {
	var calls []ToolCall
	var rest strings.Builder
	for {
		i := strings.Index(text, toolOpenMarker)
		if i < 0 {
			rest.WriteString(text)
			break
		}
		j := strings.Index(text[i+len(toolOpenMarker):], toolCloseMarker)
		if j < 0 {
			rest.WriteString(text)
			break
		}
		end := i + len(toolOpenMarker) + j + len(toolCloseMarker)
		rest.WriteString(text[:i])
		if tc, ok := parseToolCallJSON(text[i+len(toolOpenMarker) : i+len(toolOpenMarker)+j]); ok {
			calls = append(calls, tc)
		} else {
			rest.WriteString(text[i:end])
		}
		text = text[end:]
	}
	remaining := strings.TrimSpace(rest.String())
	if len(calls) == 0 {
		if cs := parseFencedToolCalls(remaining); len(cs) > 0 {
			return cs, ""
		}
	}
	return calls, remaining
}

func parseFencedToolCalls(text string) []ToolCall {
	var calls []ToolCall
	for {
		i := strings.Index(text, "```")
		if i < 0 {
			return calls
		}
		j := strings.Index(text[i+3:], "```")
		if j < 0 {
			return calls
		}
		block := text[i+3 : i+3+j]
		block = strings.TrimPrefix(strings.TrimSpace(block), "json")
		if tc, ok := parseToolCallJSON(strings.TrimSpace(block)); ok {
			calls = append(calls, tc)
		}
		text = text[i+3+j+3:]
	}
}

// ToolStreamParser incrementally separates visible text from tool call blocks
// so streaming clients get text deltas and complete tool calls.
type ToolStreamParser struct {
	pending strings.Builder
	callBuf strings.Builder
	inCall  bool
}

func NewToolStreamParser() *ToolStreamParser { return &ToolStreamParser{} }

func (p *ToolStreamParser) Feed(delta string) (string, []ToolCall) {
	p.pending.WriteString(delta)
	var text strings.Builder
	var calls []ToolCall
	for {
		cur := p.pending.String()
		if !p.inCall {
			if i := strings.Index(cur, toolOpenMarker); i >= 0 {
				text.WriteString(cur[:i])
				rest := cur[i+len(toolOpenMarker):]
				p.pending.Reset()
				p.pending.WriteString(rest)
				p.callBuf.Reset()
				p.inCall = true
				continue
			}
			keep := markerPrefixLen(cur, toolOpenMarker)
			text.WriteString(cur[:len(cur)-keep])
			p.pending.Reset()
			p.pending.WriteString(cur[len(cur)-keep:])
			break
		}
		if i := strings.Index(cur, toolCloseMarker); i >= 0 {
			p.callBuf.WriteString(cur[:i])
			rest := cur[i+len(toolCloseMarker):]
			if tc, ok := parseToolCallJSON(p.callBuf.String()); ok {
				calls = append(calls, tc)
			} else {
				text.WriteString(toolOpenMarker)
				text.WriteString(p.callBuf.String())
				text.WriteString(toolCloseMarker)
			}
			p.callBuf.Reset()
			p.pending.Reset()
			p.pending.WriteString(rest)
			p.inCall = false
			continue
		}
		p.callBuf.WriteString(cur)
		p.pending.Reset()
		break
	}
	return text.String(), calls
}

// Flush emits anything still buffered (a partial call block is returned as
// plain text).
func (p *ToolStreamParser) Flush() (string, []ToolCall) {
	var text strings.Builder
	text.WriteString(p.pending.String())
	if p.inCall {
		text.WriteString(toolOpenMarker)
		text.WriteString(p.callBuf.String())
	}
	p.pending.Reset()
	p.callBuf.Reset()
	p.inCall = false
	out := text.String()
	calls := []ToolCall{}
	if cs, remaining := ParseToolCalls(out); len(cs) > 0 {
		return remaining, cs
	}
	return out, calls
}

// markerPrefixLen is the length of the longest suffix of s that is a prefix of
// marker (text that must be held back to avoid splitting a marker).
func markerPrefixLen(s, marker string) int {
	max := len(marker) - 1
	if len(s) < max {
		max = len(s)
	}
	for n := max; n > 0; n-- {
		if strings.HasSuffix(s, marker[:n]) {
			return n
		}
	}
	return 0
}
