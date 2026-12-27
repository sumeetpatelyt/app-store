// Package apkparse extracts listing metadata (package, label, versions, icon,
// size, SHA-256) from an APK file using shogo82148/androidbinary.
package apkparse

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image/png"
	"io"
	"os"

	"github.com/shogo82148/androidbinary/apk"
)

// ErrNotAPK indicates the file could not be parsed as an Android package.
var ErrNotAPK = errors.New("apkparse: not a valid APK")

// Info is everything the upload flow needs from an APK.
type Info struct {
	Package     string
	Label       string
	VersionName string
	VersionCode int64
	SizeBytes   int64
	SHA256      string
	IconPNG     []byte
}

// Parse reads metadata from the APK at path. The path must hold the complete
// file (not a pipe); callers pass a temp file holding the uploaded bytes.
func Parse(path string) (info Info, err error) {
	// Some library accessors panic on malformed inputs; convert to errors.
	defer func() {
		if r := recover(); r != nil {
			info, err = Info{}, fmt.Errorf("%w: panic: %v", ErrNotAPK, r)
		}
	}()

	f, err := os.Open(path)
	if err != nil {
		return Info{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Info{}, err
	}
	info.SizeBytes = st.Size()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return Info{}, err
	}
	info.SHA256 = hex.EncodeToString(h.Sum(nil))
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return Info{}, err
	}

	pkgFile, err := apk.OpenFile(path)
	if err != nil {
		return Info{}, fmt.Errorf("%w: %v", ErrNotAPK, err)
	}
	defer pkgFile.Close()

	info.Package = pkgFile.PackageName()
	if info.Package == "" {
		return Info{}, ErrNotAPK
	}

	m := pkgFile.Manifest()
	if vn, err := m.VersionName.String(); err == nil {
		info.VersionName = vn
	}
	if code, err := m.VersionCode.Int32(); err == nil {
		info.VersionCode = int64(code)
	}
	if info.VersionCode == 0 {
		// versionCode is mandatory in real manifests; zero means unparsed.
		info.VersionCode = 1
	}

	if label, err := pkgFile.Label(nil); err == nil && label != "" {
		info.Label = label
	}
	if info.Label == "" {
		info.Label = info.Package
	}

	if img, err := pkgFile.Icon(nil); err == nil && img != nil {
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err == nil {
			info.IconPNG = buf.Bytes()
		}
	}
	return info, nil
}
