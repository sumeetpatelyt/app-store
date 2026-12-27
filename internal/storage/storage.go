// Package storage provides two APK/icon backends behind a common interface:
//   - Filesystem  — local disk, used in development
//   - R2          — Cloudflare R2 (S3-compatible), used in production
//
// Both backends store files under a logical key of the form
// "<package>/<versionCode>.apk" or "<package>/icon.png".
// The key is what gets recorded in the database; the backend resolves it to
// an absolute disk path or an R2 object key at runtime.
package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Backend is the common interface both storage implementations satisfy.
type Backend interface {
	// Save persists a freshly-uploaded temp file and returns the storage key.
	Save(tmpPath, pkg string, versionCode int64) (key string, err error)

	// SaveIcon persists a PNG and returns its storage key.
	SaveIcon(pkg string, png []byte) (key string, err error)

	// Delete removes a stored object (missing keys are silently ignored).
	Delete(key string) error

	// PublicURL returns a URL the browser can download the object from.
	// For Filesystem this is the /download/{id} endpoint (the caller sets it);
	// for R2 it is the direct R2 public URL (zero egress cost).
	PublicURL(key string) string

	// Open returns a ReadSeekCloser for the object (used by /download for
	// Filesystem; R2 uses PublicURL redirects instead, returning an error
	// to signal "use redirect").
	Open(key string) (io.ReadSeekCloser, int64, error)
}

// ─── Filesystem ───────────────────────────────────────────────────────────────

// Storage is a filesystem APK store rooted at a fixed directory.
// It satisfies Backend and is kept as the concrete type for the existing
// handler code that calls s.Files.Open / s.Files.Save etc.
type Storage struct{ root string }

// New creates the storage root directory and returns a Storage bound to it.
func New(root string) (*Storage, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("storage: create root: %w", err)
	}
	return &Storage{root: abs}, nil
}

// Root returns the absolute storage root.
func (s *Storage) Root() string { return s.root }

func (s *Storage) abs(rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) {
		return "", fmt.Errorf("storage: invalid relative path %q", rel)
	}
	for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/") {
		if part == ".." {
			return "", fmt.Errorf("storage: path escapes root: %q", rel)
		}
	}
	full := filepath.Join(s.root, rel)
	if full == s.root || !strings.HasPrefix(full, s.root+string(os.PathSeparator)) {
		return "", fmt.Errorf("storage: path escapes root: %q", rel)
	}
	return full, nil
}

func validPackage(pkg string) error {
	if pkg == "" || strings.ContainsAny(pkg, "/\\") || strings.HasPrefix(pkg, ".") {
		return fmt.Errorf("storage: invalid package name %q", pkg)
	}
	return nil
}

func (s *Storage) Save(tmpPath, pkg string, versionCode int64) (string, error) {
	if err := validPackage(pkg); err != nil {
		return "", err
	}
	rel := filepath.Join(pkg, strconv.FormatInt(versionCode, 10)+".apk")
	dst, err := s.abs(rel)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	os.Remove(dst)
	if err := os.Rename(tmpPath, dst); err != nil {
		if cerr := copyFile(tmpPath, dst); cerr != nil {
			return "", fmt.Errorf("storage: persist apk: %w", cerr)
		}
		os.Remove(tmpPath)
	}
	return rel, nil
}

func (s *Storage) SaveIcon(pkg string, png []byte) (string, error) {
	if err := validPackage(pkg); err != nil {
		return "", err
	}
	if len(png) == 0 {
		return "", fmt.Errorf("storage: empty icon")
	}
	rel := filepath.Join(pkg, "icon.png")
	dst, err := s.abs(rel)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	return rel, os.WriteFile(dst, png, 0o644)
}

