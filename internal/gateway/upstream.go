package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Event struct {
	Kind   string
	Text   string
	ChatID string
}

type UpstreamRequest struct {
	Prompt   string
	Messages []PromptMessage
	Model    string
	ChatID   string
	Features []string
	Files    []InlineFile
}

type Upstream interface {
	Validate(ctx context.Context, acc *Account) error
	ChatStream(ctx context.Context, acc *Account, req UpstreamRequest, emit func(Event) error) error
}

type UpstreamError struct {
	Kind       string
	Status     int
	RetryAfter int
	Message    string
}

func (e *UpstreamError) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("%s (%d): %s", e.Kind, e.Status, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Kind, e.Message)
}

func errAuth(status int, msg string) *UpstreamError {
	return &UpstreamError{Kind: "auth", Status: status, Message: msg}
}

func errRate(retry int, msg string) *UpstreamError {
	return &UpstreamError{Kind: "rate_limit", Status: 429, RetryAfter: retry, Message: msg}
}

func errUpstream(status int, msg string) *UpstreamError {
	return &UpstreamError{Kind: "error", Status: status, Message: msg}
}

type Client struct {
	Base    string
	APIBase string
	Timeout time.Duration

	OnTokens      func(accountID string, tokens *OidcTokens)
	CurrentTokens func(accountID string) *OidcTokens

	Browser *Browser

	mu        sync.Mutex
	refreshMu map[string]*sync.Mutex
	https     map[string]*http.Client
	oidcMeta  map[string]*oidcMetadata
}

func NewClient(base string, timeout time.Duration) *Client {
	return &Client{
		Base:      base,
		APIBase:   "https://api.mistral.ai",
		Timeout:   timeout,
		https:     map[string]*http.Client{},
		oidcMeta:  map[string]*oidcMetadata{},
		refreshMu: map[string]*sync.Mutex{},
	}
}

func (c *Client) httpFor(acc *Account) (*http.Client, error) {
	key := acc.Proxy.Key()
	c.mu.Lock()
	defer c.mu.Unlock()
	if cl, ok := c.https[key]; ok {
		return cl, nil
	}
	tr, err := transportFor(acc.Proxy)
	if err != nil {
		return nil, err
	}
	cl := &http.Client{Transport: tr, Timeout: c.Timeout}
	c.https[key] = cl
	return cl, nil
}

const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

func cookieHeader(cookies map[string]string) string {
	parts := make([]string, 0, len(cookies))
	for k, v := range cookies {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, "; ")
}

func (c *Client) headers(acc *Account, referer string) map[string]string {
	h := map[string]string{
		"Cookie":     cookieHeader(acc.Cookies),
		"Origin":     c.Base,
		"Referer":    referer,
		"User-Agent": browserUA,
		"Accept":     "*/*",
	}
	if csrf := acc.Cookies["csrftoken"]; csrf != "" {
		h["X-CSRFTOKEN"] = csrf
	}
	return h
}

func applyHeaders(req *http.Request, h map[string]string) {
	for k, v := range h {
		req.Header.Set(k, v)
	}
}

func readBody(r io.Reader, limit int64) string {
	b, _ := io.ReadAll(io.LimitReader(r, limit))
	return string(b)
}

func looksLikeCloudflare(body string) bool {
	b := strings.ToLower(body)
	return strings.Contains(b, "just a moment") || strings.Contains(b, "cf-challenge") ||
		strings.Contains(b, "cloudflare") && strings.Contains(b, "challenge")
}

func (c *Client) mapHTTPError(status int, hdr http.Header, body string) error {
	snippet := strings.TrimSpace(body)
	if len(snippet) > 500 {
		snippet = snippet[:500]
	}
	if status == 401 || status == 403 {
		if looksLikeCloudflare(body) {
			return &UpstreamError{Kind: "cloudflare", Status: status,
				Message: "Cloudflare challenge (TLS fingerprint): " + snippet}
		}
		return errAuth(status, "session rejected: "+snippet)
	}
	if status == 429 {
		retry := 60
		if v := hdr.Get("Retry-After"); v != "" {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				retry = n
			}
		}
		return errRate(retry, "upstream rate limit")
	}
	return errUpstream(status, snippet)
}

