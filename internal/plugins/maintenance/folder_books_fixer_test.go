// file: internal/plugins/maintenance/folder_books_fixer_test.go
// version: 1.10.3
// guid: 9d4c7a2e-1b6f-4e83-a5d0-8f2b3c6e9a17
// last-edited: 2026-11-09

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

func (f *fragFixture) fbPlan(t *testing.T, fixerID, opID string) *repairs.PlanResult {
	t.Helper()
	params, err := json.Marshal(repairs.PlanParams{FixerID: fixerID})
	require.NoError(t, err)
	rep := &repairsOpReporter{id: opID}
	require.NoError(t, f.p.runRepairsPlan(context.Background(), params, rep))
	res, ok := rep.result.(*repairs.PlanResult)
	require.True(t, ok)
	data, err := json.Marshal(res)
	require.NoError(t, err)
	s := string(data)
	f.ops.mu.Lock()
	f.ops.rows[opID] = &database.OperationV2Row{ID: opID, DefID: repairs.PlanOpID, Status: "completed", ResultData: &s}
	f.ops.mu.Unlock()
	return res
}

func (f *fragFixture) fbApply(t *testing.T, planOpID, opID string, rowIDs []string) *repairs.ApplyResult {
	t.Helper()
	no := false
	params, err := json.Marshal(repairs.ApplyParams{FixerID: fbFixerID, PlanOpID: planOpID, RowIDs: rowIDs, DryRun: &no})
	require.NoError(t, err)
	rep := &repairsOpReporter{id: opID}
	require.NoError(t, f.p.runRepairsApply(context.Background(), params, rep))
	res, ok := rep.result.(*repairs.ApplyResult)
	require.True(t, ok)
	return res
}

// fbBook creates a book holding one row per path (duration secs each).
func (f *fragFixture) fbBook(t *testing.T, role, title, path string, secs int, paths ...string) string {
	t.Helper()
	b, err := f.s.CreateBook(&database.Book{Title: title, FilePath: path})
	require.NoError(t, err)
	f.ids[role] = b.ID
	for i, p := range paths {
		f.row(t, fmt.Sprintf("%s-%d", role, i), b.ID, p, "", int64(100+i), secs, i+1)
	}
	return b.ID
}

func (f *fragFixture) setVG(t *testing.T, id, group string, primary bool) {
	t.Helper()
	_, err := f.s.ModifyBook(id, func(b *database.Book) error {
		b.VersionGroupID, b.IsPrimaryVersion = &group, &primary
		return nil
	})
	require.NoError(t, err)
}

func fbRowCount(t *testing.T, s *database.PebbleStore) int {
	t.Helper()
	all, err := s.GetAllBookFilesCore()
	require.NoError(t, err)
	return len(all)
}

func fbFindRow(res *repairs.PlanResult, bookID string) *repairs.Row {
	for i := range res.Rows {
		if slices.Contains(res.Rows[i].BookIDs, bookID) {
			return &res.Rows[i]
		}
	}
	return nil
}

// fbITunes is the iTunes Media/Audiobooks shelf under the fixture root: the
// only place the fixer creates books (organize never moves a file there).
const fbITunes = "books/itunes/iTunes Media/Audiobooks"

// seedAlfredShelf builds an author shelf "Alfred Pennyworth" under base holding four works:
// two proper books (Knightfall, Hush), Endgame (one file, also held by gOn's
// single-file book G when gOn is "endgame"), and Zero Year (01 and 02, held by no
// proper book; with gOn "zero year" G holds Zero Year/02 instead). Two folder-books
// hold all of it: FB (primary) and FB2 (an exact duplicate) in one version
// group with Knightfall (organized).
func (f *fragFixture) seedAlfredShelf(t *testing.T, base, gOn string) (all []string) {
	t.Helper()
	rel := func(s string) string { return filepath.Join(base, "Alfred Pennyworth", s) }
	var knightfall, hush, endgame, zeroYear []string
	for i := 1; i <= 3; i++ {
		knightfall = append(knightfall, f.file(t, rel(fmt.Sprintf("Knightfall/0%d.mp3", i)), 10))
		hush = append(hush, f.file(t, rel(fmt.Sprintf("Hush/0%d.mp3", i)), 10))
	}
	endgame = append(endgame, f.file(t, rel("Endgame/01.mp3"), 10))
	for i := 1; i <= 2; i++ {
		zeroYear = append(zeroYear, f.file(t, rel(fmt.Sprintf("Zero Year/0%d.mp3", i)), 10))
	}
	f.fbBook(t, "knightfall", "Knightfall Broken Bat", f.path(rel("Knightfall")), 3600, knightfall...)
	f.fbBook(t, "hush", "Hush Unmasked", f.path(rel("Hush")), 3600, hush...)
	switch gOn {
	case "endgame":
		f.fbBook(t, "g", "Endgame 01", endgame[0], 1200, endgame[0])
	case "zero year":
		f.fbBook(t, "g", "Zero Year 02", zeroYear[1], 1200, zeroYear[1])
	}
	all = append(append(append(append(all, knightfall...), hush...), endgame...), zeroYear...)
	author, err := f.s.CreateAuthor("Alfred Pennyworth")
	require.NoError(t, err)
	for _, role := range []string{"fb", "fb2"} {
		id := f.fbBook(t, role, "Alfred Pennyworth", f.path(filepath.Join(base, "Alfred Pennyworth")), 1200, all...)
		_, err := f.s.ModifyBook(id, func(b *database.Book) error { b.AuthorID = &author.ID; return nil })
		require.NoError(t, err)
	}
	f.setVG(t, f.ids["fb"], "vg-pennyworth", true)
	f.setVG(t, f.ids["fb2"], "vg-pennyworth", false)
	f.setVG(t, f.ids["knightfall"], "vg-pennyworth", false)
	f.organized(t, f.ids["knightfall"])
	return all
}

// fbSetRow rewrites one seeded book_file row (role as fbBook names them:
// "<book role>-<index>").
func (f *fragFixture) fbSetRow(t *testing.T, bookRole string, idx int, fn func(*database.BookFile)) {
	t.Helper()
	r, err := f.s.GetBookFileByID(f.ids[bookRole], f.rowIDs[fmt.Sprintf("%s-%d", bookRole, idx)])
	require.NoError(t, err)
	require.NotNil(t, r)
	fn(r)
	require.NoError(t, f.s.UpdateBookFile(r.ID, r))
}

// fbSingleRow plans and returns the one row, which must exist.
func (f *fragFixture) fbSingleRow(t *testing.T, opID string) repairs.Row {
	t.Helper()
	res := f.fbPlan(t, fbFixerID, opID)
	require.Len(t, res.Rows, 1)
	return res.Rows[0]
}

