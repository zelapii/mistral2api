package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const chatHomeURL = "https://chat.mistral.ai/chat"

func (c *Client) openChatPage(ctx context.Context, acc *Account) (*Page, error) {
	if c.Browser == nil {
		return nil, errUpstream(0, "browser is not configured")
	}
	page, err := c.Browser.NewPage()
	if err != nil {
		return nil, errUpstream(0, "browser: "+err.Error())
	}
	if err := page.SetUserAgent(); err != nil {
		page.Close()
		return nil, errUpstream(0, "browser: "+err.Error())
	}
	if err := page.SetCookies(acc.Cookies); err != nil {
		page.Close()
		return nil, errUpstream(0, "browser: "+err.Error())
	}
	if err := page.Navigate(chatHomeURL); err != nil {
		page.Close()
		return nil, errUpstream(0, "browser: "+err.Error())
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		select {
		case <-ctx.Done():
			page.Close()
			return nil, ctx.Err()
		default:
		}
		raw, err := page.Evaluate(`JSON.stringify({url: location.href, ready: document.readyState, title: document.title, text: (document.body && document.body.innerText || "").slice(0, 300)})`, 30*time.Second)
		if err == nil {
			var snap struct {
				URL   string `json:"url"`
				Ready string `json:"ready"`
				Title string `json:"title"`
				Text  string `json:"text"`
			}
			_ = json.Unmarshal([]byte(asString(raw)), &snap)
			challenge := strings.Contains(snap.Title, "Just a moment") ||
				strings.Contains(snap.Text, "Just a moment") ||
				strings.Contains(snap.Text, "Checking your browser")
			switch {
			case challenge:

			case strings.Contains(snap.URL, "auth.mistral.ai"):
				page.Close()
				return nil, errAuth(401, "session expired: redirected to auth.mistral.ai")
			case snap.Ready == "complete" && strings.HasPrefix(snap.URL, "https://chat.mistral.ai"):
				return page, nil
			}
		}
		if time.Now().After(deadline) {
			page.Close()
			return nil, &UpstreamError{Kind: "cloudflare", Message: "Cloudflare challenge did not pass within 90s"}
		}
		time.Sleep(700 * time.Millisecond)
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func (c *Client) validateBrowser(ctx context.Context, acc *Account) error {
	page, err := c.openChatPage(ctx, acc)
	if err != nil {
		return err
	}
	defer page.Close()
	raw, err := page.EvaluateAwait(`(async () => {
		const r = await fetch('/api/trpc/chat.last?batch=1&input=%7B%220%22%3A%7B%22json%22%3A%7B%22chatVisibility%22%3A%22private%22%2C%22chatPermission%22%3A%22write%22%2C%22direction%22%3A%22forward%22%2C%22limit%22%3A1%7D%7D%7D', {headers: {accept: 'application/json'}});
		return JSON.stringify({status: r.status});
	})()`, 60*time.Second)
	if err != nil {
		return errUpstream(0, "browser check: "+err.Error())
	}
	var res struct {
		Status int `json:"status"`
	}
	_ = json.Unmarshal([]byte(asString(raw)), &res)
	switch {
	case res.Status == 200:
		return nil
	case res.Status == 401 || res.Status == 403:
		return errAuth(res.Status, "session rejected by chat.mistral.ai")
	default:
		return errUpstream(res.Status, fmt.Sprintf("chat.mistral.ai returned HTTP %d", res.Status))
	}
}

func (c *Client) buildBrowserChatJS(req UpstreamRequest) string {
	if req.Features == nil {
		req.Features = []string{}
	}
	promptJSON, _ := json.Marshal(req.Prompt)
	modelJSON, _ := json.Marshal(req.Model)
	chatIDJSON, _ := json.Marshal(req.ChatID)
	featuresJSON, _ := json.Marshal(req.Features)
	callbacksJSON, _ := json.Marshal(supportedTaskCallbacks)
	tzJSON, _ := json.Marshal(timezoneOffset())
	filesJSON, _ := json.Marshal(toJSFiles(req.Files))
	return fmt.Sprintf(`(async () => {
  window.__m2a = {lines: [], done: false, error: null, chatId: null};
  const st = window.__m2a;
  const text = %s, model = %s, preset = %s, features = %s, callbacks = %s, filesIn = %s;
  const push = (l) => st.lines.push(l);
  const b64 = (s) => Uint8Array.from(atob(s), (ch) => ch.charCodeAt(0));
  const findKey = (v, key) => {
    if (v == null || typeof v !== 'object') return null;
    if (Array.isArray(v[key]) && v[key].length) return v[key];
    for (const k of Object.keys(v)) { const x = findKey(v[k], key); if (x) return x; }
    return null;
  };
  const messageFiles = [];
  for (const f of filesIn) {
    let url = null;
    try {
      const r = await fetch('/api/trpc/file.uploadFile?batch=1', {
        method: 'POST',
        headers: {'content-type': 'application/json', 'x-trpc-source': 'nextjs-react'},
        body: JSON.stringify({0: {json: {type: f.type, count: 1, includeReadUrl: true}}})
      });
      if (r.ok) {
        const j = await r.json();
        const urls = findKey(j, 'uploadURLs');
        if (urls && urls[0]) {
          const put = await fetch(urls[0], {method: 'PUT', headers: {'content-type': f.mime, 'x-ms-blob-type': 'BlockBlob'}, body: b64(f.data)});
          if (put.ok) url = urls[0];
        }
      }
    } catch (e) {}
    if (!url) {
      try {
        const fd = new FormData();
        fd.append('file', new Blob([b64(f.data)], {type: f.mime}), f.name);
        fd.append('type', f.type);
        const r = await fetch('/api/file', {method: 'POST', body: fd});
        const j = await r.json();
        if (j && j.url) url = j.url;
      } catch (e) {}
    }
    if (!url) { st.error = 'file upload failed: ' + f.name; st.done = true; return; }
    messageFiles.push({type: f.type, url, name: f.name});
  }
  const find = (v) => {
    if (v == null) return null;
    if (typeof v === 'object') {
      if (typeof v.chatId === 'string' && v.chatId) return v.chatId;
      if (v.chat && typeof v.chat.id === 'string' && v.chat.id) return v.chat.id;
      for (const k of Object.keys(v)) { const x = find(v[k]); if (x) return x; }
    }
    return null;
  };
  try {
    let chatId = preset, mode = 'append';
    if (!chatId) {
      const r = await fetch('/api/trpc/message.newChat?batch=1', {
        method: 'POST', headers: {'content-type': 'application/json'},
        body: JSON.stringify({0: {json: {content: text, files: messageFiles, features, integrations: [], libraries: [], projectId: null, productType: 'work'}}})
      });
      const j = await r.json();
      chatId = find(j); mode = 'start';
      if (!chatId) { st.error = 'newChat: ' + JSON.stringify(j).slice(0, 300); st.done = true; return; }
    }
    st.chatId = chatId;
    const body = {chatId, mode, model, boostMode: false,
      messageInput: [{type: 'text', text}], messageFiles, messageId: crypto.randomUUID(),
      features, libraries: [], integrations: [],
      clientPromptData: {currentDate: new Date().toISOString().slice(0, 10), userTimezone: %s},
      stableAnonymousIdentifier: crypto.randomUUID(),
      supportedTaskCallbacks: callbacks, disabledFeatures: []};
    const resp = await fetch('/api/chat', {method: 'POST', headers: {'content-type': 'application/json'}, body: JSON.stringify(body)});
    if (!resp.ok) { st.error = 'HTTP ' + resp.status + ': ' + (await resp.text()).slice(0, 300); st.done = true; return; }
    const reader = resp.body.getReader();
    const dec = new TextDecoder();
    let buf = '';
    for (;;) {
      const {done, value} = await reader.read();
      if (done) break;
      buf += dec.decode(value, {stream: true});
      let i;
      while ((i = buf.indexOf('\n')) >= 0) { push(buf.slice(0, i)); buf = buf.slice(i + 1); }
    }
    if (buf.trim()) push(buf);
    st.done = true;
  } catch (e) { st.error = String(e); st.done = true; }
})()`, promptJSON, modelJSON, chatIDJSON, featuresJSON, callbacksJSON, filesJSON, tzJSON)
}

func timezoneOffset() string {
	_, offset := time.Now().Zone()
	sign := "+"
	if offset < 0 {
		sign, offset = "-", -offset
	}
	return fmt.Sprintf("%s%02d:%02d", sign, offset/3600, (offset%3600)/60)
}

func classifyJSStreamError(msg string) error {
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "rate limit") || strings.Contains(low, "too many requests"):
		return errRate(60, msg)
	case strings.Contains(msg, "HTTP 401") || strings.Contains(msg, "HTTP 403"):
		return errAuth(401, msg)
	default:
		return errUpstream(0, msg)
	}
}

