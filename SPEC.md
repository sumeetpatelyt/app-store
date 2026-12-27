# Kaliya Store - Implementation Spec (resumable)

Mini Play Store served at https://store.kaliya.tech. Single admin uploads APKs; anonymous visitors browse, search, and download. Each app keeps up to 3 versions; older versions are pruned automatically. Single Go binary behind existing nginx, built by GitHub Actions, deployed over SSH.
Owner : Sumeet 
This document is the source of truth for any agent/human resuming work. Update the task checklist below as tasks complete, then commit.

## Confirmed decisions

- Stack: Go + Templ + HTMX + Alpine.js; SQLite via `modernc.org/sqlite` (no CGO); Git; GitHub Actions.
- CI-only build workflow (user decision): the production server intentionally has NO Go toolchain and no module caches. Code is written and pushed from the server repo; GitHub Actions runs `go mod tidy`, `templ generate`, `go vet`, `go test ./...`, builds `GOOS=linux GOARCH=amd64`, rsyncs the binary to `/srv/kaliya-store/bin/kaliya-store`, installs the systemd unit, and restarts the service. Pre-push compile feedback comes from CI runs, not locally.
- Server: Ubuntu x86_64 host (this machine). nginx/1.24.0 active, certbot installed; existing vhosts: default, dns.kaliya.one, kaliya.in, sea.kaliya.one; TLS certs under /etc/letsencrypt/live/. Port 8095 verified free (8090 already used by sea.kaliya.one). git and rsync present server-side; passwordless sudo for the ubuntu user works.
- Repo: /home/ubuntu/kaliya-store, remote git@github.com:sumeetpatelyt/app-store.git, branch main. SSH key ~/.ssh/github_ed25519 authenticates as sumeetpatelyt.
- Admin auth: bcrypt hash env ADMIN_PASSWORD_HASH preferred; plaintext ADMIN_PASSWORD fallback compared in constant time; HMAC-signed cookie `kstore_admin` (24h); middleware guards /admin/* routes; no user table. CLI subcommands: `hashpass`, `secret`, `parse`.
- Uploads: multipart APK to a temp file; parse with github.com/shogo82148/androidbinary (`apk.OpenFile`, `PackageName()`, `Manifest().VersionName/VersionCode`, `Label(nil)`, `Icon(nil)` encoded as PNG); SHA-256 and size computed streamingly; typed ErrNotAPK (recovers library panics).
- Retention: max 3 versions per package ordered by version_code desc (id tiebreak); pruning deletes DB rows and removes their APK files after commit.
- Storage: APK_DIR filesystem; relative paths in DB. Layout `<APK_DIR>/<package>/<versionCode>.apk` and `<APK_DIR>/<package>/icon.png`; traversal-safe path resolution; git stores no APKs except optional testdata/sample.apk fixture (its absence makes apkparse tests skip).
- Static frontend assets vendored in web/static (htmx.min.js ~51KB, alpine.min.js ~45KB, app.css) and embedded into the binary via //go:embed from root package `appstore`.

## Environment variables

| Name | Dev default | Production |
|---|---|---|
| LISTEN_ADDR | 127.0.0.1:8095 | 127.0.0.1:8095 |
| DB_PATH | ./data/store.db | /srv/kaliya-store/store.db |
| APK_DIR | ./data/apks | /srv/kaliya-store/apks |
| ADMIN_PASSWORD_HASH | empty | bcrypt hash from `kaliya-store hashpass` |
| ADMIN_PASSWORD | dev plaintext fallback | fallback plaintext (prefer hash) |
| SESSION_SECRET | – | random 64-hex from `kaliya-store secret` |

## Database schema (internal/store/store.go)

- apps(id, package_name UNIQUE, label, icon_path, description, created_at)
- versions(id, app_id FK apps ON DELETE CASCADE, version_name, version_code, size_bytes, file_path, sha256, downloads default 0, uploaded_at, UNIQUE(app_id, version_code))
- Store methods: Open (applies embedded schema), UpsertApp (empty fields preserve existing values), AddVersion (insert or update on duplicate version_code), ListApps(search), GetApp(package), ListVersions(appID), PruneVersions(appID, keep) returns removed rows, IncrementDownload, GetVersion (join for label/package), DeleteVersion.

## Endpoints (internal/handlers/server.go)

- GET /            listing page (Templ Layout+Index)
- GET /apps?q=     grid fragment when HX-Request header present, else listing page
- GET /app/{package} detail page with version rows (admin sees Delete buttons)
- GET /icon/{package} streams stored icon PNG (cached 1h)
- GET /download/{id} streams APK (Content-Type vnd.android.package-archive, Content-Disposition attachment with sanitized filename, ETag = SHA-256) and increments the counter
- GET /admin/login, POST /admin/login, POST /admin/logout
- GET /admin       upload console (Alpine busy overlay on HTMX request events)
- POST /admin/upload multipart APK + optional description; responds UploadResult fragment
- DELETE /admin/version/{id} removes row + file (hx-swap delete)
- GET /static/*    embedded assets

## Task checklist (tick + commit after each task)

- [x] Task 0: SPEC.md + repo bootstrap, git init, remote, push to origin/main
- [x] Task 1: scaffold toolchain (module, dirs, vendored HTMX/Alpine embedded via go:embed, Makefile, layout template, static routes)
- [x] Task 2: SQLite store layer + schema + tests incl. retention pruning and dedup
- [x] Task 3: APK parse module + typed errors + CLI `parse` subcommand + optional-fixture test (skips without testdata/sample.apk)
- [x] Task 4: filesystem storage service + traversal-safe paths + tests
- [x] Task 5: admin auth (bcrypt env, HMAC cookie, middleware) + tests
- [x] Task 6: upload flow end-to-end with injectable parser stub, transactional inserts, dedup, prune, 400 on bad APK + HTTP tests
- [x] Task 7: listing + detail Templ pages with HTMX search fragment + tests
- [x] Task 8: download endpoint with counter and headers + tests
- [x] Task 9: admin UI polish (Alpine progress/toast fragment, delete version) + tests
- [ ] Task 10: server provisioning done (dirs/env/systemd unit/nginx HTTP vhost active and enabled); remaining: first automated deploy after secrets, DNS correction and certbot TLS (store.kaliya.tech currently resolves to Cloudflare 104.21.36.10 while this host's IP is 129.154.250.31)
- [x] Task 11: GitHub Actions ci.yml + deploy.yml green on main (build, vet, full test suite, linux/amd64 binary; deploy self-skips with a note until SSH secrets exist)
- [ ] Task 12: README/SPEC complete; final live walkthrough after first automated deploy (upload real APK, search, download counter increments, prune on 4th upload)

## Post-green handoff steps (for the owner)

1. Repository secrets (Settings > Secrets and variables > Actions): SSH_PRIVATE_KEY = contents of server file /home/ubuntu/.ssh/github_actions_ed25519 (deploy-only key, already authorized for ubuntu); SSH_HOST = 129.154.250.31 (or the host's DNS name); SSH_USER = ubuntu. Any later push to main then builds, rsyncs to /srv/kaliya-store/bin/kaliya-store, installs the unit, restarts it, and curls the health check itself.
2. DNS: point store.kaliya.tech at 129.154.250.31 (currently behind Cloudflare 104.21.36.10). Either set a grey-cloud A record to this IP, or keep Cloudflare proxying but ensure origin traffic reaches this host; then run `sudo certbot --nginx -d store.kaliya.tech` to add TLS (expected TLS block documented in deploy/nginx-store.kaliya.tech.conf).
3. Admin login uses the initial ADMIN_PASSWORD written into /srv/kaliya-store/env (see deployment summary in chat). Rotate it: `/srv/kaliya-store/bin/kaliya-store hashpass 'newpw'`, put the hash in env as ADMIN_PASSWORD_HASH, drop ADMIN_PASSWORD, restart the service.

## Server/ops state and remaining actions

1. Push this commit; watch GitHub Actions ci+deploy runs for the first real build/test feedback (there is no local compiler).
2. Provision on server (sudo available): ensure /srv/kaliya-store/{bin,apks} owned by ubuntu; install deploy/kaliya-store.service to /etc/systemd/system with EnvironmentFile=/srv/kaliya-store/env; write env file from deploy/env.example with a strong SESSION_SECRET and an initial ADMIN_PASSWORD (then replace with hash via `hashpass`).
3. nginx: sites-available/store.kaliya.tech from deploy/nginx-store.kaliya.tech.conf (HTTP-only proxy first), symlink into sites-enabled, nginx -t, reload.
4. DNS: point store.kaliya.tech A record at this host, then `sudo certbot --nginx -d store.kaliya.tech` to add TLS (the commented TLS block documents the expected result).
5. GitHub secrets to set in repo settings: SSH_PRIVATE_KEY, SSH_HOST, SSH_USER (deploy workflow will then roll releases automatically).
6. Post-deploy acceptance: curl https://store.kaliya.tech/ ; admin login; upload one real APK via UI; verify icon/listing/detail/download counter; upload 4 versions of one package to see the oldest pruned from disk and DB.

## Resume hints

- After any interruption: `git log --oneline`, `git status`, read this checklist, then continue from the first unchecked task.
- No local Go exists: validation comes from the GitHub Actions run for the pushed HEAD. Fix compile/test failures by editing files and pushing again.
- Templ `*_templ.go` files are generated, gitignored, and produced by `templ generate` in CI before build/test.
- Service facts: systemd unit name kaliya-store; binary /srv/kaliya-store/bin/kaliya-store; loopback 127.0.0.1:8095; nginx vhost file /etc/nginx/sites-available/store.kaliya.tech.