func TestFolderBooksFixer_ApplyAndRevert(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	f.seedAlfredShelf(t, fbITunes, "endgame")
	fb, fb2 := f.ids["fb"], f.ids["fb2"]
	swordDir := f.path(filepath.Join(fbITunes, "Alfred Pennyworth", "Zero Year"))
	sw1 := filepath.Join(swordDir, "01.mp3")
	// A row-level iTunes id on the folder-book's copy of Zero Year/01: allowed,
	// and it must stay where it is.
	f.fbSetRow(t, "fb", 7, func(r *database.BookFile) { r.ITunesPersistentID = "00000000000000AB" })

	// The fragment fixer sees the live folder-books as parents of G's file.
	before := f.fbPlan(t, fragFixerID, "op-frag-before")
	require.NotNil(t, fbFindRow(before, fb), "a live folder-book is a fragment-consolidation parent")

	row := f.fbSingleRow(t, "op-plan")
	require.Equal(t, fbRowID([]string{min(fb, fb2), max(fb, fb2)}), row.RowID)
	require.Equal(t, fbTierShelf, row.Class)
	require.True(t, row.Applicable(), "skipped: %s %s", row.Skipped, row.SkipReason)
	require.Equal(t, "1", row.Proposed["new_books"])
	require.Equal(t, "7", row.Proposed["held"])
	require.Contains(t, row.BookIDs, f.ids["knightfall"], "the version group's other members are row books")
	rowsBefore := fbRowCount(t, f.s)

	out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)

	require.False(t, f.live(t, "fb"))
	require.False(t, f.live(t, "fb2"))
	for _, role := range []string{"fb", "fb2"} {
		rows, err := f.s.GetBookFiles(f.ids[role])
		require.NoError(t, err)
		require.Len(t, rows, 9, "a retired folder-book keeps its rows")
	}
	pid, err := f.s.GetBookFileByID(fb, f.rowIDs["fb-7"])
	require.NoError(t, err)
	require.Equal(t, "00000000000000AB", pid.ITunesPersistentID, "the iTunes id stays on its row")
	sh, err := f.s.GetBookByID(f.ids["knightfall"])
	require.NoError(t, err)
	require.True(t, sh.IsPrimaryVersion != nil && *sh.IsPrimaryVersion, "primacy handed to the real book")

	// One new book over Zero Year, credited to the shelf's author, at the Zero Year
	// folder: a rescan of that folder finds this book at its path.
	created, err := f.s.GetBookByFilePath(swordDir)
	require.NoError(t, err)
	require.NotNil(t, created, "the created book owns its folder path")
	require.Equal(t, "Zero Year", created.Title)
	require.False(t, created.IsSoftDeleted())
	require.NotNil(t, created.AuthorID)
	crows, err := f.s.GetBookFiles(created.ID)
	require.NoError(t, err)
	require.Len(t, crows, 2)
	require.Equal(t, sw1, crows[0].FilePath)
	for _, r := range crows {
		require.Empty(t, r.ITunesPersistentID, "a created row never carries an iTunes id")
		_, err := os.Stat(r.FilePath)
		require.NoError(t, err, "nothing moved on disk")
	}
	require.Equal(t, rowsBefore+2, fbRowCount(t, f.s), "only the new book's rows were added")

	// The hand-off happened before the soft-delete.
	changes, err := f.s.GetOperationChanges("op-apply")
	require.NoError(t, err)
	at := map[string]int{}
	for i, c := range changes {
		if c.BookID == fb {
			if _, seen := at[c.ChangeType]; !seen {
				at[c.ChangeType] = i
			}
		}
	}
	require.Contains(t, at, undo.ChangeTypeBookPrimaryHandoff)
	require.Less(t, at[undo.ChangeTypeBookPrimaryDemote], at[undo.ChangeTypeBookPrimaryHandoff])
	require.Less(t, at[undo.ChangeTypeBookPrimaryHandoff], at[undo.ChangeTypeBookSoftDelete])

	// Re-plan: nothing left to flag.
	again := f.fbPlan(t, fbFixerID, "op-plan-2")
	require.Empty(t, again.Rows)
	// The fragment fixer no longer treats the retired folder-books as parents.
	after := f.fbPlan(t, fragFixerID, "op-frag-after")
	require.Nil(t, fbFindRow(after, fb))
	require.Nil(t, fbFindRow(after, fb2))

	// The preflight agrees with the revert: every journaled row is restorable
	// except the record-only book_file_create rows.
	pre, err := preflightUndoConflicts(f.s, "op-apply")
	require.NoError(t, err)
	require.Equal(t, map[string]int{undo.ChangeTypeBookFileCreate: 2}, pre.NotRestorableTypes)
	require.Equal(t, pre.TotalChanges-pre.NotRestorable, pre.Safe, "%+v", pre)

	// Revert: folder-books live again, FB re-crowned, created book hidden,
	// no row deleted.
	_, err = audiobooks.NewRevertService(f.s).RevertOperation("op-apply")
	require.NoError(t, err)
	require.True(t, f.live(t, "fb"))
	require.True(t, f.live(t, "fb2"))
	b, err := f.s.GetBookByID(fb)
	require.NoError(t, err)
	require.Equal(t, f.path(filepath.Join(fbITunes, "Alfred Pennyworth")), b.FilePath)
	require.True(t, b.IsPrimaryVersion == nil || *b.IsPrimaryVersion, "FB is primary again")
	sh, err = f.s.GetBookByID(f.ids["knightfall"])
	require.NoError(t, err)
	require.False(t, sh.IsPrimaryVersion == nil || *sh.IsPrimaryVersion)
	created, err = f.s.GetBookByID(created.ID)
	require.NoError(t, err)
	require.True(t, created.IsSoftDeleted(), "the created book is hidden by the revert")
	require.Equal(t, rowsBefore+2, fbRowCount(t, f.s), "the revert deletes no row")
	byPath, err := f.s.GetBookFileByPath(sw1)
	require.NoError(t, err)
	require.NotNil(t, byPath)
	require.Contains(t, []string{fb, fb2}, byPath.BookID, "the path index names a live book's row again")
}

// TestFolderBooksFixer_RevertRefusesAMovedCreatedBook: once a created book's
// row names another path than the one journaled, or the book joins a version
// group, the preflight and the revert refuse to hide it.
func TestFolderBooksFixer_RevertRefusesAMovedCreatedBook(t *testing.T) {
	for _, how := range []string{"moved", "linked", "retitled"} {
		t.Run(how, func(t *testing.T) {
			f := newGlobalRootFragFixture(t)
			f.seedAlfredShelf(t, fbITunes, "endgame")
			row := f.fbSingleRow(t, "op-plan")
			out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
			require.Equal(t, 1, out.Applied, "%+v", out.Rows)
			created, err := f.s.GetBookByFilePath(f.path(filepath.Join(fbITunes, "Alfred Pennyworth", "Zero Year")))
			require.NoError(t, err)
			require.NotNil(t, created)
			if how == "moved" {
				rows, err := f.s.GetBookFiles(created.ID)
				require.NoError(t, err)
				r := rows[0]
				r.FilePath = f.path("Alfred Pennyworth/Zero Year/01.mp3")
				require.NoError(t, f.s.UpdateBookFile(r.ID, &r))
			} else if how == "linked" {
				f.setVG(t, created.ID, "vg-other", true)
			} else {
				_, err := f.s.ModifyBook(created.ID, func(b *database.Book) error { b.Title = "Zero Year (edited)"; return nil })
				require.NoError(t, err)
			}
			var c *database.OperationChange
			changes, err := f.s.GetOperationChanges("op-apply")
			require.NoError(t, err)
			for _, oc := range changes {
				if oc.ChangeType == undo.ChangeTypeRepairBookCreate {
					c = oc
				}
			}
			require.NotNil(t, c)
			require.Equal(t, undo.ReasonChangedSince, undo.RefusalReason(undo.CheckRepairBookCreate(f.s, c)))
			_, _ = audiobooks.NewRevertService(f.s).RevertOperation("op-apply")
			got, err := f.s.GetBookByID(created.ID)
			require.NoError(t, err)
			require.False(t, got.IsSoftDeleted(), "a changed created book is not hidden")
		})
	}
}

// TestFolderBooksFixer_SkipKinds: the shapes that list a row without applying it.
func TestFolderBooksFixer_SkipKinds(t *testing.T) {
	t.Run("split work", func(t *testing.T) {
		// G holds Zero Year/02, Zero Year/01 is orphaned: a new book would be a
		// second, partial Zero Year.
		f := newGlobalRootFragFixture(t)
		f.seedAlfredShelf(t, fbITunes, "zero year")
		row := f.fbSingleRow(t, "op-plan")
		require.Equal(t, fbSkipSplitWork, row.Skipped, row.SkipReason)
	})
	t.Run("duplicate title", func(t *testing.T) {
		f := newGlobalRootFragFixture(t)
		f.seedAlfredShelf(t, fbITunes, "endgame")
		a, err := f.s.GetAuthorByName("Alfred Pennyworth")
		require.NoError(t, err)
		id := f.fbBook(t, "other", "Zero Year", f.path("Elsewhere/Zero Year.m4b"), 3600)
		_, err = f.s.ModifyBook(id, func(b *database.Book) error { b.AuthorID = &a.ID; return nil })
		require.NoError(t, err)
		row := f.fbSingleRow(t, "op-plan")
		require.Equal(t, fbSkipDupTitle, row.Skipped, row.SkipReason)
	})
	t.Run("new book outside iTunes", func(t *testing.T) {
		f := newGlobalRootFragFixture(t)
		f.seedAlfredShelf(t, "", "endgame")
		row := f.fbSingleRow(t, "op-plan")
		require.Equal(t, fbSkipNeedsNewBook, row.Skipped, row.SkipReason)
	})
	t.Run("no heir", func(t *testing.T) {
		// Knightfall cannot be crowned (not organized): FB is held, not retired
		// into a headless group.
		f := newGlobalRootFragFixture(t)
		f.seedAlfredShelf(t, fbITunes, "endgame")
		imported := "imported"
		_, err := f.s.ModifyBook(f.ids["knightfall"], func(b *database.Book) error { b.LibraryState = &imported; return nil })
		require.NoError(t, err)
		row := f.fbSingleRow(t, "op-plan")
		require.Equal(t, fbSkipNoHeir, row.Skipped, row.SkipReason)
	})
}

// TestFolderBooksFixer_GroupOfOnlyFolderBooksNeedsNoHeir: a version group
// whose only members are the row's own folder-books has nobody to hand to,
// and nobody who needs it: the row applies.
func TestFolderBooksFixer_GroupOfOnlyFolderBooksNeedsNoHeir(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	f.seedAlfredShelf(t, fbITunes, "endgame")
	f.setVG(t, f.ids["knightfall"], "vg-knightfall", true)
	row := f.fbSingleRow(t, "op-plan")
	require.True(t, row.Applicable(), "%s %s", row.Skipped, row.SkipReason)
	out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	require.False(t, f.live(t, "fb"))
}

// TestFolderBooksFixer_MissingOrphansBuildNothing: a file only the
// folder-books hold, and that is gone from disk, gets no book; the row still
// retires them. The rows still say present: the disk decides, not the flag.
func TestFolderBooksFixer_MissingOrphansBuildNothing(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	all := f.seedAlfredShelf(t, fbITunes, "endgame")
	for _, i := range []int{7, 8} {
		require.NoError(t, os.Remove(all[i]))
	}
	row := f.fbSingleRow(t, "op-plan")
	require.True(t, row.Applicable(), "%s %s", row.Skipped, row.SkipReason)
	require.Equal(t, "0", row.Proposed["new_books"])
	require.Equal(t, "2", row.Proposed["missing_orphans"])
	rowsBefore := fbRowCount(t, f.s)
	out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	require.False(t, f.live(t, "fb"))
	require.Equal(t, rowsBefore, fbRowCount(t, f.s))
}

