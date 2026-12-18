# mistral2api

<p align="center">
  <img src="https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go" alt="Go Version" />
  <img src="https://img.shields.io/badge/Chromium-CDP%20Automation-4285F4?logo=googlechrome" alt="Chromium CDP" />
  <img src="https://img.shields.io/badge/Docker-Ready-2496ED?logo=docker" alt="Docker Ready" />
  <img src="https://img.shields.io/badge/API-OpenAI%20Compatible-green" alt="OpenAI API Compatible" />
  <img src="https://img.shields.io/badge/License-MIT-orange" alt="License" />
</p>

An **unofficial, self-hosted, OpenAI-compatible gateway for Mistral's consumer products**.
It exposes Mistral behind the familiar `/v1/chat/completions` shape, manages a pool of
accounts, and can authenticate either with a Le Chat web session cookie or with an OIDC
device token.

> **This is not an official Mistral service.** It is not affiliated with, endorsed by, or
> supported by Mistral AI. It speaks to Mistral's own web and API endpoints the way a
> browser would, using credentials you provide. Mistral can change or remove those
> endpoints at any time, which may break this project without notice.

> **Account risk warning.** Automating a consumer web product can violate Mistral's Terms
> of Service and may get your account **rate-limited, suspended, or permanently banned**.
> Use an account you can afford to lose (a secondary account is strongly recommended),
> keep request rates low, and never share session cookies. You use this software entirely
> at your own risk.

---

## Table of contents

