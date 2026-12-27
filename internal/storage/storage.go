// Package storage manages APK and icon files on the server filesystem.
// All paths stored in the database are relative to the storage root so the
// root directory can move without breaking rows.
package storage

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Storage is a filesystem APK store rooted at a fixed directory.
type Storage struct{ root string }

// New creates the storage root and returns a Storage bound to it.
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

// Save moves a freshly uploaded temp file into <root>/<package>/<versionCode>.apk
// and returns the storage-relative path. An existing destination is replaced.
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
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		// Cross-device rename: fall back to copy.
		if cerr := copyFile(tmpPath, dst); cerr != nil {
			return "", fmt.Errorf("storage: persist apk: %w", cerr)
		}
		os.Remove(tmpPath)
	}
	return rel, nil
}

// SaveIcon writes the PNG icon for a package and returns the relative path.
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
	if err := os.WriteFile(dst, png, 0o644); err != nil {
		return "", err
	}
	return rel, nil
}

// Delete removes a storage-relative file if present (missing files are ignored).
func (s *Storage) Delete(rel string) error {
	full, err := s.abs(rel)
	if err != nil {
		return err
	}
	if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Open opens a storage-relative file for reading.
func (s *Storage) Open(rel string) (*os.File, error) {
	full, err := s.abs(rel)
	if err != nil {
		return nil, err
	}
	return os.Open(full)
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
