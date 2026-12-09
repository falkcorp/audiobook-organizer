// file: internal/diagnostics/service_test.go
// version: 1.7.1
// guid: d1a9n0st-1cs0-t3st-s3rv-1c3t3st0001
// last-edited: 2026-11-09

package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	coredx "github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbmocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics/dxtest"
)

func setupDiagnosticsMocks(t *testing.T) *dbmocks.MockStore {
	return setupDiagnosticsMocksWith(t, nil, nil)
}

// setupDiagnosticsMocksWith is setupDiagnosticsMocks with operation rows and
// server log rows for the export to read.
func setupDiagnosticsMocksWith(t *testing.T, ops []database.OperationV2Row, logs []database.SystemActivityLog) *dbmocks.MockStore {
	store := dbmocks.NewMockStore(t)
	store.EXPECT().GetAllBooksCore(10000, 0).Return([]database.BookCore{
		{ID: "book1", Title: "Test Book"},
	}, nil).Maybe()
	store.EXPECT().GetAllBooksCore(10000, 10000).Return([]database.BookCore{}, nil).Maybe()
	store.EXPECT().GetAllAuthors().Return([]database.Author{}, nil).Maybe()
	store.EXPECT().GetAllSeries().Return([]database.Series{}, nil).Maybe()
	store.EXPECT().GetAllAuthorBookCounts().Return(map[int]int{}, nil).Maybe()
	store.EXPECT().GetAllSeriesBookCounts().Return(map[int]int{}, nil).Maybe()
	store.EXPECT().GetAllAuthorFileCounts().Return(map[int]int{}, nil).Maybe()
	store.EXPECT().GetAllSeriesFileCounts().Return(map[int]int{}, nil).Maybe()
	store.EXPECT().CountPrimaryBooks().Return(1, nil).Maybe()
	store.EXPECT().CountAuthors().Return(0, nil).Maybe()
	store.EXPECT().CountSeries().Return(0, nil).Maybe()
	store.EXPECT().GetSystemActivityLogs("", 10000).Return(logs, nil).Maybe()
	store.EXPECT().ListOperationsV2Since(mock.Anything, 100).Return(ops, nil).Maybe()
	return store
}

// SectionsForCategory is the books sections the SPA names for HEAD's category
// (web/src/services/coreTasks.ts, DIAGNOSTICS_SECTIONS_OF_CATEGORY); an unknown
// category is "general", every section.
func SectionsForCategory(category string) []string {
	base := []string{SectionSystem, SectionLibrary}
	switch category {
	case "error_analysis":
		return append(base, SectionLogs, SectionOperations)
	case "deduplication":
		return append(base, SectionVersions, SectionITunes)
	case "metadata_quality":
		return append(base, SectionMissingFields)
	}
	return append(base, SectionLogs, SectionOperations, SectionVersions, SectionITunes, SectionMissingFields)
}

// testPerm is every test section's Perm.
var testPerm = rbac.Need("core:system.manage")

// sectionsOver is Sections over svc with the narrowing n for every viewer.
func sectionsOver(svc *Service, n Narrowing) []coredx.Section {
	return Sections(testPerm, func(context.Context, coredx.Viewer) (*Service, Narrowing, error) {
		return svc, n, nil
	})
}

// bundle builds a bundle of svc's sections for a viewer holding
// core:system.manage, restricted to the category's sections.
func bundle(t *testing.T, svc *Service, n Narrowing, category string) *dxtest.Bundle {
	t.Helper()
	return dxtest.Build(t, sectionsOver(svc, n), []string{"core:system.manage"}, SectionsForCategory(category)...)
}

// has reports whether the bundle holds <section>/<name>.
func has(b *dxtest.Bundle, section, name string) bool {
	_, ok := b.Files[section+"/"+name]
	return ok
}

func file(t *testing.T, b *dxtest.Bundle, section, name string) string {
	t.Helper()
	s, ok := b.Files[section+"/"+name]
	require.True(t, ok, "%s/%s not in the bundle", section, name)
	return s
}

// TestSections_NamesAndPerm pins the books sections' names, order and Perm.
func TestSections_NamesAndPerm(t *testing.T) {
	secs := sectionsOver(NewService(setupDiagnosticsMocks(t), nil, ""), Narrowing{})
	var names []string
	for _, s := range secs {
		names = append(names, s.Name)
		assert.Equal(t, testPerm, s.Perm, "%s's Perm is the one Sections was given", s.Name)
	}
	assert.Equal(t, []string{SectionSystem, SectionLibrary, SectionLogs, SectionOperations, SectionVersions, SectionITunes, SectionMissingFields}, names)
	assert.Equal(t, names, SectionsForCategory("general"))
	assert.Equal(t, names, SectionsForCategory("no-such-category"), "an unknown category is general, as HEAD defaulted it")
}

