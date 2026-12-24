// file: internal/server/diagnostics_sections_test.go
// guid: 1d9b6f42-8e35-4a07-b2c1-5f7a03e9d684

// Books' sections of core's diagnostics bundle (F8-04a), built through core's
// own exporter over the real server: each permission row HEAD's export applied
// is pinned here or in the tests that share exportFiles
// (diagnostics_export_isolation_test.go: requester scopes on operation rows;
// operation_error_text_user_data_test.go: error and progress text;
// repairs_apply_result_user_data_test.go: user-data results;
// diagnostics_export_access_test.go: a scoped key; diagnostics_core_runs_test.go:
// core runs' actor and fixer runs).

package server

import (
	"context"
	"slices"
	"strings"
	"testing"

	coredx "github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics/dxtest"
)

// sectionsFor is DiagnosticsSections over f's server and the test atom table.
func sectionsFor(f *repairsOpAccessFixture) []coredx.Section {
	return DiagnosticsSections(func() *Server { return f.srv }, exportPerm, testExportAtoms)
}

// accountID is the id of the fixture's account named username.
func accountID(t *testing.T, f *repairsOpAccessFixture, username string) string {
	t.Helper()
	u, err := f.srv.storeForWiring().GetUserByUsername(username)
	require.NoError(t, err)
	require.NotNil(t, u, username)
	return u.ID
}

// logs.json: a reader without users.manage gets no line that names a user or
// comes from a user-data subsystem (they are counted in logs_withheld.txt) and
// no user-id column; users.manage reads every line whole.
// Not parallel: it swaps the process-wide config.
func TestDiagnosticsSections_LogsWithholdUserLinesWithoutUsersManage(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	_ = opsManagerToken(t, f)
	store := f.srv.storeForWiring()
	require.NoError(t, store.AddSystemActivityLog("abs", "info", "progress patch user="+secondaryUserID))
	require.NoError(t, store.AddSystemActivityLog("scanner", "info", "scan complete count=12"))

	_, logsJSON := exportFiles(t, f, accountID(t, f, "opsmgr"))
	assert.NotContains(t, logsJSON, secondaryUserID, "a line naming a user reached a reader without users.manage")
	assert.Contains(t, logsJSON, "scan complete", "a line naming nobody stays")

	b := dxtest.Build(t, sectionsFor(f), scopesFor(t, f, accountID(t, f, "opsmgr")), diagnostics.SectionLogs)
	assert.Contains(t, b.Files[diagnostics.SectionLogs+"/logs_withheld.txt"], "1 log line(s)", "the withheld line is said")

	_, logsJSON = exportFiles(t, f, accountID(t, f, "admin"))
	assert.Contains(t, logsJSON, secondaryUserID, "users.manage reads every line")
}

// operations.json: a Repairs run is listed only for a reader who may use its
// fixer, as every operations route lists it, and a row left out is said in
// operations_withheld.txt. The scoped fixer needs settings.manage, the default
// one library.edit_metadata (repairs.DefaultPermission).
// Not parallel: it swaps the process-wide config.
func TestDiagnosticsSections_RepairsRunsFollowTheFixersPermissions(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	settings := string(testScope(auth.PermSettingsManage))
	edit := string(testScope(auth.PermLibraryEditMetadata))
	ops := func(scopes ...string) (string, string) {
		b := dxtest.Build(t, sectionsFor(f), scopes, diagnostics.SectionOperations)
		return b.Files[diagnostics.SectionOperations+"/operations.json"], b.Files[diagnostics.SectionOperations+"/operations_withheld.txt"]
	}

	got, withheld := ops(settings)
	assert.Contains(t, got, opScopedPlan, "settings.manage reads the run of a fixer that needs it")
	assert.NotContains(t, got, opDefaultApply, "a run of a fixer that needs library.edit_metadata reached a reader without it")
	assert.Contains(t, got, opPlainScan, "a run that is not a Repairs run stays")
	assert.Contains(t, withheld, "operation row(s) were left out", "the omission is said")

	got, _ = ops(settings, edit)
	assert.Contains(t, got, opDefaultApply, "library.edit_metadata reads the default fixer's run")
}

