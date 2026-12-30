// file: internal/books/store/bookfile_fingerprinted_at_test.go
// guid: 307c69de-cc1a-47c3-8ad5-357929d5b421

package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A write that leaves the print alone (an intro transcript, a hand-set track, a
// whole-row update, a rescan) leaves the time it was computed alone too, whether
// the row records that time or predates the field.
func TestFingerprintedAt_UnrelatedWritesKeepIt(t *testing.T) {
	recorded := time.Date(2026, 9, 20, 3, 0, 0, 0, time.UTC)
	writes := map[string]func(t *testing.T, f *casFixture){
		"intro transcript": func(t *testing.T, f *casFixture) {
			text := "Batman: Year One."
			_, err := f.s.SetBookFileIntro(f.book.ID, f.file.ID, BookFileIntroResult{
				SourceHash: "gotham-hash-old", RunOpID: "op", Status: IntroStatusOK, Transcript: &text, Done: true, At: time.Now(),
			})
			require.NoError(t, err)
		},
		"track patch": func(t *testing.T, f *casFixture) {
			n := 7
			_, _, err := f.s.PatchBookFileFields(f.book.ID, f.file.ID, BookFileFieldPatch{TrackNumber: &n})
			require.NoError(t, err)
		},
		"whole-row update": func(t *testing.T, f *casFixture) {
			row := f.row(t)
			row.Title = "Chapter 1"
			require.NoError(t, f.s.UpdateBookFile(row.ID, row))
		},
		"slim-row update": func(t *testing.T, f *casFixture) {
			core := f.row(t).Core()
			row := core.AsBookFile()
			row.Title = "Chapter 1"
			require.NoError(t, f.s.UpdateBookFile(row.ID, &row))
		},
		"rescan": func(t *testing.T, f *casFixture) {
			cur := f.row(t)
			require.NoError(t, f.s.UpsertBookFile(&BookFile{BookID: cur.BookID, FilePath: cur.FilePath, FileHash: cur.FileHash, Title: "Chapter 1"}))
		},
	}
	for name, write := range writes {
		for _, legacy := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/recorded", true: "/before the field"}[legacy], func(t *testing.T) {
				f := newCASFixture(t)
				row := f.row(t)
				row.AcoustIDFingerprint = []byte{1, 2, 3, 4}
				row.AcoustIDFingerprintDurationSec = 60
				if !legacy {
					row.FingerprintedAt = &recorded
				}
				require.NoError(t, f.s.UpdateBookFile(row.ID, row))
				before := f.row(t)
				want := before.UpdatedAt
				if !legacy {
					want = recorded
				} else {
					require.Nil(t, before.FingerprintedAt, "a fresh print from a writer that names no time")
				}

				write(t, f)
				write(t, f)

				got := f.row(t)
				require.True(t, got.UpdatedAt.After(before.UpdatedAt), "the write itself is recorded")
				require.True(t, got.GetFingerprintedAt().Equal(want), "got %v, want %v", got.GetFingerprintedAt(), want)
				core := got.Core()
				require.True(t, core.GetFingerprintedAt().Equal(want))
			})
		}
	}
}

// A row with no print records no time.
func TestFingerprintedAt_NoPrintNoTime(t *testing.T) {
	f := newCASFixture(t)
	n := 7
	_, _, err := f.s.PatchBookFileFields(f.book.ID, f.file.ID, BookFileFieldPatch{TrackNumber: &n})
	require.NoError(t, err)
	require.Nil(t, f.row(t).FingerprintedAt)
}

// The visitor sees what the listing returns, from memdb and from Pebble, and the
// Complete one never answers from a memdb that lost rows.
func TestVisitBookFilesComplete_MatchesTheListing(t *testing.T) {
	f := newCASFixture(t)
	visit := func(v func(func(*BookFileCore)) error) (ids []string) {
		require.NoError(t, v(func(c *BookFileCore) { ids = append(ids, c.ID) }))
		return ids
	}
	list, err := f.s.GetAllBookFilesCoreComplete()
	require.NoError(t, err)
	var want []string
	for i := range list {
		want = append(want, list[i].ID)
	}
	require.NotEmpty(t, want)
	require.ElementsMatch(t, want, visit(f.s.VisitBookFiles))
	require.ElementsMatch(t, want, visit(f.s.VisitBookFilesComplete))
	require.ElementsMatch(t, want, visit(f.s.visitBookFilesPebble))
}

// A memdb that lost a row is short; the Complete visitor reads Pebble instead.
func TestVisitBookFilesComplete_FallsThroughWhenMemdbLostRows(t *testing.T) {
	f := newCASFixture(t)
	if f.s.mem() == nil {
		t.Fatal("fixture check: this test needs memdb")
	}
	func() {
		txn := f.s.mem().db.Txn(true)
		defer txn.Commit()
		_, err := txn.DeleteAll(memTableBookFiles, memIdxID)
		require.NoError(t, err)
	}()
	f.s.mem().recordLostRows(memTableBookFiles, 1)
	n := 0
	count := func(*BookFileCore) { n++ }
	require.NoError(t, f.s.VisitBookFiles(count))
	require.Zero(t, n, "fixture check: the plain visitor answers from the short memdb")
	require.NoError(t, f.s.VisitBookFilesComplete(count))
	require.Equal(t, 1, n)
}
