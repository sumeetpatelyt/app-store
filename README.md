# app-store

Self-hosted mini Play Store ("Kaliya Store") at https://store.kaliya.tech.

Stack: Go + Templ + HTMX + Alpine.js + SQLite. One admin uploads APKs (auto-parsed for package, version, icon); visitors browse, search, and download. Each app keeps its 3 newest versions. See SPEC.md for the full spec, env vars, deployment, and task checklist.

## What it does

- Public listing at `/` with live HTMX search (label or package substring).
- App detail pages listing each kept version with size, download counts, and a Download button that streams the APK.
- Admin area at `/admin` (session-cookie auth): APK upload with parsing of package name, label, versionName/versionCode, and embedded icon; optional description; delete-version control.
- Retention: uploading a 4th version of a package prunes the oldest version's row and deletes its APK file.

## Layout

```
cmd/server          entrypoint; subcommands: serve | parse <apk> | hashpass <pw> | secret
internal/apkparse   APK metadata extraction (shogo82148/androidbinary)
internal/store      SQLite schema + queries (modernc.org/sqlite)
internal/storage    APK/icon files under APK_DIR, relative paths in DB
internal/auth       bcrypt/HMAC-cookie admin sessions
internal/handlers   HTTP routes + upload/download flows
internal/templates  .templ components (generated at build time)
web/static          vendored htmx.min.js, alpine.min.js, app.css (embedded in binary)
deploy/            systemd unit, nginx vhost template, env example
.github/workflows   ci.yml (vet/test), deploy.yml (build+rsync+restart)
```

## Build and test

The production server has no Go toolchain by design: GitHub Actions runs
`go mod tidy`, `templ generate`, `go vet`, `go test ./...`, and the linux/amd64
build, then rsyncs the binary and restarts the systemd service. Anyone with Go
installed locally can run the same steps via `make test` / `make build`.

Required GitHub repository secrets for deploys:

- `SSH_PRIVATE_KEY` – key authorized for `ubuntu` on the server
- `SSH_HOST` – server hostname/IP
- `SSH_USER` – `ubuntu`

## Runtime environment (see deploy/env.example)

| Variable | Dev default | Production |
|---|---|---|
| LISTEN_ADDR | 127.0.0.1:8095 | 127.0.0.1:8095 (nginx proxies to it) |
| DB_PATH | data/store.db | /srv/kaliya-store/store.db |
| APK_DIR | data/apks | /srv/kaliya-store/apks |
| ADMIN_PASSWORD_HASH | – | bcrypt hash via `kaliya-store hashpass` |
| ADMIN_PASSWORD | dev password | fallback plaintext (constant-time compare) |
| SESSION_SECRET | random | random 64-hex (`kaliya-store secret`) |

## Operations

- Service: `sudo systemctl status/restart kaliya-store` (unit in deploy/).
- nginx: copy `deploy/nginx-store.kaliya.tech.conf` to sites-available, symlink to sites-enabled, then run `sudo certbot --nginx -d store.kaliya.tech` once DNS resolves to this host.
- Password change: run `/srv/kaliya-store/bin/kaliya-store hashpass 'newpw'`, put the hash in `/srv/kaliya-store/env` as `ADMIN_PASSWORD_HASH`, and restart the service.
- Inspect an APK before upload: `/srv/kaliya-store/bin/kaliya-store parse file.apk` prints package/label/version/icon/size/SHA-256 as JSON.
- Backups: copy `/srv/kaliya-store/store.db` (plus its `-wal`/`-shm` siblings after a `sqlite` checkpoint or while the service is stopped) and the whole `/srv/kaliya-store/apks` tree.
- Retention rule: exactly the 3 newest `versionCode` values per package are kept.
