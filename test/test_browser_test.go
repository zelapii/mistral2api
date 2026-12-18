package test

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	. "mistral2api/internal/gateway"
)

func findChromium() string {
	for _, c := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestBrowserPage(t *testing.T) {
	bin := findChromium()
	if bin == "" {
		t.Skip("no Chrome/Chromium installed")
	}
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><head><title>m2a</title></head><body><h1 id="h">hello</h1></body></html>`)
	}))
	defer web.Close()

	dir := t.TempDir()
	cfg := &Config{
		Chromium:    bin,
		CDPPort:     freePort(t),
		Headless:    true,
		DataDir:     dir,
		ProfileDir:  dir + "/profile",
		ChatTimeout: 60 * time.Second,
	}
	b := NewBrowser(cfg)
	defer b.Stop()

	page, err := b.NewPage()
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	defer page.Close()

	if err := page.SetUserAgent(); err != nil {
		t.Fatalf("SetUserAgent: %v", err)
	}
	if err := page.Navigate(web.URL); err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		title, err := page.Evaluate(`document.title`, 5*time.Second)
		if err == nil && title == "m2a" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("page did not load (title=%v err=%v)", title, err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	ua, err := page.Evaluate(`navigator.userAgent`, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := ua.(string); s == "" || strings.Contains(s, "HeadlessChrome") {
		t.Fatalf("user agent not masked: %v", ua)
	}
	heading, err := page.Evaluate(`document.getElementById("h").textContent`, 5*time.Second)
	if err != nil || heading != "hello" {
		t.Fatalf("eval failed: %v %v", heading, err)
	}
	if url, err := page.URL(); err != nil || !strings.HasPrefix(url, web.URL) {
		t.Fatalf("URL = %q, %v", url, err)
	}
}
