package storage

import (
	"io"
	"os"
	"path/filepath"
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
