package mistral2api

import (
	"encoding/json"
	"strings"
)

type PromptMessage struct {
	Role    string
	Content string
}

func ContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []map[string]any
	if err := json.Unmarshal(raw, &parts); err != nil {
		return string(raw)
	}
	var out []string
	for _, p := range parts {
		switch p["type"] {
		case "text", "input_text":
			if t, ok := p["text"].(string); ok {
				out = append(out, t)
			}
		case "image_url", "input_image":
			out = append(out, "[image]")
		case "input_file", "file":
			out = append(out, "[file]")
		default:
			if t, ok := p["text"].(string); ok {
				out = append(out, t)
			}
		}
	}
	return strings.Join(out, "\n")
}

func BuildPrompt(msgs []PromptMessage) string {
	var nonEmpty []PromptMessage
	for _, m := range msgs {
		if strings.TrimSpace(m.Content) != "" {
			nonEmpty = append(nonEmpty, m)
		}
	}
	if len(nonEmpty) == 1 && nonEmpty[0].Role == "user" {
		return nonEmpty[0].Content
	}
	var parts []string
	for _, m := range nonEmpty {
		switch m.Role {
		case "system", "developer":
			parts = append(parts, "[System]\n"+m.Content)
		case "assistant":
			parts = append(parts, "Assistant: "+m.Content)
		case "tool":
			parts = append(parts, "[Tool result]\n"+m.Content)
		default:
			parts = append(parts, "User: "+m.Content)
		}
	}
	return strings.Join(parts, "\n\n")
}

var modelAliases = map[string]string{
	"gpt-4o":            "mistral-large-latest",
	"gpt-4o-mini":       "mistral-small-latest",
	"gpt-4.1":           "mistral-large-latest",
	"gpt-4.1-mini":      "mistral-small-latest",
	"gpt-5":             "mistral-large-latest",
	"o3":                "mistral-large-latest",
	"claude-sonnet-4":   "mistral-large-latest",
	"claude-3-5-sonnet": "mistral-large-latest",
	"deepseek-chat":     "mistral-small-latest",
	"gemini-2.5-pro":    "mistral-large-latest",
	"gemini-2.5-flash":  "mistral-small-latest",
}

var leChatModels = []string{
	"mistral-large-latest",
	"mistral-medium-latest",
	"mistral-small-latest",
	"mistral-deepresearch-2507",
}

const defaultModel = "mistral-large-latest"

func ResolveModel(name string) string {
	name = strings.TrimSpace(strings.ToLower(name))
	if name == "" {
		return defaultModel
	}
	if m, ok := modelAliases[name]; ok {
		return m
	}
	return name
}

func EstimateTokens(s string) int {
	cjk, other := 0, 0
	for _, r := range s {
		if r >= 0x2E80 {
			cjk++
		} else {
			other++
		}
	}
	t := cjk + (other+3)/4
	if t == 0 && s != "" {
		t = 1
	}
	return t
}
