// file: internal/books/ui_manifest.go
// guid: c6526335-f49e-429e-99a7-b5c60cea9985

package books

import "github.com/falkcorp/mediacore/module"

// booksUI is books' UI declaration (07 §7.4.1, §7.5): the IDs of every page,
// nav entry and slot item the books web module (web/src/modules/books/
// module.tsx) contributes to the shell. The shell drops a client item the
// server does not declare, so this list and the client's contributions must
// agree; web/src/modules/books/manifest.gen.ts is generated from it
// (TestBooksManifestTS_Fresh) and booksModule.test.tsx checks the client side.
//
// Declaring it changes nothing served while books still owns "/" through
// ServesSPA: /api/core/v1/modules lists the IDs, and no shell is mounted to
// read them until the F9-03 flip.
func booksUI() module.UIDescriptor {
	return module.UIDescriptor{
		Pages: []string{
			"library", "fingerprints", "book", "works", "files", "series", "authors", "author",
			"playlists", "playlist", "collections", "collection", "versions", "review", "chapters", "profile", "mobile",
		},
		Nav: []string{
			"library", "library-all", "library-in-progress", "library-finished", "fingerprints",
			"series", "authors", "files", "works", "playlists", "collections", "review",
		},
		SettingsPanels: []string{
			"library", "metadata", "dedup", "paths", "performance", "security",
			"api-keys", "notifications", "tools", "system", "temp-login",
		},
		Widgets: []string{
			"announcements", "library-home", "system-info", "storage", "quota", "maintenance",
			"ai-diagnostics", "ai-jobs", "db-health", "cache-stats",
		},
		Banners:       []string{"books-banners"},
		TopBarItems:   []string{"library-search", "feedback", "operations"},
		UserPage:      []string{"accounts"},
		ActivityPanes: []string{"operations"},
		SetupSteps:    []string{"library-path", "tools", "ai", "import-folders"},
	}
}
