// Package handlers wires HTTP routes to the store, storage, auth, and APK
// parsing layers, rendering Templ templates for full pages and HTMX fragments.
package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"image/png"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "golang.org/x/image/webp"

	appstore "github.com/sumeetpatelyt/app-store"
	"github.com/sumeetpatelyt/app-store/internal/apkparse"
	"github.com/sumeetpatelyt/app-store/internal/auth"
	"github.com/sumeetpatelyt/app-store/internal/progress"
	"github.com/sumeetpatelyt/app-store/internal/storage"
	"github.com/sumeetpatelyt/app-store/internal/store"
	"github.com/sumeetpatelyt/app-store/internal/templates"
)

// maxUploadBytes bounds a single APK upload (nginx also enforces a limit).
const maxUploadBytes = 4 << 30 // 4 GiB

// maxIconBytes bounds a custom admin icon upload.
const maxIconBytes = 2 << 20 // 2 MiB

// maxIconDim bounds decoded custom icon width/height to prevent image bombs.
const maxIconDim = 4096

// Config carries environment-derived settings into the server.
type Config struct {
	ListenAddr     string
	DBPath         string
	APKDir         string // local temp/storage dir; always required
	StorageBackend string // "local" or "r2" (defaults to "r2" if R2AccountID is set, else "local")
	AdminHash      string
	AdminPlain     string
	SessionSecret  string
	SiteURL        string // e.g. https://store.kaliya.tech (for share links)

	// R2 — leave empty to use local filesystem storage.
	R2AccountID       string
	R2Bucket          string
	R2AccessKeyID     string
	R2SecretAccessKey string
	R2PublicURL       string

	// VersionLimit is how many versions to keep per app (default 3).
	VersionLimit int
}

// Server owns the runtime dependencies. Parse is injectable so tests exercise
// the upload flow with a stub parser instead of a real APK.
type Server struct {
	Store        *store.Store
	Files        storage.Backend // may be *storage.Storage or *storage.R2
	Auth         *auth.Auth
	Progress     *progress.Map
	SiteURL      string
	BackendName  string
	BucketName   string
	TempDir      string
	VersionLimit int
	Parse        func(string) (apkparse.Info, error)
	logger       *log.Logger
	commentMu    sync.Mutex
	commentSeen  map[string]time.Time
}

// New builds a Server from configuration.
func New(cfg Config) (*Server, error) {
	if cfg.DBPath == "" {
		return nil, errors.New("handlers: DB_PATH required")
	}
	if cfg.APKDir == "" {
		return nil, errors.New("handlers: APK_DIR required")
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, err
	}

	logger := log.New(os.Stderr, "kaliya-store ", log.LstdFlags)

	backend := strings.ToLower(strings.TrimSpace(cfg.StorageBackend))
	if backend == "" {
		if cfg.R2AccountID != "" {
			backend = "r2"
		} else {
			backend = "local"
		}
	}

	var files storage.Backend
	var bucketName string
	switch backend {
	case "r2":
		if err := os.MkdirAll(cfg.APKDir, 0o755); err != nil {
			st.Close()
			return nil, fmt.Errorf("handlers: create temp dir: %w", err)
		}
		r2, err := storage.NewR2(storage.R2Config{
			AccountID:       cfg.R2AccountID,
			Bucket:          cfg.R2Bucket,
			AccessKeyID:     cfg.R2AccessKeyID,
			SecretAccessKey: cfg.R2SecretAccessKey,
			PublicBaseURL:   cfg.R2PublicURL,
			TempDir:         cfg.APKDir,
		})
		if err != nil {
			st.Close()
			return nil, fmt.Errorf("handlers: R2: %w", err)
		}
		files = r2
		bucketName = cfg.R2Bucket
		logger.Printf("storage backend: r2 (bucket=%s)", cfg.R2Bucket)
	case "local":
		fs, err := storage.New(cfg.APKDir)
		if err != nil {
			st.Close()
			return nil, err
		}
		files = fs
		bucketName = filepath.Base(cfg.APKDir)
		logger.Printf("storage backend: local (dir=%s)", cfg.APKDir)
	default:
		st.Close()
		return nil, fmt.Errorf("handlers: unknown STORAGE_BACKEND %q (use local or r2)", cfg.StorageBackend)
	}

	au, err := auth.New(cfg.AdminHash, cfg.AdminPlain, cfg.SessionSecret)
	if err != nil {
		st.Close()
		return nil, err
	}
	siteURL := strings.TrimRight(cfg.SiteURL, "/")
	if siteURL == "" {
		siteURL = "https://store.kaliya.tech"
	}
	versionLimit := cfg.VersionLimit
	if versionLimit <= 0 {
		versionLimit = 3
	}
	srv := &Server{
		Store:        st,
		Files:        files,
		Auth:         au,
		Progress:     progress.New(5 * time.Minute),
		SiteURL:      siteURL,
		BackendName:  backend,
		BucketName:   bucketName,
		TempDir:      cfg.APKDir,
		VersionLimit: versionLimit,
		Parse:        apkparse.Parse,
		logger:       logger,
		commentSeen:  make(map[string]time.Time),
	}

	// Prune analytics rows older than 90 days on startup, then repeat daily.
	go srv.runAnalyticsPrune()

	return srv, nil
}

