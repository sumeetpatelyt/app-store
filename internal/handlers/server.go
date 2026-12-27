// Package handlers wires HTTP routes to the store, storage, auth, and APK
// parsing layers, rendering Templ templates for full pages and HTMX fragments.
package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	appstore "github.com/sumeetpatelyt/app-store"
	"github.com/sumeetpatelyt/app-store/internal/apkparse"
	"github.com/sumeetpatelyt/app-store/internal/auth"
	"github.com/sumeetpatelyt/app-store/internal/progress"
	"github.com/sumeetpatelyt/app-store/internal/store"
	"github.com/sumeetpatelyt/app-store/internal/storage"
	"github.com/sumeetpatelyt/app-store/internal/templates"
)

// maxUploadBytes bounds a single APK upload (nginx also enforces a limit).
const maxUploadBytes = 4 << 30 // 4 GiB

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
}

// Server owns the runtime dependencies. Parse is injectable so tests exercise
// the upload flow with a stub parser instead of a real APK.
type Server struct {
	Store    *store.Store
	Files    storage.Backend  // may be *storage.Storage or *storage.R2
	Auth     *auth.Auth
	Progress *progress.Map
	SiteURL  string
	Parse    func(string) (apkparse.Info, error)
	logger   *log.Logger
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
	switch backend {
	case "r2":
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
		logger.Printf("storage backend: r2 (bucket=%s)", cfg.R2Bucket)
	case "local":
		fs, err := storage.New(cfg.APKDir)
		if err != nil {
			st.Close()
			return nil, err
		}
		files = fs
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
	return &Server{
		Store:    st,
		Files:    files,
		Auth:     au,
		Progress: progress.New(5 * time.Minute),
		SiteURL:  siteURL,
		Parse:    apkparse.Parse,
		logger:   logger,
	}, nil
}

// Close releases resources.
func (s *Server) Close() error { return s.Store.Close() }

// Routes builds the HTTP handler with all endpoints registered.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /apps", s.handleAppsFragment)
	mux.HandleFunc("GET /app/{package}", s.handleDetail)
	mux.HandleFunc("GET /icon/{package}", s.handleIcon)
	mux.HandleFunc("GET /download/{id}", s.handleDownload)
	mux.HandleFunc("GET /progress/{dlid}", s.handleProgressSSE)

	mux.HandleFunc("GET /admin/login", s.handleLoginForm)
	mux.HandleFunc("POST /admin/login", s.handleLoginPost)
	mux.HandleFunc("POST /admin/logout", s.handleLogout)
	mux.HandleFunc("GET /admin", s.Auth.RequireAdmin(s.handleAdmin))
	mux.HandleFunc("POST /admin/upload", s.Auth.RequireAdmin(s.handleUpload))
	mux.HandleFunc("DELETE /admin/version/{id}", s.Auth.RequireAdmin(s.handleDeleteVersion))

	// /hattna is the secret admin route — not linked publicly.
	mux.HandleFunc("GET /hattna/login", s.handleLoginForm)
	mux.HandleFunc("POST /hattna/login", s.handleLoginPost)
	mux.HandleFunc("POST /hattna/logout", s.handleLogout)
	mux.HandleFunc("GET /hattna", s.Auth.RequireAdmin(s.handleAdmin))
	mux.HandleFunc("POST /hattna/upload", s.Auth.RequireAdmin(s.handleUpload))
	mux.HandleFunc("DELETE /hattna/version/{id}", s.Auth.RequireAdmin(s.handleDeleteVersion))

	if sub, err := appstore.Static(); err == nil {
		mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(sub)))
	} else {
		s.logger.Printf("static assets unavailable: %v", err)
	}

	return requestLog(s.logger, mux)
}

