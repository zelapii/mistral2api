package mistral2api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Browser struct {
	cfg *Config

	mu     sync.Mutex
	proc   *exec.Cmd
	root   *CDP
	port   int
	logger io.Closer
	uaVer  string
}

func NewBrowser(cfg *Config) *Browser { return &Browser{cfg: cfg} }

func cdpHTTPJSON(url string) (map[string]any, error) {
	cl := &http.Client{Timeout: 5 * time.Second}
	resp, err := cl.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *Browser) Start() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.startLocked()
}

func (b *Browser) startLocked() error {
	port := b.cfg.CDPPort
	versionURL := fmt.Sprintf("http://127.0.0.1:%d/json/version", port)
	if v, err := cdpHTTPJSON(versionURL); err == nil {
		wsURL, _ := v["webSocketDebuggerUrl"].(string)
		if wsURL != "" {
			root, err := DialCDP(wsURL, 180*time.Second)
			if err == nil {
				b.root, b.port = root, port
				if br, ok := v["Browser"].(string); ok {
					b.uaVer = strings.TrimPrefix(br, "Chrome/")
				}
				return nil
			}
		}
	}

	for _, name := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
		_ = os.Remove(filepath.Join(b.cfg.ProfileDir, name))
	}
	args := []string{
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-blink-features=AutomationControlled",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--remote-allow-origins=*",
		"--user-data-dir=" + b.cfg.ProfileDir,
		"about:blank",
	}
	if !b.cfg.Headless {
		args = args[1:]
	}
	cmd := exec.Command(b.cfg.Chromium, args...)
	logPath := filepath.Join(b.cfg.DataDir, "chromium.log")
	logFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if logFile != nil {
		cmd.Stdout, cmd.Stderr = logFile, logFile
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting Chromium (%s): %w", b.cfg.Chromium, err)
	}
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if v, err := cdpHTTPJSON(versionURL); err == nil {
			wsURL, _ := v["webSocketDebuggerUrl"].(string)
			root, err := DialCDP(wsURL, 180*time.Second)
			if err == nil {
				b.proc, b.root, b.port, b.logger = cmd, root, port, logFile
				if br, ok := v["Browser"].(string); ok {
					b.uaVer = strings.TrimPrefix(br, "Chrome/")
				}
				return nil
			}
		}
		time.Sleep(1 * time.Second)
	}
	_ = cmd.Process.Kill()
	return fmt.Errorf("Chromium did not expose CDP on port %d within 90s (see %s)", port, logPath)
}

func (b *Browser) Stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.root != nil {
		b.root.Close()
		b.root = nil
	}
	if b.proc != nil && b.proc.Process != nil {
		_ = b.proc.Process.Kill()
		_, _ = b.proc.Process.Wait()
		b.proc = nil
	}
	if b.logger != nil {
		b.logger.Close()
		b.logger = nil
	}
}

func (b *Browser) userAgent() string {
	ver := b.uaVer
	if ver == "" {
		ver = "126.0.0.0"
	}
	return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + ver + " Safari/537.36"
}

type Page struct {
	browser   *Browser
	cdp       *CDP
	contextID string
}

func (b *Browser) NewPage() (*Page, error) {
	if err := b.Start(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	root, port := b.root, b.port
	b.mu.Unlock()

	raw, err := root.Send("Target.createBrowserContext", map[string]any{})
	if err != nil {
		return nil, err
	}
	var ctx struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if err := json.Unmarshal(raw, &ctx); err != nil || ctx.BrowserContextID == "" {
		return nil, fmt.Errorf("createBrowserContext: %s", raw)
	}
	raw, err = root.Send("Target.createTarget", map[string]any{
		"url": "about:blank", "browserContextId": ctx.BrowserContextID,
	})
	if err != nil {
		_, _ = root.Send("Target.disposeBrowserContext", map[string]any{"browserContextId": ctx.BrowserContextID})
		return nil, err
	}
	var tgt struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(raw, &tgt); err != nil || tgt.TargetID == "" {
		return nil, fmt.Errorf("createTarget: %s", raw)
	}
	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/devtools/page/%s", port, tgt.TargetID)
	cdp, err := DialCDP(wsURL, 180*time.Second)
	if err != nil {
		_, _ = root.Send("Target.disposeBrowserContext", map[string]any{"browserContextId": ctx.BrowserContextID})
		return nil, err
	}
	for _, domain := range []string{"Network", "Page", "Runtime"} {
		if _, err := cdp.Send(domain+".enable", nil); err != nil {
			cdp.Close()
			_, _ = root.Send("Target.disposeBrowserContext", map[string]any{"browserContextId": ctx.BrowserContextID})
			return nil, err
		}
	}
	page := &Page{browser: b, cdp: cdp, contextID: ctx.BrowserContextID}
	if err := page.injectStealth(); err != nil {
		page.Close()
		return nil, err
	}
	return page, nil
}

func (p *Page) Close() {
	if p.cdp != nil {
		p.cdp.Close()
	}
	if p.browser != nil {
		p.browser.mu.Lock()
		root := p.browser.root
		p.browser.mu.Unlock()
		if root != nil {
			_, _ = root.Send("Target.disposeBrowserContext", map[string]any{"browserContextId": p.contextID})
		}
	}
}

func (p *Page) SetUserAgent() error {
	ua, err := p.cdp.EvalString("navigator.userAgent", 10*time.Second)
	if err != nil || ua == "" {
		ua = p.browser.userAgent()
	}
	ua = strings.ReplaceAll(ua, "HeadlessChrome", "Chrome")
	_, err = p.cdp.Send("Network.setUserAgentOverride", map[string]any{
		"userAgent":      ua,
		"acceptLanguage": "en-US,en;q=0.9",
	})
	return err
}

const stealthJS = `
Object.defineProperty(navigator, 'webdriver', {get: () => false});
if (!window.chrome) { window.chrome = {}; }
if (!window.chrome.runtime) { window.chrome.runtime = {}; }
Object.defineProperty(navigator, 'languages', {get: () => ['en-US', 'en']});
const origQuery = window.navigator.permissions && window.navigator.permissions.query;
if (origQuery) {
  window.navigator.permissions.query = (params) => (
    params && params.name === 'notifications'
      ? Promise.resolve({state: Notification.permission})
      : origQuery(params));
}
`

func (p *Page) injectStealth() error {
	_, err := p.cdp.Send("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": stealthJS})
	return err
}

func (p *Page) SetCookies(cookies map[string]string) error {
	for name, value := range cookies {
		params := map[string]any{
			"name": name, "value": value, "path": "/", "secure": true,
			"httpOnly": !strings.Contains(name, "csrf"),
		}
		if strings.HasPrefix(name, "__Host-") || strings.HasPrefix(name, "__Secure-") {
			params["url"] = "https://chat.mistral.ai/"
		} else {
			params["domain"] = ".mistral.ai"
		}
		if _, err := p.cdp.Send("Network.setCookie", params); err != nil {
			return fmt.Errorf("setCookie %s: %w", name, err)
		}
	}
	return nil
}

func (p *Page) Navigate(url string) error {
	_, err := p.cdp.Send("Page.navigate", map[string]any{"url": url})
	return err
}

func (p *Page) URL() (string, error) {
	return p.cdp.EvalString("location.href", 30*time.Second)
}

func (p *Page) Evaluate(expr string, timeout time.Duration) (any, error) {
	return p.cdp.Eval(expr, false, timeout)
}

func (p *Page) EvaluateAwait(expr string, timeout time.Duration) (any, error) {
	return p.cdp.Eval(expr, true, timeout)
}
