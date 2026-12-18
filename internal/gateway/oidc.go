package gateway

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	defaultOidcIssuer   = "https://auth.mistral.ai"
	defaultOidcClientID = "829da7e7-628f-4795-829a-8cca609c76d4"
	defaultOidcScope    = "openid offline_access email profile"
	defaultOidcAudience = "https://api.mistral.ai"
)

type oidcMetadata struct {
	Issuer                      string `json:"issuer"`
	DeviceAuthorizationEndpoint string `json:"device_authorization_endpoint"`
	TokenEndpoint               string `json:"token_endpoint"`
	UserinfoEndpoint            string `json:"userinfo_endpoint"`
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	IDToken          string `json:"id_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Scope            string `json:"scope"`
	TokenType        string `json:"token_type"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func discoverOIDC(ctx context.Context, issuer string) (*oidcMetadata, error) {
	issuer = strings.TrimRight(issuer, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("OIDC discovery: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OIDC discovery: HTTP %d from %s", resp.StatusCode, issuer)
	}
	var md oidcMetadata
	if err := json.NewDecoder(resp.Body).Decode(&md); err != nil {
		return nil, fmt.Errorf("OIDC discovery: invalid JSON: %w", err)
	}
	if md.TokenEndpoint == "" {
		return nil, fmt.Errorf("OIDC discovery: issuer %s advertises no token endpoint", issuer)
	}
	if md.Issuer == "" {
		md.Issuer = issuer
	}
	return &md, nil
}

func (c *Client) metadata(ctx context.Context, issuer string) (*oidcMetadata, error) {
	issuer = strings.TrimRight(issuer, "/")
	c.mu.Lock()
	md, ok := c.oidcMeta[issuer]
	c.mu.Unlock()
	if ok {
		return md, nil
	}
	md, err := discoverOIDC(ctx, issuer)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.oidcMeta[issuer] = md
	c.mu.Unlock()
	return md, nil
}

func (c *Client) refreshLock(id string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.refreshMu[id]
	if !ok {
		m = &sync.Mutex{}
		c.refreshMu[id] = m
	}
	return m
}

func (c *Client) apiBase() string {
	if c.APIBase == "" {
		return "https://api.mistral.ai"
	}
	return strings.TrimRight(c.APIBase, "/")
}

func (c *Client) oidcBundle(ctx context.Context, acc *Account) (*OidcTokens, error) {
	t := acc.Tokens
	if t == nil {
		return nil, errAuth(http.StatusUnauthorized, "account has no OIDC tokens")
	}
	if (t.IDToken != "" || t.AccessToken != "") && tokenFresh(t) {
		return t, nil
	}
	if t.RefreshToken == "" {
		if t.IDToken != "" || t.AccessToken != "" {
			return t, nil
		}
		return nil, errAuth(http.StatusUnauthorized, "OIDC account has no refresh token; run --login again")
	}
	lock := c.refreshLock(acc.ID)
	lock.Lock()
	defer lock.Unlock()
	if c.CurrentTokens != nil {
		if latest := c.CurrentTokens(acc.ID); latest != nil && tokenFresh(latest) {
			acc.Tokens = latest
			return latest, nil
		}
	}
	nt, err := c.refreshToken(ctx, acc)
	if err != nil {
		return nil, err
	}
	acc.Tokens = nt
	return nt, nil
}

func tokenFresh(t *OidcTokens) bool {
	now := time.Now().Unix()
	if t.IDToken != "" {
		if exp := jwtExpiry(t.IDToken); exp > 0 {
			return now < exp-300
		}
	}
	return now < t.ExpiresAt-120
}

func jwtExpiry(tok string) int64 {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return 0
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return 0
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return 0
	}
	return claims.Exp
}

func (c *Client) authToken(t *OidcTokens) string {
	if t.IDToken != "" {
		return t.IDToken
	}
	return t.AccessToken
}

