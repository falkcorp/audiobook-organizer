// file: internal/books/manifest_ts_test.go
// guid: 7d789199-e347-4d37-bb38-3b04f2bc11c9

package books

import (
	"bytes"
	"os"
	"testing"

	"github.com/falkcorp/mediacore/ui"
)

// booksManifestTSPath is the books web module's generated manifest (07 §7.4.1).
const booksManifestTSPath = "../../web/src/modules/books/manifest.gen.ts"

// TestBooksManifestTS_Fresh is the freshness check of 07 §7.4.1:
// web/src/modules/books/manifest.gen.ts is exactly ui.WriteManifestTS over
// books' Manifest, so the web module's contributions are typed by the IDs the
// server declares. BOOKS_WRITE_MANIFEST_TS=1 rewrites the file.
func TestBooksManifestTS_Fresh(t *testing.T) {
	m := Module().Manifest()
	perms := make([]string, 0, len(m.Permissions))
	for _, p := range m.Permissions {
		perms = append(perms, string(p.Name))
	}
	var want bytes.Buffer
	err := ui.WriteManifestTS(&want, ui.ModuleManifest{
		ID: string(m.ID), Version: m.Version, DisplayName: m.DisplayName,
		UI: ui.UIIDs{
			Pages: m.UI.Pages, Nav: m.UI.Nav, SettingsPanels: m.UI.SettingsPanels, Widgets: m.UI.Widgets,
			Banners: m.UI.Banners, TopBarItems: m.UI.TopBarItems, UserPage: m.UI.UserPage,
			ActivityPanes: m.UI.ActivityPanes, SetupSteps: m.UI.SetupSteps,
		},
		Permissions: perms,
	})
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("BOOKS_WRITE_MANIFEST_TS") == "1" {
		if err := os.WriteFile(booksManifestTSPath, want.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(booksManifestTSPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("%s is stale; run BOOKS_WRITE_MANIFEST_TS=1 go test -run TestBooksManifestTS_Fresh ./internal/books\ngot:\n%s\nwant:\n%s", booksManifestTSPath, got, want.Bytes())
	}
}