func TestSections_Deduplication(t *testing.T) {
	svc := NewService(setupDiagnosticsMocks(t), nil, "")
	b := bundle(t, svc, Narrowing{}, "deduplication")

	assert.True(t, has(b, SectionSystem, "system_info.json"))
	assert.True(t, has(b, SectionLibrary, "books.jsonl"))
	assert.True(t, has(b, SectionLibrary, "authors.json"))
	assert.True(t, has(b, SectionLibrary, "series.json"))
	assert.True(t, has(b, SectionLibrary, "batch.jsonl"))
	assert.True(t, has(b, SectionVersions, "version_groups.json"))
	assert.True(t, has(b, SectionITunes, "itunes_albums.json"))
	assert.False(t, has(b, SectionLogs, "logs.json"), "deduplication carries no logs")
	assert.False(t, has(b, SectionOperations, "operations.json"), "deduplication carries no operations")

	var sysInfo map[string]any
	require.NoError(t, json.Unmarshal([]byte(file(t, b, SectionSystem, "system_info.json")), &sysInfo))
	assert.Equal(t, "general", sysInfo["category"])
	assert.Equal(t, float64(1), sysInfo["book_count"])

	lines := strings.Split(strings.TrimSpace(file(t, b, SectionLibrary, "books.jsonl")), "\n")
	require.Len(t, lines, 1)
	var book map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &book))
	assert.Equal(t, "book1", book["id"])
	assert.Equal(t, "Test Book", book["title"])
}

func TestSections_ErrorAnalysis(t *testing.T) {
	store := setupDiagnosticsMocks(t)
	now := time.Now()
	store.EXPECT().GetSystemActivityLogs("", 10000).Unset()
	store.EXPECT().GetSystemActivityLogs("", 10000).Return([]database.SystemActivityLog{
		{ID: 1, Source: "scanner", Level: "error", Message: "scan failed", CreatedAt: now},
		{ID: 2, Source: "scanner", Level: "info", Message: "old log", CreatedAt: now.Add(-48 * time.Hour)},
	}, nil).Maybe()

	b := bundle(t, NewService(store, nil, ""), Narrowing{}, "error_analysis")
	assert.True(t, has(b, SectionLogs, "logs.json"))
	assert.True(t, has(b, SectionOperations, "operations.json"))
	assert.False(t, has(b, SectionVersions, "version_groups.json"))
	assert.False(t, has(b, SectionITunes, "itunes_albums.json"))

	var logs []database.SystemActivityLog
	require.NoError(t, json.Unmarshal([]byte(file(t, b, SectionLogs, "logs.json")), &logs))
	require.Len(t, logs, 1, "only the last 24 hours")
	assert.Equal(t, "scan failed", logs[0].Message)
}

func TestSections_MetadataQuality(t *testing.T) {
	store := setupDiagnosticsMocks(t)
	authorID, seriesID := 1, 1
	store.EXPECT().GetAllBooksCore(10000, 0).Unset()
	store.EXPECT().GetAllBooksCore(10000, 0).Return([]database.BookCore{
		{ID: "book1", Title: "Complete Book", AuthorID: &authorID, SeriesID: &seriesID},
		{ID: "book2", Title: "", AuthorID: nil},
		{ID: "book3", Title: "No Author", AuthorID: nil},
	}, nil).Maybe()

	b := bundle(t, NewService(store, nil, ""), Narrowing{}, "metadata_quality")
	var missing []map[string]any
	require.NoError(t, json.Unmarshal([]byte(file(t, b, SectionMissingFields, "missing_fields.json")), &missing))
	assert.Len(t, missing, 2, "book2 misses title, author and series; book3 author and series")
}

func TestSections_General(t *testing.T) {
	b := bundle(t, NewService(setupDiagnosticsMocks(t), nil, ""), Narrowing{}, "general")
	for _, f := range []struct{ section, name string }{
		{SectionSystem, "system_info.json"}, {SectionLibrary, "books.jsonl"}, {SectionLibrary, "authors.json"},
		{SectionLibrary, "series.json"}, {SectionLibrary, "batch.jsonl"}, {SectionLogs, "logs.json"},
		{SectionOperations, "operations.json"}, {SectionVersions, "version_groups.json"},
		{SectionITunes, "itunes_albums.json"}, {SectionMissingFields, "missing_fields.json"},
	} {
		assert.True(t, has(b, f.section, f.name), "general carries %s/%s", f.section, f.name)
	}
}

