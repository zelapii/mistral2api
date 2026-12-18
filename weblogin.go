package mistral2api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

const defaultReturnTo = "https://chat.mistral.ai/work"

type kratosNode struct {
	Type       string `json:"type"`
	Group      string `json:"group"`
	Attributes struct {
		Name  string `json:"name"`
		Type  string `json:"type"`
		Value any    `json:"value"`
	} `json:"attributes"`
	Messages []struct {
		Text string `json:"text"`
	} `json:"messages"`
}

type kratosFlow struct {
	ID    string `json:"id"`
	Error *struct {
		ID      string `json:"id"`
		Message string `json:"message"`
	} `json:"error"`
	UI struct {
		Action string       `json:"action"`
		Method string       `json:"method"`
		Nodes  []kratosNode `json:"nodes"`
	} `json:"ui"`
	SessionToken string `json:"session_token"`
	Session      *struct {
		Identity struct {
			ID     string         `json:"id"`
			Traits map[string]any `json:"traits"`
		} `json:"identity"`
	} `json:"session"`
}

func (f *kratosFlow) nodes() []kratosNode { return f.UI.Nodes }

func (f *kratosFlow) input(name string) (kratosNode, bool) {
	for _, n := range f.nodes() {
		if n.Attributes.Name == name && n.Attributes.Type != "hidden" && n.Attributes.Type != "submit" {
			return n, true
		}
	}
	return kratosNode{}, false
}

func (f *kratosFlow) hasInput(name string) bool {
	_, ok := f.input(name)
	return ok
}

func (f *kratosFlow) csrf() string {
	for _, n := range f.nodes() {
		if n.Attributes.Name == "csrf_token" {
			if v, ok := n.Attributes.Value.(string); ok {
				return v
			}
		}
	}
	return ""
}

func (f *kratosFlow) messages() string {
	var msgs []string
	if f.Error != nil && f.Error.Message != "" {
		msgs = append(msgs, f.Error.Message)
	}
	for _, n := range f.nodes() {
		for _, m := range n.Messages {
			if m.Text != "" {
				msgs = append(msgs, m.Text)
			}
		}
	}
	return strings.Join(msgs, "; ")
}

func (f *kratosFlow) methods() []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range f.nodes() {
		g := n.Group
		if g == "" || g == "default" || seen[g] {
			continue
		}
		seen[g] = true
		out = append(out, g)
	}
	return out
}

type Ask func(prompt string, secret bool) (string, error)

type kratosClient struct {
	base string
	http *http.Client
}

