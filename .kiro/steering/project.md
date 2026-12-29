# Kaliya Store — Project Steering

## What this project is

Self-hosted APK distribution site at https://store.kaliya.tech. One admin uploads APKs; visitors browse, search, and download. Each package retains its 3 newest versions.

## Stack

- **Language**: Go 1.22+, module `github.com/sumeetpatelyt/app-store`
- **Templates**: Templ (`.templ` files; `*_templ.go` are generated — never edit them directly)
- **Frontend**: HTMX + Alpine.js, embedded in the binary via `embed.go`
- **Database**: SQLite via `modernc.org/sqlite` (pure Go, no CGO)
- **Storage**: Local filesystem (`internal/storage.Storage`) or Cloudflare R2 (`internal/storage.R2`), selected by `R2_ACCOUNT_ID` env var
- **Auth**: bcrypt password + HMAC-signed session cookie (`internal/auth`)

## Directory layout

```
cmd/server/          main entrypoint; subcommands: serve | parse <apk> | hashpass <pw> | secret
internal/apkparse/   APK metadata extraction (shogo82148/androidbinary)
internal/store/      SQLite schema + CRUD (store.go, store_test.go)
internal/storage/    file backends: storage.go (Filesystem + R2), awsv4.go (signer)
internal/auth/       bcrypt + HMAC cookie sessions
internal/handlers/   HTTP routes (server.go, server_test.go)
internal/templates/  .templ components: layout.templ, pages.templ
internal/progress/   concurrency-safe SSE download progress map
web/static/          app.css, htmx.min.js, alpine.min.js, logo.png
deploy/              nginx vhost, systemd unit, env.example
.github/workflows/   ci.yml (vet/test), deploy.yml (build + rsync + restart)
```

## Coding conventions

- Follow existing Go idioms in every file; match the style already present.
- No CGO anywhere — the server has no C toolchain.
- Never edit `*_templ.go` files; only edit `.templ` sources.
- All tap targets in the UI must be ≥ 44 px tall/wide.
- CSS uses design tokens defined in `:root` in `app.css`; always use `var(--token)`.
- Mobile-first CSS; test mentally at 360 px, 393 px, 412 px, 768 px, 1440 px.
- No external CSS frameworks — plain CSS only.
- No `git reset --hard`, `rm -rf`, or force-push unless explicitly requested.
- Never commit `.env` (it is gitignored). Commit only `.env.example`.

## CI/CD pipeline

- **No Go toolchain on the server** — all building happens in GitHub Actions.
- CI order: `templ generate` → `go mod tidy` → `go vet ./...` → `go test ./...` → `GOOS=linux GOARCH=amd64 go build`
- Deploy: rsync binary to `/srv/kaliya-store/bin/` → `sudo systemctl restart kaliya-store`
- After every code change: `git add -A && git commit -m "..." && git push`, then watch `gh run list` for the CI run.

## Environment variables (key ones)

| Variable | Purpose |
|---|---|
| `LISTEN_ADDR` | `127.0.0.1:8095` |
| `DB_PATH` | SQLite file path |
| `APK_DIR` | Local temp/storage dir |
| `ADMIN_PASSWORD_HASH` | bcrypt hash (preferred) |
| `SESSION_SECRET` | 64-hex HMAC key |
| `SITE_URL` | Base URL for share links |
| `R2_ACCOUNT_ID` | Enables R2 backend when set |
| `R2_BUCKET` | R2 bucket name |
| `R2_ACCESS_KEY_ID` | R2 API key |
| `R2_SECRET_ACCESS_KEY` | R2 API secret |
| `R2_PUBLIC_URL` | Public R2 base URL for direct downloads |

## Admin access

The admin area is at the **secret route `/hattna`** — not `/admin`. Never add a public "Admin" link to the UI. The login page is `/hattna/login`. The production password hash lives in `/srv/kaliya-store/env`.

## Infrastructure

- Server: Ubuntu x86_64 at `129.154.250.31`, user `ubuntu`
- nginx 1.24.0 proxying `store.kaliya.tech` → `127.0.0.1:8095`, TLS via certbot, `proxy_buffering off`, `client_max_body_size 10240m`
- Systemd unit: `kaliya-store`
- Git remote: `git@github.com:sumeetpatelyt/app-store.git`, branch `main`