// A section whose resolver fails is an error in the bundle (core records it
// and writes the rest), never a section written without its narrowing.
func TestSections_ResolveErrorWritesNothing(t *testing.T) {
	boom := errors.New("no server yet")
	secs := Sections(testPerm, func(context.Context, coredx.Viewer) (*Service, Narrowing, error) {
		return nil, Narrowing{}, boom
	})
	b := dxtest.Build(t, secs, []string{"core:system.manage"})
	for name := range b.Files {
		assert.False(t, strings.HasPrefix(name, "books."), "%s written though the resolver failed", name)
	}
	failed := map[string]bool{}
	for _, e := range b.Manifest.Errors {
		failed[e.Section] = true
	}
	for _, s := range secs {
		assert.True(t, failed[s.Name], "%s's failure is in the manifest", s.Name)
	}
	assert.ErrorIs(t, Sections(testPerm, nil)[0].Write(context.Background(), nil, coredx.Viewer{}), ErrNoResolve)
}

// A cancelled run stops the library walk: the section fails with the context's
// error instead of reading every page.
func TestSections_HonorsCanceledContext(t *testing.T) {
	svc := NewService(setupDiagnosticsMocks(t), nil, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for b, err := range svc.eachBook(ctx) {
		_ = b
		assert.ErrorIs(t, err, context.Canceled)
	}
}

// Narrowing.Requires is recorded on every books section, so the download
// serves a section only to a downloader who still holds every scope the
// narrowing read as held: HEAD served its zip only to a caller holding every
// atom of NarrowedTo.
func TestSections_RequiresRecordedAndRechecked(t *testing.T) {
	svc := NewService(setupDiagnosticsMocks(t), nil, "")
	n := Narrowing{Requires: []rbac.Permission{"core:users.manage", "core:roles.view"}}
	b := dxtest.Build(t, sectionsOver(svc, n), []string{"core:system.manage", "core:users.manage", "core:roles.view"})
	for _, s := range b.Manifest.Sections {
		if !strings.HasPrefix(s.Name, "books.") {
			continue
		}
		assert.Equal(t, coredx.PermSpec{Kind: "all_of", Perms: []string{"core:system.manage", "core:users.manage", "core:roles.view"}}, s.Perm, s.Name)
	}
	_, omitted := b.Download("core:system.manage", "core:users.manage", "core:roles.view")
	assert.Empty(t, omitted, "a downloader holding every recorded scope gets every section")
	files, omitted := b.Download("core:system.manage")
	for _, s := range SectionsForCategory("general") {
		assert.Contains(t, omitted, s, "a narrower downloader is not served %s", s)
	}
	for name := range files {
		assert.False(t, strings.HasPrefix(name, "books."), "%s served to a narrower downloader", name)
	}

	// A narrowing that read nothing as held records nothing extra.
	b = dxtest.Build(t, sectionsOver(svc, Narrowing{}), []string{"core:system.manage"})
	_, omitted = b.Download("core:system.manage")
	assert.Empty(t, omitted)
}

func TestBuildBatchJSONL(t *testing.T) {
	books := []SlimBook{
		{ID: "b1", Title: "Book One", Format: "mp3"},
	}
	data, err := BuildBatchJSONL("deduplication", "test", books, nil, nil, nil)
	require.NoError(t, err)
	assert.Greater(t, len(data), 0)

	// Verify it's valid JSONL
	lines := bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n"))
	for line := range lines {
		var req map[string]any
		require.NoError(t, json.Unmarshal(line, &req))
		assert.Equal(t, "POST", req["method"])
		assert.Equal(t, "/v1/chat/completions", req["url"])
		assert.NotEmpty(t, req["custom_id"])

		body, ok := req["body"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, BatchModel, body["model"])

		messages, ok := body["messages"].([]any)
		require.True(t, ok)
		assert.GreaterOrEqual(t, len(messages), 2)
	}
}

func TestBuildBatchJSONL_Categories(t *testing.T) {
	books := []SlimBook{
		{ID: "b1", Title: "Book One"},
	}

	for _, category := range []string{"deduplication", "error_analysis", "metadata_quality", "general"} {
		t.Run(category, func(t *testing.T) {
			data, err := BuildBatchJSONL(category, "test", books, nil, nil, nil)
			require.NoError(t, err)
			assert.Greater(t, len(data), 0)

			lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
			require.GreaterOrEqual(t, len(lines), 1)

			var req map[string]any
			require.NoError(t, json.Unmarshal(lines[0], &req))
			assert.Equal(t, "chunk-000", req["custom_id"])
		})
	}
}

func TestBuildBatchJSONL_Chunking(t *testing.T) {
	// Create 600 books to test chunking at 500
	books := make([]SlimBook, 600)
	for i := range 600 {
		books[i] = SlimBook{ID: "b" + strings.Repeat("x", 5), Title: "Book"}
	}

	data, err := BuildBatchJSONL("deduplication", "test", books, nil, nil, nil)
	require.NoError(t, err)

	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	assert.Equal(t, 2, len(lines), "600 books should produce 2 chunks at 500 per chunk")
}

func TestBuildBatchJSONL_EmptyBooks(t *testing.T) {
	data, err := BuildBatchJSONL("deduplication", "test", []SlimBook{}, nil, nil, nil)
	require.NoError(t, err)
	assert.Greater(t, len(data), 0, "should still produce at least one request line")
}

// ExportOptions is how a bundle is narrowed to what its requester may read:
// operations.json and logs.json go through the functions it carries, a row
// they refuse is left out and counted in operations_withheld.txt (so a quiet
// file is not mistaken for a quiet system), and the zero value changes nothing.
func TestSections_AppliesExportOptions(t *testing.T) {
	now := time.Now()
	repairResult, repairParams := `{"items":[{"user_id":"01INVENTEDLISTENER000000A"}]}`, `{"target_user_id":"01INVENTEDLISTENER000000A"}`
	scanResult := `{"scanned":3}`
	ops := []database.OperationV2Row{
		{ID: "op-hidden", DefID: "repairs.apply", Params: repairParams, ResultData: &repairResult},
		{ID: "op-blanked", DefID: "maintenance.repair-merged-user-state", Params: repairParams, ResultData: &repairResult},
		{ID: "op-scan", DefID: "library.scan", Params: `{}`, ResultData: &scanResult},
	}
	logs := []database.SystemActivityLog{
		{ID: 1, UserID: "01INVENTEDLISTENER000000A", Source: "abs", Message: "progress patch user=01INVENTEDLISTENER000000A", CreatedAt: now},
		{ID: 2, UserID: "01INVENTEDLISTENER000000A", Source: "scanner", Message: "scan complete count=12", CreatedAt: now},
	}
	opts := ExportOptions{
		Operation: func(r database.OperationV2Row) (database.OperationV2Row, bool) {
			switch r.ID {
			case "op-hidden":
				return r, false
			case "op-blanked":
				r.Params, r.ResultData = "", nil
			}
			return r, true
		},
		Log: func(l database.SystemActivityLog) (database.SystemActivityLog, bool) {
			l.UserID = ""
			return l, !strings.Contains(l.Message, "user=")
		},
		CoreRuns: func() ([]database.OperationV2Row, error) {
			return []database.OperationV2Row{{ID: "run-core", DefID: "books.scan"}}, errors.New("half the listing")
		},
	}

	export := func(opts ExportOptions) *dxtest.Bundle {
		svc := NewService(setupDiagnosticsMocksWith(t, ops, logs), nil, "")
		return bundle(t, svc, Narrowing{Options: opts}, "general")
	}

	b := export(opts)
	opsJSON, logsJSON := file(t, b, SectionOperations, "operations.json"), file(t, b, SectionLogs, "logs.json")
	assert.NotContains(t, opsJSON, "op-hidden", "a row the requester may not read is left out")
	assert.NotContains(t, opsJSON, "01INVENTEDLISTENER000000A", "no user id survives in an operation row")
	assert.Contains(t, opsJSON, "op-blanked", "a row whose result is user data stays, blanked")
	assert.Contains(t, opsJSON, "op-scan")
	assert.Contains(t, opsJSON, `scanned`, "an ordinary result is untouched")
	assert.Contains(t, opsJSON, "run-core", "core runs are written beside the v2 rows")
	assert.Contains(t, file(t, b, SectionOperations, "operations_core_error.txt"), "half the listing")
	assert.Contains(t, file(t, b, SectionOperations, "operations_withheld.txt"), "1 operation row(s)")
	assert.Contains(t, file(t, b, SectionLogs, "logs_withheld.txt"), "1 log line(s)")
	assert.NotContains(t, logsJSON, "01INVENTEDLISTENER000000A", "neither the user id column nor a line naming a user")
	assert.Contains(t, logsJSON, "scan complete")
	assert.Equal(t, 2, b.Manifest.Redactions[coredx.LayerPermission], "the withheld rows are counted under the permission layer")

	b = export(ExportOptions{})
	opsJSON, logsJSON = file(t, b, SectionOperations, "operations.json"), file(t, b, SectionLogs, "logs.json")
	assert.Contains(t, opsJSON, "op-hidden", "the zero options keep every row whole")
	assert.Contains(t, opsJSON, "01INVENTEDLISTENER000000A")
	assert.Contains(t, logsJSON, "progress patch")
	assert.False(t, has(b, SectionOperations, "operations_withheld.txt"))
	assert.False(t, has(b, SectionLogs, "logs_withheld.txt"))
}
