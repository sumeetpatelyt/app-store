// Package store implements the SQLite persistence layer for Kaliya Store.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a requested row does not exist.
var ErrNotFound = errors.New("store: not found")

// App is a single APK package listing.
type App struct {
	ID                int64
	PackageName       string
	Label             string
	IconPath          string // relative path under the APK storage root
	Description       string
	CreatedAt         time.Time
	LatestVersionName string
	LatestVersionCode int64
	TotalDownloads    int64
	VersionCount      int
	TotalSizeBytes    int64
}

// Stats summarizes the store for the admin dashboard.
type Stats struct {
	TotalApps      int
	TotalVersions  int
	TotalDownloads int64
	TotalSizeBytes int64
}

// Version is one stored APK build of an app.
type Version struct {
	ID          int64
	AppID       int64
	VersionName string
	VersionCode int64
	SizeBytes   int64
	FilePath    string // relative path under the APK storage root
	SHA256      string
	UploadedAt  time.Time
	Downloads   int64
}

// VersionDetail is a Version joined with its parent app label/package.
type VersionDetail struct {
	Version
	AppLabel   string
	AppPackage string
}

// Pruned describes a version row removed by retention pruning.
type Pruned struct {
	ID       int64
	FilePath string
}

// Comment is a visitor feedback entry on an app detail page.
type Comment struct {
	ID        int64
	AppID     int64
	Author    string
	Body      string
	IPAddress string
	CreatedAt time.Time
}

// Store wraps the SQLite database.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS apps (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	package_name TEXT NOT NULL UNIQUE,
	label        TEXT NOT NULL DEFAULT '',
	icon_path    TEXT NOT NULL DEFAULT '',
	description  TEXT NOT NULL DEFAULT '',
	created_at   TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS versions (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	app_id       INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
	version_name TEXT NOT NULL DEFAULT '',
	version_code INTEGER NOT NULL,
	size_bytes   INTEGER NOT NULL DEFAULT 0,
	file_path    TEXT NOT NULL,
	sha256       TEXT NOT NULL DEFAULT '',
	downloads    INTEGER NOT NULL DEFAULT 0,
	uploaded_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(app_id, version_code)
);
CREATE INDEX IF NOT EXISTS idx_versions_app ON versions(app_id);
CREATE TABLE IF NOT EXISTS comments (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	app_id     INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
	author     TEXT NOT NULL DEFAULT '',
	body       TEXT NOT NULL,
	ip_address TEXT NOT NULL DEFAULT '',
	created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_comments_app ON comments(app_id, id DESC);
CREATE TABLE IF NOT EXISTS analytics (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	page_key    TEXT    NOT NULL,
	ip_hash     TEXT    NOT NULL,
	date        TEXT    NOT NULL,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	created_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_analytics_dedup ON analytics(page_key, ip_hash, date);
CREATE INDEX IF NOT EXISTS idx_analytics_date ON analytics(date);
`

// Open opens (creating if needed) the SQLite database at path and applies migrations.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := ensureDir(dir); err != nil {
			return nil, err
		}
	}
	dsn := path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// A single writer connection avoids SQLITE_BUSY on this small workload.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: migrate: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("store: create %s: %w", dir, err)
	}
	return nil
}

// UpsertApp inserts an app row keyed by package name, or updates label/icon/
// description fields when non-empty values are supplied. It returns the row id.
func (s *Store) UpsertApp(ctx context.Context, a App) (int64, error) {
	const q = `
INSERT INTO apps (package_name, label, icon_path, description)
VALUES (?, ?, ?, ?)
ON CONFLICT(package_name) DO UPDATE SET
	label = CASE WHEN excluded.label <> '' THEN excluded.label ELSE apps.label END,
	icon_path = CASE WHEN excluded.icon_path <> '' THEN excluded.icon_path ELSE apps.icon_path END,
	description = CASE WHEN excluded.description <> '' THEN excluded.description ELSE apps.description END
RETURNING id`
	var id int64
	err := s.db.QueryRowContext(ctx, q, a.PackageName, a.Label, a.IconPath, a.Description).Scan(&id)
	return id, err
}

// AddVersion inserts (or replaces, on duplicate version_code) a version row.
func (s *Store) AddVersion(ctx context.Context, v Version) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var id int64
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM versions WHERE app_id = ? AND version_code = ?`, v.AppID, v.VersionCode).Scan(&id)
	switch {
	case err == nil:
		_, err = tx.ExecContext(ctx, `
UPDATE versions SET version_name = ?, size_bytes = ?, file_path = ?, sha256 = ?, uploaded_at = CURRENT_TIMESTAMP
WHERE id = ?`, v.VersionName, v.SizeBytes, v.FilePath, v.SHA256, id)
		if err != nil {
			return 0, err
		}
	case errors.Is(err, sql.ErrNoRows):
		res, err := tx.ExecContext(ctx, `
INSERT INTO versions (app_id, version_name, version_code, size_bytes, file_path, sha256)
VALUES (?, ?, ?, ?, ?, ?)`,
			v.AppID, v.VersionName, v.VersionCode, v.SizeBytes, v.FilePath, v.SHA256)
		if err != nil {
			return 0, err
		}
		id, err = res.LastInsertId()
		if err != nil {
			return 0, err
		}
	default:
		return 0, err
	}
	return id, tx.Commit()
}