// runAnalyticsPrune deletes analytics rows older than 90 days. It runs once
// immediately, then sleeps until the next UTC midnight and repeats daily.
func (s *Server) runAnalyticsPrune() {
	prune := func() {
		cutoff := time.Now().UTC().AddDate(0, 0, -90)
		n, err := s.Store.PruneAnalytics(context.Background(), cutoff)
		if err != nil {
			s.logger.Printf("analytics prune: %v", err)
		} else if n > 0 {
			s.logger.Printf("analytics prune: removed %d rows older than %s", n, cutoff.Format("2006-01-02"))
		}
	}
	prune()
	for {
		now := time.Now().UTC()
		next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		time.Sleep(time.Until(next))
		prune()
	}
}

// Close releases resources.
func (s *Server) Close() error { return s.Store.Close() }

// Routes builds the HTTP handler with all endpoints registered.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /apps", s.handleAppsFragment)
	mux.HandleFunc("GET /app/{package}", s.handleDetail)
	mux.HandleFunc("POST /app/{package}/comment", s.handleAddComment)
	mux.HandleFunc("GET /icon/{package}", s.handleIcon)
	mux.HandleFunc("GET /download/{id}", s.handleDownload)
	mux.HandleFunc("GET /progress/{dlid}", s.handleProgressSSE)
	mux.HandleFunc("GET /manifest.json", s.handleManifest)
	mux.HandleFunc("GET /robots.txt", s.handleRobots)
	mux.HandleFunc("GET /sitemap.xml", s.handleSitemap)
	mux.HandleFunc("POST /beacon", s.handleBeacon)

	// Admin routes registered only on the secret /hattna prefix so /admin
	// never leaks the secret login URL via a redirect.
	const prefix = "/hattna"
	mux.HandleFunc("GET "+prefix+"/login", s.handleLoginForm)
	mux.HandleFunc("POST "+prefix+"/login", s.handleLoginPost)
	mux.HandleFunc("POST "+prefix+"/logout", s.handleLogout)
	mux.HandleFunc("GET "+prefix, s.Auth.RequireAdmin(s.handleAdmin))
	mux.HandleFunc("GET "+prefix+"/apps", s.Auth.RequireAdmin(s.handleAdminApps))
	mux.HandleFunc("GET "+prefix+"/analytics", s.Auth.RequireAdmin(s.handleAnalytics))
	mux.HandleFunc("POST "+prefix+"/upload", s.Auth.RequireAdmin(s.handleUpload))
	mux.HandleFunc("POST "+prefix+"/app/{id}", s.Auth.RequireAdmin(s.handleUpdateApp))
	mux.HandleFunc("POST "+prefix+"/app/{id}/icon", s.Auth.RequireAdmin(s.handleUploadIcon))
	mux.HandleFunc("DELETE "+prefix+"/app/{id}", s.Auth.RequireAdmin(s.handleDeleteApp))
	mux.HandleFunc("DELETE "+prefix+"/version/{id}", s.Auth.RequireAdmin(s.handleDeleteVersion))
	mux.HandleFunc("DELETE "+prefix+"/comment/{id}", s.Auth.RequireAdmin(s.handleDeleteComment))

	if sub, err := appstore.Static(); err == nil {
		staticHandler := http.FileServerFS(sub)
		mux.Handle("GET /static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Long-lived immutable cache for versioned static assets.
			// All assets are embedded at build time so the hash never changes
			// within a binary; a redeploy rotates the binary and thus busts cache.
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			staticHandler.ServeHTTP(w, r)
		})))
	} else {
		s.logger.Printf("static assets unavailable: %v", err)
	}

	return requestLog(s.logger, s.analyticsMiddleware(mux))
}

func requestLog(l *log.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Security headers on every response.
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		// CSP: standard Alpine.js v3 compiles x-* expressions with AsyncFunction,
		// which requires 'unsafe-eval'. Inline script/style are allowed for the
		// keyboard-shortcut snippet and dynamic width/background styles.
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; connect-src 'self'")
		// HSTS: tell browsers to always use HTTPS (1 year).
		if r.Header.Get("X-Forwarded-Proto") == "https" || r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
		if r.Method != http.MethodGet {
			l.Printf("%s %s", r.Method, r.URL.Path)
		}
	})
}

func renderErr(w http.ResponseWriter, status int, msg string) {
	http.Error(w, msg, status)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	s.renderListing(w, r, "")
}

func (s *Server) handleAppsFragment(w http.ResponseWriter, r *http.Request) {
	s.renderListing(w, r, strings.TrimSpace(r.URL.Query().Get("q")))
}