// TestFolderBooksFixer_Negatives: books that must not be flagged, and the
// tiers that are listed but never applied.
func TestFolderBooksFixer_Negatives(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	// One work titled with its author's name, directly in the author folder.
	var one []string
	for i := 1; i <= 6; i++ {
		one = append(one, f.file(t, fmt.Sprintf("Dick Grayson/Dick Grayson - 0%d.mp3", i), 10))
	}
	f.fbBook(t, "single", "Dick Grayson", f.path("Dick Grayson"), 6000, one...)

	// One real book whose files organize scattered, with fragment books
	// holding subsets (P>=2 alone would flag it).
	var wind []string
	for d := 1; d <= 3; d++ {
		var part []string
		for i := 1; i <= 2; i++ {
			part = append(part, f.file(t, fmt.Sprintf("BS/Wind and Truth - %d/0%d.mp3", d, i), 10))
		}
		f.fbBook(t, fmt.Sprintf("frag%d", d), fmt.Sprintf("Wind and Truth - %d", d), filepath0(part), 1800, part...)
		wind = append(wind, part...)
	}
	f.fbBook(t, "wind", "Wind and Truth", f.path("BS/Wind and Truth - 1"), 1800, wind...)

	// Deep: 100h in a series folder, listed only.
	var deep []string
	for _, d := range []string{"a", "b"} {
		for i := 1; i <= 3; i++ {
			deep = append(deep, f.file(t, fmt.Sprintf("Auth/Series/%s/0%d.mp3", d, i), 10))
		}
	}
	f.fbBook(t, "deep", "Omnibus", f.path("Auth/Series"), 60000, deep...)

	// Fragmentary: an author folder of one-minute works.
	_, err := f.s.CreateAuthor("Narrator X")
	require.NoError(t, err)
	var tracks []string
	for _, n := range []string{"Alpha", "Bravo", "Charlie", "Delta", "Echo", "Foxtrot"} {
		tracks = append(tracks, f.file(t, "Narrator X/"+n+"/01.mp3", 10))
	}
	f.fbBook(t, "flat", "Narrator X", f.path("Narrator X"), 60, tracks...)

	res := f.fbPlan(t, fbFixerID, "op-plan")
	require.Nil(t, fbFindRow(res, f.ids["single"]), "a single work titled with its author is not a folder-book")
	require.Nil(t, fbFindRow(res, f.ids["wind"]), "a scattered single book is not a folder-book")
	d := fbFindRow(res, f.ids["deep"])
	require.NotNil(t, d)
	require.Equal(t, fbTierDeep, d.Class)
	require.Equal(t, fbSkipDeep, d.Skipped)
	fl := fbFindRow(res, f.ids["flat"])
	require.NotNil(t, fl)
	require.Equal(t, fbTierShelf, fl.Class)
	require.Equal(t, fbSkipFragmentary, fl.Skipped)
}

// fbUnitLib is a one-book library for detection unit tests.
func fbUnitLib(shelves, authors []string, title string, paths []string, dur int) *fbLib {
	lib := newFBLib()
	lib.shelves = shelves
	for i, a := range authors {
		lib.authors[i+1] = a
		lib.authorNorm[fbNorm(a)] = true
	}
	var rows []database.BookFileCore
	for i, p := range paths {
		rows = append(rows, database.BookFileCore{ID: fmt.Sprint(i), BookID: "b", FilePath: p, Duration: database.Secs(dur)})
	}
	lib.add(database.BookCore{ID: "b", Title: title}, rows)
	lib.finish()
	return lib
}

// TestFolderBooksFixer_DetectionFalsePositives are the 2026-10-01 review's
// cases: real books (one folder, discs, chapter-named files, a box set, a
// long book) must never reach an applicable tier.
func TestFolderBooksFixer_DetectionFalsePositives(t *testing.T) {
	authors := []string{"Lucius Fox", "Barbara Gordon", "Selina Kyle"}
	cases := []struct {
		name, title string
		shelves     []string
		paths       []string
		dur         int
	}{
		{"import flat chapter-titled", "The Long Halloween", []string{"/imp"}, []string{
			"/imp/The Long Halloween/01 - A Dark Knight Rises.mp3", "/imp/The Long Halloween/02 - Crime Alley Nights.mp3",
			"/imp/The Long Halloween/03 - A Short Respite.mp3", "/imp/The Long Halloween/04 - Over Gotham and Under Gotham.mp3",
			"/imp/The Long Halloween/05 - Riddles in the Dark Knight.mp3"}, 2400},
		{"import multi-disc Disc N of M", "Knightfall", []string{"/imp"}, []string{
			"/imp/Knightfall/Disc 1 of 3/01.mp3", "/imp/Knightfall/Disc 1 of 3/02.mp3", "/imp/Knightfall/Disc 2 of 3/01.mp3",
			"/imp/Knightfall/Disc 2 of 3/02.mp3", "/imp/Knightfall/Disc 3 of 3/01.mp3"}, 3600},
		{"import multi-disc numeric", "Knightfall", []string{"/imp"}, []string{
			"/imp/Knightfall/1/01.mp3", "/imp/Knightfall/1/02.mp3", "/imp/Knightfall/2/01.mp3", "/imp/Knightfall/2/02.mp3", "/imp/Knightfall/3/01.mp3"}, 3600},
		{"import multi-disc Title CD1", "Knightfall", []string{"/imp"}, []string{
			"/imp/Knightfall/Knightfall CD1/01.mp3", "/imp/Knightfall/Knightfall CD1/02.mp3", "/imp/Knightfall/Knightfall CD2/01.mp3",
			"/imp/Knightfall/Knightfall CD2/02.mp3", "/imp/Knightfall/Knightfall CD3/01.mp3"}, 3600},
		{"multi-disc in an author folder", "Knightfall", []string{"/lib"}, []string{
			"/lib/Selina Kyle/Knightfall/CD1/01.mp3", "/lib/Selina Kyle/Knightfall/CD1/02.mp3", "/lib/Selina Kyle/Knightfall/CD2/01.mp3",
			"/lib/Selina Kyle/Knightfall/CD2/02.mp3", "/lib/Selina Kyle/Knightfall/CD3/01.mp3"}, 3600},
		{"root flat no-author layout", "Year One", []string{"/lib"}, []string{
			"/lib/Year One/Chapter 1 - Gordon.mp3", "/lib/Year One/Chapter 2 - Arkham.mp3",
			"/lib/Year One/Ch3 Crime Alley.mp3", "/lib/Year One/Ch4 Penguin.mp3",
			"/lib/Year One/Ch5 Blackgate.mp3"}, 2400},
		{"box set import", "Batman Eternal Box Set", []string{"/imp"}, []string{
			"/imp/Batman Eternal Box Set/Dark Victory/01.mp3", "/imp/Batman Eternal Box Set/Dark Victory/02.mp3",
			"/imp/Batman Eternal Box Set/Heart of Hush/01.mp3", "/imp/Batman Eternal Box Set/Heart of Hush/02.mp3",
			"/imp/Batman Eternal Box Set/Haunted Knight/01.mp3"}, 7200},
		{"long single book >80h in its own folder", "Court of Owls Companion", []string{"/lib"}, []string{
			"/lib/Lucius Fox/Court of Owls Companion/01.mp3", "/lib/Lucius Fox/Court of Owls Companion/02.mp3",
			"/lib/Lucius Fox/Court of Owls Companion/03.mp3", "/lib/Lucius Fox/Court of Owls Companion/04.mp3",
			"/lib/Lucius Fox/Court of Owls Companion/05.mp3"}, 60000},
		{"long single book flat in an author folder", "Gotham Central", []string{"/lib"}, []string{
			"/lib/Barbara Gordon/Gotham 01.mp3", "/lib/Barbara Gordon/Gotham 02.mp3", "/lib/Barbara Gordon/Gotham 03.mp3",
			"/lib/Barbara Gordon/Gotham 04.mp3", "/lib/Barbara Gordon/Gotham 05.mp3"}, 60000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev := fbUnitLib(c.shelves, authors, c.title, c.paths, c.dur).evaluate("b")
			require.False(t, fbApplicableTier(ev.Tier), "tier %q root %s evidence %v", ev.Tier, ev.Root, ev.Evidence)
		})
	}
}

// TestFolderBooksFixer_DetectionPositives: an author folder holding several
// works is a shelf; the same layout under a folder that names no author is
// not (it could be a box set).
func TestFolderBooksFixer_DetectionPositives(t *testing.T) {
	paths := func(dir string) []string {
		return []string{dir + "/Dark Victory/01.mp3", dir + "/Dark Victory/02.mp3",
			dir + "/Heart of Hush/01.mp3", dir + "/Heart of Hush/02.mp3", dir + "/Haunted Knight/01.mp3"}
	}
	ev := fbUnitLib([]string{"/lib"}, []string{"Jason P. Todd"}, "Jason P. Todd", paths("/lib/Jason P. Todd"), 7200).evaluate("b")
	require.Equal(t, fbTierShelf, ev.Tier, "%v", ev.Evidence)
	ev = fbUnitLib([]string{"/lib"}, nil, "Jason P. Todd", paths("/lib/Jason P. Todd"), 7200).evaluate("b")
	require.False(t, fbApplicableTier(ev.Tier), "a folder naming no known author is not an author shelf")
	ev = fbUnitLib([]string{"/lib"}, nil, "Audiobooks", paths("/lib"), 7200).evaluate("b")
	require.Equal(t, fbTierShelf, ev.Tier, "the library root itself")
}

