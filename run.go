package mistral2api

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func Run() {
	login := flag.Bool("login", false, "sign in to chat.mistral.ai, save the session cookie and exit")
	device := flag.Bool("device", false, "with --login: use the OIDC device flow (official API token) instead of web cookie login")
	email := flag.String("email", "", "email for --login (asked interactively when empty)")
	label := flag.String("label", "", "account label for the saved account")
	issuer := flag.String("issuer", env("MISTRAL2API_OIDC_ISSUER", defaultOidcIssuer), "OIDC issuer for --login")
	clientID := flag.String("client-id", env("MISTRAL2API_OIDC_CLIENT_ID", defaultOidcClientID), "OIDC public client id for --login --device")
	flag.Parse()

	cfg := LoadConfig()
	store, err := NewStore(filepath.Join(cfg.DataDir, "accounts.json"))
	if err != nil {
		log.Fatalf("store: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *login {
		if *device {
			if err := RunDeviceLogin(ctx, store, *label, *issuer, *clientID, os.Stdout); err != nil {
				log.Fatalf("login: %v", err)
			}
			return
		}
		if err := RunWebLogin(ctx, store, *label, *email, *issuer, os.Stdout, NewTerminalAsk()); err != nil {
			log.Fatalf("login: %v", err)
		}
		return
	}

	client := NewClient(cfg.UpstreamBase, cfg.ChatTimeout)
	client.APIBase = cfg.APIBase
	browser := NewBrowser(cfg)
	client.Browser = browser
	client.OnTokens = func(id string, t *OidcTokens) { store.SetTokens(id, t) }
	client.CurrentTokens = func(id string) *OidcTokens {
		if a := store.Get(id); a != nil {
			return a.Tokens
		}
		return nil
	}
	srv := NewServer(cfg, store, client)

	addr := net.JoinHostPort(cfg.Host, cfg.Port)
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go srv.KeepaliveLoop(ctx)
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		browser.Stop()
	}()

	log.Printf("mistral2api listening on http://%s (upstream %s)", addr, cfg.UpstreamBase)
	if cfg.APIKey == "" {
		log.Printf("warning: MISTRAL2API_KEY is empty - anyone who can reach this port can use the API")
	}
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server: %v", err)
	}
}
