package test

import (
	"context"
	"encoding/json"
	"io"
	. "mistral2api/internal/gateway"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeUpstream struct {
	mu        sync.Mutex
	calls     int
	events    []Event
	firstErr  error
	alwaysErr error
	last      UpstreamRequest
}

func (f *fakeUpstream) Validate(ctx context.Context, acc *Account) error { return nil }

func (f *fakeUpstream) ChatStream(ctx context.Context, acc *Account, req UpstreamRequest, emit func(Event) error) error {
	f.mu.Lock()
	f.calls++
	f.last = req
	n := f.calls
	f.mu.Unlock()
	if n == 1 && f.firstErr != nil {
		return f.firstErr
	}
	if f.alwaysErr != nil {
		return f.alwaysErr
	}
	for _, ev := range f.events {
		if err := emit(ev); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeUpstream) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func newTestServer(t *testing.T, up Upstream, accounts int) (*Server, *httptest.Server, *Store) {
	t.Helper()
	store := newTestStore(t)
	for i := 0; i < accounts; i++ {
		if _, err := store.Add("acc"+string(rune('a'+i)), map[string]string{"ory_session_" + string(rune('a'+i)): "v"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &Config{APIKey: "testkey", MaxConcurrency: 2, ChatTimeout: 30 * time.Second, UpstreamBase: "https://chat.mistral.ai"}
	srv := NewServer(cfg, store, up)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, store
}

func postChat(t *testing.T, ts *httptest.Server, key string, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("x-api-key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestChatNonStream(t *testing.T) {
	up := &fakeUpstream{events: []Event{{Kind: "delta", Text: "Hello"}, {Kind: "delta", Text: " world"}}}
	_, ts, _ := newTestServer(t, up, 1)
	resp := postChat(t, ts, "testkey", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	choice := out["choices"].([]any)[0].(map[string]any)
	msg := choice["message"].(map[string]any)
	if msg["content"] != "Hello world" {
		t.Fatalf("content = %v", msg["content"])
	}
	if out["model"] != "mistral-large-latest" {
		t.Fatalf("model = %v", out["model"])
	}
}

func TestChatStream(t *testing.T) {
	up := &fakeUpstream{events: []Event{{Kind: "delta", Text: "Hel"}, {Kind: "delta", Text: "lo"}}}
	_, ts, _ := newTestServer(t, up, 1)
	resp := postChat(t, ts, "testkey", `{"model":"mistral-small-latest","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	text := string(body)
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content type = %q", resp.Header.Get("Content-Type"))
	}
	for _, want := range []string{`"content":"Hel"`, `"content":"lo"`, `"finish_reason":"stop"`, "[DONE]"} {
		if !strings.Contains(text, want) {
			t.Fatalf("stream missing %q:\n%s", want, text)
		}
	}
}

func TestAuthRequired(t *testing.T) {
	up := &fakeUpstream{}
	_, ts, _ := newTestServer(t, up, 1)
	resp := postChat(t, ts, "", `{"messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if up.callCount() != 0 {
		t.Fatal("upstream should not be called without auth")
	}
}

func TestFailoverOnAuthError(t *testing.T) {
	up := &fakeUpstream{firstErr: &UpstreamError{Kind: "auth", Status: 401, Message: "expired"}, events: []Event{{Kind: "delta", Text: "ok"}}}
	_, ts, store := newTestServer(t, up, 2)
	resp := postChat(t, ts, "testkey", `{"messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	if up.callCount() != 2 {
		t.Fatalf("calls = %d, want 2", up.callCount())
	}
	bad := 0
	for _, a := range store.List() {
		if a.OK != nil && !*a.OK {
			bad++
		}
	}
	if bad != 1 {
		t.Fatalf("expected exactly one account marked bad, got %d", bad)
	}
}

func TestRateLimitSetsCooldown(t *testing.T) {
	up := &fakeUpstream{firstErr: &UpstreamError{Kind: "rate_limit", Status: 429, RetryAfter: 120, Message: "slow down"}, events: []Event{{Kind: "delta", Text: "ok"}}}
	_, ts, store := newTestServer(t, up, 2)
	resp := postChat(t, ts, "testkey", `{"messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	cooling := 0
	for _, a := range store.List() {
		if a.CooldownUntil > time.Now().Unix() {
			cooling++
		}
	}
	if cooling != 1 {
		t.Fatalf("expected one cooling account, got %d", cooling)
	}
}

func TestAllCoolingReturns429(t *testing.T) {
	up := &fakeUpstream{alwaysErr: &UpstreamError{Kind: "rate_limit", Status: 429, RetryAfter: 60, Message: "limit"}}
	_, ts, store := newTestServer(t, up, 1)
	acc := store.List()[0]
	store.SetCooldown(acc.ID, 600, "rate limit")
	resp := postChat(t, ts, "testkey", `{"messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("Retry-After header missing")
	}
}

func TestAdminImportAndRedaction(t *testing.T) {
	up := &fakeUpstream{}
	_, ts, _ := newTestServer(t, up, 0)
	payload := `{"label":"mine","cookie":"ory_session_top=very-secret; csrftoken=csrf1"}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/admin/accounts", strings.NewReader(payload))
	req.Header.Set("x-api-key", "testkey")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("import status = %d", resp.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/admin/accounts", nil)
	req.Header.Set("x-api-key", "testkey")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "very-secret") || strings.Contains(string(body), "csrf1") {
		t.Fatalf("admin API leaks cookie values: %s", body)
	}
	if !strings.Contains(string(body), "ory_session_top") {
		t.Fatalf("admin API should list cookie names: %s", body)
	}
}

func TestModelsEndpoint(t *testing.T) {
	up := &fakeUpstream{}
	_, ts, _ := newTestServer(t, up, 0)
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer testkey")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Object string           `json:"object"`
		Data   []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Object != "list" || len(out.Data) == 0 {
		t.Fatalf("models = %#v", out)
	}
}