func (s *Server) renderListing(w http.ResponseWriter, r *http.Request, q string) {
	apps, err := s.Store.ListPublicApps(r.Context(), q)
	if err != nil {
		renderErr(w, http.StatusInternalServerError, "listing failed")
		return
	}
	if r.Header.Get("HX-Request") != "" && r.URL.Path == "/apps" {
		if err := templates.Grid(apps, s.Auth.IsAdmin(r), q != "").Render(r.Context(), w); err != nil {
			s.logger.Printf("render grid: %v", err)
		}
		return
	}
	if err := templates.Index(apps, q, s.Auth.IsAdmin(r)).Render(r.Context(), w); err != nil {
		s.logger.Printf("render index: %v", err)
	}
}

func (s *Server) handleDetail(w http.ResponseWriter, r *http.Request) {
	pkg := r.PathValue("package")
	app, err := s.Store.GetApp(r.Context(), pkg)
	if errors.Is(err, store.ErrNotFound) {
		renderErr(w, http.StatusNotFound, "app not found")
		return
	} else if err != nil {
		renderErr(w, http.StatusInternalServerError, "detail failed")
		return
	}
	versions, err := s.Store.ListVersions(r.Context(), app.ID)
	if err != nil {
		renderErr(w, http.StatusInternalServerError, "versions failed")
		return
	}
	comments, err := s.Store.ListComments(r.Context(), app.ID)
	if err != nil {
		s.logger.Printf("comments for %s: %v", pkg, err)
		comments = nil
	}
	if err := templates.Detail(app, versions, comments, s.Auth.IsAdmin(r), s.SiteURL).Render(r.Context(), w); err != nil {
		s.logger.Printf("render detail: %v", err)
	}
}

