package test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	. "mistral2api/internal/gateway"
)

func TestExtractImages(t *testing.T) {
	msg := map[string]any{"contentChunks": []any{
		map[string]any{"type": "text", "text": "here"},
		map[string]any{"type": "image_url", "imageUrl": "https://cdn.example/1.png"},
		map[string]any{"type": "image_url", "imageUrl": map[string]any{"url": "https://cdn.example/2.png"}},
		map[string]any{"type": "image", "url": "https://cdn.example/1.png"},
	}}
	got := ExtractImages(msg)
	if len(got) != 3 || got[0] != "https://cdn.example/1.png" || got[1] != "https://cdn.example/2.png" {
		t.Fatalf("images = %#v", got)
	}
}

func TestChatReturnsImageMarkdown(t *testing.T) {
	up := &fakeUpstream{events: []Event{
		{Kind: "delta", Text: "Ini gambarnya:"},
		{Kind: "image", Text: "https://cdn.example/cat.png"},
	}}
	_, ts, _ := newTestServer(t, up, 1)
	resp := postChat(t, ts, "testkey", `{"model":"mistral-small-latest","messages":[{"role":"user","content":"buat gambar kucing"}]}`)
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	content := out.Choices[0].Message.Content
	if !strings.Contains(content, "Ini gambarnya:") || !strings.Contains(content, "![image](https://cdn.example/cat.png)") {
		t.Fatalf("content = %q", content)
	}
}

func TestImagesGeneration(t *testing.T) {
	up := &fakeUpstream{events: []Event{
		{Kind: "delta", Text: "Siap"},
		{Kind: "image", Text: "https://cdn.example/gen.png"},
	}}
	_, ts, _ := newTestServer(t, up, 1)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/images/generations",
		strings.NewReader(`{"prompt":"a red apple","size":"1792x1024"}`))
	req.Header.Set("x-api-key", "testkey")
	req.Header.Set("content-type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	var out struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Data) != 1 || out.Data[0]["url"] != "https://cdn.example/gen.png" {
		t.Fatalf("data = %#v", out.Data)
	}
	if !strings.Contains(up.last.Prompt, "16:9") {
		t.Fatalf("size hint missing from prompt: %q", up.last.Prompt)
	}
}

func TestImagesGenerationNoImage(t *testing.T) {
	up := &fakeUpstream{events: []Event{{Kind: "delta", Text: "Maaf, tidak bisa."}}}
	_, ts, _ := newTestServer(t, up, 1)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/images/generations",
		strings.NewReader(`{"prompt":"x"}`))
	req.Header.Set("x-api-key", "testkey")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "did not generate an image") {
		t.Fatalf("body = %s", b)
	}
}