// TestFolderBooksFixer_FlatWholeBooks: an author folder of whole books stored
// flat, one file each, under distinct names (the 2026-11-02 author-folder row:
// 34 files, ~485 h) is a shelf. Distinct short names stay chapters.
func TestFolderBooksFixer_FlatWholeBooks(t *testing.T) {
	dir := "/media/iTunes Media/Audiobooks/Bruce Wayne"
	works := []string{dir + "/Year One.m4b", dir + "/The Long Halloween.m4b", dir + "/Hush.m4b",
		dir + "/The Killing Joke.m4b", dir + "/Dark Victory.m4b"}
	authors := []string{"Bruce Wayne"}

	ev := fbUnitLib([]string{"/lib"}, authors, "Bruce Wayne", works, 11*3600).evaluate("b")
	require.Equal(t, fbTierShelf, ev.Tier, "flat whole books: %v", ev.Evidence)

	ev = fbUnitLib([]string{"/lib"}, authors, "Bruce Wayne", works, 40*60).evaluate("b")
	require.False(t, fbApplicableTier(ev.Tier), "40-minute files under distinct names are chapters: %v", ev.Evidence)

	parts := []string{dir + "/The Long Halloween Part 1.m4b", dir + "/The Long Halloween Part 2.m4b",
		dir + "/The Long Halloween Part 3.m4b", dir + "/The Long Halloween Part 4.m4b", dir + "/The Long Halloween Part 5.m4b"}
	ev = fbUnitLib([]string{"/lib"}, authors, "Bruce Wayne", parts, 11*3600).evaluate("b")
	require.False(t, fbApplicableTier(ev.Tier), "one long work in parts is one book: %v", ev.Evidence)
	for _, marker := range []string{"Part %s", "Volume %s"} {
		var words []string
		for _, w := range []string{"One", "Two", "Three", "Four", "Five"} {
			words = append(words, dir+"/The Long Halloween "+fmt.Sprintf(marker, w)+".m4b")
		}
		ev = fbUnitLib([]string{"/lib"}, authors, "Bruce Wayne", words, 11*3600).evaluate("b")
		require.False(t, fbApplicableTier(ev.Tier), "%s: word-numbered parts are one book: %v", marker, ev.Evidence)
	}
	var roman []string
	for _, w := range []string{"I", "II", "III", "IV", "V"} {
		roman = append(roman, dir+"/Knightfall "+w+".m4b")
	}
	ev = fbUnitLib([]string{"/lib"}, authors, "Bruce Wayne", roman, 11*3600).evaluate("b")
	require.False(t, fbApplicableTier(ev.Tier), "roman-numbered parts are one book: %v", ev.Evidence)

	// Long files are a minority: most files are chapter-sized, so the long
	// ones are not evidence of separate works.
	mixed := append([]string{}, works[:3]...)
	for i := 1; i <= 5; i++ {
		mixed = append(mixed, fmt.Sprintf("%s/Chapter %d - Gotham.m4b", dir, i))
	}
	lib := newFBLib()
	lib.shelves = []string{"/lib"}
	lib.authors[1] = "Bruce Wayne"
	lib.authorNorm[fbNorm("Bruce Wayne")] = true
	var rows []database.BookFileCore
	for i, p := range mixed {
		d := 40 * 60
		if i < 3 {
			d = 4 * 3600
		}
		rows = append(rows, database.BookFileCore{ID: fmt.Sprint(i), BookID: "b", FilePath: p, Duration: database.Secs(d)})
	}
	lib.add(database.BookCore{ID: "b", Title: "The Dark Knight"}, rows)
	lib.finish()
	ev = lib.evaluate("b")
	require.False(t, fbApplicableTier(ev.Tier), "three long files among chapters: %v", ev.Evidence)
}

// fbMixedLib is a folder-book whose files sit mostly under one shelf with the
// rest under another; held marks which minority files a proper book holds.
func fbMixedLib(major, minor []string, held map[string]bool) *fbLib {
	lib := newFBLib()
	lib.shelves = []string{"/lib"}
	lib.authors[1] = "Bruce Wayne"
	lib.authorNorm[fbNorm("Bruce Wayne")] = true
	var rows []database.BookFileCore
	for i, p := range append(append([]string{}, major...), minor...) {
		rows = append(rows, database.BookFileCore{ID: fmt.Sprint(i), BookID: "b", FilePath: p, Duration: database.Secs(11 * 3600)})
	}
	lib.add(database.BookCore{ID: "b", Title: "Bruce Wayne"}, rows)
	n := 0
	for _, p := range minor {
		if held[p] {
			n++
			id := fmt.Sprint("proper", n)
			lib.add(database.BookCore{ID: id, Title: filepath.Base(p)},
				[]database.BookFileCore{{ID: id + "-f", BookID: id, FilePath: p, Duration: database.Secs(11 * 3600)}})
		}
	}
	lib.finish()
	return lib
}

// TestFolderBooksFixer_MixedShelves: a folder-book with a few files on a
// second shelf is judged on its majority shelf when every other file has a
// proper book; otherwise it is listed (skipped_mixed_shelf), never silent.
func TestFolderBooksFixer_MixedShelves(t *testing.T) {
	dir := "/media/iTunes Media/Audiobooks/Bruce Wayne"
	var major []string
	for _, w := range []string{"Year One", "The Long Halloween", "Hush", "The Killing Joke", "Dark Victory",
		"Knightfall", "No Mans Land", "Batman RIP", "Court of Owls"} {
		major = append(major, dir+"/"+w+".m4b")
	}
	minor := []string{"/lib/Bruce Wayne/Arkham Asylum/Arkham Asylum.m4a"}

	ev := fbMixedLib(major, minor, map[string]bool{minor[0]: true}).evaluate("b")
	require.Equal(t, fbTierShelf, ev.Tier, "held minority: %v", ev.Evidence)
	require.Equal(t, dir, ev.Root, "root comes from the majority shelf")
	require.Equal(t, 10, ev.N)

	ev = fbMixedLib(major, minor, nil).evaluate("b")
	require.Equal(t, fbTierMixedShelf, ev.Tier, "orphan minority: %v", ev.Evidence)
	require.False(t, fbApplicableTier(ev.Tier))

	// Two even halves: no majority shelf, so it is listed, not applied.
	half := []string{"/lib/Bruce Wayne/A/A.m4a", "/lib/Bruce Wayne/B/B.m4a", "/lib/Bruce Wayne/C/C.m4a",
		"/lib/Bruce Wayne/D/D.m4a", "/lib/Bruce Wayne/E/E.m4a"}
	held := map[string]bool{}
	for _, p := range half {
		held[p] = true
	}
	ev = fbMixedLib(major[:5], half, held).evaluate("b")
	require.Equal(t, fbTierMixedShelf, ev.Tier, "no 80%% majority: %v", ev.Evidence)

	// A mixed-shelf book that is not a folder-book on its majority stays
	// unflagged: a real book with a copy on each shelf is not listed.
	ev = fbMixedLib([]string{dir + "/Hush/01.mp3", dir + "/Hush/02.mp3", dir + "/Hush/03.mp3", dir + "/Hush/04.mp3"},
		[]string{"/lib/Bruce Wayne/Hush/Hush.m4b"}, nil).evaluate("b")
	require.Equal(t, "", ev.Tier, "%v", ev.Evidence)
}

func filepath0(paths []string) string { return paths[0] }

func TestFBStemAndGroupKey(t *testing.T) {
	cases := map[string]string{
		"/r/A/01 Awakened Essence - 01.mp3":  "Awakened Essence",
		"/r/A/Awakened Essence - 00.mp3":     "Awakened Essence",
		"/r/A/Book Title (3 of 12).mp3":      "Book Title",
		"/r/A/Book Title - Part 2.m4b":       "Book Title",
		"/r/A/The Claw - Chapter 07 - x.mp3": "The Claw",
		"/r/A/Night Falls - A Wayne.m4b":     "Night Falls - A Wayne",
	}
	for p, want := range cases {
		require.Equal(t, want, fbStem(p), p)
	}
	k1, _, _ := fbGroupKey("/r/A/Book/CD1/01.mp3", "/r/A")
	k2, _, _ := fbGroupKey("/r/A/Book/CD2/01.mp3", "/r/A")
	require.Equal(t, k1, k2, "disc folders group with their parent")
	for _, disc := range []string{"Disc 1 of 3", "1", "Book CD2", "Book (Disc 2)"} {
		k, _, d := fbGroupKey("/r/A/Book/"+disc+"/01.mp3", "/r/A")
		require.Equal(t, k1, k, disc)
		require.Equal(t, "/r/A/Book", d, disc)
	}
	k3, l3, _ := fbGroupKey("/r/A/Title - 01.mp3", "/r/A")
	k4, _, _ := fbGroupKey("/r/A/Title - 02.mp3", "/r/A")
	require.Equal(t, k3, k4)
	require.Equal(t, "Title", l3)
}