func (c *Client) chatStreamBrowser(ctx context.Context, acc *Account, req UpstreamRequest, emit func(Event) error) error {
	page, err := c.openChatPage(ctx, acc)
	if err != nil {
		return err
	}
	defer page.Close()
	if _, err := page.Evaluate(c.buildBrowserChatJS(req), 30*time.Second); err != nil {
		return errUpstream(0, "starting chat in browser: "+err.Error())
	}

	deadline := time.Now().Add(c.Timeout)
	if c.Timeout <= 0 {
		deadline = time.Now().Add(300 * time.Second)
	}
	st := newStreamState(req.ChatID)
	idx := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		raw, err := page.Evaluate(fmt.Sprintf(`JSON.stringify({done: !!(window.__m2a && window.__m2a.done), error: (window.__m2a && window.__m2a.error) || "", chatId: (window.__m2a && window.__m2a.chatId) || "", n: (window.__m2a && window.__m2a.lines.length) || 0, lines: (window.__m2a ? window.__m2a.lines.slice(%d) : [])})`, idx), 30*time.Second)
		if err != nil {
			return errUpstream(0, "browser poll: "+err.Error())
		}
		var snap struct {
			Done   bool     `json:"done"`
			Error  string   `json:"error"`
			ChatID string   `json:"chatId"`
			N      int      `json:"n"`
			Lines  []string `json:"lines"`
		}
		_ = json.Unmarshal([]byte(asString(raw)), &snap)
		if st.chatID == "" && snap.ChatID != "" {
			st.chatID = snap.ChatID
		}
		for _, line := range snap.Lines {
			err := handleStreamLine(line, st, emit)
			if err == errStreamDone {
				return nil
			}
			if err != nil {
				return err
			}
		}
		idx = snap.N
		if snap.Error != "" {
			return classifyJSStreamError(snap.Error)
		}
		if snap.Done {
			return nil
		}
		if time.Now().After(deadline) {
			return errUpstream(0, "chat timed out")
		}
		time.Sleep(120 * time.Millisecond)
	}
}
