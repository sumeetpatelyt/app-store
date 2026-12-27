package handlers

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sumeetpatelyt/app-store/internal/apkparse"
	"github.com/sumeetpatelyt/app-store/internal/store"
	"github.com/sumeetpatelyt/app-store/internal/storage"
)

// newTestServer builds a Server over temp dirs with a stub APK parser so the
// full HTTP surface runs without a real Android binary fixture.
func newTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	srv, err := New(Config{
		DBPath:        filepath.Join(dir, "test.db"),
		APKDir:        filepath.Join(dir, "apks"),
		AdminPlain:    "secret-pass",
		SessionSecret: "test-secret",
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { srv.Close() })
	srv.Parse = func(path string) (apkparse.Info, error) {
		b, err := os.ReadFile(path)
		if err != nil {
			return apkparse.Info{}, err
		}
		if len(b) == 0 || !bytes.HasPrefix(b, []byte("PK")) {
			return apkparse.Info{}, apkparse.ErrNotAPK
		}
		return apkparse.Info{
			Package:     "com.test.demo",
			Label:       "DemoApp",
			VersionName: "1.2.3",
			VersionCode: nextCode(t, srv),
			SizeBytes:   int64(len(b)),
			SHA256:      "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			IconPNG:     []byte("png-bytes"),
		}, nil
	}
	return srv
}

var uploadCounter = map[*Server]int{}

func nextCode(t *testing.T, srv *Server) int64 {
	uploadCounter[srv]++
	return int64(6 + uploadCounter[srv]) // codes 7,8,9,10…
}

func do(t *testing.T, h http.Handler, method, target, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, target, rdr)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func login(t *testing.T, h http.Handler) string {
	form := do(t, h, http.MethodPost, "/hattna/login", "password=secret-pass",
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	for _, c := range form.Header().Values("Set-Cookie") {
		if strings.HasPrefix(c, "kstore_admin=") {
			return strings.SplitN(strings.SplitN(c, ";", 2)[0], "=", 2)[1]
		}
	}
	t.Fatalf("no session cookie set; status=%d", form.Code)
	return ""
}

func TestPublicPagesAndAuthGate(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Routes()

	w := do(t, h, http.MethodGet, "/", "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Kaliya Store") {
		t.Fatalf("index: code=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "htmx.min.js") || !strings.Contains(w.Body.String(), "alpine.min.js") {
		t.Fatal("layout must load vendored htmx/alpine")
	}
	w = do(t, h, http.MethodGet, "/static/app.css", "", nil)
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "css") {
		t.Fatalf("static css: code=%d ct=%s", w.Code, w.Header().Get("Content-Type"))
	}

	// Admin gate.
	w = do(t, h, http.MethodGet, "/hattna", "", nil)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("unauthenticated /hattna should redirect, got %d", w.Code)
	}
	w = do(t, h, http.MethodGet, "/hattna", "", map[string]string{"Cookie": "kstore_admin=" + login(t, h)})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Upload APK") {
		t.Fatalf("authenticated /hattna: code=%d", w.Code)
	}
	// Wrong password shows an error page.
	bad := do(t, h, http.MethodPost, "/hattna/login", "password=nope",
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if bad.Code != http.StatusUnauthorized || !strings.Contains(bad.Body.String(), "Wrong password") {
		t.Fatalf("bad login: code=%d", bad.Code)
	}
}