// TestFolderBooksFixer_ITunesOptOutIsThisFixerOnly: the framework guard skips
// these iTunes books for any other fixer, and still skips Doctor Who / Big
// Finish / Torchwood for this one.
func TestFolderBooksFixer_ITunesOptOutIsThisFixerOnly(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	f.seedAlfredShelf(t, fbITunes, "endgame")
	ids := []string{f.ids["fb"], f.ids["fb2"]}
	kind, _, err := repairs.GuardBooks(f.s, nil, nil, repairs.NewPathResolver(), ids)
	require.NoError(t, err)
	require.Equal(t, repairs.SkipITunes, kind, "without the opt-out the iTunes guard holds the row")
	kind, _, err = repairs.GuardBooksFor(newFolderBooksFixer(f.p), f.s, nil, nil, repairs.NewPathResolver(), ids)
	require.NoError(t, err)
	require.Empty(t, kind, "the folder-books fixer is cleared for iTunes database rows")

	dw, err := f.s.CreateSeries("Doctor Who", nil)
	require.NoError(t, err)
	_, err = f.s.ModifyBook(f.ids["fb"], func(b *database.Book) error { b.SeriesID = &dw.ID; return nil })
	require.NoError(t, err)
	row := f.fbSingleRow(t, "op-plan")
	require.Equal(t, repairs.SkipOwnerManual, row.Skipped, row.SkipReason)
}

// TestFolderBooksFixer_ChapterBooksAreNotProperBooks: a real book in its
// author's folder whose chapters an old scan imported one book each (prod's
// "Metro 2033": eleven one-hour chapter books) is not a shelf of works.
func TestFolderBooksFixer_ChapterBooksAreNotProperBooks(t *testing.T) {
	dir := "/lib/Dmitry Glukhovsky/"
	var paths []string
	for _, ch := range []string{"Intro", "Chapter One - The End", "Chapter Two - The Hunter", "Chapter Three - If",
		"Chapter Four - The V", "Chapter Five - Ka"} {
		paths = append(paths, dir+ch+".mp3")
	}
	lib := fbUnitLib([]string{"/lib"}, []string{"Dmitry Glukhovsky"}, "Metro 2033", paths, 3700)
	for i, p := range paths[1:4] {
		id := fmt.Sprintf("ch%d", i)
		d := 3700
		lib.add(database.BookCore{ID: id, Title: filepath.Base(p), Duration: &d},
			[]database.BookFileCore{{ID: id + "-0", BookID: id, FilePath: p, Duration: database.Secs(d)}})
	}
	lib.finish()
	ev := lib.evaluate("b")
	require.Equal(t, 0, ev.Proper, "a one-hour single-file chapter book is not a proper book")
	require.False(t, fbApplicableTier(ev.Tier), "tier %q evidence %v", ev.Tier, ev.Evidence)
}

// TestFolderBooksFixer_DiscFoldersUnderTheRoot: disc folders directly in an
// author folder are one work, not a shelf of "01"/"02" stems; "Vol N"
// folders there stay separate works; a number-titled group is unclear.
func TestFolderBooksFixer_DiscFoldersUnderTheRoot(t *testing.T) {
	root := "/lib/Selina Kyle"
	for _, disc := range []string{"Knightfall CD1", "Knightfall (Disc 1)", "Knightfall [CD 1]", "Knightfall, Disc 1"} {
		k, label, dir := fbGroupKey(root+"/"+disc+"/01.mp3", root)
		require.Equal(t, "Knightfall", label, disc)
		require.Empty(t, dir, disc)
		k2, _, _ := fbGroupKey(root+"/"+strings.ReplaceAll(disc, "1", "2")+"/01.mp3", root)
		require.Equal(t, k, k2, "sibling discs are one work: %s", disc)
	}
	kv2, _, _ := fbGroupKey(root+"/Owls Vol 2/01.mp3", root)
	kv3, _, _ := fbGroupKey(root+"/Owls Vol 3/01.mp3", root)
	require.NotEqual(t, kv2, kv3, "volumes are separate works")
	k1984, l1984, _ := fbGroupKey(root+"/1984/01.mp3", root)
	require.Equal(t, "1984", l1984)
	require.True(t, strings.HasPrefix(k1984, "dir:"), "a year-titled folder is a work")

	var paths []string
	for _, d := range []string{"Knightfall CD1", "Knightfall CD2", "Knightfall CD3"} {
		paths = append(paths, root+"/"+d+"/01.mp3", root+"/"+d+"/02.mp3")
	}
	ev := fbUnitLib([]string{"/lib"}, []string{"Selina Kyle"}, "Selina Kyle", paths, 3600).evaluate("b")
	require.False(t, fbApplicableTier(ev.Tier), "one multi-disc book: tier %q evidence %v", ev.Tier, ev.Evidence)
	for _, title := range []string{"01", "", "CD2", "Prologue"} {
		require.True(t, fbUnclearTitle(title), title)
	}
	require.False(t, fbUnclearTitle("Knightfall"))
}

// TestFolderBooksFixer_ResumeAfterCrash: an apply cut off after CreateBook,
// or after k of a group's rows, resumes in the same operation into the same
// book: no second book, no stuck row.
func TestFolderBooksFixer_ResumeAfterCrash(t *testing.T) {
	for _, stop := range []struct {
		stage string
		n     int
	}{{"book", 0}, {"row", 1}} {
		t.Run(fmt.Sprintf("%s-%d", stop.stage, stop.n), func(t *testing.T) {
			f := newGlobalRootFragFixture(t)
			f.seedAlfredShelf(t, fbITunes, "endgame")
			sw1 := f.path(filepath.Join(fbITunes, "Alfred Pennyworth", "Zero Year", "01.mp3"))
			row := f.fbSingleRow(t, "op-plan")
			fbCrashHook = func(stage string, n int) error {
				if stage == stop.stage && n == stop.n {
					return fmt.Errorf("injected stop at %s %d", stage, n)
				}
				return nil
			}
			t.Cleanup(func() { fbCrashHook = nil })
			out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
			require.Equal(t, 0, out.Applied, "%+v", out.Rows)
			require.True(t, f.live(t, "fb"), "the cut-off run never reached the retire")
			byPath, err := f.s.GetBookFileByPath(sw1)
			require.NoError(t, err)
			require.NotNil(t, byPath)
			require.Contains(t, []string{f.ids["fb"], f.ids["fb2"]}, byPath.BookID,
				"while the created book is hidden the path index names a live row")
			fbCrashHook = nil

			out = f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
			require.Equal(t, 1, out.Applied, "%+v", out.Rows)
			require.False(t, f.live(t, "fb"))
			owners, err := f.s.BookFilesAtPath(sw1)
			require.NoError(t, err)
			others := map[string]bool{}
			for _, o := range owners {
				if o.BookID != f.ids["fb"] && o.BookID != f.ids["fb2"] {
					others[o.BookID] = true
				}
			}
			require.Len(t, others, 1, "one created book holds Zero Year/01")
			for id := range others {
				b, err := f.s.GetBookByID(id)
				require.NoError(t, err)
				require.False(t, b.IsSoftDeleted(), "the resumed apply un-hid it")
				rows, err := f.s.GetBookFiles(id)
				require.NoError(t, err)
				require.Len(t, rows, 2, "no row created twice")
			}
		})
	}
}

// fbSeedMinor adds one file on a second shelf (the library root, outside
// iTunes) to both Pennyworth folder-books; heldBy, when set, is a proper book
// holding it.
func (f *fragFixture) fbSeedMinor(t *testing.T, heldBy bool) string {
	t.Helper()
	p := f.file(t, "library/Alfred Pennyworth/Arkham Asylum/01.mp3", 10)
	for _, role := range []string{"fb", "fb2"} {
		f.row(t, role+"-minor", f.ids[role], p, "", 190, 1200, 10)
	}
	if heldBy {
		f.fbBook(t, "arkham", "Arkham Asylum", f.path("library/Alfred Pennyworth/Arkham Asylum"), 3600, p)
	}
	return p
}

