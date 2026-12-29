# Kaliya Store — Storage & R2 Steering

This file is loaded whenever work touches `internal/storage/`, the R2 backend, APK file handling, or download/icon routing.

## Storage backend design

Two backends behind the `storage.Backend` interface:

| Method | Filesystem | R2 |
|---|---|---|
| `Save(tmpPath, pkg, versionCode)` | Renames/copies temp file to `<root>/<pkg>/<versionCode>.apk` | Uploads to R2, deletes temp file |
| `SaveIcon(pkg, png)` | Writes `<root>/<pkg>/icon.png` | Uploads to R2 |
| `Delete(key)` | Removes file from disk | Sends DELETE to R2; 404 is ignored |
| `PublicURL(key)` | Returns `""` | Returns `R2_PUBLIC_URL/key` |
| `Open(key)` | Returns `*os.File` as `io.ReadSeekCloser` | Returns error (use redirect instead) |

## Handler rules for R2

- In `handleDownload`: if `s.Files.PublicURL(key) != ""`, issue a `302` redirect to that URL. The browser downloads directly from R2 — unlimited free egress. Never proxy APK bytes through the Go server when R2 is active.
- In `handleIcon`: same — redirect to `PublicURL` if non-empty.
- Progress tracking (SSE) is only available for local filesystem downloads.

## R2 credentials

The AWS Signature V4 signer is in `internal/storage/awsv4.go`. R2 uses region `"auto"` and service `"s3"`. The endpoint is `https://<accountID>.r2.cloudflarestorage.com`.

## Object key format

Always `<package>/<versionCode>.apk` or `<package>/icon.png`. The key is what gets stored in the database column `file_path` or `icon_path`. Never store absolute paths or full URLs in the database.

## Temp file lifecycle

The Go server receives the uploaded APK to a temp file under `APK_DIR`. After calling `s.Files.Save(tmpPath, ...)` the temp file is owned by the backend — the filesystem backend renames it in place, the R2 backend uploads it and then deletes it. The handler must not touch the temp file after calling `Save`.
