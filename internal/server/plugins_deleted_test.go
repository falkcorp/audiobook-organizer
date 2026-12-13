// file: internal/server/plugins_deleted_test.go
// guid: a4311ab9-2e8f-4eba-bb03-e0be75476123

package server

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestInternalPluginDeleted is the F7-09 brief's I5 gate (ruling R9):
// internal/plugin and the webhook plugin are gone, no Go file imports either,
// and the router answers 404 for every /api/v1/plugins route HEAD served, to an
// admin session (so the 404 is not an auth refusal). Core's notify instance
// routes and the M6-migrated webhook instances replace them.
func TestInternalPluginDeleted(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, dir := range []string{"internal/plugin", "internal/plugins/webhook"} {
		if _, err := os.Stat(filepath.Join(root, dir)); !os.IsNotExist(err) {
			t.Errorf("%s still exists (stat err %v)", dir, err)
		}
	}
	const mod = "github.com/falkcorp/audiobook-organizer/"
	imports := []string{`"` + mod + `internal/plugin"`, `"` + mod + `internal/plugins/webhook"`}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".worktrees", "node_modules", "web", "core":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, imp := range imports {
			if strings.Contains(string(b), imp) {
				t.Errorf("%s imports %s", path, imp)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	f := setupCredGuardServer(t)
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/plugins"},
		{http.MethodGet, "/api/v1/plugins/webhook"},
		{http.MethodPost, "/api/v1/plugins/webhook/enable"},
		{http.MethodPost, "/api/v1/plugins/webhook/disable"},
		{http.MethodGet, "/api/v1/plugins/webhook/health"},
		{http.MethodPut, "/api/v1/plugins/webhook/settings"},
	} {
		t.Run(r.method+" "+r.path, func(t *testing.T) {
			w := f.do(t, f.sessionToken, r.method, r.path, map[string]any{"url": "https://example.invalid"})
			assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
		})
	}
}