// The bundle records, on every books section, the core scopes of the
// narrowing atoms its viewer held, and the download serves a section only to
// a downloader who still holds them: HEAD served its zip only to a caller
// holding every atom of its NarrowedTo record. A downloader without the
// section's Perm gets no books section at all.
// Not parallel: it swaps the process-wide config.
func TestDiagnosticsSections_DownloadIsHeldToTheNarrowing(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	admin := scopesFor(t, f, accountID(t, f, "admin"))
	b := dxtest.Build(t, sectionsFor(f), admin)

	narrowed := map[string]bool{}
	for _, p := range f.srv.exportNarrowedTo(func(auth.Permission) bool { return true }) {
		narrowed[string(testScope(auth.Permission(p)))] = true
	}
	require.True(t, narrowed[string(testScope(auth.PermUsersManage))], "users.manage narrows the bundle")
	books := 0
	for _, s := range b.Manifest.Sections {
		if !strings.HasPrefix(s.Name, "books.") {
			continue
		}
		books++
		assert.Equal(t, "all_of", s.Perm.Kind, s.Name)
		assert.Contains(t, s.Perm.Perms, string(testScope(auth.PermSettingsManage)), "%s keeps its Perm", s.Name)
		for p := range narrowed {
			assert.Contains(t, s.Perm.Perms, p, "%s does not record %s", s.Name, p)
		}
	}
	assert.Equal(t, 6, books, "every books section is in the admin's bundle")

	files, omitted := b.Download(admin...)
	assert.Empty(t, omitted, "the admin downloads the admin's bundle whole")
	assert.Contains(t, files, diagnostics.SectionOperations+"/operations.json")

	// A downloader who holds settings.manage but not users.manage (a custom
	// role, or a key scoped narrower than its account) is not served a books
	// section of the admin's bundle.
	narrow := slices.DeleteFunc(slices.Clone(admin), func(s string) bool { return s == string(testScope(auth.PermUsersManage)) })
	files, omitted = b.Download(narrow...)
	for name := range files {
		assert.False(t, strings.HasPrefix(name, "books."), "%s served to a downloader without users.manage", name)
	}
	assert.Contains(t, omitted, diagnostics.SectionLogs)

	// A viewer without the sections' Perm gets none of them written.
	b = dxtest.Build(t, sectionsFor(f), []string{string(testScope(auth.PermUsersManage))})
	for name := range b.Files {
		assert.False(t, strings.HasPrefix(name, "books."), "%s written for a viewer without settings.manage", name)
	}
}

// The library sections name no hidden book, nor an author only hidden books
// have, to a reader who is not the owner.
// Not parallel: it swaps the process-wide config.
func TestDiagnosticsSections_LeaveOutHiddenBooks(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	store := f.srv.storeForWiring()
	yes, group := true, "sections-group"
	for _, name := range []string{"Open", "Zebra"} {
		a, err := store.CreateAuthor(name + " Author")
		require.NoError(t, err)
		s, err := store.CreateSeries(name+" Saga", &a.ID)
		require.NoError(t, err)
		_, err = store.CreateBook(&database.Book{ID: "sections-" + name, Title: name + " Diary", FilePath: "/lib/" + name + "/a.m4b",
			AuthorID: &a.ID, SeriesID: &s.ID, IsPrimaryVersion: &yes, VersionGroupID: &group, HiddenFromOthers: name == "Zebra"})
		require.NoError(t, err)
	}
	read := func(scopes ...string) string {
		var all strings.Builder
		b := dxtest.Build(t, sectionsFor(f), scopes, diagnostics.SectionLibrary, diagnostics.SectionVersions, diagnostics.SectionMissingFields)
		for _, body := range b.Files {
			all.WriteString(body)
		}
		return all.String()
	}
	got := read(string(testScope(auth.PermSettingsManage)))
	for _, open := range []string{"Open Diary", "Open Author", "Open Saga"} {
		assert.Contains(t, got, open)
	}
	assert.NotContains(t, got, "Zebra")
	assert.Contains(t, read(scopesFor(t, f, accountID(t, f, "admin"))...), "Zebra Diary", "the owner's bundle is whole")
}

// An atom is held only when the viewer holds every core scope the table maps
// it to (stage 13's AllOf): users.manage needs core:users.manage and
// core:roles.view in books' table, and a viewer with one of them reads no user
// data.
// Not parallel: it swaps the process-wide config.
func TestDiagnosticsSections_AnAtomNeedsEveryScope(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	table := testExportAtoms()
	for i := range table {
		if table[i].Atom == auth.PermUsersManage {
			table[i].Scopes = []rbac.Permission{"test:users.a", "test:users.b"}
		}
	}
	requires := func(scopes ...string) []rbac.Permission {
		n, err := f.srv.diagnosticsNarrowing(coredx.ViewerOf("bruce", scopes), table)
		require.NoError(t, err)
		return n.Requires
	}
	assert.NotContains(t, requires("test:users.a"), rbac.Permission("test:users.a"), "one of the atom's two scopes held it")

	n, err := f.srv.diagnosticsNarrowing(coredx.ViewerOf("bruce", []string{"test:users.a", "test:users.b"}), table)
	require.NoError(t, err)
	assert.Subset(t, n.Requires, []rbac.Permission{"test:users.a", "test:users.b"}, "Requires carries every scope of a held atom")

	n, err = f.srv.diagnosticsNarrowing(coredx.ViewerOf("bruce", []string{string(rbac.CoreAdmin)}), table)
	require.NoError(t, err)
	assert.Contains(t, n.Requires, rbac.Permission("test:users.a"), "core:admin holds every atom")
}

// A section written before the server exists, or with no atom table, fails
// (the manifest lists it) and writes nothing it could not narrow.
func TestDiagnosticsSections_NoServerOrNoTableFails(t *testing.T) {
	_, err := (&Server{}).diagnosticsNarrowing(coredx.Viewer{}, nil)
	assert.ErrorIs(t, err, errSectionsNoAtoms)

	secs := DiagnosticsSections(func() *Server { return nil }, exportPerm, testExportAtoms)
	err = secs[0].Write(context.Background(), nil, coredx.ViewerOf("bruce", nil))
	assert.ErrorIs(t, err, errSectionsNoServer)

	b := dxtest.Build(t, secs, []string{string(testScope(auth.PermSettingsManage))})
	for name := range b.Files {
		assert.False(t, strings.HasPrefix(name, "books."), "%s written with no server", name)
	}
	assert.Len(t, b.Manifest.Errors, len(secs), "every books section's failure is listed")
}