// clientIP extracts the visitor's IP address behind nginx reverse proxy.
func clientIP(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); ip != "" {
		return ip
	}
	if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); ip != "" {
		return ip
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		if ip := strings.TrimSpace(parts[0]); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (s *Server) allowComment(ip string) bool {
	if ip == "" {
		return true
	}
	now := time.Now()
	s.commentMu.Lock()
	defer s.commentMu.Unlock()
	if s.commentSeen == nil {
		s.commentSeen = make(map[string]time.Time)
	}
	// Light periodic cleanup so the map stays small.
	if len(s.commentSeen) > 512 {
		cutoff := now.Add(-1 * time.Minute)
		for k, t := range s.commentSeen {
			if t.Before(cutoff) {
				delete(s.commentSeen, k)
			}
		}
	}
	if last, ok := s.commentSeen[ip]; ok && now.Sub(last) < 3*time.Second {
		return false
	}
	s.commentSeen[ip] = now
	return true
}

func (s *Server) handleAddComment(w http.ResponseWriter, r *http.Request) {
	pkg := r.PathValue("package")
	app, err := s.Store.GetApp(r.Context(), pkg)
	if errors.Is(err, store.ErrNotFound) {
		renderErr(w, http.StatusNotFound, "app not found")
		return
	} else if err != nil {
		renderErr(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if err := r.ParseForm(); err != nil {
		renderErr(w, http.StatusBadRequest, "bad form")
		return
	}
	author := strings.TrimSpace(r.PostFormValue("author"))
	if ar := []rune(author); len(ar) > 80 {
		author = string(ar[:80])
	}
	body := strings.TrimSpace(r.PostFormValue("body"))
	isAdmin := s.Auth.IsAdmin(r)
	renderComments := func(notice string, isErr bool) {
		comments, cerr := s.Store.ListComments(r.Context(), app.ID)
		if cerr != nil {
			s.logger.Printf("list comments for %s: %v", pkg, cerr)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := templates.CommentsSection(app.PackageName, comments, isAdmin, notice, isErr).Render(r.Context(), w); err != nil {
			s.logger.Printf("render comments: %v", err)
		}
	}
	if body == "" {
		renderComments("Please write a comment before sending.", true)
		return
	}
	if len([]rune(body)) > 1000 {
		renderComments("Comment must be 1000 characters or fewer.", true)
		return
	}
	ip := clientIP(r)
	if !isAdmin && !s.allowComment(ip) {
		renderComments("Please wait a moment before posting another comment.", true)
		return
	}
	if _, err := s.Store.AddComment(r.Context(), store.Comment{
		AppID:     app.ID,
		Author:    author,
		Body:      body,
		IPAddress: ip,
	}); err != nil {
		s.logger.Printf("add comment for %s: %v", pkg, err)
		renderComments("Could not save comment. Please try again.", true)
		return
	}
	s.logger.Printf("comment posted on %s from %s", pkg, ip)
	renderComments("Comment posted. Thanks for the feedback!", false)
}

func (s *Server) handleDeleteComment(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		renderErr(w, http.StatusBadRequest, "bad comment id")
		return
	}
	if err := s.Store.DeleteComment(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			renderErr(w, http.StatusNotFound, "comment not found")
			return
		}
		renderErr(w, http.StatusInternalServerError, "delete comment failed")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleIcon(w http.ResponseWriter, r *http.Request) {
	app, err := s.Store.GetApp(r.Context(), r.PathValue("package"))
	if err != nil || app.IconPath == "" {
		http.NotFound(w, r)
		return
	}
	if pub := s.Files.PublicURL(app.IconPath); pub != "" {
		http.Redirect(w, r, pub, http.StatusFound)
		return
	}
	f, _, err := s.Files.Open(app.IconPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	io.Copy(w, f)
}

var unsafeFilename = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func downloadFilename(label, pkg, versionName string) string {
	name := unsafeFilename.ReplaceAllString(label, "-")
	name = strings.Trim(name, "-")
	if name == "" {
		name = unsafeFilename.ReplaceAllString(pkg, "-")
	}
	if versionName != "" {
		name += "-" + unsafeFilename.ReplaceAllString(versionName, "-")
	}
	if name == "" {
		name = "app"
	}
	return name + ".apk"
}

const maxProgressPerClient = 10

type countingWriter struct {
	http.ResponseWriter
	dlID string
	prog *progress.Map
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.ResponseWriter.Write(p)
	if n > 0 {
		cw.prog.Add(cw.dlID, int64(n))
	}
	return n, err
}

var dlIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		renderErr(w, http.StatusBadRequest, "bad version id")
		return
	}
	vd, err := s.Store.GetVersion(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		renderErr(w, http.StatusInternalServerError, "lookup failed")
		return
	}

	name := downloadFilename(vd.AppLabel, vd.AppPackage, vd.VersionName)

	// R2 path: redirect directly to the public R2 URL (unlimited free egress).
	// Before redirecting, pre-create a finished progress entry so the SSE
	// widget resolves to "done" immediately instead of timing out to "error".
	if pub := s.Files.PublicURL(vd.FilePath); pub != "" {
		if r.Method == http.MethodGet {
			if err := s.Store.IncrementDownload(r.Context(), id); err != nil {
				s.logger.Printf("increment download for %d: %v", id, err)
			}
		}
		// If the client supplied a dlid, mark it done right now so the SSE
		// endpoint sends a done event immediately instead of timing out.
		if dlID := r.URL.Query().Get("dlid"); dlIDRe.MatchString(dlID) {
			if s.Progress.Create(dlID, vd.SizeBytes) {
				s.Progress.Finish(dlID)
			}
		}
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
		http.Redirect(w, r, pub, http.StatusFound)
		return
	}

	// Local filesystem path: stream with http.ServeContent and optional SSE progress.
	f, total, err := s.Files.Open(vd.FilePath)
	if err != nil {
		renderErr(w, http.StatusGone, "apk file missing")
		return
	}
	defer f.Close()

	if r.Method == http.MethodGet && r.Header.Get("Range") == "" {
		if err := s.Store.IncrementDownload(r.Context(), id); err != nil {
			s.logger.Printf("increment download for %d: %v", id, err)
		}
	}

	type stater interface{ Stat() (os.FileInfo, error) }
	var modTime = time.Time{}
	if sf, ok := f.(stater); ok {
		if fi, err := sf.Stat(); err == nil {
			modTime = fi.ModTime()
		}
	}

	w.Header().Set("Content-Type", "application/vnd.android.package-archive")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	w.Header().Set("ETag", `"`+vd.SHA256+`"`)
	w.Header().Set("Accept-Ranges", "bytes")

	dlID := r.URL.Query().Get("dlid")
	if dlIDRe.MatchString(dlID) && s.Progress.Len() < maxProgressPerClient*100 {
		if s.Progress.Create(dlID, total) {
			if rs, ok := f.(io.ReadSeeker); ok {
				cw := &countingWriter{ResponseWriter: w, dlID: dlID, prog: s.Progress}
				http.ServeContent(cw, r, name, modTime, rs)
				s.Progress.Finish(dlID)
				return
			}
		}
	}
	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, name, modTime, rs)
	} else {
		io.Copy(w, f)
	}
}

func (s *Server) handleProgressSSE(w http.ResponseWriter, r *http.Request) {
	dlID := r.PathValue("dlid")
	if !dlIDRe.MatchString(dlID) {
		renderErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		renderErr(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	staleLimit := 3 * time.Minute
	lastProgress := time.Now()
	started := time.Now()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			e, ok := s.Progress.Get(dlID)
			if !ok {
				// Grace period for the download request to reach /download first.
				if time.Since(started) < 2*time.Second {
					continue
				}
				fmt.Fprintf(w, "event: done\ndata: notfound\n\n")
				flusher.Flush()
				return
			}
			pct := 0
			if e.Total > 0 {
				pct = int(e.Sent * 100 / e.Total)
				if pct > 100 {
					pct = 100
				} else if pct < 0 {
					pct = 0
				}
			}
			if e.Sent > 0 {
				lastProgress = time.Now()
			}
			fmt.Fprintf(w, "event: progress\ndata: {\"pct\":%d,\"sent\":%d,\"total\":%d,\"done\":%t}\n\n",
				pct, e.Sent, e.Total, e.Done)
			flusher.Flush()
			if e.Done {
				return
			}
			if time.Since(lastProgress) > staleLimit {
				fmt.Fprintf(w, "event: stale\ndata: timeout\n\n")
				flusher.Flush()
				return
			}
		}
	}
}

func (s *Server) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	if s.Auth.IsAdmin(r) {
		http.Redirect(w, r, "/hattna", http.StatusSeeOther)
		return
	}
	if err := templates.Login("").Render(r.Context(), w); err != nil {
		s.logger.Printf("render login: %v", err)
	}
}

