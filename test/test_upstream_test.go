package test

import (
	"context"
	"fmt"
	. "mistral2api/internal/gateway"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseStreamLine(t *testing.T) {
	cases := []struct {
		line string
		code int
		ok   bool
	}{
		{`0:"Hello"`, 0, true},
		{`8:`, 8, true},
		{`8:null`, 8, true},
		{`6:{"json":{"category":"rate_limit","retryAfterSeconds":30}}`, 6, true},
		{`15:{"type":"message","messageId":"m1","patches":[]}`, 15, true},
		{`0:"x"__context__:{"foo":1}`, 0, true},
		{`garbage`, 0, false},
		{`x:{"a":1}`, 0, false},
	}
	for _, c := range cases {
		code, _, ok := ParseStreamLine(c.line)
		if ok != c.ok || (ok && code != c.code) {
			t.Errorf("ParseStreamLine(%q) = (%d, %v), want (%d, %v)", c.line, code, ok, c.code, c.ok)
		}
	}
}

func TestRateLimitInfo(t *testing.T) {
	_, val, _ := ParseStreamLine(`6:{"json":{"category":"rate_limit","retryAfterSeconds":42}}`)
	retry, ok := RateLimitInfo(val)
	if !ok || retry != 42 {
		t.Fatalf("RateLimitInfo = (%d, %v), want (42, true)", retry, ok)
	}
	if _, ok := RateLimitInfo(map[string]any{"message": "boom"}); ok {
		t.Fatal("non rate-limit payload detected as rate limit")
	}
}

func TestApplyPatches(t *testing.T) {
	doc := map[string]any{
		"contentChunks": []any{map[string]any{"type": "text", "text": "P"}},
		"keep":          "x",
	}
	ApplyPatches(doc, []any{
		map[string]any{"op": "append", "path": "/contentChunks/0/text", "value": "ONG"},
		map[string]any{"op": "add", "path": "/contentChunks/-", "value": map[string]any{"type": "text", "text": "!"}},
	})
	chunks := doc["contentChunks"].([]any)
	if chunks[0].(map[string]any)["text"] != "PONG" || len(chunks) != 2 {
		t.Fatalf("append/add failed: %#v", doc)
	}

	ApplyPatches(doc, []any{map[string]any{"op": "replace", "path": "/", "value": map[string]any{"a": float64(1)}}})
	if _, has := doc["keep"]; has || doc["a"] != float64(1) {
		t.Fatalf("root replace failed: %#v", doc)
	}

	ApplyPatches(doc, []any{map[string]any{"op": "remove", "path": "/a"}})
	if _, has := doc["a"]; has {
		t.Fatalf("remove failed: %#v", doc)
	}
}

func TestExtractTextAndReasoning(t *testing.T) {
	msg := map[string]any{"contentChunks": []any{
		map[string]any{"type": "text", "text": "Hi"},
		map[string]any{"type": "text", "text": "think", "_context": map[string]any{"type": "reasoning"}},
		map[string]any{"type": "text", "text": " there"},
	}}
	if got := ExtractText(msg); got != "Hi there" {
		t.Fatalf("ExtractText = %q", got)
	}
	if got := ExtractReasoning(msg); got != "think" {
		t.Fatalf("ExtractReasoning = %q", got)
	}
}

func TestFindChatID(t *testing.T) {
	v := map[string]any{"0": map[string]any{"result": map[string]any{"data": map[string]any{
		"json": map[string]any{"messages": map[string]any{"chatId": "chat123"}},
	}}}}
	if got := FindChatID(v); got != "chat123" {
		t.Fatalf("FindChatID = %q", got)
	}
	v2 := []any{map[string]any{"chat": map[string]any{"id": "c2"}}}
	if got := FindChatID(v2); got != "c2" {
		t.Fatalf("FindChatID array = %q", got)
	}
}

func testAccount() *Account {
	return &Account{ID: "a1", Label: "t", Enabled: true,
		Cookies: map[string]string{"ory_session_x": "v"}}
}

func TestChatStreamAgainstFakeServer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/trpc/message.newChat", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"0":{"result":{"data":{"json":{"messages":{"chatId":"chat123"}}}}}}`)
	})
	mux.HandleFunc("/api/chat", func(w http.ResponseWriter, r *http.Request) {
		lines := []string{
			`15:{"type":"bootstrap","chat":{"id":"chat123"}}`,
			`15:{"type":"message","messageId":"m1","patches":[{"op":"replace","path":"/contentChunks","value":[{"type":"text","text":"Hel"}]}]}`,
			`0:"lo"`,
			`15:{"type":"message","messageId":"m1","patches":[{"op":"append","path":"/contentChunks/0/text","value":" world"}]}`,
			`8:`,
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, l := range lines {
			fmt.Fprintln(w, l)
		}
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	c := NewClient(ts.URL, 10*time.Second)
	var got strings.Builder
	var chatIDs []string
	err := c.ChatStream(context.Background(), testAccount(),
		UpstreamRequest{Prompt: "hi", Model: "mistral-large-latest"},
		func(ev Event) error {
			if ev.Kind == "delta" {
				got.WriteString(ev.Text)
			}
			if ev.ChatID != "" {
				chatIDs = append(chatIDs, ev.ChatID)
			}
			return nil
		})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if got.String() != "Hello world" {
		t.Fatalf("streamed text = %q, want %q", got.String(), "Hello world")
	}
	if len(chatIDs) == 0 || chatIDs[0] != "chat123" {
		t.Fatalf("chat id not propagated: %#v", chatIDs)
	}
}

func TestChatStreamRateLimit(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/trpc/message.newChat", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"0":{"result":{"data":{"json":{"messages":{"chatId":"c"}}}}}}`)
	})
	mux.HandleFunc("/api/chat", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `6:{"json":{"category":"rate_limit","retryAfterSeconds":42}}`)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	c := NewClient(ts.URL, 10*time.Second)
	err := c.ChatStream(context.Background(), testAccount(),
		UpstreamRequest{Prompt: "hi", Model: "m"}, func(Event) error { return nil })
	ue, ok := AsUpstreamError(err)
	if !ok || ue.Kind != "rate_limit" || ue.RetryAfter != 42 {
		t.Fatalf("expected rate_limit 42, got %v", err)
	}
}

func TestValidateAuthRejected(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer ts.Close()
	c := NewClient(ts.URL, 5*time.Second)
	err := c.Validate(context.Background(), testAccount())
	ue, ok := AsUpstreamError(err)
	if !ok || ue.Kind != "auth" {
		t.Fatalf("expected auth error, got %v", err)
	}
}