const appSelect = `
SELECT a.id, a.package_name, a.label, a.icon_path, a.description, a.created_at,
	COALESCE((SELECT v.version_name FROM versions v WHERE v.app_id = a.id ORDER BY v.version_code DESC, v.id DESC LIMIT 1), '') AS latest_version_name,
	COALESCE((SELECT v.version_code FROM versions v WHERE v.app_id = a.id ORDER BY v.version_code DESC, v.id DESC LIMIT 1), 0) AS latest_version_code,
	COALESCE((SELECT SUM(v.downloads) FROM versions v WHERE v.app_id = a.id), 0) AS total_downloads,
	(SELECT COUNT(*) FROM versions v WHERE v.app_id = a.id) AS version_count,
	COALESCE((SELECT SUM(v.size_bytes) FROM versions v WHERE v.app_id = a.id), 0) AS total_size_bytes
FROM apps a `

func parseSQLiteTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05Z07:00",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func scanApp(row interface{ Scan(...any) error }) (App, error) {
	var a App
	var created string
	err := row.Scan(&a.ID, &a.PackageName, &a.Label, &a.IconPath, &a.Description, &created,
		&a.LatestVersionName, &a.LatestVersionCode, &a.TotalDownloads, &a.VersionCount, &a.TotalSizeBytes)
	if err != nil {
		return a, err
	}
	a.CreatedAt = parseSQLiteTime(created)
	return a, nil
}

// ListApps returns all apps newest first; when q is non-empty it filters by
// label or package name substring (case-insensitive LIKE with escaping).
func (s *Store) ListApps(ctx context.Context, q string) ([]App, error) {
	return s.listApps(ctx, q, false)
}

// ListPublicApps returns only apps that have at least one version available.
func (s *Store) ListPublicApps(ctx context.Context, q string) ([]App, error) {
	return s.listApps(ctx, q, true)
}

func (s *Store) listApps(ctx context.Context, q string, onlyWithVersions bool) ([]App, error) {
	query := appSelect
	var clauses []string
	var args []any
	if onlyWithVersions {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM versions v WHERE v.app_id = a.id)")
	}
	if q != "" {
		esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
		pattern := "%" + esc.Replace(q) + "%"
		clauses = append(clauses, `(a.label LIKE ? ESCAPE '\' OR a.package_name LIKE ? ESCAPE '\')`)
		args = append(args, pattern, pattern)
	}
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY a.created_at DESC, a.id DESC"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []App
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetStats returns aggregate store metrics for the admin dashboard.
func (s *Store) GetStats(ctx context.Context) (Stats, error) {
	var st Stats
	err := s.db.QueryRowContext(ctx, `
SELECT
	(SELECT COUNT(*) FROM apps),
	(SELECT COUNT(*) FROM versions),
	COALESCE((SELECT SUM(downloads) FROM versions), 0),
	COALESCE((SELECT SUM(size_bytes) FROM versions), 0)`).Scan(
		&st.TotalApps, &st.TotalVersions, &st.TotalDownloads, &st.TotalSizeBytes)
	return st, err
}

