package test

import (
	"encoding/json"
	. "mistral2api/internal/gateway"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStoreAddPersistAndRedact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	s, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	acc, err := s.Add("one", map[string]string{"ory_session_abc": "secret-value"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !acc.HasCredential() {
		t.Fatal("account with ory_session should have a credential")
	}
	pub := acc.Public()
	if _, has := pub["cookies"]; has {
		t.Fatal("public view must not expose cookies")
	}
	if strings.Contains(toJSON(t, pub), "secret-value") {
		t.Fatal("public view leaks the cookie value")
	}

	s2, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := s2.Get(acc.ID); got == nil || got.Cookies["ory_session_abc"] != "secret-value" {
		t.Fatalf("account not persisted: %#v", got)
	}
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestChooseSkipsCooldownAndDisabled(t *testing.T) {
	s := newTestStore(t)
	a, _ := s.Add("a", map[string]string{"ory_session_a": "1"}, nil)
	b, _ := s.Add("b", map[string]string{"ory_session_b": "2"}, nil)
	now := time.Now()

	s.SetCooldown(a.ID, 120, "rate limit")
	if got := s.Choose(nil, now); got == nil || got.ID != b.ID {
		t.Fatalf("cooling account should be skipped, got %#v", got)
	}
	s.Update(b.ID, map[string]any{"enabled": false})
	if got := s.Choose(nil, now); got != nil {
		t.Fatalf("disabled account should be skipped, got %#v", got)
	}
	if until := s.EarliestCooldown(); until <= now.Unix() {
		t.Fatalf("earliest cooldown = %d", until)
	}
	s.ClearCooldown(a.ID)
	if got := s.Choose(nil, now); got == nil || got.ID != a.ID {
		t.Fatalf("cleared cooldown should be usable, got %#v", got)
	}
}

func TestChooseLRU(t *testing.T) {
	s := newTestStore(t)
	a, _ := s.Add("a", map[string]string{"ory_session_a": "1"}, nil)
	b, _ := s.Add("b", map[string]string{"ory_session_b": "2"}, nil)
	now := time.Now()

	s.Touch(b.ID)
	if got := s.Choose(nil, now); got == nil || got.ID != a.ID {
		t.Fatalf("expected LRU account %s, got %#v", a.ID, got)
	}
}

func TestOidcAccount(t *testing.T) {
	s := newTestStore(t)
	acc, err := s.AddOidc("me@example.com", &OidcTokens{AccessToken: "at", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if acc.Kind() != "oidc" || !acc.HasCredential() {
		t.Fatalf("oidc account wrong: %#v", acc)
	}
	s.SetTokens(acc.ID, &OidcTokens{AccessToken: "at2", RefreshToken: "rt2"})
	got := s.Get(acc.ID)
	if got.Tokens.AccessToken != "at2" || got.Tokens.RefreshToken != "rt2" {
		t.Fatalf("tokens not updated: %#v", got.Tokens)
	}
	pub := toJSON(t, got.Public())
	if strings.Contains(pub, "at2") || strings.Contains(pub, "rt2") {
		t.Fatal("public view leaks OIDC tokens")
	}
	if got := s.Choose(nil, time.Now()); got == nil || got.ID != acc.ID {
		t.Fatalf("oidc account should be selectable, got %#v", got)
	}
}

func TestDeleteAndStats(t *testing.T) {
	s := newTestStore(t)
	a, _ := s.Add("a", map[string]string{"ory_session_a": "1"}, nil)
	s.Mark(a.ID, false, "expired")
	st := s.Stats()
	if st["total"].(int) != 1 || st["error"].(int) != 1 {
		t.Fatalf("stats = %#v", st)
	}
	if !s.Delete(a.ID) {
		t.Fatal("delete failed")
	}
	if s.Delete(a.ID) {
		t.Fatal("double delete should fail")
	}
	if len(s.List()) != 0 {
		t.Fatal("account still present")
	}
}

func TestParseProxy(t *testing.T) {
	p, err := ParseProxy("socks5://host:1080", "u", "p")
	if err != nil || p == nil {
		t.Fatalf("ParseProxy: %v %#v", err, p)
	}
	if p.URL() != "socks5://u:p@host:1080" {
		t.Fatalf("proxy URL = %q", p.URL())
	}
	if _, err := ParseProxy("ftp://host:21", "", ""); err == nil {
		t.Fatal("unsupported scheme should fail")
	}
	if _, err := ParseProxy("", "", ""); err != nil {
		t.Fatalf("empty proxy should be allowed: %v", err)
	}
}
