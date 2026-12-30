package templates

import "github.com/sumeetpatelyt/app-store/internal/store"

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
