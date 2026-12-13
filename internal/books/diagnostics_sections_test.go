// file: internal/books/diagnostics_sections_test.go
// guid: 5b8e2d17-9c46-4f3a-a0d5-e71c94b36f28

package books

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	coredx "github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
)

// The sections' table is the atom table row for row, and their Perm is the
// settings.manage atom's route requirement: HEAD's gate on the export routes.
func TestDiagnosticsSections_ReadTheAtomTable(t *testing.T) {
	table := AtomTable()
	got := exportAtoms()
	require.Len(t, got, len(table))
	for i, a := range table {
		assert.Equal(t, auth.Permission(a.Name), got[i].Atom)
		assert.Equal(t, a.Scopes, got[i].Scopes, a.Name)
	}
	var settings Atom
	for _, a := range table {
		if a.Name == string(auth.PermSettingsManage) {
			settings = a
		}
	}
	require.False(t, settings.Route.IsZero())
	assert.Equal(t, settings.Route, diagnosticsPerm())
}

// No scope of an atom the bundle narrows by is Sensitive, so whether the run
// was started from an interactive session (core compiles the viewer's checker
// with Interactive only for one) never changes what a books section carries:
// HEAD's export, which had no such notion, narrowed by the same atoms.
// users.manage and every fixer's permission are what narrow it
// (server.exportNarrowingPermissions); a new fixer permission with a Sensitive
// scope fails here.
func TestDiagnosticsSections_NoNarrowingAtomIsSensitive(t *testing.T) {
	cat, err := rbac.NewCatalog(slices.Concat(rbac.CoreScopes(), booksPermissions())...)
	require.NoError(t, err)
	narrowing := []string{string(auth.PermUsersManage), string(auth.PermSettingsManage), string(auth.PermLibraryEditMetadata)}
	for _, a := range AtomTable() {
		for _, sc := range a.Scopes {
			spec, ok := cat.Lookup(sc)
			require.True(t, ok, "%s: scope %s is not declared", a.Name, sc)
			if slices.Contains(narrowing, a.Name) {
				assert.False(t, spec.Sensitive, "%s narrows the bundle and its scope %s is Sensitive", a.Name, sc)
			}
		}
	}
}

// The library root is the configured root_dir, named "library"; none when it
// is unset.
func TestDiagnosticsRoots_TheLibraryRoot(t *testing.T) {
	orig := libroot.Dir()
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(orig) }) })
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest("") })
	assert.Empty(t, diagnosticsRoots())
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest("/srv/gotham/audiobooks") })
	assert.Equal(t, []coredx.PathRoot{{Name: "library", Path: "/srv/gotham/audiobooks"}}, diagnosticsRoots())
}

// TestDiagnosticsBundle_FullBoot drives the export end to end over the real
// boot: the SPA's start (POST /api/core/v1/diagnostics with a category's
// sections), core's native core.diagnostics.export run over books' registered
// sections, and the download (GET /api/core/v1/diagnostics/{run}) as the
// signed-in administrator who started it.
func TestDiagnosticsBundle_FullBoot(t *testing.T) {
	if testing.Short() {
		t.Skip("boots and runs the composition")
	}
	r := runComposedWith(t, func(c *config.Config) { c.EnableAuth = true }, nil, nil, nil)
	admin := newCoreAdmin(t, r)

	body, err := json.Marshal(map[string]any{"sections": []string{
		"core.build", diagnostics.SectionSystem, diagnostics.SectionOperations, diagnostics.SectionLogs,
	}})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/core/v1/diagnostics", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.10:41000"
	req.AddCookie(admin.cookie)
	rec := httptest.NewRecorder()
	r.app.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var started struct {
		RunID string `json:"run_id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &started), rec.Body.String())
	require.NotEmpty(t, started.RunID)

	var got *httptest.ResponseRecorder
	require.Eventually(t, func() bool {
		got = admin.do(http.MethodGet, "/api/core/v1/diagnostics/"+started.RunID)
		return got.Code != http.StatusConflict
	}, 60*time.Second, 100*time.Millisecond, "the bundle was never ready")
	require.Equal(t, http.StatusOK, got.Code, got.Body.String())

	raw := got.Body.Bytes()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	require.NoError(t, err)
	files := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		require.NoError(t, err)
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		require.NoError(t, err)
		files[f.Name] = string(b)
	}
	for _, name := range []string{
		diagnostics.SectionSystem + "/system_info.json",
		diagnostics.SectionOperations + "/operations.json",
		diagnostics.SectionLogs + "/logs.json",
	} {
		assert.Contains(t, files, name, "the bundle carries %s", name)
	}
	var m coredx.Manifest
	require.NoError(t, json.Unmarshal([]byte(files[coredx.ManifestFile]), &m))
	assert.Empty(t, m.Errors, "a section failed")
	for _, s := range m.Sections {
		if strings.HasPrefix(s.Name, "books.") {
			assert.Contains(t, s.Perm.Perms, "core:users.manage", "%s does not record the administrator's users.manage narrowing", s.Name)
		}
	}
}
