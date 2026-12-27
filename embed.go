package appstore

import (
	"embed"
	"io/fs"
)

// staticFS embeds the vendored frontend assets (HTMX, Alpine.js, CSS) so the
// deployed binary is fully self-contained.
//
//go:embed web/static
var staticFS embed.FS

// Static returns the embedded static asset tree rooted at web/static.
func Static() (fs.FS, error) {
	return fs.Sub(staticFS, "web/static")
}