func (s *Server) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		renderErr(w, http.StatusBadRequest, "bad form")
		return
	}
	if !s.Auth.VerifyPassword(r.PostFormValue("password")) {
		w.WriteHeader(http.StatusUnauthorized)
		if err := templates.Login("Wrong password.").Render(r.Context(), w); err != nil {
			s.logger.Printf("render login error: %v", err)
		}
		return
	}
	s.Auth.SetSessionCookie(w, r)
	http.Redirect(w, r, "/hattna", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.Auth.ClearSessionCookie(w)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) buildAdminView(ctx context.Context, notice string, noticeErr bool) (templates.AdminView, error) {
	stats, err := s.Store.GetStats(ctx)
	if err != nil {
		return templates.AdminView{}, err
	}
	apps, err := s.Store.ListApps(ctx, "")
	if err != nil {
		return templates.AdminView{}, err
	}
	items := make([]templates.AdminApp, 0, len(apps))
	for _, a := range apps {
		vs, err := s.Store.ListVersions(ctx, a.ID)
		if err != nil {
			return templates.AdminView{}, err
		}
		items = append(items, templates.AdminApp{App: a, Versions: vs})
	}
	return templates.AdminView{
		Stats:        stats,
		Apps:         items,
		BackendName:  s.BackendName,
		BucketName:   s.BucketName,
		VersionLimit: s.VersionLimit,
		Notice:       notice,
		NoticeErr:    noticeErr,
	}, nil
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	view, err := s.buildAdminView(r.Context(), "", false)
	if err != nil {
		s.logger.Printf("build admin view: %v", err)
		renderErr(w, http.StatusInternalServerError, "admin dashboard failed")
		return
	}
	if err := templates.Admin(view).Render(r.Context(), w); err != nil {
		s.logger.Printf("render admin: %v", err)
	}
}

func (s *Server) handleAdminApps(w http.ResponseWriter, r *http.Request) {
	view, err := s.buildAdminView(r.Context(), "", false)
	if err != nil {
		s.logger.Printf("build admin apps: %v", err)
		renderErr(w, http.StatusInternalServerError, "failed to load apps")
		return
	}
	if err := templates.AdminDashboardBody(view).Render(r.Context(), w); err != nil {
		s.logger.Printf("render admin apps: %v", err)
	}
}

func (s *Server) handleAnalytics(w http.ResponseWriter, r *http.Request) {
	since := time.Now().UTC().AddDate(0, 0, -30)
	summary, err := s.Store.GetAnalyticsSummary(r.Context(), since)
	if err != nil {
		s.logger.Printf("analytics summary: %v", err)
		renderErr(w, http.StatusInternalServerError, "analytics unavailable")
		return
	}
	topPages, err := s.Store.GetTopPages(r.Context(), since, 10)
	if err != nil {
		s.logger.Printf("analytics top pages: %v", err)
		renderErr(w, http.StatusInternalServerError, "analytics unavailable")
		return
	}
	appStats, err := s.Store.GetAppAnalytics(r.Context(), since)
	if err != nil {
		s.logger.Printf("analytics app stats: %v", err)
		renderErr(w, http.StatusInternalServerError, "analytics unavailable")
		return
	}
	view := templates.AnalyticsView{
		Summary:  summary,
		TopPages: topPages,
		AppStats: appStats,
		Since:    since,
	}
	if err := templates.AnalyticsPage(view).Render(r.Context(), w); err != nil {
		s.logger.Printf("render analytics: %v", err)
	}
}

func (s *Server) handleUpdateApp(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		renderErr(w, http.StatusBadRequest, "bad app id")
		return
	}
	if err := r.ParseForm(); err != nil {
		renderErr(w, http.StatusBadRequest, "bad form")
		return
	}
	label := strings.TrimSpace(r.PostFormValue("label"))
	desc := strings.TrimSpace(r.PostFormValue("description"))
	if err := s.Store.UpdateAppMeta(r.Context(), id, label, desc); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			renderErr(w, http.StatusNotFound, "app not found")
			return
		}
		renderErr(w, http.StatusInternalServerError, "update failed")
		return
	}
	view, err := s.buildAdminView(r.Context(), "App details updated.", false)
	if err != nil {
		renderErr(w, http.StatusInternalServerError, "reload failed")
		return
	}
	if err := templates.AdminDashboardBody(view).Render(r.Context(), w); err != nil {
		s.logger.Printf("render admin after update: %v", err)
	}
}