func (c *Client) Validate(ctx context.Context, acc *Account) error {
	if acc.Kind() == "oidc" {
		return c.validateOIDC(ctx, acc)
	}
	if c.Browser != nil {
		return c.validateBrowser(ctx, acc)
	}
	cl, err := c.httpFor(acc)
	if err != nil {
		return errUpstream(0, err.Error())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/api/session", nil)
	if err != nil {
		return errUpstream(0, err.Error())
	}
	applyHeaders(req, c.headers(acc, c.Base+"/chat"))
	resp, err := cl.Do(req)
	if err != nil {
		return errUpstream(0, "network: "+err.Error())
	}
	defer resp.Body.Close()
	body := readBody(resp.Body, 64<<10)
	if resp.StatusCode >= 400 {
		return c.mapHTTPError(resp.StatusCode, resp.Header, body)
	}
	return nil
}

type newChatResp struct {
	ChatID string
}

func (c *Client) NewChat(ctx context.Context, acc *Account, text string, features []string) (string, error) {
	cl, err := c.httpFor(acc)
	if err != nil {
		return "", errUpstream(0, err.Error())
	}
	payload := map[string]any{
		"0": map[string]any{"json": map[string]any{
			"content": text, "files": []any{}, "features": features,
			"integrations": []any{}, "libraries": []any{}, "projectId": nil,
		}},
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.Base+"/api/trpc/message.newChat?batch=1", bytes.NewReader(body))
	if err != nil {
		return "", errUpstream(0, err.Error())
	}
	for k, v := range c.headers(acc, c.Base+"/chat") {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := cl.Do(req)
	if err != nil {
		return "", errUpstream(0, "network: "+err.Error())
	}
	defer resp.Body.Close()
	raw := readBody(resp.Body, 4<<20)
	if resp.StatusCode >= 400 {
		return "", c.mapHTTPError(resp.StatusCode, resp.Header, raw)
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return "", errUpstream(resp.StatusCode, "invalid newChat response: "+raw[:min(len(raw), 300)])
	}
	id := FindChatID(v)
	if id == "" {
		return "", errUpstream(resp.StatusCode, "newChat returned no chatId: "+raw[:min(len(raw), 300)])
	}
	return id, nil
}

var supportedTaskCallbacks = []string{
	"ask_user_question", "ask_user_confirmation", "enable_connector",
	"ask_retry_or_continue_rate_limit", "collect_workflow_input",
	"delegate_workflow_execution",
}

func (c *Client) buildChatBody(chatID, mode, model, text, messageID, anonID string, features []string) map[string]any {
	if features == nil {
		features = []string{}
	}
	return map[string]any{
		"chatId":    chatID,
		"mode":      mode,
		"model":     model,
		"boostMode": false,
		"messageInput": []any{
			map[string]any{"type": "text", "text": text},
		},
		"messageFiles":              []any{},
		"messageId":                 messageID,
		"features":                  features,
		"libraries":                 []any{},
		"integrations":              []any{},
		"clientPromptData":          map[string]any{"currentDate": time.Now().Format("2006-01-02"), "userTimezone": timezoneOffset()},
		"stableAnonymousIdentifier": anonID,
		"supportedTaskCallbacks":    supportedTaskCallbacks,
		"disabledFeatures":          []any{},
	}
}

func (c *Client) ChatStream(ctx context.Context, acc *Account, req UpstreamRequest, emit func(Event) error) error {
	if acc.Kind() == "oidc" {
		return c.chatStreamOIDC(ctx, acc, req, emit)
	}
	if c.Browser != nil {
		return c.chatStreamBrowser(ctx, acc, req, emit)
	}
	if len(req.Files) > 0 {
		return errUpstream(0, "file upload requires the browser transport (Chromium)")
	}
	chatID := req.ChatID
	mode := "append"
	if chatID == "" {
		id, err := c.NewChat(ctx, acc, req.Prompt, req.Features)
		if err != nil {
			return err
		}
		chatID, mode = id, "start"
	}
	cl, err := c.httpFor(acc)
	if err != nil {
		return errUpstream(0, err.Error())
	}
	body := c.buildChatBody(chatID, mode, req.Model, req.Prompt, newUUID(), newUUID(), req.Features)
	raw, _ := json.Marshal(body)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+"/api/chat", bytes.NewReader(raw))
	if err != nil {
		return errUpstream(0, err.Error())
	}
	for k, v := range c.headers(acc, c.Base+"/chat/"+chatID) {
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	resp, err := cl.Do(httpReq)
	if err != nil {
		return errUpstream(0, "network: "+err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return c.mapHTTPError(resp.StatusCode, resp.Header, readBody(resp.Body, 64<<10))
	}

	st := newStreamState(chatID)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	done := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		err := handleStreamLine(line, st, emit)
		if err == errStreamDone {
			done = true
			break
		}
		if err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return errUpstream(0, "stream read: "+err.Error())
	}
	if !done {
		return errUpstream(0, "stream ended before the done event")
	}
	return nil
}

var errStreamDone = errors.New("stream done")

func handleStreamLine(line string, st *streamState, emit func(Event) error) error {
	code, val, ok := ParseStreamLine(line)
	if !ok {
		return nil
	}
	switch code {
	case 7:
		if u := imageURLFrom(val); u != "" && !st.imageSeen[u] {
			st.imageSeen[u] = true
			return emit(Event{Kind: "image", Text: u})
		}
	case 0:
		if text, ok := val.(string); ok && text != "" {
			st.lastContent += text
			return emit(Event{Kind: "delta", Text: text, ChatID: st.chatID})
		}
	case 6:
		if retry, isRate := RateLimitInfo(val); isRate {
			return errRate(retry, "message rate limit reached")
		}
		msg := "unknown upstream error"
		if m := unwrapJSON(val); m != nil {
			if s, ok := m["message"].(string); ok {
				msg = s
			} else if s, ok := m["detail"].(string); ok {
				msg = s
			}
		}
		return errUpstream(0, msg)
	case 8:
		return errStreamDone
	case 12:
		if text, ok := val.(string); ok && text != "" {
			st.lastReasoning += text
			return emit(Event{Kind: "reasoning", Text: text, ChatID: st.chatID})
		}
	case 15:
		return st.handleStateUpdate(val, emit)
	}
	return nil
}

type streamState struct {
	messages      map[string]map[string]any
	lastContent   string
	lastReasoning string
	imageSeen     map[string]bool
	chatID        string
}

func newStreamState(chatID string) *streamState {
	return &streamState{messages: map[string]map[string]any{}, imageSeen: map[string]bool{}, chatID: chatID}
}

// imageURLFrom reads an image URL out of a direct stream part.
func imageURLFrom(v any) string {
	switch n := v.(type) {
	case string:
		if strings.HasPrefix(n, "http") || strings.HasPrefix(n, "data:image") {
			return n
		}
	case map[string]any:
		for _, k := range []string{"url", "imageUrl", "image_url", "src"} {
			if s, ok := n[k].(string); ok && s != "" {
				return s
			}
			if m, ok := n[k].(map[string]any); ok {
				if s, ok := m["url"].(string); ok && s != "" {
					return s
				}
			}
		}
	}
	return ""
}

// ExtractImages returns the image URLs carried by a patched message.
func ExtractImages(msg map[string]any) []string {
	chunks, ok := msg["contentChunks"].([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, ch := range chunks {
		m, ok := ch.(map[string]any)
		if !ok {
			continue
		}
		switch m["type"] {
		case "image_url", "image", "output_image":
			if u := imageURLFrom(m); u != "" {
				out = append(out, u)
			}
		}
	}
	return out
}

func (s *streamState) advance(last *string, full, kind string, emit func(Event) error) error {
	if full == *last {
		return nil
	}
	var delta string
	switch {
	case strings.HasPrefix(full, *last):
		delta = full[len(*last):]
	case strings.HasPrefix(*last, full):
		delta = ""
	default:
		delta = full[commonPrefixLen(full, *last):]
	}
	*last = full
	if delta == "" {
		return nil
	}
	return emit(Event{Kind: kind, Text: delta, ChatID: s.chatID})
}

func commonPrefixLen(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	i := 0
	for i < len(ra) && i < len(rb) && ra[i] == rb[i] {
		i++
	}
	return len(string(ra[:i]))
}

func (s *streamState) handleStateUpdate(val any, emit func(Event) error) error {
	v := unwrapJSON(val)
	if v == nil {
		return nil
	}
	switch v["type"] {
	case "bootstrap":
		if chat, ok := v["chat"].(map[string]any); ok {
			if id, ok := chat["id"].(string); ok && id != "" {
				s.chatID = id
			}
		}
	case "message":
		mid, _ := v["messageId"].(string)
		if mid == "" {
			return nil
		}
		if len(s.messages) >= 64 {
			s.messages = map[string]map[string]any{}
		}
		msg, ok := s.messages[mid]
		if !ok {
			msg = map[string]any{}
			s.messages[mid] = msg
		}
		if patches, ok := v["patches"].([]any); ok {
			ApplyPatches(msg, patches)
		}
		if _, has := msg["contentChunks"]; !has {
			if _, has := msg["content"].(string); !has {
				return nil
			}
		}
		content := ExtractText(msg)
		if err := s.advance(&s.lastContent, content, "delta", emit); err != nil {
			return err
		}
		reasoning := ExtractReasoning(msg)
		if err := s.advance(&s.lastReasoning, reasoning, "reasoning", emit); err != nil {
			return err
		}
		for _, u := range ExtractImages(msg) {
			if s.imageSeen[u] {
				continue
			}
			s.imageSeen[u] = true
			if err := emit(Event{Kind: "image", Text: u, ChatID: s.chatID}); err != nil {
				return err
			}
		}
	}
	return nil
}

func ParseStreamLine(line string) (int, any, bool) {
	line = strings.TrimSpace(line)
	idx := strings.IndexByte(line, ':')
	if idx < 0 {
		return 0, nil, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(line[:idx]))
	if err != nil {
		return 0, nil, false
	}
	rest := line[idx+1:]
	if i := strings.Index(rest, "__context__:"); i >= 0 {
		rest = rest[:i]
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return code, nil, true
	}
	var v any
	if err := json.Unmarshal([]byte(rest), &v); err != nil {
		return 0, nil, false
	}
	return code, v, true
}

func unwrapJSON(v any) map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	if inner, ok := m["json"].(map[string]any); ok {
		return inner
	}
	return m
}

func RateLimitInfo(v any) (int, bool) {
	m := unwrapJSON(v)
	if m == nil {
		return 0, false
	}
	retry := 0
	if n, ok := m["retryAfterSeconds"].(float64); ok {
		retry = int(n)
	}
	if cat, _ := m["category"].(string); cat == "rate_limit" {
		if retry > 0 {
			return retry, true
		}
		return 60, true
	}
	if msg, _ := m["message"].(string); strings.Contains(strings.ToLower(msg), "rate limit") {
		if retry > 0 {
			return retry, true
		}
		return 60, true
	}
	return 0, false
}

func FindChatID(v any) string {
	switch n := v.(type) {
	case map[string]any:
		if id, ok := n["chatId"].(string); ok && id != "" {
			return id
		}
		if chat, ok := n["chat"].(map[string]any); ok {
			if id, ok := chat["id"].(string); ok && id != "" {
				return id
			}
		}
		for _, child := range n {
			if id := FindChatID(child); id != "" {
				return id
			}
		}
	case []any:
		for _, child := range n {
			if id := FindChatID(child); id != "" {
				return id
			}
		}
	}
	return ""
}

func ExtractText(msg map[string]any) string {
	if s, ok := msg["content"].(string); ok && s != "" {
		return s
	}
	chunks, ok := msg["contentChunks"].([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, ch := range chunks {
		m, ok := ch.(map[string]any)
		if !ok || isReasoningChunk(m) {
			continue
		}
		if m["type"] == "text" {
			if t, ok := m["text"].(string); ok {
				b.WriteString(t)
			}
		}
	}
	return b.String()
}

func ExtractReasoning(msg map[string]any) string {
	var b strings.Builder
	if chunks, ok := msg["contentChunks"].([]any); ok {
		for _, ch := range chunks {
			m, ok := ch.(map[string]any)
			if !ok || !isReasoningChunk(m) {
				continue
			}
			if t, ok := m["text"].(string); ok {
				b.WriteString(t)
			}
		}
		return b.String()
	}
	if r, ok := msg["reasoning"].(string); ok {
		return r
	}
	return ""
}

func isReasoningChunk(m map[string]any) bool {
	ctx, ok := m["_context"].(map[string]any)
	if !ok {
		return false
	}
	t, _ := ctx["type"].(string)
	return t == "reasoning"
}

const maxPatchIndex = 100000

func ApplyPatches(doc map[string]any, patches []any) {
	for _, p := range patches {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		op, _ := pm["op"].(string)
		path, _ := pm["path"].(string)
		val := pm["value"]
		parts := splitPointer(path)
		if len(parts) == 0 {
			if (op == "replace" || op == "add") && val != nil {
				if m, ok := val.(map[string]any); ok {
					for k := range doc {
						delete(doc, k)
					}
					for k, v := range m {
						doc[k] = v
					}
				}
			}
			continue
		}

		patchNode(doc, parts, val, op)
	}
}

func splitPointer(path string) []string {
	path = strings.TrimPrefix(path, "/")
	if path == "" {
		return nil
	}
	parts := strings.Split(path, "/")
	for i, p := range parts {
		p = strings.ReplaceAll(p, "~1", "/")
		p = strings.ReplaceAll(p, "~0", "~")
		parts[i] = p
	}
	return parts
}

func patchNode(node any, parts []string, val any, op string) any {
	if len(parts) == 0 {
		switch op {
		case "append":
			if s, ok := node.(string); ok {
				if add, ok := val.(string); ok {
					return s + add
				}
			}
			return node
		case "remove":
			return nil
		default:
			return val
		}
	}
	seg, rest := parts[0], parts[1:]
	switch n := node.(type) {
	case map[string]any:
		child, exists := n[seg]
		if !exists {
			child = map[string]any{}
		}
		if op == "remove" && len(rest) == 0 {
			delete(n, seg)
			return n
		}
		n[seg] = patchNode(child, rest, val, op)
		return n
	case []any:
		if seg == "-" {
			if op != "add" {
				return n
			}
			if len(rest) == 0 {
				return append(n, val)
			}
			return append(n, patchNode(nil, rest, val, op))
		}
		idx, err := strconv.Atoi(seg)
		if err != nil || idx < 0 || idx > maxPatchIndex {
			return n
		}
		if idx >= len(n) {
			if op != "add" {
				return n
			}
			for len(n) <= idx {
				n = append(n, nil)
			}
		}
		if op == "remove" && len(rest) == 0 {
			return append(n[:idx], n[idx+1:]...)
		}
		n[idx] = patchNode(n[idx], rest, val, op)
		return n
	default:
		if len(rest) == 0 && op == "append" {
			if s, ok := node.(string); ok {
				if add, ok := val.(string); ok {
					return s + add
				}
			}
		}
		return node
	}
}

func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	dst := make([]byte, 36)
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst)
}

func AsUpstreamError(err error) (*UpstreamError, bool) {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		return ue, true
	}
	return nil, false
}