1. [Features](#features)
2. [Account types](#account-types)
3. [How it works](#how-it-works)
4. [Flowchart](#flowchart)
5. [Repository layout](#repository-layout)
6. [Requirements](#requirements)
7. [Quick start](#quick-start)
8. [Login without copying cookies](#login-without-copying-cookies)
9. [Importing a cookie manually](#importing-a-cookie-manually)
10. [API reference](#api-reference)
11. [Admin console](#admin-console)
12. [Configuration](#configuration)
13. [Docker](#docker)
14. [Troubleshooting](#troubleshooting)
15. [Security notes](#security-notes)
16. [Limits and known issues](#limits-and-known-issues)
17. [Testing](#testing)
18. [Contributing](#contributing)
19. [License](#license)

---

## Features

- **OpenAI-compatible surface** - `POST /v1/chat/completions` (streaming SSE and
  non-streaming) and `GET /v1/models`. Works with the official OpenAI SDKs via
  `base_url=http://127.0.0.1:18611/v1`.
- **Fast and think modes** - `reasoning_effort` / `thinking` / `X-Mistral-Reasoning`
  toggle Le Chat's reasoning feature, and the reasoning text is captured as
  `reasoning_content` alongside the answer.
- **Tool calling** - OpenAI `tools` / `tool_choice` are accepted; the model's call blocks
  are parsed and returned as standard `tool_calls` (best-effort on the web path, see below).
- **File attachments** - inline files in chat messages (`file` / `input_file` parts and
  data-URI `image_url`) are uploaded to Le Chat storage and attached to the message.
- **Image generation** - `POST /v1/images/generations` generates images through Le Chat and
  returns them as `url` (or `b64_json`); images generated inside a chat are returned as
  markdown `![image](url)`.
- **Multi-account pool** - every generation leases one account; different accounts run in
  parallel. Selection is least-recently-used and skips disabled, cooling-down and
  unusable accounts.
- **Automatic failover** - a `401` marks the account bad and rotates to another one; a
  `429` sets a cooldown (honouring `Retry-After` / `retryAfterSeconds`) and rotates too.
- **Two authentication paths** - web session cookies (Le Chat) and OIDC device tokens
  (official API), sharing one account store and one API surface.
- **Automatic web login** - `--login` drives the Ory Kratos login flow over HTTP and
  captures the `ory_session_*` cookie for you; no DevTools copy-paste.
- **Real browser transport** - Le Chat requests run inside an isolated headless Chromium
  context over the DevTools Protocol, so Cloudflare sees a genuine browser fingerprint.
- **Per-account HTTP/SOCKS5 proxy** - isolated per account, with no silent direct fallback.
- **Admin console** - a dependency-free dark UI at `/admin` for accounts, sessions,
  cooldowns and imports.
- **Chrome cookie exporter** - a Manifest V3 extension served as a zip from the gateway.
- **Secrets stay server-side** - cookie values and OIDC tokens are never returned by the
  API; only names and metadata are exposed.
- **Light footprint** - Go with a single external dependency (`gorilla/websocket`); the
  rest is the standard library.

## Account types

| Type | Credential | Upstream | Added with |
| --- | --- | --- | --- |
| `web` | chat.mistral.ai session cookie (`ory_session_*`, csrf token) | Le Chat web app, driven by a real headless Chromium | `--login`, admin console, Chrome extension |
| `oidc` | OIDC device-flow token bundle (ID token + rotating refresh token) | Official API `api.mistral.ai` | `--login --device` |

Notes:

- `web` accounts consume your Le Chat web quota, exactly like using the site.
- `oidc` accounts use the official API; the API requires an **API plan** on the account
  (pay-as-you-go), otherwise requests return `402 Payment Required`.
- Both types live in the same pool and are selected transparently.

## How it works

1. **HTTP layer** (`internal/gateway/app.go`) - a small router exposes the OpenAI endpoints,
   an admin API and a keepalive loop. Requests are authenticated with `x-api-key`,
   `Authorization: Bearer`, or `?key=` on admin paths. Concurrency is capped by
   `MISTRAL2API_CONCURRENCY`.
2. **Account pool** (`store.go`, `pool.go`) - accounts are JSON on disk with atomic writes
   (`data/accounts.json`). A lease is a per-account mutex, so one account never runs two
   generations at once while different accounts run in parallel.
3. **Web generation** (`browser.go`, `webpage.go`, `cdp_ws.go`) - one headless Chromium is
   launched lazily and driven over CDP. Each generation gets its own browser context with
   your cookies injected. Inside the page the gateway creates a chat
   (`message.newChat`, `productType: "work"`) and POSTs `/api/chat`; the NDJSON reply
   (`<code>:<json>`, fast-json-patch messages) is polled from Go and converted into
   OpenAI chunks.
4. **OIDC generation** (`oidc.go`) - the RFC 8628 device flow yields an ID token. The ID
   token is sent to `api.mistral.ai` with the tenant headers discovered from
   `GET /v1/users/me/workspaces` (`x-external-organization-id`,
   `x-external-workspace-id`). Refresh is single-flight per account and rotated refresh
   tokens are persisted.
5. **Prompt building** (`prompt.go`) - OpenAI messages are flattened into a single Mistral
   turn (system block plus `User:` / `Assistant:` markers) unless there is exactly one user
   message. Model names are aliased (`gpt-4o` -> `mistral-large-latest`, ...); unknown ids
   pass through unchanged.

## Flowchart

Request path:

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

Login path:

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

## Repository layout

This is a monorepo: one Go module with several components (library, CLI, web assets,
browser extension, deployment files) side by side.

```
.
├── cmd/
│   └── mistral2api/            # the CLI binary (thin main -> gateway.Run)
├── internal/
│   └── gateway/                # the gateway library (package gateway)
│       ├── app.go              #   HTTP routes: OpenAI API, admin API, keepalive
│       ├── upstream.go         #   Le Chat HTTP client + NDJSON stream parser
│       ├── webpage.go          #   Le Chat through the browser (in-page fetch)
│       ├── browser.go          #   Chromium lifecycle + isolated contexts
│       ├── cdp_ws.go           #   minimal Chrome DevTools Protocol client
│       ├── oidc.go             #   device flow, token refresh, official API
│       ├── weblogin.go         #   --login: Kratos flow -> session cookie
│       ├── store.go            #   accounts/tokens JSON store
│       ├── pool.go             #   account leasing + concurrency
│       ├── proxy.go            #   per-account HTTP/SOCKS5 proxy
│       ├── prompt.go           #   message flattening, model aliases
│       ├── config.go           #   environment configuration
│       ├── proc_unix.go        #   process-group cleanup (unix)
│       ├── proc_windows.go     #   process cleanup (windows)
│       ├── assets.go           #   //go:embed of the static files below
│       ├── static/
│       │   └── admin.html      #   admin console served at /admin
│       └── extension/          #   Chrome MV3 cookie exporter (served as a zip)
├── test/                       # test_<area>_test.go (Go requires the _test suffix)
├── deploy/
│   ├── Dockerfile              # multi-stage build (Go + Chromium runtime)
│   └── docker-compose.yml      # one-command deployment
├── data/
│   └── accounts.example.json   # runtime state lives here (git-ignored)
├── go.mod
├── go.sum
├── .env.example
├── LICENSE
└── README.md
```

## Requirements

- Go 1.24+ to build from source (or Docker)
- Chromium or Google Chrome for `web` accounts (auto-detected; override with
  `MISTRAL2API_CHROMIUM`)
- A Mistral account

## Quick start

```bash
git clone https://github.com/zelapii/mistral2api.git
cd mistral2api
go build -o mistral2api ./cmd/mistral2api
cp .env.example .env        # optional: set MISTRAL2API_KEY here
./mistral2api              # listens on :18611
```

Then open `http://127.0.0.1:18611/admin`, paste your `MISTRAL2API_KEY`, and add an account -
or use `--login` first:

```bash
./mistral2api --login
```

Send your first request:

```bash
curl http://127.0.0.1:18611/v1/chat/completions \
  -H "x-api-key: $MISTRAL2API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"mistral-large-latest",
       "messages":[{"role":"user","content":"Hello"}],
       "stream":true}'
```

## Login without copying cookies

`--login` drives the Ory Kratos login flow at `auth.mistral.ai` over plain HTTP: it submits
your email, then the password or the email code (whichever the account offers), and saves
the resulting session cookie as a `web` account.

```bash
./mistral2api --login
# Email: you@example.com
# Password: (hidden)
# Login OK. Akun tersimpan: "you@example.com" (abc123, type web).
```

Flags:

| Flag | Meaning |
| --- | --- |
| `--login` | Web cookie login (default) |
| `--login --device` | OIDC device flow instead (official API token) |
| `--email you@example.com` | Prefill the email |
| `--label my-account` | Account label (defaults to the email) |
| `--issuer`, `--client-id` | Override the OIDC issuer / public client id |

If your account only supports social sign-in (Google, Apple, Microsoft), the automated
flow cannot complete - import the cookie from your browser instead.

## Importing a cookie manually

1. Sign in at `chat.mistral.ai`.
2. Open DevTools -> Network -> any request -> copy the `Cookie` header.
3. Paste it into the admin console, or use the bundled Chrome extension:
   download it from `/admin/extension`, then
   chrome://extensions -> Developer mode -> Load unpacked.

The cookie must contain a Mistral session cookie (for example `ory_session_*` or
`mistral-chat-session`).

## API reference

### Authentication

Every `/v1/*` and admin API request needs `MISTRAL2API_KEY` via one of:

- `x-api-key: <key>`
- `Authorization: Bearer <key>`
- `?key=<key>` (admin paths only, convenient for the console)

### `GET /v1/models`

```json
{"object": "list", "data": [{"id": "mistral-large-latest", "object": "model", "owned_by": "mistral"}]}
```

### `POST /v1/chat/completions`

Accepts the OpenAI chat body (`model`, `messages`, `stream`, `max_tokens`,
`temperature`, `stream_options.include_usage`, ...). Unknown fields such as `tools` are
ignored rather than rejected.

Extra request fields and headers:

| Field / header | Meaning |
| --- | --- |
| `X-Mistral-Chat-Id: <id>` | Continue an existing Le Chat conversation (web accounts) |
| `reasoning_effort: "low" \| "medium" \| "high"` | Think mode (`beta-reasoning`); `"none"` or omitted = fast mode |
| `thinking: true` | Same as `reasoning_effort` (extension field) |
| `X-Mistral-Reasoning: 1` | Think mode as a header |
| `X-Mistral-Websearch: 1` | Enable web search |

Reasoning output is returned as `reasoning_content` in the message (non-stream)
and in the stream deltas; the final answer stays in `content`.

### File attachments

Send files inline in the message content as data URIs (no remote fetching, by design):

```json
{"model": "mistral-large-latest",
 "messages": [{"role": "user", "content": [
   {"type": "text", "text": "Summarize this document"},
   {"type": "file", "file": {"filename": "report.pdf",
    "file_data": "data:application/pdf;base64,JVBERi0xLjQK..."}}
 ]}]}
```

Supported parts: `file` (`filename` + `file_data`), `input_file` (`filename` +
`file_data`/`file_url`) and data-URI `image_url`. Limits: 3 files, 20 MB each, 30 MB
total. Attachments need a `web` account and the browser transport; the MIME type decides
the Le Chat category (image, audio, spreadsheet, text, document).

Streaming returns standard OpenAI chunks terminated by `data: [DONE]`.

### `POST /v1/images/generations`

```bash
curl http://127.0.0.1:18611/v1/images/generations \
  -H "x-api-key: $MISTRAL2API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"prompt": "a red apple on a wooden table", "size": "1024x1024",
       "response_format": "url"}'
```

Returns the OpenAI images shape:

```json
{"created": 1797000000, "data": [{"url": "https://..."}]}
```

`n` (1-4), `size` (a matching aspect-ratio hint is added to the prompt) and
`response_format` (`url` default, `b64_json` downloads the image) are supported.
Generated images inside normal chat replies appear as `![image](url)` markdown.

### Admin API

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/healthz`, `/readyz` | Liveness / readiness (public) |
| GET | `/admin/status` | Accounts, stats, config snapshot |
| GET | `/admin/accounts` | List accounts (redacted) |
| POST | `/admin/accounts` | Import: `{"label","cookie"}` or `{"cookies":{...}}`, proxy optional |
| PATCH | `/admin/accounts/{id}` | Update `label`, `enabled`, `proxy` |
| DELETE | `/admin/accounts/{id}` | Delete an account |
| POST | `/admin/accounts/{id}/test` | Validate the session or token |
| POST | `/admin/accounts/{id}/cookies` | Merge new cookies |
| POST | `/admin/accounts/{id}/clear-cooldown` | Reset a rate-limit cooldown |
| GET | `/admin/apikey` | Current API key |
| GET | `/admin/extension` | Chrome extension as a zip |

## Admin console

`/admin` is a single self-contained page (embedded in the binary):

- Status cards: total, enabled, healthy, cooling, errors, accounts without credentials.
- Add-account form: label, cookie header, optional proxy (server, username, password).
- Account table: type, health pill, cooldown countdown, last use, actions
  (test, enable/disable, clear cooldown, delete).
- Auto-refresh every 8 seconds; the API key is stored in your browser's localStorage.

## Configuration

All variables are optional. See `.env.example`.

| Variable | Default | Meaning |
| --- | --- | --- |
| `MISTRAL2API_KEY` | *(empty)* | Client key; empty disables auth (not recommended) |
| `MISTRAL2API_HOST` | `0.0.0.0` | Listen address |
| `MISTRAL2API_PORT` | `18611` | Listen port |
| `MISTRAL2API_PUBLIC_BASE` | *(empty)* | Public base URL shown in the console |
| `MISTRAL2API_DATA_DIR` | `data` | Where accounts and the browser profile live |
| `MISTRAL2API_UPSTREAM` | `https://chat.mistral.ai` | Le Chat web upstream |
| `MISTRAL2API_API_BASE` | `https://api.mistral.ai` | Official API base (OIDC accounts) |
| `MISTRAL2API_CHAT_TIMEOUT` | `300` | Seconds per chat request |
| `MISTRAL2API_CONCURRENCY` | `4` | Parallel generations |
| `MISTRAL2API_KEEPALIVE_INTERVAL` | `900` | Seconds between session re-checks (0 disables) |
| `MISTRAL2API_ESTIMATE_USAGE` | `0` | `1` estimates token counts (the web app reports none) |
| `MISTRAL2API_CHROMIUM` | auto-detect | Chromium/Chrome binary |
| `MISTRAL2API_CDP_PORT` | `19220` | DevTools port for the managed browser |
| `MISTRAL2API_HEADFUL` | `0` | `1` shows the browser window (needs a display or `xvfb-run`) |
| `MISTRAL2API_PROFILE_DIR` | `data/chromium-profile` | Browser profile directory |
| `MISTRAL2API_OIDC_ISSUER` | `https://auth.mistral.ai` | OIDC issuer for login |
| `MISTRAL2API_OIDC_CLIENT_ID` | Vibe CLI public client | OIDC client id for `--device` |

## Docker

```bash
docker compose -f deploy/docker-compose.yml up -d --build
```

The image bundles Chromium so `web` accounts work out of the box. Mount `data/` to keep
your accounts and browser profile across restarts.

## Troubleshooting

| Symptom | Cause / fix |
| --- | --- |
| `cloudflare: Cloudflare challenge did not pass` | The browser could not clear Cloudflare. Try `MISTRAL2API_HEADFUL=1` with a display (or `xvfb-run`), or a different network. |
| `402 Payment Required` on `oidc` accounts | The account has no API plan. Enable pay-as-you-go on admin.mistral.ai, or use a `web` account. |
| `auth (401)` | The session or token expired. Re-import the cookie or run `--login` again. |
| `akun ini tidak menawarkan password/kode` | The account only supports social sign-in; import the browser cookie instead. |
| `429 Too Many Requests` from the gateway | All accounts are cooling down after upstream rate limits; wait for `Retry-After`. |
| Browser fails to start | Check `data/chromium.log`, install Chromium/Chrome, or set `MISTRAL2API_CHROMIUM`. |

## Security notes

- Cookie values and OIDC tokens are never returned by the API, only cookie names and
  token metadata.
- `data/accounts.json` contains live credentials - keep it private, and it is git-ignored
  by default.
- Always set `MISTRAL2API_KEY` before exposing the port; the admin API can read and modify
  your accounts.
- Prefer binding to `127.0.0.1` behind a reverse proxy you control.
- Per-account proxies never fall back to a direct connection: if the proxy fails, the
  request fails.

## Limits and known issues

- Text chat, inline file attachments and image generation (no video generation yet).
- `web` accounts need a Chromium/Chrome installation.
- The web app returns no token counts, so `usage` is zero unless
  `MISTRAL2API_ESTIMATE_USAGE=1`.
- Undocumented endpoints change without notice; selectors and RPC shapes can break.
- Anthropic-style (`/v1/messages`) and Responses (`/v1/responses`) endpoints are not
  implemented yet.

## Testing

```bash
go test ./...
```

The suite covers the NDJSON stream parser, JSON-patch application, prompt building, the
account store, the HTTP layer (auth, streaming, failover, cooldown, redaction), the device
login flow against fake OIDC servers, the web login flow against a fake Kratos server, and
a real Chromium page test (skipped when no browser is installed).

## Contributing

Issues and pull requests are welcome. Please do not paste cookie values, tokens,
passwords or other account data in issues or PRs - redact them first.

## License

MIT - see [LICENSE](LICENSE). Provided as-is, without warranty. This project is not an
official Mistral product and is not affiliated with Mistral AI.