func (s *Server) handleUploadIcon(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		renderErr(w, http.StatusBadRequest, "bad app id")
		return
	}
	app, err := s.Store.GetAppByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		renderErr(w, http.StatusNotFound, "app not found")
		return
	} else if err != nil {
		renderErr(w, http.StatusInternalServerError, "lookup failed")
		return
	}

	renderNotice := func(msg string, isErr bool) {
		view, berr := s.buildAdminView(r.Context(), msg, isErr)
		if berr != nil {
			s.logger.Printf("build admin view after icon upload: %v", berr)
			renderErr(w, http.StatusInternalServerError, msg)
			return
		}
		templates.AdminDashboardBody(view).Render(r.Context(), w)
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxIconBytes+64<<10)
	if err := r.ParseMultipartForm(maxIconBytes + 64<<10); err != nil {
		renderNotice("Icon must be under 2 MB.", true)
		return
	}
	f, _, err := r.FormFile("icon")
	if err != nil {
		renderNotice("Missing icon file.", true)
		return
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxIconBytes+1))
	if err != nil || int64(len(raw)) > maxIconBytes {
		renderNotice("Icon file exceeds 2 MB limit.", true)
		return
	}
	cfgImg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		renderNotice("Unsupported image format (use PNG, JPEG, or WebP).", true)
		return
	}
	if cfgImg.Width <= 0 || cfgImg.Height <= 0 || cfgImg.Width > maxIconDim || cfgImg.Height > maxIconDim {
		renderNotice(fmt.Sprintf("Icon dimensions must be at most %dx%d px.", maxIconDim, maxIconDim), true)
		return
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		renderNotice("Unsupported image format (use PNG, JPEG, or WebP).", true)
		return
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		renderNotice("Could not encode icon as PNG.", true)
		return
	}
	iconKey, err := s.Files.SaveIcon(app.PackageName, buf.Bytes())
	if err != nil {
		s.logger.Printf("custom icon save for %s: %v", app.PackageName, err)
		renderNotice("Failed to store icon.", true)
		return
	}
	if err := s.Store.SetAppIcon(r.Context(), id, iconKey); err != nil {
		s.logger.Printf("custom icon db update for %s: %v", app.PackageName, err)
		renderNotice("Failed to update icon record.", true)
		return
	}
	renderNotice("Updated icon for "+app.Label+".", false)
}

func (s *Server) handleDeleteApp(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		renderErr(w, http.StatusBadRequest, "bad app id")
		return
	}
	keys, err := s.Store.DeleteApp(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		renderErr(w, http.StatusNotFound, "app not found")
		return
	} else if err != nil {
		renderErr(w, http.StatusInternalServerError, "delete app failed")
		return
	}
	for _, k := range keys {
		if err := s.Files.Delete(k); err != nil {
			s.logger.Printf("delete app file %s: %v", k, err)
		}
	}
	view, err := s.buildAdminView(r.Context(), "App and all its versions deleted.", false)
	if err != nil {
		renderErr(w, http.StatusInternalServerError, "reload failed")
		return
	}
	templates.AdminDashboardBody(view).Render(r.Context(), w)
}

