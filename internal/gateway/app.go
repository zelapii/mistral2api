package gateway

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"time"
)

type Server struct {
	cfg    *Config
	store  *Store
	client Upstream
	pool   *Pool
	sem    chan struct{}
	mux    *http.ServeMux
}

func NewServer(cfg *Config, store *Store, client Upstream) *Server {
	s := &Server{
		cfg:    cfg,
		store:  store,
		client: client,
		pool:   NewPool(store),
		sem:    make(chan struct{}, cfg.MaxConcurrency),
		mux:    http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) Handler() http.Handler {
	return withCORS(s.mux)
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Max-Age", "600")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /readyz", s.handleReady)
	s.mux.HandleFunc("GET /v1/models", s.requireKey(s.handleModels))
	s.mux.HandleFunc("POST /v1/chat/completions", s.requireKey(s.handleChat))
	s.mux.HandleFunc("POST /v1/images/generations", s.requireKey(s.handleImages))

	s.mux.HandleFunc("GET /admin", s.handleAdminPage)
	s.mux.HandleFunc("GET /admin/", s.handleAdminPage)
	s.mux.HandleFunc("GET /admin/status", s.requireKey(s.handleStatus))
	s.mux.HandleFunc("GET /admin/accounts", s.requireKey(s.handleAccountsList))
	s.mux.HandleFunc("POST /admin/accounts", s.requireKey(s.handleAccountsCreate))
	s.mux.HandleFunc("PATCH /admin/accounts/{id}", s.requireKey(s.handleAccountPatch))
	s.mux.HandleFunc("DELETE /admin/accounts/{id}", s.requireKey(s.handleAccountDelete))
	s.mux.HandleFunc("POST /admin/accounts/{id}/test", s.requireKey(s.handleAccountTest))
	s.mux.HandleFunc("POST /admin/accounts/{id}/cookies", s.requireKey(s.handleAccountCookies))
	s.mux.HandleFunc("POST /admin/accounts/{id}/clear-cooldown", s.requireKey(s.handleAccountClearCooldown))
	s.mux.HandleFunc("GET /admin/apikey", s.requireKey(s.handleAPIKey))
	s.mux.HandleFunc("GET /admin/extension", s.requireKey(s.handleExtensionZip))
	s.mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/admin", http.StatusFound)
	})
}

func (s *Server) keyFrom(r *http.Request) string {
	if v := r.Header.Get("x-api-key"); v != "" {
		return v
	}
	if v := r.Header.Get("Authorization"); strings.HasPrefix(v, "Bearer ") {
		return strings.TrimPrefix(v, "Bearer ")
	}
	if strings.HasPrefix(r.URL.Path, "/admin") {
		return r.URL.Query().Get("key")
	}
	return ""
}

