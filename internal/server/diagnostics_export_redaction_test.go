// file: internal/server/diagnostics_export_redaction_test.go
// version: 1.2.2
// guid: 2d6a9f13-8b47-4c20-a5e1-7f3b0c92d684
// last-edited: 2026-12-06

package server

import (
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics/dxtest"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
)

// testScope is the core scope testExportAtoms maps the atom a to.
func testScope(a auth.Permission) rbac.Permission { return rbac.Permission("test:" + string(a)) }

// testExportAtoms is an atom table that maps every HEAD atom to one scope of its
// own (testScope), so a viewer's scopes say exactly which atoms it holds.
func testExportAtoms() []ExportAtom {
	var out []ExportAtom
	for _, a := range auth.All() {
		out = append(out, ExportAtom{Atom: a, Scopes: []rbac.Permission{testScope(a)}})
	}
	return out
}

// exportPerm is the books sections' Perm in these tests: the settings.manage
// atom's scope, as books passes the atom's route requirement.
var exportPerm = rbac.Need(testScope(auth.PermSettingsManage))

// scopesFor is the viewer core would resolve for the books account userID: the
// scopes of the atoms its roles hold now, capped (when capAt is given) at the
// atoms of the start request's snapshot, as an API key's scopes cap it.
func scopesFor(t *testing.T, f *repairsOpAccessFixture, userID string, capAt ...auth.Permission) []string {
	t.Helper()
	store := f.srv.storeForWiring()
	u, err := store.GetUserByID(userID)
	require.NoError(t, err)
	require.NotNil(t, u, "account %s", userID)
	var out []string
	for _, a := range servermiddleware.EffectivePermissionsFor(store, u) {
		if len(capAt) == 0 || slices.Contains(capAt, a) {
			out = append(out, string(testScope(a)))
		}
	}
	return out
}

// exportFiles builds a real diagnostics bundle of books' sections for the books
// account userID (capped at capAt, when given) through core's exporter, and
// returns operations.json and logs.json.
func exportFiles(t *testing.T, f *repairsOpAccessFixture, userID string, capAt ...auth.Permission) (opsJSON, logsJSON string) {
	t.Helper()
	b := dxtest.Build(t, DiagnosticsSections(func() *Server { return f.srv }, exportPerm, testExportAtoms),
		scopesFor(t, f, userID, capAt...), diagnostics.SectionOperations, diagnostics.SectionLogs)
	read := func(section, name string) string {
		s, ok := b.Files[section+"/"+name]
		require.True(t, ok, "%s/%s is not in the bundle (manifest errors: %v)", section, name, b.Manifest.Errors)
		return s
	}
	return read(diagnostics.SectionOperations, "operations.json"), read(diagnostics.SectionLogs, "logs.json")
}
