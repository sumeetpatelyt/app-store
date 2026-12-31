# Analytics Panel — Task Tracker

## Spec Summary
- Track unique-IP visits (deduplicated per IP per page per calendar day) across all public pages: `/`, `/app/{pkg}`, `/download`
- Time on page measured client-side (JS beacon via `navigator.sendBeacon`) and stored server-side
- Rolling 30-day admin panel: summary cards, top-10 pages, per-app breakdown
- Raw IP never stored — SHA-256 hash only
- Auto-prune rows older than 90 days

---

## Tasks

| # | Description | Status |
|---|---|---|
| 1 | Add `analytics` table to SQLite schema + store layer (`RecordVisit`, `UpdateDuration`, `GetAnalyticsSummary`, `GetTopPages`, `GetAppAnalytics`, `PruneAnalytics` + tests) | ✅ Done |
| 2 | Visit recording middleware + beacon endpoint in handlers (`analyticsMiddleware`, `POST /beacon`, startup pruning + tests) | ✅ Done |
| 3 | Client-side beacon JS in `app.js` (`sendBeacon` on `visibilitychange`/`pagehide`) | ⬜ Pending |
| 4 | Inject `<meta name="analytics-page">` tag in layout templates | ⬜ Pending |
| 5 | `AnalyticsView` model + `AnalyticsPage` templ component (summary cards, top pages, per-app breakdown) | ⬜ Pending |
| 6 | Wire analytics route into admin console (`GET /hattna/analytics`, nav links, tests) | ⬜ Pending |

---

## Schema

```sql
CREATE TABLE IF NOT EXISTS analytics (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  page_key    TEXT    NOT NULL,                        -- "/", "/app/com.pkg", "/download"
  ip_hash     TEXT    NOT NULL,                        -- SHA-256 hex of visitor IP
  date        TEXT    NOT NULL,                        -- "2026-12-31" UTC
  duration_ms INTEGER NOT NULL DEFAULT 0,
  created_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_analytics_dedup ON analytics(page_key, ip_hash, date);
CREATE INDEX IF NOT EXISTS idx_analytics_date ON analytics(date);
```

## Key Design Decisions
- Beacon sends `page_key + duration_ms` as form-encoded body; server resolves IP hash itself
- `INSERT OR IGNORE` for visit dedup; separate `UPDATE` for duration (takes the max)
- `/download/{id}` normalised to `"/download"` so each download event doesn't create a unique page_key per version ID
- HTMX fragment requests (`HX-Request` header present) are skipped — only full page loads counted
- Admin pages (`/hattna*`) never tracked
- Prune runs once at startup + daily at midnight UTC