func (s *Server) requireKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.APIKey != "" && s.keyFrom(r) != s.cfg.APIKey {
			writeAPIError(w, http.StatusUnauthorized, "invalid_request_error", "invalid API key")
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func errorType(status int) string {
	switch {
	case status == 404:
		return "not_found_error"
	case status == 429:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

func writeAPIError(w http.ResponseWriter, status int, typ, msg string) {
	if typ == "" {
		typ = errorType(status)
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": typ, "param": nil, "code": status},
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "time": time.Now().Unix()})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	usable := s.store.CountUsable(time.Now())
	status := "ready"
	code := http.StatusOK
	if usable == 0 {
		status = "no_account"
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{"status": status, "usable_accounts": usable})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	now := time.Now().Unix()
	data := make([]map[string]any, 0, len(leChatModels))
	for _, m := range leChatModels {
		data = append(data, map[string]any{
			"id": m, "object": "model", "created": now, "owned_by": "mistral",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

type ChatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

type chatRequest struct {
	Model         string        `json:"model"`
	Messages      []ChatMessage `json:"messages"`
	Stream        bool          `json:"stream"`
	MaxTokens     int           `json:"max_tokens"`
	Temperature   *float64      `json:"temperature"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Tools           []ToolDef       `json:"tools"`
	ToolChoice      json.RawMessage `json:"tool_choice"`
	ReasoningEffort string          `json:"reasoning_effort"`
	Thinking        *bool           `json:"thinking"`
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20))
	if err := dec.Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "", "invalid JSON body: "+err.Error())
		return
	}
	if len(req.Messages) == 0 {
		writeAPIError(w, http.StatusBadRequest, "", "messages is required")
		return
	}
	msgs := make([]PromptMessage, 0, len(req.Messages)+1)
	for _, m := range req.Messages {
		text := ChatMessageText(m)
		if text == "" && m.Role != "assistant" {
			continue
		}
		msgs = append(msgs, PromptMessage{Role: m.Role, Content: text})
	}
	if instr := ToolInstructions(req.Tools, req.ToolChoice); instr != "" {
		msgs = append([]PromptMessage{{Role: "system", Content: instr}}, msgs...)
	}
	files, err := ExtractFiles(req.Messages)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "", "invalid file attachment: "+err.Error())
		return
	}
	prompt := BuildPrompt(msgs)
	model := ResolveModel(req.Model)

	upReq := UpstreamRequest{
		Prompt:   prompt,
		Messages: msgs,
		Model:    model,
		ChatID:   r.Header.Get("X-Mistral-Chat-Id"),
		Files:    files,
	}
	wantThink := r.Header.Get("X-Mistral-Reasoning") == "1" ||
		(req.ReasoningEffort != "" && req.ReasoningEffort != "none") ||
		(req.Thinking != nil && *req.Thinking)
	if wantThink {
		upReq.Features = append(upReq.Features, "beta-reasoning")
	}
	if r.Header.Get("X-Mistral-Websearch") == "1" {
		upReq.Features = append(upReq.Features, "beta-websearch")
	}

	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-r.Context().Done():
		return
	}

	includeUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	exclude := map[string]bool{}
	var lastErr error
	const maxAttempts = 3

	for attempt := 0; attempt < maxAttempts; attempt++ {
		acc, release, err := s.pool.Acquire(r.Context(), exclude)
		if err != nil {
			s.writeAcquireError(w, r, err, lastErr)
			return
		}
		if req.Stream {
			started, err := s.streamAttempt(w, r, acc, upReq, model, includeUsage, req.Tools)
			release()
			if err == nil {
				return
			}
			if started {
				return
			}
			lastErr = err
			if !s.classify(acc, err, exclude) {
				writeAPIError(w, http.StatusBadGateway, "", err.Error())
				return
			}
			continue
		}
		res, err := s.completeAttempt(r.Context(), acc, upReq)
		release()
		if err == nil {
			text := res.Text + ImageMarkdown(res.Images)
			s.writeCompletion(w, model, text, res.Reasoning, prompt, req.Tools)
			return
		}
		lastErr = err
		if !s.classify(acc, err, exclude) {
			writeAPIError(w, http.StatusBadGateway, "", err.Error())
			return
		}
	}
	s.writeAcquireError(w, r, ErrNoAccount, lastErr)
}

func (s *Server) classify(acc *Account, err error, exclude map[string]bool) bool {
	ue, ok := AsUpstreamError(err)
	if !ok {
		s.store.Mark(acc.ID, true, "last error: "+truncate(err.Error(), 120))
		return false
	}
	switch ue.Kind {
	case "auth":
		s.store.Mark(acc.ID, false, "session expired")
		exclude[acc.ID] = true
		return true
	case "rate_limit":
		s.store.SetCooldown(acc.ID, ue.RetryAfter, "rate limit")
		exclude[acc.ID] = true
		return true
	default:
		s.store.Mark(acc.ID, true, "last error: "+truncate(ue.Message, 120))
		return false
	}
}

func (s *Server) writeAcquireError(w http.ResponseWriter, r *http.Request, err, lastErr error) {
	var cooling *AllCoolingError
	if errors.As(err, &cooling) || errors.As(lastErr, &cooling) {
		if cooling.Until > 0 {
			retry := int(cooling.Until - time.Now().Unix())
			if retry < 1 {
				retry = 1
			}
			w.Header().Set("Retry-After", fmt.Sprintf("%d", retry))
		}
		writeAPIError(w, http.StatusTooManyRequests, "", cooling.Error())
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	if lastErr != nil {
		writeAPIError(w, http.StatusBadGateway, "", lastErr.Error())
		return
	}
	writeAPIError(w, http.StatusServiceUnavailable, "", err.Error())
}

type genResult struct {
	Text      string
	Reasoning string
	Images    []string
}

// ImageMarkdown renders generated images the way the Le Chat web app copies
// them into text.
func ImageMarkdown(images []string) string {
	if len(images) == 0 {
		return ""
	}
	var b strings.Builder
	for _, u := range images {
		b.WriteString("\n\n![image](")
		b.WriteString(u)
		b.WriteString(")")
	}
	return b.String()
}

func (s *Server) completeAttempt(ctx context.Context, acc *Account, upReq UpstreamRequest) (genResult, error) {
	var res genResult
	var text, reasoning strings.Builder
	err := s.client.ChatStream(ctx, acc, upReq, func(ev Event) error {
		switch ev.Kind {
		case "delta":
			text.WriteString(ev.Text)
		case "reasoning":
			reasoning.WriteString(ev.Text)
		case "image":
			res.Images = append(res.Images, ev.Text)
		}
		return nil
	})
	res.Text, res.Reasoning = text.String(), reasoning.String()
	return res, err
}

type imagesRequest struct {
	Prompt         string `json:"prompt"`
	Model          string `json:"model"`
	N              int    `json:"n"`
	Size           string `json:"size"`
	ResponseFormat string `json:"response_format"`
}

func imageSizeHint(size string) string {
	switch size {
	case "1024x1024", "512x512", "256x256":
		return " Use a 1:1 square aspect ratio."
	case "1792x1024", "1344x768":
		return " Use a 16:9 landscape aspect ratio."
	case "1024x1792", "768x1344":
		return " Use a 9:16 portrait aspect ratio."
	}
	var w, h int
	if _, err := fmt.Sscanf(size, "%dx%d", &w, &h); err == nil && w > 0 && h > 0 {
		switch {
		case w == h:
			return " Use a 1:1 square aspect ratio."
		case w > h:
			return " Use a landscape aspect ratio."
		default:
			return " Use a portrait aspect ratio."
		}
	}
	return ""
}

func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	var req imagesRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "", "invalid JSON body: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		writeAPIError(w, http.StatusBadRequest, "", "prompt is required")
		return
	}
	n := req.N
	if n < 1 {
		n = 1
	}
	if n > 4 {
		n = 4
	}
	prompt := "Create an image: " + req.Prompt + "." + imageSizeHint(req.Size) +
		" Use the image generation tool and return the generated image."
	upReq := UpstreamRequest{Prompt: prompt, Model: ResolveModel(req.Model)}

	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-r.Context().Done():
		return
	}

	exclude := map[string]bool{}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		acc, release, err := s.pool.Acquire(r.Context(), exclude)
		if err != nil {
			s.writeAcquireError(w, r, err, lastErr)
			return
		}
		res, err := s.completeAttempt(r.Context(), acc, upReq)
		release()
		if err == nil {
			images := res.Images
			if len(images) == 0 {
				writeAPIError(w, http.StatusBadGateway, "",
					"the model did not generate an image: "+truncate(res.Text, 300))
				return
			}
			if len(images) > n {
				images = images[:n]
			}
			data := make([]map[string]any, 0, len(images))
			for _, u := range images {
				if req.ResponseFormat == "b64_json" {
					if b64, err := fetchAsBase64(r.Context(), u, acc); err == nil {
						data = append(data, map[string]any{"b64_json": b64})
						continue
					}
				}
				data = append(data, map[string]any{"url": u})
			}
			writeJSON(w, http.StatusOK, map[string]any{"created": time.Now().Unix(), "data": data})
			return
		}
		lastErr = err
		if !s.classify(acc, err, exclude) {
			writeAPIError(w, http.StatusBadGateway, "", err.Error())
			return
		}
	}
	s.writeAcquireError(w, r, ErrNoAccount, lastErr)
}

// fetchAsBase64 downloads a generated image so it can be returned inline.
func fetchAsBase64(ctx context.Context, imageURL string, acc *Account) (string, error) {
	cl, err := http.DefaultClient, error(nil)
	if acc != nil {
		tr, terr := transportFor(acc.Proxy)
		if terr == nil {
			cl = &http.Client{Transport: tr, Timeout: 60 * time.Second}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := cl.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 30<<20))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

func (s *Server) writeCompletion(w http.ResponseWriter, model, text, reasoning, prompt string, tools []ToolDef) {
	usage := s.usage(prompt, text)
	message := map[string]any{"role": "assistant", "content": text}
	if reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	finish := "stop"
	if len(tools) > 0 {
		if calls, remaining := ParseToolCalls(text); len(calls) > 0 {
			message["tool_calls"] = calls
			if remaining != "" {
				message["content"] = remaining
			} else {
				message["content"] = nil
			}
			finish = "tool_calls"
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl-" + randHex(8),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
		}},
		"usage": usage,
	})
}

// ChatMessageText flattens one OpenAI message, including tool results and
// assistant tool calls, into the text sent upstream.
func ChatMessageText(m ChatMessage) string {
	text := ContentText(m.Content)
	switch m.Role {
	case "tool":
		label := "[Tool result]"
		if m.Name != "" {
			label = "[Tool result: " + m.Name + "]"
		}
		return label + "\n" + text
	case "assistant":
		if rendered := renderToolCalls(m.ToolCalls); rendered != "" {
			if text != "" {
				return text + "\n" + rendered
			}
			return rendered
		}
	}
	return text
}

func renderToolCalls(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var calls []struct {
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &calls) != nil {
		return ""
	}
	var parts []string
	for _, call := range calls {
		parts = append(parts, fmt.Sprintf("[Called tool %s(%s)]", call.Function.Name, call.Function.Arguments))
	}
	return strings.Join(parts, "\n")
}

func (s *Server) usage(prompt, completion string) map[string]any {
	p, c := 0, 0
	if s.cfg.EstimateUsage {
		p, c = EstimateTokens(prompt), EstimateTokens(completion)
	}
	return map[string]any{"prompt_tokens": p, "completion_tokens": c, "total_tokens": p + c}
}

func (s *Server) streamAttempt(w http.ResponseWriter, r *http.Request, acc *Account, upReq UpstreamRequest, model string, includeUsage bool, tools []ToolDef) (bool, error) {
	flusher, _ := w.(http.Flusher)
	id := "chatcmpl-" + randHex(8)
	created := time.Now().Unix()
	started := false
	var full strings.Builder

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")

	writeChunk := func(delta map[string]any, finish any) {
		choice := map[string]any{"index": 0, "delta": delta, "finish_reason": finish}
		payload := map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created,
			"model": model, "choices": []any{choice},
		}
		b, _ := json.Marshal(payload)
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	start := func() {
		if started {
			return
		}
		started = true
		writeChunk(map[string]any{"role": "assistant", "content": ""}, nil)
	}

	var tp *ToolStreamParser
	if len(tools) > 0 {
		tp = NewToolStreamParser()
	}
	toolIndex := 0
	emitText := func(txt string) {
		if txt == "" {
			return
		}
		start()
		full.WriteString(txt)
		writeChunk(map[string]any{"content": txt}, nil)
	}
	emitCalls := func(calls []ToolCall) {
		for _, call := range calls {
			start()
			writeChunk(map[string]any{"tool_calls": []any{map[string]any{
				"index": toolIndex, "id": call.ID, "type": "function",
				"function": map[string]any{"name": call.Function.Name, "arguments": call.Function.Arguments},
			}}}, nil)
			toolIndex++
		}
	}

	err := s.client.ChatStream(r.Context(), acc, upReq, func(ev Event) error {
		switch ev.Kind {
		case "delta":
			if tp != nil {
				txt, calls := tp.Feed(ev.Text)
				emitText(txt)
				emitCalls(calls)
			} else {
				emitText(ev.Text)
			}
		case "reasoning":
			start()
			writeChunk(map[string]any{"reasoning_content": ev.Text}, nil)
		case "image":
			emitText(ImageMarkdown([]string{ev.Text}))
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	})
	if err != nil {
		if started {
			b, _ := json.Marshal(map[string]any{"error": map[string]any{
				"message": err.Error(), "type": errorType(http.StatusBadGateway),
			}})
			fmt.Fprintf(w, "data: %s\n\n", b)
			fmt.Fprint(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
		return started, err
	}
	if tp != nil {
		txt, calls := tp.Flush()
		emitText(txt)
		emitCalls(calls)
	}
	finish := any("stop")
	if toolIndex > 0 {
		finish = "tool_calls"
	}
	start()
	writeChunk(map[string]any{}, finish)
	if includeUsage {
		usage := s.usage(upReq.Prompt, full.String())
		payload := map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created,
			"model": model, "choices": []any{}, "usage": usage,
		}
		b, _ := json.Marshal(payload)
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return started, nil
}

func (s *Server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/admin" && r.URL.Path != "/admin/" {
		http.NotFound(w, r)
		return
	}
	data, err := embedded.ReadFile("static/admin.html")
	if err != nil {
		http.Error(w, "admin page missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	accounts := s.store.List()
	pub := make([]map[string]any, 0, len(accounts))
	for _, a := range accounts {
		pub = append(pub, a.Public())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts":    pub,
		"stats":       s.store.Stats(),
		"upstream":    s.cfg.UpstreamBase,
		"concurrency": s.cfg.MaxConcurrency,
		"time":        time.Now().Unix(),
	})
}

func (s *Server) handleAccountsList(w http.ResponseWriter, r *http.Request) {
	accounts := s.store.List()
	pub := make([]map[string]any, 0, len(accounts))
	for _, a := range accounts {
		pub = append(pub, a.Public())
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": pub})
}

func ParseCookieText(text string) map[string]string {
	text = strings.TrimSpace(text)
	text = strings.TrimPrefix(text, "Cookie:")
	cookies := map[string]string{}
	for _, part := range strings.Split(text, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, val, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		cookies[name] = strings.TrimSpace(val)
	}
	return cookies
}

type importItem struct {
	Label   string
	Cookie  string
	Cookies map[string]string
	Proxy   *ProxyConfig
}

func parseImportItem(m map[string]any) importItem {
	item := importItem{Label: stringOf(m["label"])}
	if v := stringOf(m["cookie"]); v != "" {
		item.Cookie = v
	} else if v := stringOf(m["cookie_header"]); v != "" {
		item.Cookie = v
	}
	if cm, ok := m["cookies"].(map[string]any); ok {
		item.Cookies = map[string]string{}
		for k, v := range cm {
			item.Cookies[k] = fmt.Sprint(v)
		}
	}
	if pm, ok := m["proxy"].(map[string]any); ok {
		if p, err := ParseProxy(stringOf(pm["server"]), stringOf(pm["username"]), stringOf(pm["password"])); err == nil {
			item.Proxy = p
		}
	}
	return item
}

func (s *Server) handleAccountsCreate(w http.ResponseWriter, r *http.Request) {
	var body any
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	if err := dec.Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON: " + err.Error()})
		return
	}
	var items []importItem
	switch v := body.(type) {
	case []any:
		for _, entry := range v {
			if m, ok := entry.(map[string]any); ok {
				items = append(items, parseImportItem(m))
			}
		}
	case map[string]any:
		if batch := stringOf(v["batch"]); batch != "" {
			for _, line := range strings.Split(batch, "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				label, cookie := "", line
				if i := strings.Index(line, "|"); i >= 0 {
					label = strings.TrimSpace(line[:i])
					cookie = strings.TrimSpace(line[i+1:])
				}
				items = append(items, importItem{Label: label, Cookie: cookie})
			}
		} else {
			items = append(items, parseImportItem(v))
		}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "expected an object or array"})
		return
	}
	if len(items) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "nothing to import"})
		return
	}
	var created []map[string]any
	for _, item := range items {
		cookies := item.Cookies
		if len(cookies) == 0 {
			cookies = ParseCookieText(item.Cookie)
		}
		if len(cookies) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "no cookies found in item"})
			return
		}
		acc, err := s.store.Add(item.Label, cookies, item.Proxy)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		created = append(created, acc.Public())
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": created})
}

func (s *Server) handleAccountPatch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var patch map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON: " + err.Error()})
		return
	}
	acc, found, err := s.store.Update(id, patch)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "account not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acc.Public()})
}

func (s *Server) handleAccountDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.pool.Busy(id) {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "account is busy"})
		return
	}
	if !s.store.Delete(id) {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "account not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAccountTest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	acc := s.store.Get(id)
	if acc == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "account not found"})
		return
	}
	if s.pool.Busy(id) {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "account is busy"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	err := s.client.Validate(ctx, acc)
	if err == nil {
		s.store.Mark(id, true, "session ok")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "session ok"})
		return
	}
	if ue, ok := AsUpstreamError(err); ok && ue.Kind == "auth" {
		s.store.Mark(id, false, "session expired")
	} else {
		s.store.Mark(id, true, "check failed: "+truncate(err.Error(), 120))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
}

func (s *Server) handleAccountCookies(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Cookie  string            `json:"cookie"`
		Cookies map[string]string `json:"cookies"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON"})
		return
	}
	cookies := body.Cookies
	if len(cookies) == 0 {
		cookies = ParseCookieText(body.Cookie)
	}
	if len(cookies) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "no cookies"})
		return
	}
	acc, found, err := s.store.Update(id, map[string]any{"cookies": cookies})
	if err != nil || !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "account not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acc.Public()})
}

func (s *Server) handleAccountClearCooldown(w http.ResponseWriter, r *http.Request) {
	if !s.store.ClearCooldown(r.PathValue("id")) {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "account not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAPIKey(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"api_key": s.cfg.APIKey})
}

func (s *Server) handleExtensionZip(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="mistral2api-extension.zip"`)
	zw := zip.NewWriter(w)
	defer zw.Close()
	fs.WalkDir(embedded, "extension", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		data, err := embedded.ReadFile(path)
		if err != nil {
			return nil
		}
		name := strings.TrimPrefix(path, "extension/")
		f, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		return err
	})
}

func (s *Server) KeepaliveLoop(ctx context.Context) {
	if s.cfg.KeepaliveEvery <= 0 {
		return
	}
	ticker := time.NewTicker(s.cfg.KeepaliveEvery)
	defer ticker.Stop()
	s.keepalivePass(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.keepalivePass(ctx)
		}
	}
}

func (s *Server) keepalivePass(ctx context.Context) {
	for _, acc := range s.store.List() {
		if !acc.Enabled {
			continue
		}
		staleOidc := acc.Kind() == "oidc" && acc.Tokens != nil && !tokenFresh(acc.Tokens)
		if !staleOidc && acc.CheckedAt > 0 && time.Since(time.Unix(acc.CheckedAt, 0)) < 6*time.Hour {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := s.client.Validate(cctx, acc)
		cancel()
		if err == nil {
			s.store.Mark(acc.ID, true, "keepalive ok")
		} else if ue, ok := AsUpstreamError(err); ok && ue.Kind == "auth" {
			s.store.Mark(acc.ID, false, "session expired")
		} else {
			log.Printf("keepalive %s: %v", acc.ID, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
