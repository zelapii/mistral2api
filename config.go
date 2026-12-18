package mistral2api

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Host           string
	Port           string
	APIKey         string
	Chromium       string
	CDPPort        int
	Headless       bool
	ProfileDir     string
	PublicBase     string
	DataDir        string
	UpstreamBase   string
	APIBase        string
	ChatTimeout    time.Duration
	MaxConcurrency int
	KeepaliveEvery time.Duration
	EstimateUsage  bool
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(env(key, "")); err == nil {
		return v
	}
	return def
}

func envBool(key string) bool {
	v := strings.ToLower(env(key, "0"))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func LoadConfig() *Config {
	return &Config{
		Host:           env("MISTRAL2API_HOST", "0.0.0.0"),
		Port:           env("MISTRAL2API_PORT", "18611"),
		APIKey:         env("MISTRAL2API_KEY", ""),
		Chromium:       detectChromium(),
		CDPPort:        envInt("MISTRAL2API_CDP_PORT", 19220),
		Headless:       !envBool("MISTRAL2API_HEADFUL"),
		ProfileDir:     env("MISTRAL2API_PROFILE_DIR", "data/chromium-profile"),
		PublicBase:     strings.TrimRight(env("MISTRAL2API_PUBLIC_BASE", ""), "/"),
		DataDir:        env("MISTRAL2API_DATA_DIR", "data"),
		UpstreamBase:   strings.TrimRight(env("MISTRAL2API_UPSTREAM", "https://chat.mistral.ai"), "/"),
		APIBase:        strings.TrimRight(env("MISTRAL2API_API_BASE", "https://api.mistral.ai"), "/"),
		ChatTimeout:    time.Duration(envInt("MISTRAL2API_CHAT_TIMEOUT", 300)) * time.Second,
		MaxConcurrency: max(1, envInt("MISTRAL2API_CONCURRENCY", 4)),
		KeepaliveEvery: time.Duration(envInt("MISTRAL2API_KEEPALIVE_INTERVAL", 900)) * time.Second,
		EstimateUsage:  envBool("MISTRAL2API_ESTIMATE_USAGE"),
	}
}

func detectChromium() string {
	if v := env("MISTRAL2API_CHROMIUM", ""); v != "" {
		return v
	}
	candidates := []string{
		"/usr/bin/chromium", "/usr/bin/chromium-browser", "/snap/bin/chromium",
		"/usr/bin/google-chrome", "/usr/bin/google-chrome-stable",
		"chromium", "chromium-browser", "google-chrome", "chrome",
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
		if strings.Contains(c, "/") == false {
			if p, err := exec.LookPath(c); err == nil {
				return p
			}
		}
	}
	return "chromium"
}
