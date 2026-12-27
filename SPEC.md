# Kaliya Store - Implementation Spec (resumable)

Mini Play Store served at https://store.kaliya.tech. Single admin uploads APKs; anonymous visitors browse, search, and download. Each app keeps up to 3 versions; older versions are pruned automatically. Single Go binary behind existing nginx, built by GitHub Actions, deployed over SSH.

This document is the source of truth for any agent/human resuming work. Update the task checklist below as tasks complete, then commit.

## Confirmed decisions

- Stack: Go + Templ + HTMX + Alpine.js; SQLite via `modernc.org/sqlite` (no CGO); Git; GitHub Actions.
- Server: this Ubuntu x86_64 host. nginx/1.24.0 active, certbot installed, existing vhosts: default, dns.kaliya.one, kaliya.in, sea.kaliya.one. TLS certs live in /etc/letsencrypt/live/.
- App listens on 127.0.0.1:8095 (port verified free; 8090 already used by sea.kaliya.one).
- Repo: local /home/ubuntu/kaliya-store, remote git@github.com:sumeetpatelyt/app-store.git, branch main. SSH key ~/.ssh/github_ed25519 already authenticates as sumeetpatelyt.
- Go toolchain: /usr/local/go (go1.27.5), installed because the server previously had no Go. Only the Actions runner needs Go for production builds; server-side Go is for local dev/tests.
- Admin auth: bcrypt hash in env ADMIN_PASSWORD_HASH; HMAC-signed session cookie (SESSION_SECRET); middleware guards /admin/*. No user table.
- Uploads: parse APK automatically with github.com/shogo82148/androidbinary: package name, label, versionName, versionCode, icon (saved as PNG).
- Version retention: max 3 versions per app package; a 4th upload prunes the oldest version row and deletes its APK file.
- APK storage: filesystem only (APK_DIR), default ./data/apks locally, /srv/kaliya-store/apks in production. Layout: <APK_DIR>/<package>/<versionCode>.apk and <APK_DIR>/<package>/icon.png. Git never stores APKs except tiny test fixtures.
- Download endpoint streams the APK with Content-Disposition and increments a per-version counter; SHA-256 stored per version for integrity.

## Environment variables

| Name | Dev default | Production value |
|---|---|---|
| LISTEN_ADDR | 127.0.0.1:8095 | 127.0.0.1:8095 |
| DB_PATH | ./data/store.db | /srv/kaliya-store/store.db |
| APK_DIR | ./data/apks | /srv/kaliya-store/apks |
| ADMIN_PASSWORD_HASH | bcrypt hash of dev password | bcrypt hash of real password |
| SESSION_SECRET | random dev secret | random strong secret |

## Database schema

- apps(id INTEGER PK, package_name TEXT UNIQUE NOT NULL, label TEXT NOT NULL, icon_path TEXT, description TEXT, created_at TIMESTAMP)
- versions(id INTEGER PK, app_id INTEGER FK apps, version_name TEXT, version_code INTEGER, size_bytes INTEGER, file_path TEXT, sha256 TEXT, uploaded_at TIMESTAMP)
- versions.downloads INTEGER NOT NULL DEFAULT 0 (atomic UPDATE versions SET downloads = downloads + 1)

## Endpoints

- GET /            -> app listing grid, newest first
- GET /apps?q=     -> HTMX fragment: filtered app grid (search box swap target)
- GET /app/{package} -> detail page: icon, label, description, version list newest-first with download buttons and counts
- GET /download/{versionID} -> stream APK, increment counter
- GET /admin/login, POST /admin/login, POST /admin/logout
- GET /admin       -> upload page (Alpine progress + toast)
- POST /admin/upload -> multipart APK upload -> parse -> store -> prune
- DELETE /admin/version/{id} -> remove version row + file (hx-delete)
- GET /static/*    -> vendored HTMX, Alpine.js, CSS, icons

## Directory layout

- cmd/server/          main entry, CLI subcommands (serve, parse)
- internal/apkparse/   APK metadata extraction
- internal/store/      SQLite migrations + Store methods
- internal/storage/    filesystem APK/icon storage
- internal/auth/       session cookie + middleware
- internal/handlers/   HTTP handlers
- internal/templates/  .templ components (generated *_templ.go built in CI)
- web/static/          vendored htmx.min.js, alpine.min.js (or alpine-collapse CDN copy), app.css
- testdata/            minimal APK fixture for tests
- deploy/              kaliya-store.service, nginx site file, helper scripts
- .github/workflows/   ci.yml, deploy.yml
- SPEC.md, README.md

## Server/ops facts

- nginx template to copy: /etc/nginx/sites-enabled/sea.kaliya.one (80->443 redirect, ssl_certificate paths, client_max_body_size 10240m, proxy_request_buffering off, proxy_pass loopback, long proxy timeouts).
- Cert issuance: sudo certbot --nginx -d store.kaliya.tech (DNS must point at this host first).
- systemd unit: deploy/kaliya-store.service, EnvironmentFile or Environment= for vars above, Restart=always, restart via sudo systemctl restart kaliya-store.
- Deployment: Actions builds GOOS=linux GOARCH=amd64, rsyncs binary + web/static + unit file, restarts service. GitHub secrets needed: SSH_PRIVATE_KEY, SSH_HOST, SSH_USER.
- Backups: copy DB_PATH file and APK_DIR directory tree (documented in README).

## Task checklist (tick + commit after each task)

- [x] Task 0: SPEC.md + repo bootstrap, git init, remote, push to origin/main
- [ ] Task 1: scaffold toolchain (module, dirs, vendored HTMX/Alpine, Makefile, layout template, / placeholder, handler test)
- [ ] Task 2: SQLite store layer + migrations + tests (incl. pruning rule)
- [ ] Task 3: APK parse module + CLI subcommand + fixture test
- [ ] Task 4: filesystem storage service + tests
- [ ] Task 5: admin auth (bcrypt env, HMAC cookie, middleware) + tests
- [ ] Task 6: upload flow end-to-end (parse, store, transactional insert, dedup, prune, 400 on bad APK) + HTTP tests
- [ ] Task 7: listing + detail Templ pages with HTMX search + tests
- [ ] Task 8: download endpoint with counter + tests
- [ ] Task 9: admin UI polish (Alpine progress/toast, delete version) + tests
- [ ] Task 10: server provisioning + nginx vhost + certbot + TLS live at store.kaliya.tech
- [ ] Task 11: GitHub Actions ci.yml + deploy.yml, end-to-end deploy verified
- [ ] Task 12: seed data, README, final SPEC sync, live end-to-end walkthrough

## Resume hints

- After any interruption, read this checklist top-down, run `git log --oneline` and `/usr/local/go/bin/go test ./...` to see actual state, then continue from the first unchecked task.
- Templ generated files are NOT committed; run `templ generate` before build/test.