// handleUpload receives the multipart APK, parses it, persists file + rows in
// one sequence, and prunes retention beyond 3 versions per app.
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)

	mr, err := r.MultipartReader()
	if err != nil {
		renderErr(w, http.StatusBadRequest, "expected multipart form")
		return
	}

	tmp, err := os.CreateTemp(s.TempDir, "kstore-upload-*.apk")
	if err != nil {
		renderErr(w, http.StatusInternalServerError, "temp file failed")
		return
	}
	tmpPath := tmp.Name()
	defer func() {
		tmp.Close()
		os.Remove(tmpPath)
	}()

	customLabel := ""
	description := ""
	targetAppIDStr := ""
	haveAPK := false
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			renderErr(w, http.StatusBadRequest, "malformed multipart body")
			return
		}
		switch part.FormName() {
		case "apk":
			if haveAPK {
				part.Close()
				continue
			}
			haveAPK = true
			if _, err := io.Copy(tmp, part); err != nil {
				part.Close()
				renderErr(w, http.StatusBadRequest, "upload read failed")
				return
			}
		case "target_app_id":
			b, err := io.ReadAll(io.LimitReader(part, 32))
			if err == nil {
				targetAppIDStr = strings.TrimSpace(string(b))
			}
		case "label":
			b, err := io.ReadAll(io.LimitReader(part, 256))
			if err == nil {
				customLabel = strings.TrimSpace(string(b))
			}
		case "description":
			b, err := io.ReadAll(io.LimitReader(part, 8<<10))
			if err == nil {
				description = strings.TrimSpace(string(b))
			}
		}
		part.Close()
	}
	tmp.Close()
	if !haveAPK {
		renderErr(w, http.StatusBadRequest, "missing apk file field")
		return
	}

	ctx := context.Background()
	var targetApp *store.App
	if targetAppIDStr != "" {
		tid, err := strconv.ParseInt(targetAppIDStr, 10, 64)
		if err != nil || tid <= 0 {
			renderErr(w, http.StatusBadRequest, "invalid target app")
			return
		}
		a, err := s.Store.GetAppByID(ctx, tid)
		if errors.Is(err, store.ErrNotFound) {
			renderErr(w, http.StatusBadRequest, "target app not found")
			return
		} else if err != nil {
			renderErr(w, http.StatusInternalServerError, "lookup target app failed")
			return
		}
		targetApp = &a
	}

	info, err := s.Parse(tmpPath)
	if err != nil {
		renderErr(w, http.StatusBadRequest, "could not parse APK: "+err.Error())
		return
	}
	if customLabel != "" {
		info.Label = customLabel
	}

	storePkg := info.Package
	displayLabel := info.Label
	if targetApp != nil {
		storePkg = targetApp.PackageName
		displayLabel = targetApp.Label
	}

	apkRel, err := s.Files.Save(tmpPath, storePkg, info.VersionCode)
	if err != nil {
		s.logger.Printf("store apk for %s (code %d): %v", storePkg, info.VersionCode, err)
		renderErr(w, http.StatusInternalServerError, "storing apk failed")
		return
	}

	var appID int64
	hasIcon := len(info.IconPNG) > 0
	if targetApp != nil {
		appID = targetApp.ID
		// Only update label/description if admin explicitly supplied non-empty overrides.
		if customLabel != "" || description != "" {
			if _, uerr := s.Store.UpsertApp(ctx, store.App{
				PackageName: targetApp.PackageName,
				Label:       customLabel,
				Description: description,
			}); uerr != nil {
				s.logger.Printf("update target app %s: %v", targetApp.PackageName, uerr)
			} else if customLabel != "" {
				displayLabel = customLabel
			}
		}
		// Only attach extracted icon if the target app does not already have one.
		if targetApp.IconPath == "" && hasIcon {
			if iconRel, ierr := s.Files.SaveIcon(targetApp.PackageName, info.IconPNG); ierr == nil {
				if uerr := s.Store.SetAppIcon(ctx, appID, iconRel); uerr != nil {
					s.logger.Printf("icon db update for %s: %v", targetApp.PackageName, uerr)
				}
			} else {
				hasIcon = false
				s.logger.Printf("icon save for %s: %v", targetApp.PackageName, ierr)
			}
		} else {
			hasIcon = targetApp.IconPath != ""
		}
	} else {
		appID, err = s.Store.UpsertApp(ctx, store.App{
			PackageName: info.Package,
			Label:       info.Label,
			IconPath:    "",
			Description: description,
		})
		if err != nil {
			s.Files.Delete(apkRel)
			renderErr(w, http.StatusInternalServerError, "saving app failed")
			return
		}
		if hasIcon {
			iconRel, err := s.Files.SaveIcon(info.Package, info.IconPNG)
			if err == nil {
				if _, uerr := s.Store.UpsertApp(ctx, store.App{PackageName: info.Package, IconPath: iconRel}); uerr != nil {
					s.logger.Printf("icon db update for %s: %v", info.Package, uerr)
				}
			} else {
				hasIcon = false
				s.logger.Printf("icon save for %s: %v", info.Package, err)
			}
		}
	}
	if _, err := s.Store.AddVersion(ctx, store.Version{
		AppID:       appID,
		VersionName: info.VersionName,
		VersionCode: info.VersionCode,
		SizeBytes:   info.SizeBytes,
		FilePath:    apkRel,
		SHA256:      info.SHA256,
	}); err != nil {
		s.Files.Delete(apkRel)
		renderErr(w, http.StatusInternalServerError, "saving version failed")
		return
	}

	pruned, err := s.Store.PruneVersions(ctx, appID, s.VersionLimit)
	if err != nil {
		s.logger.Printf("prune for app %d: %v", appID, err)
	}
	for _, p := range pruned {
		if err := s.Files.Delete(p.FilePath); err != nil {
			s.logger.Printf("delete pruned file %s: %v", p.FilePath, err)
		} else {
			s.logger.Printf("pruned old version %d (%s)", p.ID, filepath.Base(p.FilePath))
		}
	}

	w.Header().Set("HX-Trigger", "appsChanged")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := templates.UploadResult(displayLabel, info.VersionName, storePkg, hasIcon).Render(r.Context(), w); err != nil {
		s.logger.Printf("render upload result: %v", err)
	}
}

func (s *Server) handleDeleteVersion(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		renderErr(w, http.StatusBadRequest, "bad version id")
		return
	}
	v, err := s.Store.DeleteVersion(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		renderErr(w, http.StatusNotFound, "version not found")
		return
	} else if err != nil {
		renderErr(w, http.StatusInternalServerError, "delete failed")
		return
	}
	if err := s.Files.Delete(v.FilePath); err != nil {
		s.logger.Printf("delete file for version %d: %v", id, err)
	}
	w.Header().Set("HX-Trigger", "appsChanged")
	w.WriteHeader(http.StatusOK)
}

// handleManifest serves the PWA web app manifest so browsers can offer
// "Add to Home Screen" and show the store as a standalone installed app.
func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	fmt.Fprintf(w, `{
  "name": "Kaliya Store",
  "short_name": "Kaliya",
  "description": "Self-hosted APK distribution — browse, search and download apps.",
  "start_url": "/",
  "id": "/",
  "display": "standalone",
  "orientation": "portrait",
  "theme_color": "#000000",
  "background_color": "#0d1117",
  "icons": [
    { "src": "/static/logo.png", "sizes": "1024x1024", "type": "image/png", "purpose": "any maskable" }
  ],
  "categories": ["utilities"],
  "screenshots": []
}`)
}

