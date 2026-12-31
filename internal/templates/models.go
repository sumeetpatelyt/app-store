package templates

import (
	"time"

	"github.com/sumeetpatelyt/app-store/internal/store"
)

// AdminApp bundles an app row with its stored versions for the admin console.
type AdminApp struct {
	App      store.App
	Versions []store.Version
}

// AdminView carries everything rendered by the /hattna admin console.
type AdminView struct {
	Stats        store.Stats
	Apps         []AdminApp
	BackendName  string // "r2" or "local"
	BucketName   string // R2 bucket name or local directory basename
	VersionLimit int    // configured retention limit per app
	Notice       string // optional flash message after HTMX mutation
	NoticeErr    bool
}

// AnalyticsView carries everything rendered by the /hattna/analytics panel.
type AnalyticsView struct {
	Summary  store.AnalyticsSummary
	TopPages []store.PageStat
	AppStats []store.AppStat
	Since    time.Time // start of the rolling window (30 days ago)
}