// TestFolderBooksFixer_MixedShelfRowPlansAndResumes: a folder-book with one
// file on a second shelf that a proper book holds plans on its majority
// shelf, and a cut-off apply resumes into the same book: Replan groups with
// the same root as Plan (2026-11-03 review blocker). Without a holder the row
// is skipped_mixed_shelf.
func TestFolderBooksFixer_MixedShelfRowPlansAndResumes(t *testing.T) {
	t.Run("orphan minor is listed", func(t *testing.T) {
		f := newGlobalRootFragFixture(t)
		f.seedAlfredShelf(t, fbITunes, "endgame")
		f.fbSeedMinor(t, false)
		row := f.fbSingleRow(t, "op-plan")
		require.Equal(t, fbSkipMixedShelf, row.Skipped, "%s", row.SkipReason)
	})
	// The stop lands in the group of a file directly in the author folder:
	// only a flat file's key depends on the root (a stem under the majority
	// root, the folder itself under the whole set's).
	for _, stop := range []struct {
		stage string
		n     int
	}{{"book", 0}, {"row", 1}} {
		t.Run(fmt.Sprintf("resume-%s-%d", stop.stage, stop.n), func(t *testing.T) {
			f := newGlobalRootFragFixture(t)
			f.seedAlfredShelf(t, fbITunes, "endgame")
			f.fbSeedMinor(t, true)
			flat := f.file(t, filepath.Join(fbITunes, "Alfred Pennyworth", "Year One.mp3"), 10)
			for _, role := range []string{"fb", "fb2"} {
				f.row(t, role+"-flat", f.ids[role], flat, "", 191, 3600, 11)
			}
			row := f.fbSingleRow(t, "op-plan")
			require.Empty(t, row.Skipped, "%s", row.SkipReason)
			books := 0
			fbCrashHook = func(stage string, n int) error {
				if stage == "book" {
					books++
				}
				// Zero Year's group is first (dir: sorts before stem:); stop
				// in the second, the flat file's.
				if books == 2 && stage == stop.stage && n == stop.n {
					return fmt.Errorf("injected stop at %s %d", stage, n)
				}
				return nil
			}
			t.Cleanup(func() { fbCrashHook = nil })
			out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
			require.Equal(t, 0, out.Applied, "%+v", out.Rows)
			fbCrashHook = nil

			out = f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
			require.Equal(t, 1, out.Applied, "%+v", out.Rows)
			require.False(t, f.live(t, "fb"))
			owners, err := f.s.BookFilesAtPath(flat)
			require.NoError(t, err)
			others := map[string]bool{}
			for _, o := range owners {
				if o.BookID != f.ids["fb"] && o.BookID != f.ids["fb2"] {
					others[o.BookID] = true
				}
			}
			require.Len(t, others, 1, "one created book holds the flat file")
			for id := range others {
				b, err := f.s.GetBookByID(id)
				require.NoError(t, err)
				require.False(t, b.IsSoftDeleted(), "the resumed apply un-hid it")
			}
		})
	}
}

// TestFolderBooksFixer_PreviouslyResolvedFileIsNotRecreated: an orphan a
// soft-deleted book holds (a merge loser, a deleted book) was resolved once;
// the row skips rather than bring it back.
func TestFolderBooksFixer_PreviouslyResolvedFileIsNotRecreated(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	f.seedAlfredShelf(t, fbITunes, "endgame")
	sw1 := f.path(filepath.Join(fbITunes, "Alfred Pennyworth", "Zero Year", "01.mp3"))
	id := f.fbBook(t, "loser", "Zero Year (old)", sw1, 1200, sw1)
	yes := true
	now := time.Now()
	_, err := f.s.ModifyBook(id, func(b *database.Book) error {
		b.MarkedForDeletion, b.MarkedForDeletionAt = &yes, &now
		return nil
	})
	require.NoError(t, err)
	row := f.fbSingleRow(t, "op-plan")
	require.Equal(t, fbSkipResolved, row.Skipped, row.SkipReason)
}

// TestFolderBooksFixer_RootFolderOnlyRetires: a folder-book over the iTunes
// media root itself never creates books; it is skipped while it has orphans.
func TestFolderBooksFixer_RootFolderOnlyRetires(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	var paths []string
	for _, w := range []string{"Ann/Work One", "Bob/Work Two"} {
		for i := 1; i <= 3; i++ {
			paths = append(paths, f.file(t, filepath.Join(fbITunes, w, fmt.Sprintf("0%d.mp3", i)), 10))
		}
	}
	f.fbBook(t, "root", "iTunes Media", f.path(fbITunes), 3600, paths...)
	row := f.fbSingleRow(t, "op-plan")
	require.Equal(t, fbTierShelf, row.Class)
	require.Equal(t, fbSkipRootFolder, row.Skipped, row.SkipReason)
}

// TestFolderBooksFixer_DuplicateCreatedAfterPlan: a book with a group's
// title and author that appears between plan and apply stops the row under
// the merge lock.
func TestFolderBooksFixer_DuplicateCreatedAfterPlan(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	f.seedAlfredShelf(t, fbITunes, "endgame")
	row := f.fbSingleRow(t, "op-plan")
	require.True(t, row.Applicable(), "%s %s", row.Skipped, row.SkipReason)
	a, err := f.s.GetAuthorByName("Alfred Pennyworth")
	require.NoError(t, err)
	id := f.fbBook(t, "late", "Zero Year", f.path("Elsewhere/Zero Year.m4b"), 3600)
	_, err = f.s.ModifyBook(id, func(b *database.Book) error { b.AuthorID = &a.ID; return nil })
	require.NoError(t, err)
	require.NoError(t, f.s.SetBookAuthors(id, []database.BookAuthor{{BookID: id, AuthorID: a.ID, Role: "author"}}))
	out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
	require.Equal(t, 0, out.Applied, "%+v", out.Rows)
	require.True(t, f.live(t, "fb"), "nothing was written")
}

// TestFolderBooksFixer_SubsetRowNeverStrandsAPresentFile: folder-books A
// (fb, fb2 over Alfred Pennyworth) and B (over the whole iTunes media folder, a
// superset) share Zero Year; A's rows say Missing and B's are present. Missing is
// per row, so A must not read Zero Year as missing from its own copy: it builds
// Zero Year from B's present row, and B, whose only keeper of Zero Year (A) holds no
// present copy, waits instead of retiring first and stranding the file on
// soft-deleted books.
func TestFolderBooksFixer_SubsetRowNeverStrandsAPresentFile(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	all := f.seedAlfredShelf(t, fbITunes, "endgame")
	sw1 := f.path(filepath.Join(fbITunes, "Alfred Pennyworth", "Zero Year", "01.mp3"))
	for _, role := range []string{"fb", "fb2"} {
		for _, i := range []int{7, 8} {
			f.fbSetRow(t, role, i, func(r *database.BookFile) { r.Missing = true })
		}
	}
	var ann []string
	for i := 1; i <= 3; i++ {
		ann = append(ann, f.file(t, filepath.Join(fbITunes, "Ann", "Work One", fmt.Sprintf("0%d.mp3", i)), 10))
	}
	f.fbBook(t, "ann", "Work One", f.path(filepath.Join(fbITunes, "Ann", "Work One")), 3600, ann...)
	f.fbBook(t, "root", "iTunes Media", f.path(fbITunes), 1200, append(append([]string(nil), all...), ann...)...)

	res := f.fbPlan(t, fbFixerID, "op-plan")
	a, b := fbFindRow(res, f.ids["fb"]), fbFindRow(res, f.ids["root"])
	require.NotNil(t, a)
	require.NotNil(t, b)
	require.True(t, a.Applicable(), "%s %s", a.Skipped, a.SkipReason)
	require.Equal(t, "1", a.Proposed["new_books"], "Zero Year has a present copy on B: not missing")
	require.Equal(t, "0", a.Proposed["missing_orphans"])
	require.Equal(t, fbSkipOnlyPresentCopy, b.Skipped, b.SkipReason)

	out := f.fbApply(t, "op-plan", "op-apply", []string{a.RowID, b.RowID})
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	require.False(t, f.live(t, "fb"))
	require.True(t, f.live(t, "root"), "B waited")

	// Now Zero Year's keeper is the created book with a present row: B retires.
	again := f.fbPlan(t, fbFixerID, "op-plan-2")
	b = fbFindRow(again, f.ids["root"])
	require.NotNil(t, b)
	require.True(t, b.Applicable(), "%s %s", b.Skipped, b.SkipReason)
	out = f.fbApply(t, "op-plan-2", "op-apply-2", []string{b.RowID})
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	require.False(t, f.live(t, "root"))

	owners, err := f.s.BookFilesAtPath(sw1)
	require.NoError(t, err)
	livePresent := 0
	for _, o := range owners {
		bk, err := f.s.GetBookByID(o.BookID)
		require.NoError(t, err)
		if bk != nil && !bk.IsSoftDeleted() && !o.Missing {
			livePresent++
		}
	}
	require.Equal(t, 1, livePresent, "Zero Year/01 keeps exactly one live, present holder")
	byPath, err := f.s.GetBookFileByPath(sw1)
	require.NoError(t, err)
	require.NotNil(t, byPath)
	bk, err := f.s.GetBookByID(byPath.BookID)
	require.NoError(t, err)
	require.False(t, bk.IsSoftDeleted(), "the path index names the live holder")
}

// TestFBCreatedPath: a disc group directly under the root and a stem group
// never get the root as file_path (every such group of a row would share
// it); a folder group gets its folder, one disc folder its folder.
func TestFBCreatedPath(t *testing.T) {
	root := "/lib/Selina Kyle"
	group := func(rels ...string) fbGroup {
		var g fbGroup
		for i, r := range rels {
			k, lbl, dir := fbGroupKey(root+"/"+r, root)
			if i == 0 {
				g.Key, g.Title, g.Dir = k, lbl, dir
			}
			require.Equal(t, g.Key, k, "one work: %v", rels)
			g.Files = append(g.Files, fbNewFile{Path: root + "/" + r})
		}
		return g
	}
	cases := []struct {
		name string
		g    fbGroup
		want string
	}{
		{"discs under root", group("Knightfall CD1/01.mp3", "Knightfall CD2/01.mp3"), root + "/Knightfall CD1/01.mp3"},
		{"one disc under root", group("Knightfall CD1/01.mp3", "Knightfall CD1/02.mp3"), root + "/Knightfall CD1"},
		{"stem", group("Children of Knightfall - Part 1.mp3", "Children of Knightfall - Part 2.mp3"),
			root + "/Children of Knightfall - Part 1.mp3"},
		{"single-file stem", group("God Emperor of Knightfall.m4b"), root + "/God Emperor of Knightfall.m4b"},
		{"folder", group("Heretics/01.mp3", "Heretics/Disc 2/01.mp3"), root + "/Heretics"},
	}
	seen := map[string]string{}
	for _, c := range cases {
		got := fbCreatedPath(c.g, root)
		require.Equal(t, c.want, got, c.name)
		require.NotEqual(t, root, got, c.name)
		require.Empty(t, seen[got], "%s shares %s with %s", c.name, got, seen[got])
		seen[got] = c.name
	}
}

