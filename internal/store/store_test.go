package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestUpsertAndSearch(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()

	id, err := s.UpsertApp(ctx, App{PackageName: "com.example.alpha", Label: "Alpha", Description: "first"})
	if err != nil || id == 0 {
		t.Fatalf("upsert: id=%d err=%v", id, err)
	}
	if _, err := s.UpsertApp(ctx, App{PackageName: "com.example.beta", Label: "Beta"}); err != nil {
		t.Fatalf("upsert beta: %v", err)
	}
	// Re-upsert alpha with empty description must preserve the stored one.
	id2, err := s.UpsertApp(ctx, App{PackageName: "com.example.alpha", Label: "Alpha2"})
	if err != nil || id2 != id {
		t.Fatalf("re-upsert: id=%d id2=%d err=%v", id, id2, err)
	}

	apps, err := s.ListApps(ctx, "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(apps) != 2 {
		t.Fatalf("want 2 apps, got %d", len(apps))
	}
	apps, err = s.ListApps(ctx, "lph")
	if err != nil || len(apps) != 1 || apps[0].PackageName != "com.example.alpha" {
		t.Fatalf("search label: apps=%+v err=%v", apps, err)
	}
	apps, err = s.ListApps(ctx, "example.beta")
	if err != nil || len(apps) != 1 {
		t.Fatalf("search package: apps=%+v err=%v", apps, err)
	}
	got, err := s.GetApp(ctx, "com.example.alpha")
	if err != nil || got.Description != "first" || got.Label != "Alpha2" {
		t.Fatalf("getapp: got=%+v err=%v", got, err)
	}
	if _, err := s.GetApp(ctx, "missing"); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestVersionPruneKeepsThree(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()

	id, _ := s.UpsertApp(ctx, App{PackageName: "com.example.pruneme", Label: "PruneMe"})
	for code := int64(1); code <= 3; code++ {
		if _, err := s.AddVersion(ctx, Version{AppID: id, VersionCode: code,
			VersionName: "1.0", FilePath: filepath.Join("com.example.pruneme", "x.apk")}); err != nil {
			t.Fatalf("add %d: %v", code, err)
		}
	}
	pruned, err := s.PruneVersions(ctx, id, 3)
	if err != nil || len(pruned) != 0 {
		t.Fatalf("prune with 3 kept should remove nothing: pruned=%+v err=%v", pruned, err)
	}

	// Fourth (newest) upload: the oldest must be pruned.
	if _, err := s.AddVersion(ctx, Version{AppID: id, VersionCode: 4,
		VersionName: "1.3", FilePath: filepath.Join("com.example.pruneme", "4.apk")}); err != nil {
		t.Fatalf("add 4: %v", err)
	}
	pruned, err = s.PruneVersions(ctx, id, 3)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(pruned) != 1 || pruned[0].ID == 0 {
		t.Fatalf("want exactly one pruned row, got %+v", pruned)
	}

	vs, err := s.ListVersions(ctx, id)
	if err != nil {
		t.Fatalf("list versions: %v", err)
	}
	if len(vs) != 3 {
		t.Fatalf("want 3 versions after prune, got %d", len(vs))
	}
	wantCodes := []int64{4, 3, 2}
	for i, want := range wantCodes {
		if vs[i].VersionCode != want {
			t.Fatalf("version %d: want code %d, got %d", i, want, vs[i].VersionCode)
		}
	}
	// Deeper history: codes 5 and 6 arrive, so codes 2 and 3 must both go.
	for _, code := range []int64{5, 6} {
		if _, err := s.AddVersion(ctx, Version{AppID: id, VersionCode: code,
			VersionName: "1.4", FilePath: filepath.Join("com.example.pruneme", "x.apk")}); err != nil {
			t.Fatalf("add %d: %v", code, err)
		}
	}
	pruned, err = s.PruneVersions(ctx, id, 3)
	if err != nil {
		t.Fatalf("prune deep: %v", err)
	}
	if len(pruned) != 2 {
		t.Fatalf("want 2 pruned rows for codes 2 and 3, got %+v", pruned)
	}
	vs, _ = s.ListVersions(ctx, id)
	if len(vs) != 3 || vs[0].VersionCode != 6 || vs[2].VersionCode != 4 {
		t.Fatalf("deep prune retained wrong set: %+v", vs)
	}
	// Dedup: re-adding the newest code updates rather than inserts.
	if _, err := s.AddVersion(ctx, Version{AppID: id, VersionCode: 6,
		VersionName: "1.6-fixed", FilePath: "fixed.apk"}); err != nil {
		t.Fatalf("dedup insert: %v", err)
	}
	vs, _ = s.ListVersions(ctx, id)
	if len(vs) != 3 || vs[0].VersionName != "1.6-fixed" || vs[0].FilePath != "fixed.apk" {
		t.Fatalf("dedup result: %+v", vs)
	}
}

func TestDownloadCounterAndVersionGet(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()
	id, _ := s.UpsertApp(ctx, App{PackageName: "com.example.dl", Label: "DL"})
	vid, err := s.AddVersion(ctx, Version{AppID: id, VersionCode: 9, VersionName: "9.0", FilePath: "p/9.apk"})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := s.IncrementDownload(ctx, vid); err != nil {
		t.Fatalf("increment: %v", err)
	}
	vd, err := s.GetVersion(ctx, vid)
	if err != nil || vd.Downloads != 1 || vd.AppLabel != "DL" || vd.AppPackage != "com.example.dl" {
		t.Fatalf("getversion: vd=%+v err=%v", vd, err)
	}
	if vd.UploadedAt.IsZero() {
		t.Fatalf("expected non-zero UploadedAt timestamp")
	}
	if err := s.IncrementDownload(ctx, 9999); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	// Deleted file path survives DB deletion for cleanup by the handler.
	if _, err := os.Stat(vd.FilePath); err == nil {
		t.Fatal("filePath is expected to be a storage-relative path, not an existing file here")
	}
	removed, err := s.DeleteVersion(ctx, vid)
	if err != nil || removed.ID != vid || removed.FilePath != "p/9.apk" {
		t.Fatalf("deleteversion: removed=%+v err=%v", removed, err)
	}
	if _, err := s.GetVersion(ctx, vid); err != ErrNotFound {
		t.Fatalf("want ErrNotFound after delete, got %v", err)
	}
}

func TestAdminStatsUpdateAndDeleteApp(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()

	id, err := s.UpsertApp(ctx, App{PackageName: "com.example.full", Label: "Full", Description: "old", IconPath: "com.example.full/icon.png"})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	emptyID, _ := s.UpsertApp(ctx, App{PackageName: "com.example.empty", Label: "Empty"})
	vid, err := s.AddVersion(ctx, Version{AppID: id, VersionCode: 10, VersionName: "1.0", SizeBytes: 1024, FilePath: "com.example.full/10.apk"})
	if err != nil {
		t.Fatalf("add version: %v", err)
	}
	_ = s.IncrementDownload(ctx, vid)

	pub, err := s.ListPublicApps(ctx, "")
	if err != nil || len(pub) != 1 || pub[0].ID != id {
		t.Fatalf("ListPublicApps should hide empty app: pub=%+v err=%v", pub, err)
	}
	all, err := s.ListApps(ctx, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("ListApps should include empty app: all=%+v err=%v", all, err)
	}

	st, err := s.GetStats(ctx)
	if err != nil || st.TotalApps != 2 || st.TotalVersions != 1 || st.TotalDownloads != 1 || st.TotalSizeBytes != 1024 {
		t.Fatalf("stats mismatch: %+v err=%v", st, err)
	}

	if err := s.UpdateAppMeta(ctx, id, "Renamed", ""); err != nil {
		t.Fatalf("update meta: %v", err)
	}
	got, err := s.GetAppByID(ctx, id)
	if err != nil || got.Label != "Renamed" || got.Description != "" {
		t.Fatalf("updated app mismatch: %+v err=%v", got, err)
	}
	if err := s.SetAppIcon(ctx, emptyID, "com.example.empty/icon.png"); err != nil {
		t.Fatalf("set icon: %v", err)
	}

	keys, err := s.DeleteApp(ctx, id)
	if err != nil {
		t.Fatalf("delete app: %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("expected apk + icon keys, got %+v", keys)
	}
	if _, err := s.GetAppByID(ctx, id); err != ErrNotFound {
		t.Fatalf("deleted app still exists: %v", err)
	}
}

func TestCommentsLifecycle(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()

	appID, err := s.UpsertApp(ctx, App{PackageName: "com.example.chat", Label: "Chat"})
	if err != nil {
		t.Fatal(err)
	}
	c1, err := s.AddComment(ctx, Comment{AppID: appID, Author: "", Body: "Great app!", IPAddress: "203.0.113.10"})
	if err != nil {
		t.Fatalf("add comment: %v", err)
	}
	if c1.Author != "Anonymous" || c1.IPAddress != "203.0.113.10" {
		t.Fatalf("unexpected comment: %+v", c1)
	}
	c2, err := s.AddComment(ctx, Comment{AppID: appID, Author: "Alice", Body: "Crash on Android 15", IPAddress: "198.51.100.7"})
	if err != nil {
		t.Fatalf("add comment 2: %v", err)
	}
	list, err := s.ListComments(ctx, appID)
	if err != nil || len(list) != 2 || list[0].ID != c2.ID {
		t.Fatalf("list comments: %+v err=%v", list, err)
	}
	if err := s.DeleteComment(ctx, c1.ID); err != nil {
		t.Fatalf("delete comment: %v", err)
	}
	if err := s.DeleteComment(ctx, 99999); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestAnalyticsRecordAndDedup(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()

	today := "2026-12-31"
	yesterday := "2026-12-30"

	// First visit: should insert.
	if err := s.RecordVisit(ctx, "/", "hash-ip1", today); err != nil {
		t.Fatalf("first RecordVisit: %v", err)
	}
	// Second call with same (page, ip, date) must be silently ignored.
	if err := s.RecordVisit(ctx, "/", "hash-ip1", today); err != nil {
		t.Fatalf("duplicate RecordVisit should not error: %v", err)
	}
	// Different IP same page same day counts separately.
	if err := s.RecordVisit(ctx, "/", "hash-ip2", today); err != nil {
		t.Fatalf("second ip RecordVisit: %v", err)
	}
	// Same IP, same page, different day counts separately.
	if err := s.RecordVisit(ctx, "/", "hash-ip1", yesterday); err != nil {
		t.Fatalf("yesterday RecordVisit: %v", err)
	}

	since := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	sum, err := s.GetAnalyticsSummary(ctx, since)
	if err != nil {
		t.Fatalf("GetAnalyticsSummary: %v", err)
	}
	// Two distinct IP hashes visited today.
	if sum.UniqueVisitors != 2 {
		t.Errorf("unique visitors: want 2, got %d", sum.UniqueVisitors)
	}
	// Two rows exist for today (the third is yesterday, filtered out by since).
	if sum.TotalPageViews != 2 {
		t.Errorf("total page views: want 2, got %d", sum.TotalPageViews)
	}
}

func TestAnalyticsDurationUpdate(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()

	date := "2026-12-31"
	if err := s.RecordVisit(ctx, "/app/com.test", "hash-x", date); err != nil {
		t.Fatalf("RecordVisit: %v", err)
	}

	// First beacon: 5000 ms.
	if err := s.UpdateDuration(ctx, "/app/com.test", "hash-x", date, 5000); err != nil {
		t.Fatalf("UpdateDuration 5000: %v", err)
	}
	// Second beacon with lower value must NOT overwrite (MAX semantics).
	if err := s.UpdateDuration(ctx, "/app/com.test", "hash-x", date, 2000); err != nil {
		t.Fatalf("UpdateDuration 2000: %v", err)
	}
	// Third beacon with higher value MUST overwrite.
	if err := s.UpdateDuration(ctx, "/app/com.test", "hash-x", date, 9000); err != nil {
		t.Fatalf("UpdateDuration 9000: %v", err)
	}

	// Beacon for a row that doesn't exist must not error or insert.
	if err := s.UpdateDuration(ctx, "/app/com.test", "hash-nonexistent", date, 1000); err != nil {
		t.Fatalf("UpdateDuration nonexistent row: %v", err)
	}

	since := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	sum, err := s.GetAnalyticsSummary(ctx, since)
	if err != nil {
		t.Fatalf("GetAnalyticsSummary: %v", err)
	}
	if sum.AvgDurationMs != 9000 {
		t.Errorf("avg duration: want 9000, got %d", sum.AvgDurationMs)
	}
}

func TestAnalyticsTopPages(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()

	date := "2026-12-31"
	pages := []struct {
		page string
		ips  []string
	}{
		{"/app/com.a", []string{"ip1", "ip2", "ip3"}},
		{"/app/com.b", []string{"ip1", "ip2"}},
		{"/", []string{"ip1"}},
	}
	for _, p := range pages {
		for _, ip := range p.ips {
			if err := s.RecordVisit(ctx, p.page, ip, date); err != nil {
				t.Fatalf("RecordVisit %s %s: %v", p.page, ip, err)
			}
		}
	}

	since := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	top, err := s.GetTopPages(ctx, since, 10)
	if err != nil {
		t.Fatalf("GetTopPages: %v", err)
	}
	if len(top) != 3 {
		t.Fatalf("want 3 top pages, got %d", len(top))
	}
	if top[0].PageKey != "/app/com.a" || top[0].UniqueVisits != 3 {
		t.Errorf("top[0]: want /app/com.a with 3 visits, got %+v", top[0])
	}
	if top[1].PageKey != "/app/com.b" || top[1].UniqueVisits != 2 {
		t.Errorf("top[1]: want /app/com.b with 2 visits, got %+v", top[1])
	}
	if top[2].PageKey != "/" || top[2].UniqueVisits != 1 {
		t.Errorf("top[2]: want / with 1 visit, got %+v", top[2])
	}
}

func TestAnalyticsGetAppAnalytics(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()

	appID, _ := s.UpsertApp(ctx, App{PackageName: "com.example.visited", Label: "Visited App"})
	_, _ = s.UpsertApp(ctx, App{PackageName: "com.example.novisit", Label: "Unvisited App"})

	vid, _ := s.AddVersion(ctx, Version{AppID: appID, VersionCode: 1, VersionName: "1.0", FilePath: "com.example.visited/1.apk"})
	_ = s.IncrementDownload(ctx, vid)
	_ = s.IncrementDownload(ctx, vid)

	date := "2026-12-31"
	for _, ip := range []string{"ip1", "ip2"} {
		_ = s.RecordVisit(ctx, "/app/com.example.visited", ip, date)
	}

	since := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	stats, err := s.GetAppAnalytics(ctx, since)
	if err != nil {
		t.Fatalf("GetAppAnalytics: %v", err)
	}
	// Only the visited/downloaded app should appear; the unvisited one has no downloads either.
	if len(stats) != 1 {
		t.Fatalf("want 1 app stat, got %d: %+v", len(stats), stats)
	}
	if stats[0].PackageName != "com.example.visited" {
		t.Errorf("wrong package: %s", stats[0].PackageName)
	}
	if stats[0].UniqueVisits != 2 {
		t.Errorf("unique visits: want 2, got %d", stats[0].UniqueVisits)
	}
	if stats[0].Downloads != 2 {
		t.Errorf("downloads: want 2, got %d", stats[0].Downloads)
	}
}

func TestAnalyticsPrune(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()

	// Insert rows across three different dates.
	for _, d := range []string{"2026-10-01", "2026-11-15", "2026-12-31"} {
		if err := s.RecordVisit(ctx, "/", "hash-ip1", d); err != nil {
			t.Fatalf("RecordVisit %s: %v", d, err)
		}
	}

	// Prune everything before 2026-12-01 (should remove 2 rows).
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	n, err := s.PruneAnalytics(ctx, cutoff)
	if err != nil {
		t.Fatalf("PruneAnalytics: %v", err)
	}
	if n != 2 {
		t.Errorf("pruned rows: want 2, got %d", n)
	}

	// Only the Dec 31 row should remain.
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sum, err := s.GetAnalyticsSummary(ctx, since)
	if err != nil {
		t.Fatalf("GetAnalyticsSummary after prune: %v", err)
	}
	if sum.TotalPageViews != 1 {
		t.Errorf("total page views after prune: want 1, got %d", sum.TotalPageViews)
	}
}