func (s *Storage) Delete(key string) error {
	full, err := s.abs(key)
	if err != nil {
		return err
	}
	if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// PublicURL is not used for local storage — the handler streams via /download.
func (s *Storage) PublicURL(_ string) string { return "" }

// Open opens a storage-relative file for streaming.
func (s *Storage) Open(key string) (io.ReadSeekCloser, int64, error) {
	full, err := s.abs(key)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(full)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, fi.Size(), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// ─── Cloudflare R2 ────────────────────────────────────────────────────────────

// R2Config holds the credentials and bucket information for a Cloudflare R2
// bucket accessed via its S3-compatible API.
type R2Config struct {
	AccountID       string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	// PublicBaseURL is the public URL prefix for the bucket (no trailing slash).
	// Set via R2_PUBLIC_URL.  Used to build direct download links.
	PublicBaseURL string
	// TempDir is a local directory for staging uploads before they go to R2.
	TempDir string
}

// R2 is a storage backend that keeps files in a Cloudflare R2 bucket.
// It uses the S3-compatible endpoint with AWS Signature Version 4.
type R2 struct {
	cfg      R2Config
	endpoint string
	client   *http.Client
	signer   *awsV4Signer
}

// NewR2 constructs an R2 backend and validates the configuration.
func NewR2(cfg R2Config) (*R2, error) {
	if cfg.AccountID == "" || cfg.Bucket == "" || cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
		return nil, fmt.Errorf("storage/r2: missing required config (account id, bucket, keys)")
	}
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	if cfg.PublicBaseURL == "" {
		return nil, fmt.Errorf("storage/r2: R2_PUBLIC_URL must be set")
	}
	if cfg.TempDir == "" {
		cfg.TempDir = os.TempDir()
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 2 * time.Minute
	return &R2{
		cfg:      cfg,
		endpoint: fmt.Sprintf("https://%s.r2.cloudflarestorage.com", cfg.AccountID),
		client:   &http.Client{Transport: tr},
		signer:   &awsV4Signer{keyID: cfg.AccessKeyID, secret: cfg.SecretAccessKey, region: "auto", service: "s3"},
	}, nil
}

func (r *R2) objectURL(key string) string {
	return fmt.Sprintf("%s/%s/%s", strings.TrimRight(r.endpoint, "/"), r.cfg.Bucket, key)
}

// Save uploads the temp file to R2 and returns the object key.
func (r *R2) Save(tmpPath, pkg string, versionCode int64) (string, error) {
	if err := validPackage(pkg); err != nil {
		return "", err
	}
	key := pkg + "/" + strconv.FormatInt(versionCode, 10) + ".apk"
	if err := r.upload(tmpPath, key, "application/vnd.android.package-archive"); err != nil {
		return "", fmt.Errorf("storage/r2: upload apk: %w", err)
	}
	os.Remove(tmpPath) // temp file no longer needed
	return key, nil
}

// SaveIcon uploads a PNG icon to R2.
func (r *R2) SaveIcon(pkg string, png []byte) (string, error) {
	if err := validPackage(pkg); err != nil {
		return "", err
	}
	if len(png) == 0 {
		return "", fmt.Errorf("storage/r2: empty icon")
	}
	key := pkg + "/icon.png"
	// Write to a temp file so we can pass it to upload.
	tmp, err := os.CreateTemp(r.cfg.TempDir, "kstore-icon-*.png")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(png); err != nil {
		tmp.Close()
		return "", err
	}
	tmp.Close()
	if err := r.upload(tmp.Name(), key, "image/png"); err != nil {
		return "", fmt.Errorf("storage/r2: upload icon: %w", err)
	}
	return key, nil
}

// Delete removes an R2 object (404 is silently ignored).
func (r *R2) Delete(key string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, r.objectURL(key), nil)
	if err != nil {
		return err
	}
	r.signer.sign(req, nil)
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusOK {
		return nil
	}
	detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("storage/r2: delete %s: status %d: %s", key, resp.StatusCode, strings.TrimSpace(string(detail)))
}

// PublicURL returns the direct R2 public URL for the object.
// The browser downloads straight from R2 — unlimited free egress.
func (r *R2) PublicURL(key string) string {
	return r.cfg.PublicBaseURL + "/" + key
}

// Open is not used for R2; callers should redirect to PublicURL instead.
// It returns an error so the handler falls back to the redirect path.
func (r *R2) Open(_ string) (io.ReadSeekCloser, int64, error) {
	return nil, 0, fmt.Errorf("storage/r2: use PublicURL redirect instead of Open")
}

// upload streams a file to R2 via a signed PUT request without buffering it in memory.
func (r *R2) upload(localPath, key, contentType string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	payloadHash := hex.EncodeToString(h.Sum(nil))
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPut,
		r.objectURL(key), f)
	if err != nil {
		return err
	}
	req.ContentLength = fi.Size()
	req.Header.Set("Content-Type", contentType)
	r.signer.signHash(req, payloadHash)

	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("storage/r2: PUT %s: status %d: %s", key, resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	return nil
}