// TestFolderBooksFixer_DuplicateIsSymmetric: an authored group matches a
// live AUTHORLESS same-title book, and a live book with no rows sitting at
// the group's folder is that work's book, both at plan and under the merge
// lock at apply.
func TestFolderBooksFixer_DuplicateIsSymmetric(t *testing.T) {
	for _, kind := range []string{"authorless", "at-folder"} {
		for _, when := range []string{"before-plan", "after-plan"} {
			t.Run(kind+"/"+when, func(t *testing.T) {
				f := newGlobalRootFragFixture(t)
				f.seedAlfredShelf(t, fbITunes, "endgame")
				swordDir := f.path(filepath.Join(fbITunes, "Alfred Pennyworth", "Zero Year"))
				add := func() {
					if kind == "authorless" {
						f.fbBook(t, "late", "Zero Year", f.path("Elsewhere/Zero Year.m4b"), 3600)
					} else {
						f.fbBook(t, "late", "Some Other Title", swordDir, 3600)
					}
				}
				if when == "before-plan" {
					add()
				}
				row := f.fbSingleRow(t, "op-plan")
				if when == "before-plan" {
					require.Equal(t, fbSkipDupTitle, row.Skipped, row.SkipReason)
					return
				}
				require.True(t, row.Applicable(), "%s %s", row.Skipped, row.SkipReason)
				add()
				out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
				require.Equal(t, 0, out.Applied, "%+v", out.Rows)
				require.True(t, f.live(t, "fb"), "nothing was written")
			})
		}
	}
}

// TestFolderBooksFixer_RevertReindexesAnAlreadyHiddenBook: a created book
// already hidden when the revert reaches it (a cut-off revert, an apply cut
// off before its un-hide) still has the path index handed back to a live
// row.
func TestFolderBooksFixer_RevertReindexesAnAlreadyHiddenBook(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	f.seedAlfredShelf(t, fbITunes, "endgame")
	swordDir := f.path(filepath.Join(fbITunes, "Alfred Pennyworth", "Zero Year"))
	sw1 := filepath.Join(swordDir, "01.mp3")
	row := f.fbSingleRow(t, "op-plan")
	out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	created, err := f.s.GetBookByFilePath(swordDir)
	require.NoError(t, err)
	require.NotNil(t, created)
	byPath, err := f.s.GetBookFileByPath(sw1)
	require.NoError(t, err)
	require.Equal(t, created.ID, byPath.BookID, "the live created book owns the path key after apply")
	yes, now := true, time.Now()
	_, err = f.s.ModifyBook(created.ID, func(b *database.Book) error {
		b.MarkedForDeletion, b.MarkedForDeletionAt = &yes, &now
		return nil
	})
	require.NoError(t, err)
	_, err = audiobooks.NewRevertService(f.s).RevertOperation("op-apply")
	require.NoError(t, err)
	byPath, err = f.s.GetBookFileByPath(sw1)
	require.NoError(t, err)
	require.NotNil(t, byPath)
	require.Contains(t, []string{f.ids["fb"], f.ids["fb2"]}, byPath.BookID,
		"the already-hidden created book gave the path key back")
}

// TestFolderBooksFixer_StrandCheckRunsUnderTheLock: B is applicable at plan
// (A's copy of Zero Year is present, so A keeps it); A's rows turn Missing
// before the apply, and B's apply refuses under the merge lock instead of
// retiring the only present copy.
func TestFolderBooksFixer_StrandCheckRunsUnderTheLock(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	all := f.seedAlfredShelf(t, fbITunes, "endgame")
	var ann []string
	for i := 1; i <= 3; i++ {
		ann = append(ann, f.file(t, filepath.Join(fbITunes, "Ann", "Work One", fmt.Sprintf("0%d.mp3", i)), 10))
	}
	f.fbBook(t, "ann", "Work One", f.path(filepath.Join(fbITunes, "Ann", "Work One")), 3600, ann...)
	f.fbBook(t, "root", "iTunes Media", f.path(fbITunes), 1200, append(append([]string(nil), all...), ann...)...)
	res := f.fbPlan(t, fbFixerID, "op-plan")
	b := fbFindRow(res, f.ids["root"])
	require.NotNil(t, b)
	require.True(t, b.Applicable(), "%s %s", b.Skipped, b.SkipReason)
	for _, role := range []string{"fb", "fb2"} {
		for _, i := range []int{7, 8} {
			f.fbSetRow(t, role, i, func(r *database.BookFile) { r.Missing = true })
		}
	}
	out := f.fbApply(t, "op-plan", "op-apply", []string{b.RowID})
	require.Equal(t, 0, out.Applied, "%+v", out.Rows)
	require.True(t, f.live(t, "root"), "B was not retired")
}

// TestFolderBooksFixer_DupNowFindsTheDuplicateAmongManySameTitleBooks: every
// same-title candidate is checked, however many there are (250 by another
// author come first), and titles match by fbNorm equality ("It!" is "It").
func TestFolderBooksFixer_DupNowFindsTheDuplicateAmongManySameTitleBooks(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	other, err := f.s.CreateAuthor("Someone Else")
	require.NoError(t, err)
	mine, err := f.s.CreateAuthor("Oswald Cobblepot")
	require.NoError(t, err)
	for i := range 250 {
		id := f.fbBook(t, fmt.Sprintf("it-%d", i), "It", f.path(fmt.Sprintf("Other/It %d.m4b", i)), 3600)
		_, err := f.s.ModifyBook(id, func(b *database.Book) error { b.AuthorID = &other.ID; return nil })
		require.NoError(t, err)
	}
	fx := &folderBooksFixer{}
	g := fbGroup{Title: "It", AuthorID: &mine.ID}
	idx, err := fx.titleIndex(f.s, "it")
	require.NoError(t, err)
	require.Len(t, idx, 250)
	why, err := fx.dupNow(f.s, nil, "", g, nil)
	require.NoError(t, err)
	require.Empty(t, why, "another author's same-title books are not duplicates")

	late := f.fbBook(t, "late", "It!", f.path("Elsewhere/It.m4b"), 3600) // authorless, sorts after the 250
	idx, err = fx.titleIndex(f.s, "it")
	require.NoError(t, err)
	require.Len(t, idx, 251, "the create moved the generation: the index caught up")
	why, err = fx.dupNow(f.s, nil, "", g, nil)
	require.NoError(t, err)
	require.Contains(t, why, late, "an authorless fbNorm-equal title after 250 other candidates")
}

// fbSeedAnn adds a second author shelf "Ann Author" holding two proper books
// and an orphan "Zero Year" folder, under an authorless folder-book: its Zero Year
// group is created with no author, so it duplicates Alfred Pennyworth's Zero Year.
func (f *fragFixture) fbSeedAnn(t *testing.T) {
	t.Helper()
	rel := func(s string) string { return filepath.Join(fbITunes, "Ann Author", s) }
	var one, two, zeroYear []string
	for i := 1; i <= 3; i++ {
		one = append(one, f.file(t, rel(fmt.Sprintf("One/0%d.mp3", i)), 10))
		two = append(two, f.file(t, rel(fmt.Sprintf("Two/0%d.mp3", i)), 10))
	}
	for i := 1; i <= 2; i++ {
		zeroYear = append(zeroYear, f.file(t, rel(fmt.Sprintf("Zero Year/0%d.mp3", i)), 10))
	}
	f.fbBook(t, "ann-one", "Book One", f.path(rel("One")), 3600, one...)
	f.fbBook(t, "ann-two", "Book Two", f.path(rel("Two")), 3600, two...)
	_, err := f.s.CreateAuthor("Ann Author")
	require.NoError(t, err)
	f.fbBook(t, "ann", "Ann Author", f.path(filepath.Join(fbITunes, "Ann Author")), 1200,
		append(append(append([]string(nil), one...), two...), zeroYear...)...)
}

// liveTitled counts live books whose fbNorm title is title.
func (f *fragFixture) liveTitled(t *testing.T, title string) int {
	t.Helper()
	all, err := f.s.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	n := 0
	for _, b := range all {
		if !b.IsSoftDeleted() && fbNorm(b.Title) == fbNorm(title) {
			n++
		}
	}
	return n
}

