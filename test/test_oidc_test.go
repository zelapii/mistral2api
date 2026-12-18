package test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	. "mistral2api/internal/gateway"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func oidcAccount() *Account {
	return &Account{
		ID: "o1", Label: "me@example.com", Type: "oidc", Enabled: true,
		Cookies: map[string]string{},
		Tokens: &OidcTokens{
			AccessToken: "access-tok",
			IDToken:     "id-tok",
			ExpiresAt:   time.Now().Add(time.Hour).Unix(),
		},
	}
}

func newFakePlatform(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/users/me/workspaces", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer id-tok" {
			t.Errorf("workspaces auth = %q", r.Header.Get("Authorization"))
		}
		fmt.Fprint(w, `{"workspaces":[{"organization_id":"org1","id":"ws1"}]}`)
	})
	tenantOK := func(r *http.Request) bool {
		return r.Header.Get("x-external-organization-id") == "org1" &&
			r.Header.Get("x-external-workspace-id") == "ws1" &&
			r.Header.Get("Authorization") == "Bearer id-tok"
	}
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if !tenantOK(r) {
			http.Error(w, `{"detail":"Invalid API Key"}`, http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"object":"list","data":[]}`)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if !tenantOK(r) {
			http.Error(w, `{"detail":"Invalid API Key"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"He\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"llo\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func TestOidcValidateDiscoversTenant(t *testing.T) {
	ts := newFakePlatform(t)
	c := NewClient("https://chat.mistral.ai", 10*time.Second)
	c.APIBase = ts.URL
	var saved *OidcTokens
	c.OnTokens = func(id string, tok *OidcTokens) { saved = tok }

	acc := oidcAccount()
	if err := c.Validate(context.Background(), acc); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if saved == nil || saved.OrganizationID != "org1" || saved.WorkspaceID != "ws1" {
		t.Fatalf("tenant not persisted: %#v", saved)
	}
}

func TestOidcChatStream(t *testing.T) {
	ts := newFakePlatform(t)
	c := NewClient("https://chat.mistral.ai", 10*time.Second)
	c.APIBase = ts.URL
	c.OnTokens = func(string, *OidcTokens) {}

	acc := oidcAccount()
	acc.Tokens.OrganizationID = "org1"
	acc.Tokens.WorkspaceID = "ws1"

	var got strings.Builder
	err := c.ChatStream(context.Background(), acc,
		UpstreamRequest{Model: "mistral-large-latest", Messages: []PromptMessage{{Role: "user", Content: "hi"}}},
		func(ev Event) error {
			if ev.Kind == "delta" {
				got.WriteString(ev.Text)
			}
			return nil
		})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if got.String() != "Hello" {
		t.Fatalf("text = %q", got.String())
	}
}

func TestOidcRefreshAndReuse(t *testing.T) {
	var tokenCalls atomic.Int32
	var authCalls atomic.Int32
	var ts *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"issuer": ts.URL, "token_endpoint": ts.URL + "/oauth/token"})
	})
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		r.ParseForm()
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt-old" {
			t.Errorf("bad refresh form: %v", r.Form)
		}
		fmt.Fprintf(w, `{"access_token":"at-new","id_token":%q,"refresh_token":"rt-new","expires_in":3600}`, makeJWT(time.Now().Add(time.Hour).Unix()))
	})
	mux.HandleFunc("/v1/users/me/workspaces", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"workspaces":[{"organization_id":"org1","id":"ws1"}]}`)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		authCalls.Add(1)
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") || auth == "Bearer "+makeJWT(1) {
			http.Error(w, `{"detail":"Invalid API Key"}`, http.StatusUnauthorized)
			return
		}
		if r.Header.Get("x-external-organization-id") != "org1" {
			http.Error(w, `{"detail":"missing tenant"}`, http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	})
	ts = httptest.NewServer(mux)
	defer ts.Close()

	c := NewClient("https://chat.mistral.ai", 10*time.Second)
	c.APIBase = ts.URL
	var saved *OidcTokens
	c.OnTokens = func(id string, tk *OidcTokens) { saved = tk }
	stale := func() *OidcTokens {
		return &OidcTokens{IDToken: makeJWT(1), RefreshToken: "rt-old", Issuer: ts.URL, ClientID: "cid", ExpiresAt: 1}
	}
	acc := &Account{ID: "o1", Type: "oidc", Tokens: stale()}

	var got strings.Builder
	err := c.ChatStream(context.Background(), acc,
		UpstreamRequest{Model: "mistral-large-latest", Messages: []PromptMessage{{Role: "user", Content: "hi"}}},
		func(ev Event) error { got.WriteString(ev.Text); return nil })
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if tokenCalls.Load() != 1 || authCalls.Load() != 1 {
		t.Fatalf("tokenCalls=%d authCalls=%d", tokenCalls.Load(), authCalls.Load())
	}
	if saved == nil || saved.RefreshToken != "rt-new" {
		t.Fatal("rotated tokens were not persisted")
	}
	if got.String() != "ok" {
		t.Fatalf("text = %q", got.String())
	}

	acc.Tokens = stale()
	c.CurrentTokens = func(string) *OidcTokens { return saved }
	var second strings.Builder
	err = c.ChatStream(context.Background(), acc,
		UpstreamRequest{Model: "mistral-large-latest", Messages: []PromptMessage{{Role: "user", Content: "hi"}}},
		func(ev Event) error { second.WriteString(ev.Text); return nil })
	if err != nil {
		t.Fatalf("second ChatStream: %v", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("second call refreshed again (tokenCalls=%d)", tokenCalls.Load())
	}
}

func TestOidcRefreshRejected(t *testing.T) {
	var ts *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"issuer": ts.URL, "token_endpoint": ts.URL + "/oauth/token"})
	})
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"invalid_grant"}`)
	})
	ts = httptest.NewServer(mux)
	defer ts.Close()

	c := NewClient("https://chat.mistral.ai", 10*time.Second)
	c.APIBase = ts.URL
	acc := &Account{ID: "o1", Type: "oidc",
		Tokens: &OidcTokens{IDToken: makeJWT(1), RefreshToken: "rt-old", Issuer: ts.URL, ClientID: "cid", ExpiresAt: 1}}
	err := c.ChatStream(context.Background(), acc,
		UpstreamRequest{Model: "m", Messages: []PromptMessage{{Role: "user", Content: "hi"}}},
		func(Event) error { return nil })
	ue, ok := AsUpstreamError(err)
	if !ok || ue.Kind != "auth" {
		t.Fatalf("expected auth error on invalid_grant, got %v", err)
	}
}

func makeJWT(exp int64) string {
	payload := fmt.Sprintf(`{"exp":%d}`, exp)
	return "h." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".s"
}
