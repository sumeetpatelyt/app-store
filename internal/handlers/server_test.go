package handlers

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sumeetpatelyt/app-store/internal/apkparse"
	"github.com/sumeetpatelyt/app-store/internal/storage"
	"github.com/sumeetpatelyt/app-store/internal/store"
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
	if !strings.Contains(w.Body.String(), "htmx.min.js") || !strings.Contains(w.Body.String(), "alpine.min.js") || !strings.Contains(w.Body.String(), "app.js") {
		t.Fatal("layout must load vendored htmx/app/alpine")
	}
	body := w.Body.String()
	if idxApp, idxAlpine := strings.Index(body, `defer src="/static/app.js"`), strings.Index(body, `defer src="/static/alpine.min.js"`); idxApp < 0 || idxAlpine < 0 || idxApp > idxAlpine {
		t.Fatal("app.js must be deferred before deferred alpine.min.js")
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "'unsafe-eval'") {
		t.Fatalf("CSP must allow 'unsafe-eval' for Alpine.js, got %q", csp)
	}
	// /admin must not leak the secret /hattna prefix via redirect.
	w = do(t, h, http.MethodGet, "/admin", "", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("/admin should 404 (not leak /hattna), got %d", w.Code)
	}
	w = do(t, h, http.MethodGet, "/manifest.json", "", nil)
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "manifest+json") {
		t.Fatalf("manifest: code=%d ct=%s", w.Code, w.Header().Get("Content-Type"))
	}
	w = do(t, h, http.MethodGet, "/robots.txt", "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Disallow: /hattna") {
		t.Fatalf("robots.txt: code=%d body=%s", w.Code, w.Body.String())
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
	if !strings.Contains(w.Body.String(), `shareBtn($el.dataset.shareTitle)`) || !strings.Contains(w.Body.String(), `copyBtn($el.dataset.copyVal)`) || !strings.Contains(w.Body.String(), `dlWidget(`) {
		t.Fatal("detail page missing Alpine component wiring")
	}
	w = do(t, h, http.MethodGet, "/sitemap.xml", "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "/app/com.test.demo") {
		t.Fatalf("sitemap.xml: code=%d body=%s", w.Code, w.Body.String())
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

func TestAdminManageEditIconAndDeleteApp(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Routes()
	cookie := "kstore_admin=" + login(t, h)
	ctx := t.Context()

	appID, err := srv.Store.UpsertApp(ctx, store.App{PackageName: "com.test.mgr", Label: "OrigLabel", Description: "old"})
	if err != nil {
		t.Fatal(err)
	}
	apkTmp := filepath.Join(t.TempDir(), "x.apk")
	os.WriteFile(apkTmp, []byte("PK\x03\x04demo"), 0o644)
	rel, err := srv.Files.Save(apkTmp, "com.test.mgr", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Store.AddVersion(ctx, store.Version{AppID: appID, VersionCode: 1, VersionName: "1.0", SizeBytes: 8, FilePath: rel}); err != nil {
		t.Fatal(err)
	}

	// Admin console renders stats and managed app.
	w := do(t, h, http.MethodGet, "/hattna", "", map[string]string{"Cookie": cookie})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "OrigLabel") || !strings.Contains(w.Body.String(), "Manage Apps") {
		t.Fatalf("admin dashboard missing expected content: code=%d", w.Code)
	}

	// Edit label & description.
	w = do(t, h, http.MethodPost, "/hattna/app/"+strconv.FormatInt(appID, 10),
		"label=NewLabel&description=Updated+desc",
		map[string]string{"Cookie": cookie, "Content-Type": "application/x-www-form-urlencoded"})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "NewLabel") {
		t.Fatalf("update app failed: code=%d body=%s", w.Code, w.Body.String())
	}
	got, _ := srv.Store.GetAppByID(ctx, appID)
	if got.Label != "NewLabel" || got.Description != "Updated desc" {
		t.Fatalf("app not updated: %+v", got)
	}

	// Upload custom PNG icon.
	img := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	img.Set(0, 0, color.NRGBA{R: 10, G: 132, B: 255, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("icon", "icon.png")
	fw.Write(pngBuf.Bytes())
	mw.Close()
	r := httptest.NewRequest(http.MethodPost, "/hattna/app/"+strconv.FormatInt(appID, 10)+"/icon", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Header.Set("Cookie", cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Updated icon") {
		t.Fatalf("custom icon upload failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Delete entire app.
	w = do(t, h, http.MethodDelete, "/hattna/app/"+strconv.FormatInt(appID, 10), "", map[string]string{"Cookie": cookie})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "No apps uploaded yet") {
		t.Fatalf("delete app failed: code=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := srv.Store.GetAppByID(ctx, appID); err != store.ErrNotFound {
		t.Fatalf("deleted app still in DB: %v", err)
	}
}

func TestCommentsSubmitPrivacyAndDelete(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Routes()
	cookie := "kstore_admin=" + login(t, h)
	ctx := t.Context()

	appID, err := srv.Store.UpsertApp(ctx, store.App{PackageName: "com.test.fb", Label: "FeedApp"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Store.AddVersion(ctx, store.Version{AppID: appID, VersionCode: 1, VersionName: "1.0", FilePath: "p/1.apk"}); err != nil {
		t.Fatal(err)
	}

	// Home card has stretched link for whole-card clicking.
	home := do(t, h, http.MethodGet, "/", "", nil)
	if !strings.Contains(home.Body.String(), "card-hit") {
		t.Fatal("home page missing whole-card click overlay")
	}

	// Public comment stores real IP from proxy header, but does NOT leak IP to public viewers.
	post := do(t, h, http.MethodPost, "/app/com.test.fb/comment",
		"author=Bob&body=Works+great",
		map[string]string{
			"Content-Type":    "application/x-www-form-urlencoded",
			"X-Forwarded-For": "203.0.113.42, 10.0.0.1",
		})
	if post.Code != 200 || !strings.Contains(post.Body.String(), "Works great") || !strings.Contains(post.Body.String(), "Bob") {
		t.Fatalf("comment post failed: code=%d body=%s", post.Code, post.Body.String())
	}
	if strings.Contains(post.Body.String(), "203.0.113.42") {
		t.Fatal("visitor IP must NOT be shown to unauthenticated visitors")
	}

	comments, err := srv.Store.ListComments(ctx, appID)
	if err != nil || len(comments) != 1 || comments[0].IPAddress != "203.0.113.42" {
		t.Fatalf("stored comment/ip mismatch: %+v err=%v", comments, err)
	}

	// Admin sees the recorded IP and can delete the comment.
	adminView := do(t, h, http.MethodGet, "/app/com.test.fb", "", map[string]string{"Cookie": cookie})
	if adminView.Code != 200 || !strings.Contains(adminView.Body.String(), "203.0.113.42") {
		t.Fatalf("admin detail view missing recorded IP")
	}
	del := do(t, h, http.MethodDelete, "/hattna/comment/"+strconv.FormatInt(comments[0].ID, 10), "", map[string]string{"Cookie": cookie})
	if del.Code != 200 {
		t.Fatalf("admin delete comment failed: code=%d", del.Code)
	}
	comments, _ = srv.Store.ListComments(ctx, appID)
	if len(comments) != 0 {
		t.Fatalf("comment not deleted: %+v", comments)
	}
}

func TestUploadIntoTargetApp(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Routes()
	cookie := "kstore_admin=" + login(t, h)
	ctx := t.Context()

	// Seed an existing app with a DIFFERENT package name than the stub parser returns (com.test.demo).
	targetID, err := srv.Store.UpsertApp(ctx, store.App{
		PackageName: "com.target.photos",
		Label:       "Target Photos",
		IconPath:    "com.target.photos/icon.png",
		Description: "Existing description",
	})
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("apk", "cloned-build.apk")
	fw.Write([]byte("PK\x03\x04cloned-payload"))
	mw.WriteField("target_app_id", strconv.FormatInt(targetID, 10))
	mw.Close()

	r := httptest.NewRequest(http.MethodPost, "/hattna/upload", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Header.Set("Cookie", cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Target Photos") {
		t.Fatalf("target upload failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Must NOT create a second app for com.test.demo.
	apps, _ := srv.Store.ListApps(ctx, "")
	if len(apps) != 1 || apps[0].ID != targetID {
		t.Fatalf("expected single target app, got %+v", apps)
	}
	if apps[0].Label != "Target Photos" || apps[0].Description != "Existing description" {
		t.Fatalf("target app metadata unexpectedly overwritten: %+v", apps[0])
	}
	vs, _ := srv.Store.ListVersions(ctx, targetID)
	if len(vs) != 1 || !strings.HasPrefix(vs[0].FilePath, "com.target.photos/") {
		t.Fatalf("expected version stored under target app package prefix, got %+v", vs)
	}

	// Invalid target_app_id returns 400.
	var badBuf bytes.Buffer
	bmw := multipart.NewWriter(&badBuf)
	bfw, _ := bmw.CreateFormFile("apk", "x.apk")
	bfw.Write([]byte("PK\x03\x04x"))
	bmw.WriteField("target_app_id", "99999")
	bmw.Close()
	br := httptest.NewRequest(http.MethodPost, "/hattna/upload", &badBuf)
	br.Header.Set("Content-Type", bmw.FormDataContentType())
	br.Header.Set("Cookie", cookie)
	brec := httptest.NewRecorder()
	h.ServeHTTP(brec, br)
	if brec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing target_app_id, got %d", brec.Code)
	}
}

func TestAnalyticsMiddlewareRecordsVisits(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Routes()
	ctx := t.Context()

	// Seed an app so /app/{pkg} returns 200.
	appID, err := srv.Store.UpsertApp(ctx, store.App{PackageName: "com.test.track", Label: "Track"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Store.AddVersion(ctx, store.Version{
		AppID: appID, VersionCode: 1, VersionName: "1.0", FilePath: "com.test.track/1.apk",
	}); err != nil {
		t.Fatal(err)
	}

	// GET / should record a visit.
	do(t, h, http.MethodGet, "/", "", map[string]string{"X-Real-IP": "10.0.0.1"})
	do(t, h, http.MethodGet, "/", "", map[string]string{"X-Real-IP": "10.0.0.2"})
	// Same IP twice on same day — dedup should mean only 1 unique visitor from 10.0.0.1.
	do(t, h, http.MethodGet, "/", "", map[string]string{"X-Real-IP": "10.0.0.1"})

	// GET /app/{pkg} should record a visit.
	do(t, h, http.MethodGet, "/app/com.test.track", "", map[string]string{"X-Real-IP": "10.0.0.3"})

	// HTMX fragment request must NOT be recorded.
	do(t, h, http.MethodGet, "/apps?q=track", "", map[string]string{
		"HX-Request": "true",
		"X-Real-IP":  "10.0.0.4",
	})

	// Admin page must NOT be recorded.
	do(t, h, http.MethodGet, "/hattna/login", "", map[string]string{"X-Real-IP": "10.0.0.5"})

	// Static asset must NOT be recorded.
	do(t, h, http.MethodGet, "/static/app.css", "", map[string]string{"X-Real-IP": "10.0.0.6"})

	// Give the fire-and-forget goroutines a moment to complete.
	time.Sleep(50 * time.Millisecond)

	since := time.Now().UTC().AddDate(0, 0, -1)
	sum, err := srv.Store.GetAnalyticsSummary(ctx, since)
	if err != nil {
		t.Fatalf("GetAnalyticsSummary: %v", err)
	}
	// 10.0.0.1 and 10.0.0.2 on "/", 10.0.0.3 on "/app/..." = 3 unique visitors.
	if sum.UniqueVisitors != 3 {
		t.Errorf("unique visitors: want 3, got %d", sum.UniqueVisitors)
	}
	// 3 total rows (dedup means 10.0.0.1's second "/" visit was ignored).
	if sum.TotalPageViews != 3 {
		t.Errorf("total page views: want 3, got %d", sum.TotalPageViews)
	}
}

func TestBeaconEndpoint(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Routes()
	ctx := t.Context()

	// Seed a visit row so UpdateDuration has something to update.
	today := time.Now().UTC().Format("2006-01-02")
	if err := srv.Store.RecordVisit(ctx, "/app/com.test.beacon", hashIP("10.0.0.1"), today); err != nil {
		t.Fatalf("seed visit: %v", err)
	}

	// Valid beacon — should return 204.
	w := do(t, h, http.MethodPost, "/beacon",
		"page_key=/app/com.test.beacon&duration_ms=7500",
		map[string]string{
			"Content-Type": "application/x-www-form-urlencoded",
			"X-Real-IP":    "10.0.0.1",
		})
	if w.Code != http.StatusNoContent {
		t.Fatalf("valid beacon: want 204, got %d", w.Code)
	}

	time.Sleep(50 * time.Millisecond)

	since := time.Now().UTC().AddDate(0, 0, -1)
	sum, err := srv.Store.GetAnalyticsSummary(ctx, since)
	if err != nil {
		t.Fatalf("GetAnalyticsSummary: %v", err)
	}
	if sum.AvgDurationMs != 7500 {
		t.Errorf("avg duration after beacon: want 7500, got %d", sum.AvgDurationMs)
	}

	// Duration above 1 hour cap — should be ignored (still 204, no update).
	w = do(t, h, http.MethodPost, "/beacon",
		"page_key=/app/com.test.beacon&duration_ms=99999999",
		map[string]string{
			"Content-Type": "application/x-www-form-urlencoded",
			"X-Real-IP":    "10.0.0.1",
		})
	if w.Code != http.StatusNoContent {
		t.Fatalf("over-cap beacon: want 204, got %d", w.Code)
	}

	// Missing page_key — 204 but no crash.
	w = do(t, h, http.MethodPost, "/beacon",
		"duration_ms=1000",
		map[string]string{
			"Content-Type": "application/x-www-form-urlencoded",
			"X-Real-IP":    "10.0.0.1",
		})
	if w.Code != http.StatusNoContent {
		t.Fatalf("missing page_key beacon: want 204, got %d", w.Code)
	}

	// Negative duration — 204 but no crash.
	w = do(t, h, http.MethodPost, "/beacon",
		"page_key=/&duration_ms=-1",
		map[string]string{
			"Content-Type": "application/x-www-form-urlencoded",
			"X-Real-IP":    "10.0.0.1",
		})
	if w.Code != http.StatusNoContent {
		t.Fatalf("negative duration beacon: want 204, got %d", w.Code)
	}
}

func TestAnalyticsRouteAuthAndContent(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Routes()
	ctx := t.Context()

	// Unauthenticated request must redirect to login.
	w := do(t, h, http.MethodGet, "/hattna/analytics", "", nil)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("unauthenticated /hattna/analytics: want 303, got %d", w.Code)
	}

	cookie := "kstore_admin=" + login(t, h)

	// With no data yet, page must still render 200 with the expected headings.
	w = do(t, h, http.MethodGet, "/hattna/analytics", "",
		map[string]string{"Cookie": cookie})
	if w.Code != 200 {
		t.Fatalf("authenticated /hattna/analytics: want 200, got %d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{"Analytics", "Unique Visitors", "Page Views", "Avg Time on Page", "Top Pages", "Apps"} {
		if !strings.Contains(body, want) {
			t.Errorf("/hattna/analytics missing %q", want)
		}
	}

	// Seed visit data and confirm it surfaces on the page.
	appID, _ := srv.Store.UpsertApp(ctx, store.App{PackageName: "com.test.analytics", Label: "AnalyticsApp"})
	_, _ = srv.Store.AddVersion(ctx, store.Version{AppID: appID, VersionCode: 1, VersionName: "1.0", FilePath: "com.test.analytics/1.apk"})

	// Simulate a visit via the middleware by hitting the detail page.
	do(t, h, http.MethodGet, "/app/com.test.analytics", "",
		map[string]string{"X-Real-IP": "10.1.2.3"})

	time.Sleep(50 * time.Millisecond)

	w = do(t, h, http.MethodGet, "/hattna/analytics", "",
		map[string]string{"Cookie": cookie})
	if w.Code != 200 {
		t.Fatalf("analytics after visit: want 200, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "/app/com.test.analytics") {
		t.Error("analytics page should show the visited page key")
	}
}