// TestFolderBooksFixer_TwoRowsOfOneApplyCreateOneTitle: two rows of ONE
// apply both plan a new "Zero Year"; the second, under the merge lock, sees the
// first's book (its create and un-hide moved the library generation, so the
// shared title index is rebuilt) and refuses.
func TestFolderBooksFixer_TwoRowsOfOneApplyCreateOneTitle(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	f.seedAlfredShelf(t, fbITunes, "endgame")
	f.fbSeedAnn(t)
	res := f.fbPlan(t, fbFixerID, "op-plan")
	a, b := fbFindRow(res, f.ids["fb"]), fbFindRow(res, f.ids["ann"])
	require.NotNil(t, a)
	require.NotNil(t, b)
	require.True(t, a.Applicable(), "%s %s", a.Skipped, a.SkipReason)
	require.True(t, b.Applicable(), "%s %s", b.Skipped, b.SkipReason)
	require.Zero(t, f.liveTitled(t, "Zero Year"))
	out := f.fbApply(t, "op-plan", "op-apply", []string{a.RowID, b.RowID})
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	require.Equal(t, 1, f.liveTitled(t, "Zero Year"), "one Zero Year, not two")
}

// TestFolderBooksFixer_RetitleAfterTheIndexIsCaught: the shared title index
// was built (an earlier row) before another merge-lock holder retitled a
// book to the group's title; the generation moved, so the apply rebuilds the
// index under the lock and refuses.
func TestFolderBooksFixer_RetitleAfterTheIndexIsCaught(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	f.seedAlfredShelf(t, fbITunes, "endgame")
	id := f.fbBook(t, "renamed", "Something Else", f.path("Elsewhere/x.m4b"), 3600)
	row := f.fbSingleRow(t, "op-plan")
	require.True(t, row.Applicable(), "%s %s", row.Skipped, row.SkipReason)
	fixer, ok := f.p.repairsReg.Get(fbFixerID)
	require.True(t, ok)
	fx := fixer.(*folderBooksFixer)
	idx, err := fx.titleIndex(f.s, "zero year")
	require.NoError(t, err)
	require.Empty(t, idx)
	_, err = f.s.ModifyBook(id, func(b *database.Book) error { b.Title = "Zero Year"; return nil })
	require.NoError(t, err)
	out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
	require.Equal(t, 0, out.Applied, "%+v", out.Rows)
	require.True(t, f.live(t, "fb"), "nothing was written")
}

// TestFolderBooksFixer_CreatedRowChangedBeforeClaim: a created row moved off
// its path, or gone, after the un-hide is not re-indexed; the row stops.
func TestFolderBooksFixer_CreatedRowChangedBeforeClaim(t *testing.T) {
	for _, how := range []string{"moved", "vanished"} {
		t.Run(how, func(t *testing.T) {
			f := newGlobalRootFragFixture(t)
			f.seedAlfredShelf(t, fbITunes, "endgame")
			swordDir := f.path(filepath.Join(fbITunes, "Alfred Pennyworth", "Zero Year"))
			row := f.fbSingleRow(t, "op-plan")
			hit := false
			fbCrashHook = func(stage string, n int) error {
				if stage != "claim" || n != 1 || hit {
					return nil
				}
				hit = true
				created, err := f.s.GetBookByFilePath(swordDir)
				if err != nil || created == nil {
					return fmt.Errorf("created book: %v", err)
				}
				rows, err := f.s.GetBookFiles(created.ID)
				if err != nil || len(rows) == 0 {
					return fmt.Errorf("created rows: %v", err)
				}
				r := rows[0]
				if how == "vanished" {
					return f.s.DeleteBookFile(r.ID)
				}
				r.FilePath = f.path("Elsewhere/moved.mp3")
				return f.s.UpdateBookFile(r.ID, &r)
			}
			t.Cleanup(func() { fbCrashHook = nil })
			out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
			require.True(t, hit)
			require.Equal(t, 0, out.Applied, "%+v", out.Rows)
			require.Equal(t, 1, out.Partial, "%+v", out.Rows)
			require.True(t, f.live(t, "fb"), "the row stopped before the retire")
		})
	}
}

// TestFolderBooksFixer_SourceRowChangedBeforeReindex: the source row a new
// row was copied from vanishes, or moves off the path, before the apply
// hands its path key back: the row stops (changed since plan) rather than
// re-index a row that no longer names the file.
func TestFolderBooksFixer_SourceRowChangedBeforeReindex(t *testing.T) {
	for _, how := range []string{"vanished", "moved"} {
		t.Run(how, func(t *testing.T) {
			f := newGlobalRootFragFixture(t)
			f.seedAlfredShelf(t, fbITunes, "endgame")
			row := f.fbSingleRow(t, "op-plan")
			hit := false
			fbCrashHook = func(stage string, n int) error {
				if stage != "reindex" || n != 1 || hit {
					return nil
				}
				hit = true
				for _, role := range []string{"fb", "fb2"} {
					rid := f.rowIDs[role+"-7"]
					if how == "vanished" {
						if err := f.s.DeleteBookFile(rid); err != nil {
							return err
						}
						continue
					}
					r, err := f.s.GetBookFileByID(f.ids[role], rid)
					if err != nil || r == nil {
						return fmt.Errorf("read %s: %v", rid, err)
					}
					r.FilePath = f.path("Elsewhere/moved.mp3")
					if err := f.s.UpdateBookFile(r.ID, r); err != nil {
						return err
					}
				}
				return nil
			}
			t.Cleanup(func() { fbCrashHook = nil })
			out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
			require.True(t, hit)
			require.Equal(t, 0, out.Applied, "%+v", out.Rows)
			require.Equal(t, 1, out.Partial, "%+v", out.Rows)
			require.True(t, f.live(t, "fb"), "the row stopped before the retire")
		})
	}
}

func TestFBCoreTitle(t *testing.T) {
	for in, want := range map[string]string{
		"Hush_ The Batman Saga, Book":                "Hush",
		"Hush: The Batman Saga, Book 2":              "Hush",
		"Hush: The Batman Saga Book 2":               "Hush",
		"The Batman Saga - 3 - Dark Victory":         "Dark Victory",
		"The Batman Saga - 3.5 - Dark Victory":       "Dark Victory",
		"The Batman Saga - 3 - Hush_ Saga, Book 3":   "Hush",
		"The Long Halloween: Haunted Knight, Book 1": "The Long Halloween",
		"Year One":              "Year One",
		"Year One: Book One":    "Year One: Book One", // no series name: a real subtitle
		"Hush: A Real Subtitle": "Hush: A Real Subtitle",
		"Hush_Part":             "Hush_Part",
		"12 - 3 -":              "12 - 3 -",
	} {
		require.Equal(t, want, fbCoreTitle(in), in)
	}
}

// TestFolderBooksFixer_DupNowIgnoresSeriesSuffixes: a proposed title that only
// differs from a live book's by series furniture is a duplicate, for the same
// author, on either side; a different work or author is not.
func TestFolderBooksFixer_DupNowIgnoresSeriesSuffixes(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	selina, err := f.s.CreateAuthor("Selina Kyle")
	require.NoError(t, err)
	harvey, err := f.s.CreateAuthor("Harvey Dent")
	require.NoError(t, err)
	live := func(role, title string, a int) string {
		id := f.fbBook(t, role, title, f.path("Elsewhere/"+role+".m4b"), 3600)
		_, err := f.s.ModifyBook(id, func(b *database.Book) error { b.AuthorID = &a; return nil })
		require.NoError(t, err)
		return id
	}
	hush := live("hush", "Hush", selina.ID)
	victory := live("victory", "Dark Victory", selina.ID)
	halloween := live("halloween", "The Long Halloween: Haunted Knight, Book 1", selina.ID)
	live("yearone", "Year One", harvey.ID)

	fx := &folderBooksFixer{}
	check := func(title string, author int) string {
		why, err := fx.dupNow(f.s, nil, "", fbGroup{Title: title, AuthorID: &author}, nil)
		require.NoError(t, err)
		return why
	}
	require.Contains(t, check("Hush_ The Batman Saga, Book", selina.ID), hush)
	require.Contains(t, check("The Batman Saga - 3 - Dark Victory", selina.ID), victory)
	require.Contains(t, check("Dark Victory", selina.ID), victory)
	require.Contains(t, check("The Long Halloween", selina.ID), halloween, "the live side is reduced to its core too")
	require.Empty(t, check("Long Halloween", selina.ID), "a different work: no leading article")
	require.Empty(t, check("Hush Hush", selina.ID))
	require.Empty(t, check("Year One_ The Batman Saga, Book", selina.ID), "another author's Year One")
}

// TestFolderBooksFixer_PlanSkipsDupOfLiveBookWithSeriesSubtitle: the plan
// itself (not just apply) skips a row whose new book is the core title of a
// live book of the same author.
func TestFolderBooksFixer_PlanSkipsDupOfLiveBookWithSeriesSubtitle(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	f.seedAlfredShelf(t, fbITunes, "endgame")
	head, err := f.s.GetBookByID(f.ids["fb"])
	require.NoError(t, err)
	id := f.fbBook(t, "other", "Zero Year: The Batman Saga, Book 1", f.path("Elsewhere/Zero Year.m4b"), 3600)
	_, err = f.s.ModifyBook(id, func(b *database.Book) error { b.AuthorID = head.AuthorID; return nil })
	require.NoError(t, err)
	row := f.fbSingleRow(t, "op-plan")
	require.Equal(t, fbSkipDupTitle, row.Skipped, row.SkipReason)
}