func newKratosClient(base string) (*kratosClient, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &kratosClient{
		base: strings.TrimRight(base, "/"),
		http: &http.Client{
			Jar:     jar,
			Timeout: 30 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (k *kratosClient) request(ctx context.Context, method, target string, form url.Values) (*kratosFlow, int, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusSeeOther || resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusTemporaryRedirect {
		return nil, resp.StatusCode, nil
	}
	var flow kratosFlow
	if err := json.Unmarshal(raw, &flow); err != nil {

		var sess struct {
			SessionToken string `json:"session_token"`
			Session      any    `json:"session"`
		}
		if json.Unmarshal(raw, &sess) == nil && sess.SessionToken != "" {
			return &kratosFlow{SessionToken: sess.SessionToken}, resp.StatusCode, nil
		}
		return nil, resp.StatusCode, fmt.Errorf("unexpected Kratos response (HTTP %d): %s", resp.StatusCode, truncate(string(raw), 200))
	}
	return &flow, resp.StatusCode, nil
}

func (k *kratosClient) startFlow(ctx context.Context, returnTo string) (*kratosFlow, error) {
	target := k.base + "/self-service/login/browser?return_to=" + url.QueryEscape(returnTo)
	flow, status, err := k.request(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	if flow == nil || flow.UI.Action == "" {
		return nil, fmt.Errorf("could not start the login flow (HTTP %d)", status)
	}
	return flow, nil
}

func (k *kratosClient) submit(ctx context.Context, flow *kratosFlow, values url.Values) (*kratosFlow, int, error) {
	if flow.csrf() != "" {
		values.Set("csrf_token", flow.csrf())
	}
	return k.request(ctx, http.MethodPost, flow.UI.Action, values)
}

func (k *kratosClient) collectCookies() map[string]string {
	out := map[string]string{}
	for _, u := range []string{k.base + "/", "https://auth.mistral.ai/", "https://chat.mistral.ai/", "https://mistral.ai/"} {
		parsed, err := url.Parse(u)
		if err != nil {
			continue
		}
		for _, c := range k.http.Jar.Cookies(parsed) {
			out[c.Name] = c.Value
		}
	}
	return out
}

func hasSessionCookie(cookies map[string]string) bool {
	for name := range cookies {
		if name == "mistral-chat-session" || strings.HasPrefix(name, "ory_session_") {
			return true
		}
	}
	return false
}

func RunWebLogin(ctx context.Context, store *Store, label, email, issuer string, out io.Writer, ask Ask) error {
	if issuer == "" {
		issuer = defaultOidcIssuer
	}
	k, err := newKratosClient(issuer)
	if err != nil {
		return err
	}
	flow, err := k.startFlow(ctx, defaultReturnTo)
	if err != nil {
		return err
	}
	if !flow.hasInput("identifier") && flow.hasInput("password") {

	}

	for round := 0; round < 6; round++ {
		if msg := flow.messages(); msg != "" && round > 0 {
			fmt.Fprintf(out, "Kratos: %s\n", msg)
		}
		var method string
		values := url.Values{}
		switch {
		case flow.hasInput("identifier") && !flow.hasInput("password") && !flow.hasInput("code"):
			method = "identifier_first"
			answer, err := ask("Email: ", false)
			if err != nil {
				return err
			}
			identifier := strings.TrimSpace(answer)
			if identifier == "" {
				identifier = email
			}
			if identifier == "" {
				return fmt.Errorf("email is required")
			}
			email = identifier
			values.Set("identifier", identifier)
		case flow.hasInput("password"):
			method = "password"
			if email != "" {
				values.Set("identifier", email)
			}
			pw, err := ask("Password: ", true)
			if err != nil {
				return err
			}
			values.Set("password", pw)
		case flow.hasInput("code"):
			method = "code"
			if email != "" {
				values.Set("identifier", email)
			}
			code, err := ask("Kode dari email: ", false)
			if err != nil {
				return err
			}
			values.Set("code", strings.TrimSpace(code))
		default:
			var providers []string
			for _, n := range flow.nodes() {
				if n.Attributes.Name == "provider" {
					if v, ok := n.Attributes.Value.(string); ok {
						providers = append(providers, v)
					}
				}
			}
			extra := ""
			if len(providers) > 0 {
				extra = " (provider: " + strings.Join(providers, ", ") + ")"
			}
			msg := flow.messages()
			if msg != "" {
				msg = " [" + msg + "]"
			}
			return fmt.Errorf("akun ini tidak menawarkan password/kode, hanya: %s%s%s - pakai import cookie manual (extension)",
				strings.Join(flow.methods(), ", "), extra, msg)
		}
		values.Set("method", method)
		next, status, err := k.submit(ctx, flow, values)
		if err != nil {
			return err
		}
		if next != nil && (next.SessionToken != "" || next.Session != nil) {
			break
		}
		if status >= 300 && status < 400 {

			break
		}
		if next == nil {
			return fmt.Errorf("login stopped unexpectedly (HTTP %d)", status)
		}
		flow = next
	}

	cookies := k.collectCookies()
	if !hasSessionCookie(cookies) {
		return fmt.Errorf("login selesai tapi tidak ada cookie sesi (ory_session_*) yang diterima - coba import cookie manual")
	}
	if label == "" {
		label = email
	}
	acc, err := store.Add(label, cookies, nil)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(cookies))
	for n := range cookies {
		names = append(names, n)
	}
	fmt.Fprintf(out, "Login OK. Akun tersimpan: %q (%s, type web).\nCookie: %s\n",
		acc.Label, acc.ID, strings.Join(names, ", "))
	return nil
}

type terminalAsk struct{ in *bufio.Reader }

func NewTerminalAsk() Ask {
	ta := &terminalAsk{in: bufio.NewReader(os.Stdin)}
	return ta.ask
}

func (ta *terminalAsk) ask(prompt string, secret bool) (string, error) {
	fmt.Print(prompt)
	reader := ta.in
	if !secret {
		line, err := reader.ReadString('\n')
		return strings.TrimRight(line, "\r\n"), err
	}
	if _, err := exec.LookPath("stty"); err == nil {
		off := exec.Command("stty", "-echo")
		off.Stdin = os.Stdin
		if err := off.Run(); err == nil {
			defer func() {
				on := exec.Command("stty", "echo")
				on.Stdin = os.Stdin
				_ = on.Run()
				fmt.Println()
			}()
		}
	}
	line, err := reader.ReadString('\n')
	return strings.TrimRight(line, "\r\n"), err
}