func TestUploadFlowVersionsDownloadPruneDelete(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Routes()
	cookie := "kstore_admin=" + login(t, h)

	upload := func(content []byte) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("apk", "demo.apk")
		fw.Write(content)
		mw.WriteField("description", "A demo app for tests")
		mw.Close()
		r := httptest.NewRequest(http.MethodPost, "/hattna/upload", &buf)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		r.Header.Set("Cookie", cookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	apkBytes := append([]byte("PK\x03\x04"), bytes.Repeat([]byte("payload-"), 64)...)

	// helper to get the local storage root from the Backend interface
	localRoot := func() string {
		if fs, ok := srv.Files.(*storage.Storage); ok {
			return fs.Root()
		}
		t.Fatal("expected *storage.Storage backend in tests")
		return ""
	}

	// Invalid upload first: not an APK.
	if w := upload([]byte("plain garbage")); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid upload should 400, got %d body=%s", w.Code, w.Body.String())
	}
	// Missing field.
	empty := do(t, h, http.MethodPost, "/hattna/upload", "",
		map[string]string{"Cookie": cookie, "Content-Type": "multipart/form-data; boundary=x"})
	if empty.Code != http.StatusBadRequest {
		t.Fatalf("missing-field upload should 400, got %d", empty.Code)
	}

	for i := 0; i < 4; i++ {
		if w := upload(apkBytes); w.Code != 200 || !strings.Contains(w.Body.String(), "DemoApp") {
			t.Fatalf("upload %d: code=%d body=%s", i, w.Code, w.Body.String())
		}
	}

	ctx := t.Context()
	apps, _ := srv.Store.ListApps(ctx, "")
	if len(apps) != 1 || apps[0].PackageName != "com.test.demo" {
		t.Fatalf("apps after uploads: %+v", apps)
	}
	if apps[0].Description != "A demo app for tests" || apps[0].Label != "DemoApp" {
		t.Fatalf("app fields: %+v", apps[0])
	}
	if apps[0].LatestVersionCode != 10 {
		t.Fatalf("latest version code = %d, want 10", apps[0].LatestVersionCode)
	}
	vs, _ := srv.Store.ListVersions(ctx, apps[0].ID)
	if len(vs) != 3 { // retention: 4 uploads, oldest pruned
		t.Fatalf("want 3 retained versions, got %d", len(vs))
	}
	// Pruned file removed from disk.
	if _, err := os.Stat(filepath.Join(localRoot(), "com.test.demo", "7.apk")); !os.IsNotExist(err) {
		t.Fatal("pruned apk file still on disk")
	}
	// Kept files exist.
	for _, code := range []int64{8, 9, 10} {
		if _, err := os.Stat(filepath.Join(localRoot(), "com.test.demo", strconv.FormatInt(code, 10)+".apk")); err != nil {
			t.Fatalf("kept apk %d missing: %v", code, err)
		}
	}
	if _, err := os.Stat(filepath.Join(localRoot(), "com.test.demo", "icon.png")); err != nil {
		t.Fatalf("icon missing: %v", err)
	}

	// Listing/detail/search rendering with seeded data.
	w := do(t, h, http.MethodGet, "/", "", nil)
	if !strings.Contains(w.Body.String(), "DemoApp") || !strings.Contains(w.Body.String(), "/icon/com.test.demo") {
		t.Fatalf("listing missing demo card: %s", w.Body.String())
	}
	w = do(t, h, http.MethodGet, "/apps?q=demo", "",
		map[string]string{"HX-Request": "true"})
	if !strings.Contains(w.Body.String(), "com.test.demo") {
		t.Fatal("search fragment missing demo")
	}
	w = do(t, h, http.MethodGet, "/apps?q=zzzz", "",
		map[string]string{"HX-Request": "true"})
	if strings.Contains(w.Body.String(), "com.test.demo") || !strings.Contains(w.Body.String(), "No apps found") {
		t.Fatal("empty search fragment wrong")
	}
	w = do(t, h, http.MethodGet, "/app/com.test.demo", "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "1.2.3") {
		t.Fatalf("detail page: code=%d", w.Code)
	}
	w = do(t, h, http.MethodGet, "/icon/com.test.demo", "", nil)
	if w.Code != 200 || w.Body.String() != "png-bytes" {
		t.Fatalf("icon endpoint: code=%d", w.Code)
	}

	// Download endpoint streams the file and bumps the counter.
	var vid int64
	for _, v := range vs {
		vid = v.ID
	}
	w = do(t, h, http.MethodGet, "/download/"+strconv.FormatInt(vid, 10), "", nil)
	if w.Code != 200 || w.Body.String() != string(apkBytes) {
		t.Fatalf("download body mismatch (len=%d)", w.Body.Len())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/vnd.android.package-archive" {
		t.Fatalf("download content type = %s", ct)
	}
	if cd := w.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, ".apk") {
		t.Fatalf("content disposition = %s", cd)
	}
	vd, err := srv.Store.GetVersion(ctx, vid)
	if err != nil || vd.Downloads != 1 {
		t.Fatalf("download counter: vd=%+v err=%v", vd, err)
	}

	// Admin delete of a version removes row and file.
	target := filepath.Join(localRoot(), "com.test.demo", "8.apk")
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("file to delete missing: %v", err)
	}
	w = do(t, h, http.MethodDelete, "/hattna/version/"+strconv.FormatInt(vs[2].ID, 10), "",
		map[string]string{"Cookie": cookie})
	if w.Code != 200 {
		t.Fatalf("delete version: code=%d", w.Code)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("deleted version file still present")
	}
	if _, err := srv.Store.GetVersion(ctx, vs[2].ID); err != store.ErrNotFound {
		t.Fatalf("deleted row still readable: %v", err)
	}
	// Unauthenticated delete is redirected, not performed.
	w = do(t, h, http.MethodDelete, "/hattna/version/1", "", nil)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("unauthenticated delete should redirect, got %d", w.Code)
	}
}

func TestStorageBackendSelection(t *testing.T) {
	dir := t.TempDir()
	srv, err := New(Config{
		DBPath:         filepath.Join(dir, "local.db"),
		APKDir:         filepath.Join(dir, "apks"),
		StorageBackend: "local",
		R2AccountID:    "should-be-ignored-when-local",
		AdminPlain:     "pw",
		SessionSecret:  "secret",
	})
	if err != nil {
		t.Fatalf("local override failed: %v", err)
	}
	defer srv.Close()
	if _, ok := srv.Files.(*storage.Storage); !ok {
		t.Fatalf("expected *storage.Storage when STORAGE_BACKEND=local, got %T", srv.Files)
	}

	if _, err := New(Config{
		DBPath:         filepath.Join(dir, "bad.db"),
		APKDir:         filepath.Join(dir, "apks2"),
		StorageBackend: "bogus",
		AdminPlain:     "pw",
		SessionSecret:  "secret",
	}); err == nil {
		t.Fatal("expected error for unknown STORAGE_BACKEND")
	}
}
