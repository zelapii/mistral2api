package test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	. "mistral2api/internal/gateway"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func flowJSON(action string, nodes ...map[string]any) map[string]any {
	return map[string]any{
		"id": "flow1",
		"ui": map[string]any{
			"action": action,
			"method": "POST",
			"nodes":  nodes,
		},
	}
}

func node(group, typ, name string, value any) map[string]any {
	return map[string]any{
		"type":       typ,
		"group":      group,
		"attributes": map[string]any{"name": name, "type": typ, "value": value},
	}
}

func writeFlow(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func scriptedAsk(answers ...string) (Ask, *[]string) {
	var prompts []string
	return func(prompt string, secret bool) (string, error) {
		prompts = append(prompts, strings.TrimSpace(prompt))
		if len(answers) == 0 {
			return "", fmt.Errorf("no scripted answer for %q", prompt)
		}
		a := answers[0]
		answers = answers[1:]
		return a, nil
	}, &prompts
}

func TestWebLoginPasswordFlow(t *testing.T) {
	var ts *httptest.Server
	action := ""
	mux := http.NewServeMux()
	mux.HandleFunc("/self-service/login/browser", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("browser flow should be requested as JSON")
		}
		writeFlow(w, flowJSON(action,
			node("default", "hidden", "csrf_token", "csrf1"),
			node("identifier_first", "input", "identifier", ""),
			node("oidc", "input", "provider", "google"),
		))
	})
	mux.HandleFunc("/self-service/login", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("csrf_token") == "" {
			t.Errorf("csrf token missing")
		}
		switch r.Form.Get("method") {
		case "identifier_first":
			if r.Form.Get("identifier") != "user@example.com" {
				t.Errorf("identifier = %q", r.Form.Get("identifier"))
			}
			writeFlow(w, flowJSON(action,
				node("default", "hidden", "csrf_token", "csrf2"),
				node("password", "input", "password", ""),
			))
		case "password":
			if r.Form.Get("password") == "wrong" {
				pw := node("password", "input", "password", "")
				pw["messages"] = []any{map[string]any{"text": "The provided credentials are invalid."}}
				w.WriteHeader(http.StatusBadRequest)
				writeFlow(w, flowJSON(action, node("default", "hidden", "csrf_token", "csrf3"), pw))
				return
			}
			if r.Form.Get("password") != "hunter2" {
				t.Errorf("password = %q", r.Form.Get("password"))
			}
			http.SetCookie(w, &http.Cookie{Name: "ory_session_test", Value: "sess-value", Path: "/"})
			writeFlow(w, map[string]any{"session_token": "st1", "session": map[string]any{"identity": map[string]any{"id": "i1"}}})
		default:
			t.Errorf("unexpected method %q", r.Form.Get("method"))
		}
	})
	ts = httptest.NewServer(mux)
	defer ts.Close()
	action = ts.URL + "/self-service/login?flow=flow1"

	store := newTestStore(t)
	ask, prompts := scriptedAsk("user@example.com", "wrong", "hunter2")
	var out bytes.Buffer
	if err := RunWebLogin(context.Background(), store, "", "", ts.URL, &out, ask); err != nil {
		t.Fatalf("RunWebLogin: %v\n%s", err, out.String())
	}
	accounts := store.List()
	if len(accounts) != 1 {
		t.Fatalf("accounts = %d", len(accounts))
	}
	acc := accounts[0]
	if acc.Kind() != "web" || acc.Cookies["ory_session_test"] != "sess-value" {
		t.Fatalf("account = %#v", acc)
	}
	if !acc.SessionCookie() {
		t.Fatal("session cookie not recognized")
	}
	if got := strings.Join(*prompts, "|"); got != "Email:|Password:|Password:" {
		t.Fatalf("prompts = %q", got)
	}
	if !strings.Contains(out.String(), "Login OK") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestWebLoginUnsupportedMethod(t *testing.T) {
	var ts *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/self-service/login/browser", func(w http.ResponseWriter, r *http.Request) {
		writeFlow(w, flowJSON(ts.URL+"/self-service/login?flow=f",
			node("oidc", "input", "provider", "google"),
		))
	})
	ts = httptest.NewServer(mux)
	defer ts.Close()

	store := newTestStore(t)
	ask, _ := scriptedAsk()
	err := RunWebLogin(context.Background(), store, "", "", ts.URL, &bytes.Buffer{}, ask)
	if err == nil || !strings.Contains(err.Error(), "oidc") {
		t.Fatalf("expected unsupported-method error, got %v", err)
	}
	if len(store.List()) != 0 {
		t.Fatal("failed login must not save an account")
	}
}
