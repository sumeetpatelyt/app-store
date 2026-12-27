package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveOverwriteDelete(t *testing.T) {
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	tmpDir := filepath.Join(root, "incoming")
	os.MkdirAll(tmpDir, 0o755)
	tmp := filepath.Join(tmpDir, "upload.tmp")
	if err := os.WriteFile(tmp, []byte("apk-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	rel, err := s.Save(tmp, "com.example.app", 7)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if rel != filepath.Join("com.example.app", "7.apk") {
		t.Fatalf("rel path = %q", rel)
	}
	full := filepath.Join(root, rel)
	got, _ := os.ReadFile(full)
	if string(got) != "apk-bytes" {
		t.Fatalf("stored content = %q", got)
	}

	iconRel, err := s.SaveIcon("com.example.app", []byte("pngdata"))
	if err != nil {
		t.Fatalf("save icon: %v", err)
	}
	f, _, err := s.Open(iconRel)
	if err != nil {
		t.Fatalf("open icon: %v", err)
	}
	io.Copy(io.Discard, f)
	f.Close()

	// Same versionCode re-upload replaces the file.
	tmp2 := filepath.Join(tmpDir, "upload2.tmp")
	os.WriteFile(tmp2, []byte("apk-new"), 0o644)
	if _, err := s.Save(tmp2, "com.example.app", 7); err != nil {
		t.Fatalf("resave: %v", err)
	}
	got, _ = os.ReadFile(full)
	if string(got) != "apk-new" {
		t.Fatalf("replaced content = %q", got)
	}

	if err := s.Delete(rel); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(full); !os.IsNotExist(err) {
		t.Fatalf("file should be gone: %v", err)
	}
	// Deleting again is fine.
	if err := s.Delete(rel); err != nil {
		t.Fatalf("delete missing: %v", err)
	}

	// PublicURL is empty for local storage.
	if u := s.PublicURL(rel); u != "" {
		t.Fatalf("local PublicURL should be empty, got %q", u)
	}
}

func TestPathEscapeRejected(t *testing.T) {
	root := t.TempDir()
	s, _ := New(root)
	if _, err := s.Save(filepath.Join(root, "x"), "../evil", 1); err == nil {
		t.Fatal("invalid package accepted")
	}
	if err := s.Delete("../../etc/passwd"); err == nil {
		t.Fatal("traversal delete accepted")
	}
}

func TestR2StreamingUploadIconDelete(t *testing.T) {
	type seenReq struct {
		method      string
		path        string
		contentType string
		payloadHash string
		auth        string
		body        string
	}
	var seen []seenReq
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = append(seen, seenReq{
			method:      r.Method,
			path:        r.URL.Path,
			contentType: r.Header.Get("Content-Type"),
			payloadHash: r.Header.Get("x-amz-content-sha256"),
			auth:        r.Header.Get("Authorization"),
			body:        string(b),
		})
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	dir := t.TempDir()
	r2, err := NewR2(R2Config{
		AccountID:       "acct123",
		Bucket:          "apps",
		AccessKeyID:     "keyid",
		SecretAccessKey: "secret",
		PublicBaseURL:   "https://pub-example.r2.dev/",
		TempDir:         dir,
	})
	if err != nil {
		t.Fatalf("NewR2: %v", err)
	}
	r2.endpoint = ts.URL

	tmp := filepath.Join(dir, "upload.apk")
	payload := "streamed-apk-payload"
	if err := os.WriteFile(tmp, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}
	key, err := r2.Save(tmp, "com.example.r2", 42)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if key != "com.example.r2/42.apk" {
		t.Fatalf("key = %q", key)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temp file should be removed after Save")
	}
	if got := r2.PublicURL(key); got != "https://pub-example.r2.dev/com.example.r2/42.apk" {
		t.Fatalf("PublicURL = %q", got)
	}
	if _, _, err := r2.Open(key); err == nil {
		t.Fatal("Open on R2 should return error")
	}

	if _, err := r2.SaveIcon("com.example.r2", []byte("png")); err != nil {
		t.Fatalf("SaveIcon: %v", err)
	}
	if err := r2.Delete(key); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if len(seen) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(seen))
	}
	sum := sha256.Sum256([]byte(payload))
	wantHash := hex.EncodeToString(sum[:])
	if seen[0].method != http.MethodPut || seen[0].path != "/apps/com.example.r2/42.apk" ||
		seen[0].body != payload || seen[0].payloadHash != wantHash ||
		seen[0].contentType != "application/vnd.android.package-archive" ||
		!strings.HasPrefix(seen[0].auth, "AWS4-HMAC-SHA256 ") {
		t.Fatalf("unexpected PUT apk req: %+v", seen[0])
	}
	if seen[1].method != http.MethodPut || seen[1].path != "/apps/com.example.r2/icon.png" ||
		seen[1].contentType != "image/png" {
		t.Fatalf("unexpected PUT icon req: %+v", seen[1])
	}
	if seen[2].method != http.MethodDelete || seen[2].path != "/apps/com.example.r2/42.apk" {
		t.Fatalf("unexpected DELETE req: %+v", seen[2])
	}
}
