package mistral2api

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type ProxyConfig struct {
	Server   string `json:"server"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

func (p *ProxyConfig) URL() string {
	u := p.Server
	if p.Username == "" {
		return u
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return u
	}
	parsed.User = url.UserPassword(p.Username, p.Password)
	return parsed.String()
}

func (p *ProxyConfig) Public() map[string]any {
	if p == nil || p.Server == "" {
		return nil
	}
	return map[string]any{
		"server":       p.Server,
		"username":     p.Username,
		"has_password": p.Password != "",
	}
}

func (p *ProxyConfig) Key() string {
	if p == nil || p.Server == "" {
		return ""
	}
	return p.URL()
}

func ParseProxy(server, username, password string) (*ProxyConfig, error) {
	server = strings.TrimSpace(server)
	if server == "" {
		return nil, nil
	}
	if !strings.Contains(server, "://") {
		server = "http://" + server
	}
	u, err := url.Parse(server)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid proxy server %q", server)
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q (use http, https, socks5 or socks5h)", u.Scheme)
	}
	if u.User != nil {
		if username == "" {
			username = u.User.Username()
			password, _ = u.User.Password()
		}
		u.User = nil
	}
	u.Path, u.RawQuery, u.Fragment = "", "", ""
	return &ProxyConfig{Server: u.String(), Username: username, Password: password}, nil
}

func transportFor(p *ProxyConfig) (*http.Transport, error) {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 4
	if p == nil || p.Server == "" {
		t.Proxy = http.ProxyFromEnvironment
		return t, nil
	}
	proxyURL, err := url.Parse(p.URL())
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL: %w", err)
	}
	t.Proxy = http.ProxyURL(proxyURL)
	return t, nil
}