func (c *Client) refreshToken(ctx context.Context, acc *Account) (*OidcTokens, error) {
	t := acc.Tokens
	issuer := t.Issuer
	if issuer == "" {
		issuer = defaultOidcIssuer
	}
	clientID := t.ClientID
	if clientID == "" {
		clientID = defaultOidcClientID
	}
	md, err := c.metadata(ctx, issuer)
	if err != nil {
		return nil, errUpstream(0, err.Error())
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {t.RefreshToken},
		"client_id":     {clientID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, md.TokenEndpoint,
		strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errUpstream(0, err.Error())
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", browserUA)
	cl, err := c.httpFor(acc)
	if err != nil {
		return nil, errUpstream(0, err.Error())
	}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, errUpstream(0, "network: "+err.Error())
	}
	defer resp.Body.Close()
	body := readBody(resp.Body, 1<<20)
	var tr tokenResponse
	_ = json.Unmarshal([]byte(body), &tr)
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
		return nil, errAuth(resp.StatusCode, "refresh rejected: "+truncate(body, 200))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errUpstream(resp.StatusCode, truncate(body, 200))
	}
	if tr.AccessToken == "" {
		return nil, errUpstream(resp.StatusCode, "token response missing access_token")
	}
	nt := &OidcTokens{
		AccessToken:    tr.AccessToken,
		IDToken:        tr.IDToken,
		RefreshToken:   tr.RefreshToken,
		ExpiresAt:      time.Now().Unix() + tr.ExpiresIn,
		Scope:          tr.Scope,
		Issuer:         md.Issuer,
		ClientID:       clientID,
		OrganizationID: t.OrganizationID,
		WorkspaceID:    t.WorkspaceID,
	}
	if nt.IDToken == "" {
		nt.IDToken = t.IDToken
	}
	if nt.RefreshToken == "" {
		nt.RefreshToken = t.RefreshToken
	}
	if nt.Scope == "" {
		nt.Scope = t.Scope
	}
	if c.OnTokens != nil {
		c.OnTokens(acc.ID, nt)
	}
	return nt, nil
}