func requestLog(l *log.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	apps, err := s.Store.ListApps(r.Context(), q)
	if err != nil {
		renderErr(w, http.StatusInternalServerError, "listing failed")
		return
	}
	if r.Header.Get("HX-Request") != "" && r.URL.Path == "/apps" {
		// Search fragment swap: send only the grid.
		if err := templates.Grid(apps, s.Auth.IsAdmin(r)).Render(r.Context(), w); err != nil {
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
	if err := templates.Detail(app, versions, s.Auth.IsAdmin(r)).Render(r.Context(), w); err != nil {
		s.logger.Printf("render detail: %v", err)
	}
}

func (s *Server) handleIcon(w http.ResponseWriter, r *http.Request) {
	app, err := s.Store.GetApp(r.Context(), r.PathValue("package"))
	if err != nil || app.IconPath == "" {
		http.NotFound(w, r)
		return
	}
	// For R2, redirect to the public URL — zero egress, no proxy.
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

// maxProgressPerClient caps how many concurrent downloads a single client may
// track (guards the progress map against trivial exhaustion attacks).
const maxProgressPerClient = 10

// countingWriter wraps an http.ResponseWriter and reports byte counts to the
// progress map so the SSE endpoint can relay live progress.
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

// validDLID ensures the download-ID path value is a UUID so we never build
// file-system paths from it.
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

	// R2 path: redirect directly to the public R2 URL — browser downloads
	// straight from R2 (unlimited free egress). Progress tracking is not
	// available for R2 redirects; the Alpine widget falls back gracefully.
	if pub := s.Files.PublicURL(vd.FilePath); pub != "" {
		if err := s.Store.IncrementDownload(r.Context(), id); err != nil {
			s.logger.Printf("increment download for %d: %v", id, err)
		}
		http.Redirect(w, r, pub, http.StatusFound)
		return
	}

	// Local filesystem path: stream with http.ServeContent and optional
	// progress tracking via the SSE endpoint.
	f, total, err := s.Files.Open(vd.FilePath)
	if err != nil {
		renderErr(w, http.StatusGone, "apk file missing")
		return
	}
	defer f.Close()

	if err := s.Store.IncrementDownload(r.Context(), id); err != nil {
		s.logger.Printf("increment download for %d: %v", id, err)
	}

	// Recover the ModTime for http.ServeContent by stat-ing the underlying file.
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
			// ReadSeeker is required by http.ServeContent; our local Open returns *os.File.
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

// handleProgressSSE streams download progress for one dlid as Server-Sent Events.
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
	w.Header().Set("X-Accel-Buffering", "no") // tells nginx not to buffer SSE
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	staleLimit := 3 * time.Minute
	lastProgress := time.Now()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			e, ok := s.Progress.Get(dlID)
			if !ok {
				fmt.Fprintf(w, "event: done\ndata: notfound\n\n")
				flusher.Flush()
				return
			}
			pct := 0
			if e.Total > 0 {
				pct = int(e.Sent * 100 / e.Total)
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

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	if err := templates.Admin().Render(r.Context(), w); err != nil {
		s.logger.Printf("render admin: %v", err)
	}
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

	tmp, err := os.CreateTemp("", "kstore-upload-*.apk")
	if err != nil {
		renderErr(w, http.StatusInternalServerError, "temp file failed")
		return
	}
	tmpPath := tmp.Name()
	defer func() {
		tmp.Close()
		os.Remove(tmpPath)
	}()

	description := ""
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

	info, err := s.Parse(tmpPath)
	if err != nil {
		renderErr(w, http.StatusBadRequest, "could not parse APK: "+err.Error())
		return
	}

	apkRel, err := s.Files.Save(tmpPath, info.Package, info.VersionCode)
	if err != nil {
		s.logger.Printf("store apk for %s (code %d): %v", info.Package, info.VersionCode, err)
		renderErr(w, http.StatusInternalServerError, "storing apk failed")
		return
	}
	// Save() moved or uploaded the temp file; the deferred remove now no-ops harmlessly.

	ctx := context.Background()
	appID, err := s.Store.UpsertApp(ctx, store.App{
		PackageName: info.Package,
		Label:       info.Label,
		IconPath:    "", // set below when an icon exists
		Description: description,
	})
	if err != nil {
		s.Files.Delete(apkRel)
		renderErr(w, http.StatusInternalServerError, "saving app failed")
		return
	}
	if len(info.IconPNG) > 0 {
		iconRel, err := s.Files.SaveIcon(info.Package, info.IconPNG)
		if err == nil {
			if _, uerr := s.Store.UpsertApp(ctx, store.App{PackageName: info.Package, IconPath: iconRel}); uerr != nil {
				s.logger.Printf("icon db update for %s: %v", info.Package, uerr)
			}
		} else {
			s.logger.Printf("icon save for %s: %v", info.Package, err)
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

	pruned, err := s.Store.PruneVersions(ctx, appID, 3)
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

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := templates.UploadResult(info.Label, info.VersionName, info.Package).Render(r.Context(), w); err != nil {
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
	w.WriteHeader(http.StatusOK)
}