// GetApp returns one app by package name.
func (s *Store) GetApp(ctx context.Context, pkg string) (App, error) {
	row := s.db.QueryRowContext(ctx, appSelect+" WHERE a.package_name = ?", pkg)
	a, err := scanApp(row)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

// GetAppByID returns one app by numeric id.
func (s *Store) GetAppByID(ctx context.Context, id int64) (App, error) {
	row := s.db.QueryRowContext(ctx, appSelect+" WHERE a.id = ?", id)
	a, err := scanApp(row)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

// UpdateAppMeta updates an app's label (if non-empty) and description (may be cleared).
func (s *Store) UpdateAppMeta(ctx context.Context, id int64, label, description string) error {
	label = strings.TrimSpace(label)
	description = strings.TrimSpace(description)
	res, err := s.db.ExecContext(ctx, `
UPDATE apps
SET label = CASE WHEN ? <> '' THEN ? ELSE label END,
    description = ?
WHERE id = ?`, label, label, description, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAppIcon sets the stored icon key for an app.
func (s *Store) SetAppIcon(ctx context.Context, id int64, iconPath string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE apps SET icon_path = ? WHERE id = ?`, iconPath, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteApp removes an app and all its versions (via FK cascade), returning
// every storage key (APKs and icon) that should be deleted after commit.
func (s *Store) DeleteApp(ctx context.Context, id int64) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var iconPath string
	if err := tx.QueryRowContext(ctx, `SELECT icon_path FROM apps WHERE id = ?`, id).Scan(&iconPath); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT file_path FROM versions WHERE app_id = ?`, id)
	if err != nil {
		return nil, err
	}
	var keys []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		if p != "" {
			keys = append(keys, p)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if iconPath != "" {
		keys = append(keys, iconPath)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM apps WHERE id = ?`, id); err != nil {
		return nil, err
	}
	return keys, tx.Commit()
}

// ListVersions returns an app's versions newest first.
func (s *Store) ListVersions(ctx context.Context, appID int64) ([]Version, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, app_id, version_name, version_code, size_bytes, file_path, sha256, uploaded_at, downloads
FROM versions WHERE app_id = ? ORDER BY version_code DESC, id DESC`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Version
	for rows.Next() {
		var v Version
		var uploaded string
		if err := rows.Scan(&v.ID, &v.AppID, &v.VersionName, &v.VersionCode, &v.SizeBytes,
			&v.FilePath, &v.SHA256, &uploaded, &v.Downloads); err != nil {
			return nil, err
		}
		v.UploadedAt = parseSQLiteTime(uploaded)
		out = append(out, v)
	}
	return out, rows.Err()
}

// PruneVersions keeps the newest `keep` versions of an app (by version_code,
// tie-broken by row id) and deletes the rest, returning the removed rows so
// callers can delete their APK files after commit.
func (s *Store) PruneVersions(ctx context.Context, appID int64, keep int) ([]Pruned, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
SELECT id, file_path FROM versions WHERE app_id = ? ORDER BY version_code DESC, id DESC`, appID)
	if err != nil {
		return nil, err
	}
	var pruned []Pruned
	var doomed []int64
	kept := 0
	for rows.Next() {
		var p Pruned
		if err := rows.Scan(&p.ID, &p.FilePath); err != nil {
			rows.Close()
			return nil, err
		}
		// Rows arrive newest-first: the first `keep` are retained, the rest pruned.
		if kept < keep {
			kept++
			continue
		}
		doomed = append(doomed, p.ID)
		pruned = append(pruned, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for _, id := range doomed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM versions WHERE id = ?`, id); err != nil {
			return nil, err
		}
	}
	return pruned, tx.Commit()
}

// IncrementDownload atomically bumps the download counter for a version.
func (s *Store) IncrementDownload(ctx context.Context, versionID int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE versions SET downloads = downloads + 1 WHERE id = ?`, versionID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

const versionJoin = `
SELECT v.id, v.app_id, v.version_name, v.version_code, v.size_bytes, v.file_path, v.sha256, v.uploaded_at, v.downloads,
       a.label, a.package_name
FROM versions v JOIN apps a ON a.id = v.app_id `

// GetVersion returns a version with its app label/package.
func (s *Store) GetVersion(ctx context.Context, id int64) (VersionDetail, error) {
	var vd VersionDetail
	var uploaded string
	err := s.db.QueryRowContext(ctx, versionJoin+" WHERE v.id = ?", id).Scan(
		&vd.ID, &vd.AppID, &vd.VersionName, &vd.VersionCode, &vd.SizeBytes,
		&vd.FilePath, &vd.SHA256, &uploaded, &vd.Downloads, &vd.AppLabel, &vd.AppPackage)
	if errors.Is(err, sql.ErrNoRows) {
		return vd, ErrNotFound
	}
	if err != nil {
		return vd, err
	}
	vd.UploadedAt = parseSQLiteTime(uploaded)
	return vd, nil
}

// DeleteVersion removes a version row and returns it so the caller deletes the file.
func (s *Store) DeleteVersion(ctx context.Context, id int64) (Version, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Version{}, err
	}
	defer tx.Rollback()

	var v Version
	var uploaded string
	err = tx.QueryRowContext(ctx, `
SELECT id, app_id, version_name, version_code, size_bytes, file_path, sha256, uploaded_at, downloads
FROM versions WHERE id = ?`, id).Scan(&v.ID, &v.AppID, &v.VersionName, &v.VersionCode, &v.SizeBytes,
		&v.FilePath, &v.SHA256, &uploaded, &v.Downloads)
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	if err != nil {
		return v, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM versions WHERE id = ?`, id); err != nil {
		return v, err
	}
	return v, tx.Commit()
}

// AddComment inserts a visitor comment for an app and returns the stored row.
func (s *Store) AddComment(ctx context.Context, c Comment) (Comment, error) {
	c.Author = strings.TrimSpace(c.Author)
	if c.Author == "" {
		c.Author = "Anonymous"
	}
	c.Body = strings.TrimSpace(c.Body)
	if c.Body == "" {
		return Comment{}, errors.New("store: comment body required")
	}
	var created string
	err := s.db.QueryRowContext(ctx, `
INSERT INTO comments (app_id, author, body, ip_address)
VALUES (?, ?, ?, ?)
RETURNING id, created_at`, c.AppID, c.Author, c.Body, c.IPAddress).Scan(&c.ID, &created)
	if err != nil {
		return Comment{}, err
	}
	c.CreatedAt = parseSQLiteTime(created)
	return c, nil
}

// ListComments returns comments for an app newest first.
func (s *Store) ListComments(ctx context.Context, appID int64) ([]Comment, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, app_id, author, body, ip_address, created_at
FROM comments WHERE app_id = ? ORDER BY id DESC`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Comment
	for rows.Next() {
		var c Comment
		var created string
		if err := rows.Scan(&c.ID, &c.AppID, &c.Author, &c.Body, &c.IPAddress, &created); err != nil {
			return nil, err
		}
		c.CreatedAt = parseSQLiteTime(created)
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteComment removes a single comment by id.
func (s *Store) DeleteComment(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM comments WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ─── Analytics ────────────────────────────────────────────────────────────────

// AnalyticsSummary holds aggregate metrics for the analytics panel.
type AnalyticsSummary struct {
	UniqueVisitors int64
	TotalPageViews int64
	AvgDurationMs  int64
}

// PageStat is one row in the top-pages breakdown.
type PageStat struct {
	PageKey       string
	UniqueVisits  int64
	AvgDurationMs int64
}

// AppStat combines analytics visit data with download counts for one app.
type AppStat struct {
	PackageName   string
	Label         string
	IconPath      string
	UniqueVisits  int64
	Downloads     int64
	AvgDurationMs int64
}

// RecordVisit inserts a new analytics row for (pageKey, ipHash, date).
// If a row already exists for that combination (same IP, same page, same day)
// the INSERT is silently ignored — deduplication is enforced by the unique index.
func (s *Store) RecordVisit(ctx context.Context, pageKey, ipHash, date string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO analytics (page_key, ip_hash, date) VALUES (?, ?, ?)`,
		pageKey, ipHash, date)
	return err
}

// UpdateDuration sets the stored duration for a visit to the greater of the
// current value and the supplied value. Only updates rows that already exist
// (i.e. were created by RecordVisit) so a rogue beacon cannot insert rows.
func (s *Store) UpdateDuration(ctx context.Context, pageKey, ipHash, date string, ms int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE analytics SET duration_ms = MAX(duration_ms, ?)
		 WHERE page_key = ? AND ip_hash = ? AND date = ?`,
		ms, pageKey, ipHash, date)
	return err
}

// GetAnalyticsSummary returns aggregate metrics for all visits on or after since.
func (s *Store) GetAnalyticsSummary(ctx context.Context, since time.Time) (AnalyticsSummary, error) {
	sinceDate := since.UTC().Format("2006-01-02")
	var sum AnalyticsSummary
	err := s.db.QueryRowContext(ctx, `
SELECT
	COUNT(DISTINCT ip_hash)                                                        AS unique_visitors,
	COUNT(*)                                                                       AS total_page_views,
	CAST(COALESCE(AVG(CASE WHEN duration_ms > 0 THEN duration_ms END), 0) AS INTEGER) AS avg_duration_ms
FROM analytics
WHERE date >= ?`, sinceDate).Scan(&sum.UniqueVisitors, &sum.TotalPageViews, &sum.AvgDurationMs)
	return sum, err
}

// GetTopPages returns the top `limit` pages by unique visitor count for visits
// on or after since, ordered descending.
func (s *Store) GetTopPages(ctx context.Context, since time.Time, limit int) ([]PageStat, error) {
	sinceDate := since.UTC().Format("2006-01-02")
	rows, err := s.db.QueryContext(ctx, `
SELECT
	page_key,
	COUNT(DISTINCT ip_hash)                                                           AS unique_visits,
	CAST(COALESCE(AVG(CASE WHEN duration_ms > 0 THEN duration_ms END), 0) AS INTEGER) AS avg_duration_ms
FROM analytics
WHERE date >= ?
GROUP BY page_key
ORDER BY unique_visits DESC, page_key ASC
LIMIT ?`, sinceDate, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PageStat
	for rows.Next() {
		var p PageStat
		if err := rows.Scan(&p.PageKey, &p.UniqueVisits, &p.AvgDurationMs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetAppAnalytics returns per-app visit and download stats for visits on or
// after since. Only apps that have at least one visit or one download are
// included.
func (s *Store) GetAppAnalytics(ctx context.Context, since time.Time) ([]AppStat, error) {
	sinceDate := since.UTC().Format("2006-01-02")
	rows, err := s.db.QueryContext(ctx, `
SELECT
	a.package_name,
	a.label,
	a.icon_path,
	COALESCE(v.unique_visits, 0)   AS unique_visits,
	COALESCE(dl.downloads, 0)      AS downloads,
	COALESCE(v.avg_duration_ms, 0) AS avg_duration_ms
FROM apps a
LEFT JOIN (
	SELECT
		SUBSTR(page_key, 6) AS package_name,
		COUNT(DISTINCT ip_hash) AS unique_visits,
		CAST(COALESCE(AVG(CASE WHEN duration_ms > 0 THEN duration_ms END), 0) AS INTEGER) AS avg_duration_ms
	FROM analytics
	WHERE page_key LIKE '/app/%' AND date >= ?
	GROUP BY page_key
) v ON v.package_name = a.package_name
LEFT JOIN (
	SELECT ver.app_id, SUM(ver.downloads) AS downloads
	FROM versions ver
	GROUP BY ver.app_id
) dl ON dl.app_id = a.id
WHERE COALESCE(v.unique_visits, 0) > 0 OR COALESCE(dl.downloads, 0) > 0
ORDER BY unique_visits DESC, downloads DESC, a.label ASC`, sinceDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AppStat
	for rows.Next() {
		var as AppStat
		if err := rows.Scan(&as.PackageName, &as.Label, &as.IconPath,
			&as.UniqueVisits, &as.Downloads, &as.AvgDurationMs); err != nil {
			return nil, err
		}
		out = append(out, as)
	}
	return out, rows.Err()
}

// PruneAnalytics deletes all analytics rows with a date strictly before the
// given cutoff time. Returns the number of rows removed.
func (s *Store) PruneAnalytics(ctx context.Context, before time.Time) (int64, error) {
	cutoff := before.UTC().Format("2006-01-02")
	res, err := s.db.ExecContext(ctx, `DELETE FROM analytics WHERE date < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
