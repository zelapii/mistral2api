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
	"sync/atomic"
	"testing"
	"time"
)

func TestDeviceLogin(t *testing.T) {
	var polls atomic.Int32
	var ts *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                        ts.URL,
			"device_authorization_endpoint": ts.URL + "/oauth/device/code",
			"token_endpoint":                ts.URL + "/oauth/token",
			"userinfo_endpoint":             ts.URL + "/userinfo",
		})
	})
	mux.HandleFunc("/oauth/device/code", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if r.Form.Get("client_id") != "client1" {
			t.Errorf("client_id = %q", r.Form.Get("client_id"))
		}
		if !strings.Contains(r.Form.Get("scope"), "openid") {
			t.Errorf("scope = %q", r.Form.Get("scope"))
		}
		json.NewEncoder(w).Encode(map[string]any{
			"device_code":      "dev-code",
			"user_code":        "USER-1",
			"verification_uri": ts.URL + "/activate",
			"expires_in":       60,
			"interval":         1,
		})
	})
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
			t.Errorf("grant_type = %q", r.Form.Get("grant_type"))
		}
		if polls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"authorization_pending"}`)
			return
		}
		fmt.Fprint(w, `{"access_token":"at1","id_token":"idt1","refresh_token":"rt1","expires_in":3600,"scope":"openid","token_type":"Bearer"}`)
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at1" {
			t.Errorf("userinfo auth = %q", r.Header.Get("Authorization"))
		}
		fmt.Fprint(w, `{"email":"user@example.com"}`)
	})
	ts = httptest.NewServer(mux)
	defer ts.Close()

	store := newTestStore(t)
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := RunDeviceLogin(ctx, store, "", ts.URL, "client1", &out)
	if err != nil {
		t.Fatalf("runDeviceLogin: %v\noutput: %s", err, out.String())
	}
	if !strings.Contains(out.String(), "USER-1") {
		t.Fatalf("user code not shown: %s", out.String())
	}
	accounts := store.List()
	if len(accounts) != 1 {
		t.Fatalf("accounts = %d", len(accounts))
	}
	acc := accounts[0]
	if acc.Kind() != "oidc" || acc.Label != "user@example.com" {
		t.Fatalf("account = %#v", acc)
	}
	if acc.Tokens == nil || acc.Tokens.AccessToken != "at1" || acc.Tokens.RefreshToken != "rt1" || acc.Tokens.IDToken != "idt1" {
		t.Fatalf("tokens = %#v", acc.Tokens)
	}
	if acc.Tokens.Issuer != ts.URL || acc.Tokens.ClientID != "client1" {
		t.Fatalf("token metadata = %#v", acc.Tokens)
	}
}

func TestDeviceLoginDenied(t *testing.T) {
	var ts *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                        ts.URL,
			"device_authorization_endpoint": ts.URL + "/oauth/device/code",
			"token_endpoint":                ts.URL + "/oauth/token",
		})
	})
	mux.HandleFunc("/oauth/device/code", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"device_code":"dc","user_code":"UC","verification_uri":"https://x/activate","expires_in":60,"interval":1}`)
	})
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"access_denied"}`)
	})
	ts = httptest.NewServer(mux)
	defer ts.Close()

	store := newTestStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := RunDeviceLogin(ctx, store, "", ts.URL, "client1", &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("expected denial error, got %v", err)
	}
	if len(store.List()) != 0 {
		t.Fatal("denied login must not save an account")
	}
}
