package mistral2api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type OidcTokens struct {
	AccessToken  string `json:"access_token"`
	IDToken      string `json:"id_token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ExpiresAt    int64  `json:"expires_at"`
	Scope        string `json:"scope,omitempty"`
	Issuer       string `json:"issuer,omitempty"`
	ClientID     string `json:"client_id,omitempty"`

	OrganizationID string `json:"organization_id,omitempty"`
	WorkspaceID    string `json:"workspace_id,omitempty"`
}

type Account struct {
	ID             string            `json:"id"`
	Label          string            `json:"label"`
	Type           string            `json:"type,omitempty"`
	Cookies        map[string]string `json:"cookies"`
	Tokens         *OidcTokens       `json:"tokens,omitempty"`
	Enabled        bool              `json:"enabled"`
	CreatedAt      int64             `json:"created_at"`
	LastUsed       int64             `json:"last_used"`
	UseCount       int64             `json:"use_count"`
	OK             *bool             `json:"ok"`
	Note           string            `json:"note"`
	CooldownUntil  int64             `json:"cooldown_until"`
	CooldownReason string            `json:"cooldown_reason"`
	CheckedAt      int64             `json:"checked_at"`
	Proxy          *ProxyConfig      `json:"proxy,omitempty"`
}

func (a *Account) Clone() *Account {
	c := *a
	c.Cookies = make(map[string]string, len(a.Cookies))
	for k, v := range a.Cookies {
		c.Cookies[k] = v
	}
	if a.OK != nil {
		ok := *a.OK
		c.OK = &ok
	}
	if a.Proxy != nil {
		p := *a.Proxy
		c.Proxy = &p
	}
	if a.Tokens != nil {
		t := *a.Tokens
		c.Tokens = &t
	}
	return &c
}

func (a *Account) Kind() string {
	if a.Type == "oidc" {
		return "oidc"
	}
	return "web"
}

func (a *Account) HasCredential() bool {
	if a.Kind() == "oidc" {
		return a.Tokens != nil && (a.Tokens.AccessToken != "" || a.Tokens.RefreshToken != "")
	}
	return a.SessionCookie()
}

func (a *Account) Cooling(now time.Time) bool {
	return a.CooldownUntil > now.Unix()
}

func (a *Account) SessionCookie() bool {
	for name := range a.Cookies {
		if name == "mistral-chat-session" || len(name) >= len("ory_session_") && name[:len("ory_session_")] == "ory_session_" {
			return true
		}
	}
	return false
}

func (a *Account) Public() map[string]any {
	names := make([]string, 0, len(a.Cookies))
	for n := range a.Cookies {
		names = append(names, n)
	}
	sort.Strings(names)
	var ok any
	if a.OK != nil {
		ok = *a.OK
	}
	pub := map[string]any{
		"id":              a.ID,
		"label":           a.Label,
		"type":            a.Kind(),
		"enabled":         a.Enabled,
		"ok":              ok,
		"note":            a.Note,
		"created_at":      a.CreatedAt,
		"last_used":       a.LastUsed,
		"use_count":       a.UseCount,
		"cooldown_until":  a.CooldownUntil,
		"cooldown_reason": a.CooldownReason,
		"checked_at":      a.CheckedAt,
		"cookie_names":    names,
		"cookie_count":    len(a.Cookies),
		"has_session":     a.HasCredential(),
		"proxy":           a.Proxy.Public(),
	}
	if a.Tokens != nil {
		pub["token_expires_at"] = a.Tokens.ExpiresAt
		pub["has_refresh_token"] = a.Tokens.RefreshToken != ""
		pub["organization_id"] = a.Tokens.OrganizationID
		pub["workspace_id"] = a.Tokens.WorkspaceID
	}
	return pub
}

type Store struct {
	mu       sync.RWMutex
	path     string
	accounts []*Account
}

func NewStore(path string) (*Store, error) {
	s := &Store{path: path}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err == nil && len(data) > 0 {
		if err := json.Unmarshal(data, &s.accounts); err != nil {
			return nil, err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, a := range s.accounts {
		if a.Cookies == nil {
			a.Cookies = map[string]string{}
		}
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(s.accounts, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".accounts-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, s.path)
}

func (s *Store) List() []*Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Account, len(s.accounts))
	for i, a := range s.accounts {
		out[i] = a.Clone()
	}
	return out
}

func (s *Store) Get(id string) *Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.accounts {
		if a.ID == id {
			return a.Clone()
		}
	}
	return nil
}

func (s *Store) Add(label string, cookies map[string]string, proxy *ProxyConfig) (*Account, error) {
	if label == "" {
		label = "mst-" + randHex(4)
	}
	a := &Account{
		ID:        randHex(6),
		Label:     label,
		Cookies:   cookies,
		Enabled:   true,
		CreatedAt: time.Now().Unix(),
		Proxy:     proxy,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts = append(s.accounts, a)
	if err := s.saveLocked(); err != nil {
		s.accounts = s.accounts[:len(s.accounts)-1]
		return nil, err
	}
	return a.Clone(), nil
}

func (s *Store) Update(id string, patch map[string]any) (*Account, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.accounts {
		if a.ID != id {
			continue
		}
		if v, ok := patch["label"].(string); ok && v != "" {
			a.Label = v
		}
		if v, ok := patch["enabled"].(bool); ok {
			a.Enabled = v
		}
		if v, ok := patch["note"].(string); ok {
			a.Note = v
		}
		if v, ok := patch["cookies"].(map[string]string); ok && len(v) > 0 {
			if a.Cookies == nil {
				a.Cookies = map[string]string{}
			}
			for k, val := range v {
				a.Cookies[k] = val
			}
		}
		if v, exists := patch["proxy"]; exists {
			if v == nil {
				a.Proxy = nil
			} else if m, ok := v.(map[string]any); ok {
				p, err := ParseProxy(stringOf(m["server"]), stringOf(m["username"]), stringOf(m["password"]))
				if err != nil {
					return nil, true, err
				}
				a.Proxy = p
			}
		}
		if err := s.saveLocked(); err != nil {
			return nil, true, err
		}
		return a.Clone(), true, nil
	}
	return nil, false, nil
}

func (s *Store) Delete(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.accounts {
		if a.ID == id {
			s.accounts = append(s.accounts[:i], s.accounts[i+1:]...)
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *Store) Mark(id string, ok bool, note string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.accounts {
		if a.ID == id {
			v := ok
			a.OK = &v
			a.Note = note
			a.CheckedAt = time.Now().Unix()
			s.saveLocked()
			return
		}
	}
}

func (s *Store) SetCooldown(id string, seconds int, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.accounts {
		if a.ID == id {
			if seconds <= 0 {
				seconds = 60
			}
			a.CooldownUntil = time.Now().Add(time.Duration(seconds) * time.Second).Unix()
			a.CooldownReason = reason
			s.saveLocked()
			return
		}
	}
}

func (s *Store) ClearCooldown(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.accounts {
		if a.ID == id {
			a.CooldownUntil = 0
			a.CooldownReason = ""
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *Store) Touch(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.accounts {
		if a.ID == id {
			a.LastUsed = time.Now().Unix()
			a.UseCount++
			s.saveLocked()
			return
		}
	}
}

func (s *Store) Choose(exclude map[string]bool, now time.Time) *Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var best, fallback *Account
	pick := func(cur **Account, a *Account) {
		if *cur == nil || a.LastUsed < (*cur).LastUsed {
			*cur = a
		}
	}
	for _, a := range s.accounts {
		if !a.Enabled || !a.HasCredential() || exclude[a.ID] || a.Cooling(now) {
			continue
		}
		if a.OK != nil && !*a.OK {
			pick(&fallback, a)
		} else {
			pick(&best, a)
		}
	}
	if best != nil {
		return best.Clone()
	}
	if fallback != nil {
		return fallback.Clone()
	}
	return nil
}

func (s *Store) EarliestCooldown() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var earliest int64
	for _, a := range s.accounts {
		if !a.Enabled || !a.HasCredential() {
			continue
		}
		if a.CooldownUntil > 0 && (earliest == 0 || a.CooldownUntil < earliest) {
			earliest = a.CooldownUntil
		}
	}
	return earliest
}

func (s *Store) CountUsable(now time.Time) int {
	return s.CountUsableExcluding(nil, now)
}

func (s *Store) CountUsableExcluding(exclude map[string]bool, now time.Time) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, a := range s.accounts {
		if a.Enabled && a.HasCredential() && !a.Cooling(now) && !exclude[a.ID] {
			n++
		}
	}
	return n
}

func (s *Store) AddOidc(label string, tokens *OidcTokens) (*Account, error) {
	if label == "" {
		label = "oidc-" + randHex(4)
	}
	a := &Account{
		ID:        randHex(6),
		Label:     label,
		Type:      "oidc",
		Cookies:   map[string]string{},
		Tokens:    tokens,
		Enabled:   true,
		CreatedAt: time.Now().Unix(),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts = append(s.accounts, a)
	if err := s.saveLocked(); err != nil {
		s.accounts = s.accounts[:len(s.accounts)-1]
		return nil, err
	}
	return a.Clone(), nil
}

func (s *Store) SetTokens(id string, tokens *OidcTokens) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.accounts {
		if a.ID == id {
			t := *tokens
			a.Tokens = &t
			s.saveLocked()
			return
		}
	}
}

func (s *Store) Stats() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now()
	var enabled, cooling, healthy, bad, expired int
	for _, a := range s.accounts {
		if a.Enabled {
			enabled++
		}
		if a.Cooling(now) {
			cooling++
		}
		if a.OK != nil {
			if *a.OK {
				healthy++
			} else {
				bad++
			}
		}
		if a.Kind() == "web" && !a.SessionCookie() {
			expired++
		}
	}
	return map[string]any{
		"total":           len(s.accounts),
		"enabled":         enabled,
		"cooling":         cooling,
		"healthy":         healthy,
		"error":           bad,
		"missing_session": expired,
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().String()))[:2*n]
	}
	return hex.EncodeToString(b)
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}
