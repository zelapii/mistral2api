# mistral2api

An **unofficial, self-hosted OpenAI-compatible gateway** for Mistral's consumer products, in
the spirit of [muse2api](https://github.com/czg86389-hub/muse2api) but written in Go with
**zero external dependencies** except a WebSocket client (standard library everywhere else).

> **This is not an official Mistral service.** It is not affiliated with, endorsed by, or
> supported by Mistral AI. It talks to Mistral's web/API endpoints the way a browser would,
> using credentials you provide. Mistral can change those endpoints at any time.

> **Account risk warning.** Automating a consumer web product may violate Mistral's Terms of
> Service and can get your account **rate-limited, suspended, or permanently banned**. Use an
> account you can afford to lose (a secondary account is recommended), keep request rates
> low, and do not share session cookies. You use this software entirely at your own risk.

## What it does

It exposes Mistral behind the OpenAI API shape (`/v1/chat/completions`, `/v1/models`) and
manages a pool of accounts:

| Account type | Credential | Upstream | Added with |
| --- | --- | --- | --- |
| `web` | chat.mistral.ai session cookie (`ory_session_*`, csrf) | Le Chat web app, driven by a real headless Chromium | `--login` (auto), admin console, Chrome extension |
| `oidc` | OIDC device-flow token bundle (ID/refresh token) | Official API `api.mistral.ai` | `--login --device` |

`--login` drives the Ory Kratos login flow over HTTP (email, then password or an email
code), so the web session cookie is captured **automatically** - no DevTools copy-paste.

## Flowchart

```mermaid
flowchart LR
    subgraph Clients
        A[OpenAI SDK / curl]
    end
    subgraph mistral2api
        B[HTTP API<br/>/v1/chat/completions]
        P[(Account pool<br/>LRU + cooldown)]
        C[Chromium<br/>headless via CDP]
        D[OIDC token client]
        Q[(data/accounts.json)]
        P --- Q
    end
    subgraph Mistral
        E[chat.mistral.ai<br/>Le Chat web app]
        F[api.mistral.ai<br/>official API]
    end
    A -->|OpenAI JSON / SSE| B
    B --> P
    P -->|web account| C
    P -->|oidc account| D
    C -->|in-page fetch<br/>NDJSON stream| E
    D -->|Bearer ID token<br/>+ tenant headers| F
    E -->|code:json lines| B
    F -->|OpenAI SSE| B
    B -->|OpenAI chunks| A
```

Login flow:

```mermaid
sequenceDiagram
    participant U as You
    participant CLI as mistral2api --login
    participant K as auth.mistral.ai (Kratos)
    participant S as data/accounts.json
    U->>CLI: email + password (or email code)
    CLI->>K: GET /self-service/login/browser (JSON)
    K-->>CLI: flow (csrf, methods)
    CLI->>K: POST identifier, then password/code
    K-->>CLI: Set-Cookie ory_session_* + session
    CLI->>S: save account (cookies, redacted in API)
```

## How it works

1. **Account pool** (`store.go`, `pool.go`) - accounts are JSON on disk with atomic writes.
   Each generation leases one account (per-account mutex); different accounts run in
   parallel. Selection is least-recently-used, skipping disabled, cooling-down and
   unusable accounts. A `429` from upstream sets a cooldown (`Retry-After` or
   `retryAfterSeconds`) and the request fails over to the next account; a `401`
   marks the account bad and rotates away.
2. **Web generation** (`browser.go`, `webpage.go`) - a headless Chromium is launched once
   and driven over the CDP WebSocket. Every request gets an isolated
   `Target.createBrowserContext` with your cookies injected, so accounts never share state.
   The page loads `chat.mistral.ai`, creates a chat (`message.newChat`, `productType: work`)
   and POSTs `/api/chat` from inside the page - the browser's real fingerprint passes
   Cloudflare, and the NDJSON reply (`<code>:<json>` with fast-json-patch messages) is
   polled from Go and converted to OpenAI chunks.
3. **OIDC generation** (`oidc.go`) - `--login --device` runs the RFC 8628 device flow. The
   resulting **ID token** is sent to `api.mistral.ai` together with the tenant headers
   (`x-external-organization-id`, `x-external-workspace-id`) discovered from
   `GET /v1/users/me/workspaces`. Tokens refresh in the background, single-flight per
   account, and rotated refresh tokens are persisted. The official API requires an API
   plan on the account.
4. **Prompt building** (`prompt.go`) - OpenAI messages are flattened into one Mistral turn
   (system block, `User:`/`Assistant:` markers), unless there is a single user message.
   Model names are aliased (`gpt-4o` -> `mistral-large-latest`, ...), unknown ids pass
   through.

## Folder structure

```
.
├── cmd/mistral2api/        # the binary (thin main, calls mistral2api.Run)
├── *.go                    # importable gateway library (package mistral2api)
│   ├── app.go              #   HTTP routes: OpenAI API, admin API, keepalive
│   ├── upstream.go         #   Le Chat HTTP client + NDJSON stream parser
│   ├── webpage.go          #   Le Chat through the browser (in-page fetch)
│   ├── browser.go          #   Chromium lifecycle + isolated contexts
│   ├── cdp_ws.go           #   minimal Chrome DevTools Protocol client
│   ├── oidc.go             #   device flow, token refresh, official API client
│   ├── weblogin.go         #   --login: Kratos flow -> session cookie
│   ├── store.go            #   accounts/tokens JSON store
│   ├── pool.go             #   account leasing + concurrency
│   ├── proxy.go            #   per-account HTTP/SOCKS5 proxy
│   ├── prompt.go           #   message flattening, model aliases
│   └── config.go           #   env configuration
├── static/admin.html       # embedded admin console (/admin)
├── extension/              # Chrome MV3 cookie exporter (served as zip)
├── test/                   # tests: test_<area>_test.go (Go requires _test.go)
├── data/                   # runtime state (accounts.json, chromium profile, media)
├── go.mod
├── .env.example
└── README.md
```

## Usage

### Build and run

```bash
go build -o mistral2api ./cmd/mistral2api
cp .env.example .env             # optional
./mistral2api                   # listens on :18611
```

Open `http://127.0.0.1:18611/admin`, paste your `MISTRAL2API_KEY`, and manage accounts.

### Log in (recommended)

```bash
./mistral2api --login
# Email: you@example.com
# Password: (hidden)
# Login OK. Saved account "you@example.com" (abc123, type web).
```

Useful flags: `--email you@example.com`, `--label my-account`, `--device` (OIDC device
flow instead), `--issuer`, `--client-id`.

If your Mistral account only supports Google/Apple/Microsoft sign-in, the automated flow
cannot be used - import the cookie from your browser instead.

### Import a cookie manually

1. Sign in at `chat.mistral.ai`.
2. DevTools -> Network -> any request -> copy the `Cookie` header.
3. Paste it in the admin console, or use the bundled Chrome extension
   (`/admin/extension`, then chrome://extensions -> Developer mode -> Load unpacked).

### Call the API

```bash
curl http://127.0.0.1:18611/v1/chat/completions \
  -H "x-api-key: $MISTRAL2API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"mistral-large-latest","messages":[{"role":"user","content":"Hello"}],"stream":true}'
```

Any OpenAI SDK works with `base_url=http://127.0.0.1:18611/v1`.

Optional request headers:

- `X-Mistral-Chat-Id: <chat id>` - continue an existing Le Chat conversation (web accounts)
- `X-Mistral-Reasoning: 1` / `X-Mistral-Websearch: 1` - enable those features

### Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/healthz`, `/readyz` | Liveness / readiness (public) |
| GET | `/v1/models` | Model list |
| POST | `/v1/chat/completions` | Chat, streaming or not |
| GET | `/admin` | Admin console (public page, key entered in the UI) |
| GET | `/admin/status` | Accounts, stats, config snapshot |
| GET/POST | `/admin/accounts` | List / import accounts (cookie or cookie map, proxy optional) |
| PATCH/DELETE | `/admin/accounts/{id}` | Update label/enabled/proxy, delete |
| POST | `/admin/accounts/{id}/test` | Validate session or token |
| POST | `/admin/accounts/{id}/cookies` | Merge cookies |
| POST | `/admin/accounts/{id}/clear-cooldown` | Reset a rate-limit cooldown |
| GET | `/admin/apikey` | Current API key |
| GET | `/admin/extension` | Chrome extension as a zip |

### Configuration

Everything is optional; see `.env.example`. Highlights:

| Variable | Default | Meaning |
| --- | --- | --- |
| `MISTRAL2API_KEY` | *(empty)* | Client key; empty = open access (not recommended) |
| `MISTRAL2API_HOST` / `PORT` | `0.0.0.0` / `18611` | Listen address |
| `MISTRAL2API_CONCURRENCY` | `4` | Parallel generations |
| `MISTRAL2API_CHAT_TIMEOUT` | `300` | Seconds per chat |
| `MISTRAL2API_CHROMIUM` | auto-detect | Chromium/Chrome binary |
| `MISTRAL2API_HEADFUL` | `0` | `1` shows the browser window (needs a display or `xvfb-run`) |
| `MISTRAL2API_ESTIMATE_USAGE` | `0` | `1` estimates token counts (the web app reports none) |

## Security notes

- Cookie values and OIDC tokens are never returned by the API (only names/metadata).
- Set `MISTRAL2API_KEY` before exposing the port; the admin API can read your accounts.
- Prefer binding to `127.0.0.1` behind a reverse proxy you control.

## Limits

- Text chat only (no file attachments, images or videos yet).
- Web accounts need Chromium/Chrome installed (auto-detected).
- The web app returns no token counts, so `usage` is zero unless estimation is enabled.
- Undocumented endpoints change without notice; this project can break at any time.

## Tests

```bash
go test ./...
```

Covers the NDJSON stream parser, JSON-patch application, prompt building, the account
store, the HTTP layer (auth, streaming, failover, cooldown, redaction), the device login
flow against fake OIDC servers, and a real Chromium page test (skipped when no browser is
installed).

## License

MIT. Provided as-is, without warranty. Not an official Mistral product.