func (c *Client) discoverTenant(ctx context.Context, acc *Account, t *OidcTokens) error {
	if t.OrganizationID != "" {
		return nil
	}
	cl, err := c.httpFor(acc)
	if err != nil {
		return errUpstream(0, err.Error())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.apiBase()+"/v1/users/me/workspaces", nil)
	if err != nil {
		return errUpstream(0, err.Error())
	}
	req.Header.Set("Authorization", "Bearer "+c.authToken(t))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", browserUA)
	resp, err := cl.Do(req)
	if err != nil {
		return errUpstream(0, "network: "+err.Error())
	}
	defer resp.Body.Close()
	body := readBody(resp.Body, 1<<20)
	if resp.StatusCode >= 400 {
		return c.mapHTTPError(resp.StatusCode, resp.Header, body)
	}
	var out struct {
		Workspaces []struct {
			OrganizationID string `json:"organization_id"`
			ID             string `json:"id"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || len(out.Workspaces) == 0 {
		return errUpstream(resp.StatusCode, "no accessible workspace for this OIDC account")
	}
	t.OrganizationID = out.Workspaces[0].OrganizationID
	t.WorkspaceID = out.Workspaces[0].ID
	if c.OnTokens != nil {
		c.OnTokens(acc.ID, t)
	}
	return nil
}

func (c *Client) oidcHeaders(t *OidcTokens) map[string]string {
	h := map[string]string{
		"Authorization": "Bearer " + c.authToken(t),
		"Accept":        "application/json",
		"User-Agent":    browserUA,
	}
	if t.OrganizationID != "" {
		h["x-external-organization-id"] = t.OrganizationID
	}
	if t.WorkspaceID != "" {
		h["x-external-workspace-id"] = t.WorkspaceID
	}
	return h
}

func (c *Client) validateOIDC(ctx context.Context, acc *Account) error {
	t, err := c.oidcBundle(ctx, acc)
	if err != nil {
		return err
	}
	if err := c.discoverTenant(ctx, acc, t); err != nil {
		return err
	}
	cl, err := c.httpFor(acc)
	if err != nil {
		return errUpstream(0, err.Error())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase()+"/v1/models", nil)
	if err != nil {
		return errUpstream(0, err.Error())
	}
	for k, v := range c.oidcHeaders(t) {
		req.Header.Set(k, v)
	}
	resp, err := cl.Do(req)
	if err != nil {
		return errUpstream(0, "network: "+err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return c.mapHTTPError(resp.StatusCode, resp.Header, readBody(resp.Body, 64<<10))
	}
	return nil
}

func (c *Client) chatStreamOIDC(ctx context.Context, acc *Account, req UpstreamRequest, emit func(Event) error) error {
	if len(req.Files) > 0 {
		return errUpstream(0, "file upload is not supported for oidc accounts")
	}
	t, err := c.oidcBundle(ctx, acc)
	if err != nil {
		return err
	}
	if err := c.discoverTenant(ctx, acc, t); err != nil {
		return err
	}
	msgs := req.Messages
	if len(msgs) == 0 {
		msgs = []PromptMessage{{Role: "user", Content: req.Prompt}}
	}
	apiMsgs := make([]map[string]string, 0, len(msgs))
	for _, m := range msgs {
		role := m.Role
		switch role {
		case "developer":
			role = "system"
		case "tool":
			role = "user"
		case "":
			role = "user"
		}
		apiMsgs = append(apiMsgs, map[string]string{"role": role, "content": m.Content})
	}
	payload := map[string]any{"model": req.Model, "messages": apiMsgs, "stream": true}
	raw, _ := json.Marshal(payload)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.apiBase()+"/v1/chat/completions", strings.NewReader(string(raw)))
	if err != nil {
		return errUpstream(0, err.Error())
	}
	for k, v := range c.oidcHeaders(t) {
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	cl, err := c.httpFor(acc)
	if err != nil {
		return errUpstream(0, err.Error())
	}
	resp, err := cl.Do(httpReq)
	if err != nil {
		return errUpstream(0, "network: "+err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return c.mapHTTPError(resp.StatusCode, resp.Header, readBody(resp.Body, 64<<10))
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	done := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			done = true
			break
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(data), &obj); err != nil {
			continue
		}
		if e, ok := obj["error"].(map[string]any); ok {
			return errUpstream(0, fmt.Sprint(e["message"]))
		}
		choices, _ := obj["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if content, ok := delta["content"].(string); ok && content != "" {
			if err := emit(Event{Kind: "delta", Text: content}); err != nil {
				return err
			}
		}
		if reasoning, ok := delta["reasoning_content"].(string); ok && reasoning != "" {
			if err := emit(Event{Kind: "reasoning", Text: reasoning}); err != nil {
				return err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return errUpstream(0, "stream read: "+err.Error())
	}
	if !done {
		return errUpstream(0, "stream ended before [DONE]")
	}
	return nil
}

type deviceAuthResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int64  `json:"expires_in"`
	Interval                int64  `json:"interval"`
}

func RunDeviceLogin(ctx context.Context, store *Store, label, issuer, clientID string, out io.Writer) error {
	return runDeviceLogin(ctx, store, label, issuer, clientID, 0, out)
}

func runDeviceLogin(ctx context.Context, store *Store, label, issuer, clientID string, intervalOverride time.Duration, out io.Writer) error {
	if issuer == "" {
		issuer = defaultOidcIssuer
	}
	if clientID == "" {
		clientID = defaultOidcClientID
	}
	md, err := discoverOIDC(ctx, issuer)
	if err != nil {
		return err
	}
	if md.DeviceAuthorizationEndpoint == "" {
		return fmt.Errorf("issuer %s does not support the device authorization flow", issuer)
	}
	form := url.Values{
		"client_id": {clientID},
		"scope":     {defaultOidcScope},
		"audience":  {defaultOidcAudience},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, md.DeviceAuthorizationEndpoint,
		strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("device authorization: %w", err)
	}
	defer resp.Body.Close()
	body := readBody(resp.Body, 1<<20)
	if resp.StatusCode != http.StatusOK {
		var e tokenResponse
		_ = json.Unmarshal([]byte(body), &e)
		msg := e.ErrorDescription
		if msg == "" {
			msg = e.Error
		}
		if msg == "" {
			msg = truncate(body, 200)
		}
		return fmt.Errorf("device authorization failed (HTTP %d): %s", resp.StatusCode, msg)
	}
	var da deviceAuthResponse
	if err := json.Unmarshal([]byte(body), &da); err != nil || da.DeviceCode == "" || da.UserCode == "" {
		return fmt.Errorf("device authorization response is invalid")
	}

	verifyURL := da.VerificationURIComplete
	if verifyURL == "" {
		verifyURL = da.VerificationURI
	}
	fmt.Fprintf(out, "Sign in at: %s\n", verifyURL)
	fmt.Fprintf(out, "Code: %s\n", da.UserCode)
	fmt.Fprintln(out, "Waiting for authorization...")
	openBrowser(verifyURL)

	interval := time.Duration(da.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if intervalOverride > 0 {
		interval = intervalOverride
	}
	deadline := time.Now().Add(time.Duration(da.ExpiresIn) * time.Second)
	if da.ExpiresIn <= 0 {
		deadline = time.Now().Add(15 * time.Minute)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("device code expired; run --login again")
		}
		tr, wait, slow, err := pollDeviceToken(ctx, md.TokenEndpoint, clientID, da.DeviceCode)
		if err != nil {
			return err
		}
		if wait {
			if slow {
				interval += 5 * time.Second
			}
			continue
		}
		tokens := &OidcTokens{
			AccessToken:  tr.AccessToken,
			IDToken:      tr.IDToken,
			RefreshToken: tr.RefreshToken,
			ExpiresAt:    time.Now().Unix() + tr.ExpiresIn,
			Scope:        tr.Scope,
			Issuer:       md.Issuer,
			ClientID:     clientID,
		}
		if label == "" && md.UserinfoEndpoint != "" {
			if email := fetchUserinfo(ctx, md.UserinfoEndpoint, tokens.AccessToken); email != "" {
				label = email
			}
		}
		acc, err := store.AddOidc(label, tokens)
		if err != nil {
			return fmt.Errorf("saving account: %w", err)
		}
		fmt.Fprintf(out, "Login OK. Saved account %q (%s, type oidc).\n", acc.Label, acc.ID)
		return nil
	}
}

func pollDeviceToken(ctx context.Context, endpoint, clientID, deviceCode string) (*tokenResponse, bool, bool, error) {
	form := url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {deviceCode},
		"client_id":   {clientID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, false, false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, false, false, fmt.Errorf("token poll: %w", err)
	}
	defer resp.Body.Close()
	body := readBody(resp.Body, 1<<20)
	var tr tokenResponse
	_ = json.Unmarshal([]byte(body), &tr)
	if resp.StatusCode == http.StatusOK {
		if tr.AccessToken == "" {
			return nil, false, false, fmt.Errorf("token response missing access_token")
		}
		return &tr, false, false, nil
	}
	switch tr.Error {
	case "authorization_pending":
		return nil, true, false, nil
	case "slow_down":
		return nil, true, true, nil
	case "access_denied":
		return nil, false, false, fmt.Errorf("sign-in was denied")
	case "expired_token":
		return nil, false, false, fmt.Errorf("device code expired; run --login again")
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, true, true, nil
	}
	return nil, false, false, fmt.Errorf("token poll failed (HTTP %d): %s", resp.StatusCode, truncate(body, 200))
}

func fetchUserinfo(ctx context.Context, endpoint, accessToken string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var info map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return ""
	}
	for _, k := range []string{"email", "preferred_username", "name"} {
		if v, ok := info[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func openBrowser(u string) {
	if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	_ = cmd.Start()
}