// handleRobots serves robots.txt — allow all crawlers, link to sitemap.
func (s *Server) handleRobots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	fmt.Fprintf(w, "User-agent: *\nAllow: /\nDisallow: /hattna\nSitemap: %s/sitemap.xml\n", s.SiteURL)
}

// handleSitemap generates a minimal XML sitemap listing every public app page.
func (s *Server) handleSitemap(w http.ResponseWriter, r *http.Request) {
	apps, err := s.Store.ListPublicApps(r.Context(), "")
	if err != nil {
		renderErr(w, http.StatusInternalServerError, "sitemap failed")
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>`+"\n")
	fmt.Fprintf(w, `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+"\n")
	writeLoc := func(raw string) {
		fmt.Fprint(w, "  <url><loc>")
		_ = xml.EscapeText(w, []byte(raw))
		fmt.Fprint(w, "</loc></url>\n")
	}
	writeLoc(s.SiteURL + "/")
	for _, a := range apps {
		writeLoc(s.SiteURL + "/app/" + url.PathEscape(a.PackageName))
	}
	fmt.Fprintf(w, "</urlset>\n")
}

// ─── Analytics middleware & beacon ────────────────────────────────────────────

// statusCapture wraps ResponseWriter to capture the HTTP status code written
// by a handler, so the analytics middleware can inspect it after the fact.
type statusCapture struct {
	http.ResponseWriter
	status int
}

func (sc *statusCapture) WriteHeader(code int) {
	sc.status = code
	sc.ResponseWriter.WriteHeader(code)
}

func (sc *statusCapture) Write(b []byte) (int, error) {
	if sc.status == 0 {
		sc.status = http.StatusOK
	}
	return sc.ResponseWriter.Write(b)
}

// analyticsPageKey derives the canonical page_key for a request path, or
// returns "" if the request should not be tracked.
//
// Tracked page keys:
//   - "/"              — home listing
//   - "/app/<pkg>"     — app detail page
//   - "/download"      — any APK download (version ID normalised away)
//
// Everything else (static assets, icons, admin, HTMX fragments, etc.) returns "".
func analyticsPageKey(r *http.Request) string {
	// Skip non-GET and HTMX fragment refreshes.
	if r.Method != http.MethodGet {
		return ""
	}
	if r.Header.Get("HX-Request") != "" {
		return ""
	}
	p := r.URL.Path
	switch {
	case p == "/":
		return "/"
	case strings.HasPrefix(p, "/app/"):
		pkg := strings.TrimPrefix(p, "/app/")
		if pkg == "" {
			return ""
		}
		return "/app/" + pkg
	case strings.HasPrefix(p, "/download/"):
		return "/download"
	default:
		return ""
	}
}

// hashIP returns the hex-encoded SHA-256 of the visitor's IP address so the
// raw IP is never stored in the analytics table.
func hashIP(ip string) string {
	h := sha256.Sum256([]byte(ip))
	return hex.EncodeToString(h[:])
}

// analyticsMiddleware records a visit row for eligible page requests after the
// inner handler has finished. The DB write happens in a goroutine so it never
// adds latency to the response.
func (s *Server) analyticsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageKey := analyticsPageKey(r)
		if pageKey == "" {
			next.ServeHTTP(w, r)
			return
		}
		sc := &statusCapture{ResponseWriter: w}
		next.ServeHTTP(sc, r)
		if sc.status != 0 && sc.status != http.StatusOK {
			return
		}
		ip := clientIP(r)
		ipHash := hashIP(ip)
		date := time.Now().UTC().Format("2006-01-02")
		go func() {
			if err := s.Store.RecordVisit(context.Background(), pageKey, ipHash, date); err != nil {
				s.logger.Printf("analytics record visit %s: %v", pageKey, err)
			}
		}()
	})
}

// maxBeaconDuration caps the duration_ms a beacon may report to 1 hour.
const maxBeaconDuration = int64(60 * 60 * 1000)

// handleBeacon accepts time-on-page data sent by the client-side JS beacon.
// It always responds 204 — the browser ignores the body for sendBeacon calls.
//
// Expected form fields:
//
//	page_key    — the canonical page key (must start with "/" and ≤ 128 chars)
//	duration_ms — time the user spent on the page in milliseconds (1–3600000)
func (s *Server) handleBeacon(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	pageKey := strings.TrimSpace(r.PostFormValue("page_key"))
	if pageKey == "" || !strings.HasPrefix(pageKey, "/") || len(pageKey) > 128 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	msStr := strings.TrimSpace(r.PostFormValue("duration_ms"))
	ms, err := strconv.ParseInt(msStr, 10, 64)
	if err != nil || ms < 1 || ms > maxBeaconDuration {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ip := clientIP(r)
	ipHash := hashIP(ip)
	date := time.Now().UTC().Format("2006-01-02")
	go func() {
		if err := s.Store.UpdateDuration(context.Background(), pageKey, ipHash, date, ms); err != nil {
			s.logger.Printf("analytics update duration %s: %v", pageKey, err)
		}
	}()
	w.WriteHeader(http.StatusNoContent)
}
