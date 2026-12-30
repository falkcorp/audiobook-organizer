// file: internal/metafetch/apply_merge_test.go
// guid: 0a4d7900-6d3e-4d2f-98ca-66eb4744e2e3

package metafetch

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// mergeCandidate is the record both copies of the pair end up carrying.
var mergeCandidate = MetadataCandidate{
	Title: "The Lost Star Gate", Author: "Real Author", Narrator: "Real Narrator",
	Description: "The full description of the book.", Publisher: "Real Publisher",
	Source: "audible", ASIN: "B000MERGE1",
}

// mergePair is the production shape: "library" is the organized copy, thinly
// described; "loose" is outside the library. Both are of one record, and
// "library" already carries its hash, so applying the record to "loose" merges
// "loose" into it.
func mergePair(t *testing.T) (*match4Fixture, *Service) {
	t.Helper()
	f := newMatch4Fixture(t)
	f.hash = CandidateSourceHash(mergeCandidate)
	f.book(t, "library", "vg-a", "organized", f.root, 1, match4Base)
	f.book(t, "loose", "vg-b", "imported", f.newbooks, 1, match4Base.Add(time.Hour))
	f.edit(t, "loose", func(b *database.Book) { b.MetadataSourceHash = nil; b.IsPrimaryVersion = new(true) })
	return f, NewService(f.store)
}

func (f *match4Fixture) edit(t *testing.T, id string, fn func(*database.Book)) {
	t.Helper()
	_, err := f.store.ModifyBook(id, func(b *database.Book) error { fn(b); return nil })
	require.NoError(t, err)
}

func (f *match4Fixture) get(t *testing.T, id string) *database.Book {
	t.Helper()
	b, err := f.store.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b)
	return b
}

func applyMerge(t *testing.T, svc *Service, id string) {
	t.Helper()
	_, err := svc.ApplyMetadataCandidate(id, mergeCandidate, nil)
	require.NoError(t, err)
}

// The reported bug: undo-last-apply put the applied fields back and left the
// book merged away.
func TestApplyMerge_UndoOnTheAppliedBookSeparatesThem(t *testing.T) {
	f, svc := mergePair(t)
	applyMerge(t, svc, "loose")
	require.Equal(t, "library", f.mergedInto(t, "loose"))
	require.Equal(t, "Real Narrator", derefStr(f.get(t, "library").Narrator), "the survivor takes the better metadata")

	res, err := svc.UndoLastApply("loose", nil)
	require.NoError(t, err)
	require.Equal(t, []string{"loose"}, res.Unmerged)
	require.Contains(t, res.Reverted, "narrator")

	loose := f.get(t, "loose")
	require.Nil(t, loose.MergedIntoBookID, "nil, not a pointer to an empty string: the hash lookup reads that as merged")
	require.True(t, *loose.IsPrimaryVersion)
	require.Empty(t, derefStr(loose.Narrator))
	library := f.get(t, "library")
	require.Empty(t, derefStr(library.Narrator), "the fields filled by the merge go back too")
	require.Empty(t, derefStr(library.Description))

	_, err = svc.UndoLastApply("loose", nil)
	require.ErrorIs(t, err, ErrApplyAlreadyUndone)
	_, err = svc.UndoLastApply("library", nil)
	require.ErrorIs(t, err, ErrNoApplyToUndo, "the merge is undone on every book it touched")
}

// The merged-away copy leaves the list, so the survivor is where the owner
// looks. Undo there separates the books and leaves the other book's apply.
func TestApplyMerge_UndoFromTheSurvivor(t *testing.T) {
	f, svc := mergePair(t)
	applyMerge(t, svc, "loose")

	res, err := svc.UndoLastApply("library", nil)
	require.NoError(t, err)
	require.Equal(t, []string{"loose"}, res.Unmerged)
	require.Empty(t, f.mergedInto(t, "loose"))
	require.Empty(t, derefStr(f.get(t, "library").Narrator))
	require.Equal(t, "Real Narrator", derefStr(f.get(t, "loose").Narrator))

	res, err = svc.UndoLastApply("loose", nil)
	require.NoError(t, err, "the apply itself can still be undone")
	require.Contains(t, res.Reverted, "narrator")
}

// "Undo all" after a bulk apply undoes each book's own apply, also when a later
// apply in the same run merged the two.
func TestApplyMerge_UndoAllAfterApplyingBothCopies(t *testing.T) {
	f, svc := mergePair(t)
	f.edit(t, "library", func(b *database.Book) { b.MetadataSourceHash = nil })
	applyMerge(t, svc, "library")
	applyMerge(t, svc, "loose")
	require.Equal(t, "library", f.mergedInto(t, "loose"))

	for _, id := range []string{"library", "loose"} {
		_, err := svc.UndoLastApply(id, nil)
		require.NoError(t, err, id)
	}
	for _, id := range []string{"library", "loose"} {
		b := f.get(t, id)
		require.Empty(t, derefStr(b.MergedIntoBookID), id)
		require.Empty(t, derefStr(b.Narrator), id)
	}
}

func TestApplyMerge_UndoFromTheHistoryRow(t *testing.T) {
	for _, tc := range []struct{ book, field string }{
		{"loose", "merged_into_book_id"}, {"loose", "is_primary_version"}, {"loose", "apply"}, {"library", "apply"},
	} {
		t.Run(tc.book+"/"+tc.field, func(t *testing.T) {
			f, svc := mergePair(t)
			applyMerge(t, svc, "loose")
			_, err := svc.UndoFieldChange(tc.book, tc.field, nil)
			require.NoError(t, err)
			loose := f.get(t, "loose")
			require.Nil(t, loose.MergedIntoBookID)
			require.True(t, *loose.IsPrimaryVersion)
			require.Empty(t, derefStr(f.get(t, "library").Narrator))
			_, err = svc.UndoFieldChange(tc.book, tc.field, nil)
			require.ErrorIs(t, err, ErrFieldAlreadyUndone)
		})
	}
}

func TestApplyMerge_FillKeepsRealValuesAndLocks(t *testing.T) {
	f, svc := mergePair(t)
	f.edit(t, "library", func(b *database.Book) {
		b.Narrator = new("Kept Narrator")
		b.Publisher = new("Unknown")
	})
	require.NoError(t, f.store.UpsertMetadataFieldState(&database.MetadataFieldState{
		BookID: "library", Field: database.FieldKeyDescription, OverrideLocked: true}))
	applyMerge(t, svc, "loose")

	library := f.get(t, "library")
	require.Equal(t, "Kept Narrator", *library.Narrator)
	require.Equal(t, "Real Publisher", *library.Publisher, "a placeholder is a gap")
	require.Empty(t, derefStr(library.Description), "a locked field is the user's")
}

func TestApplyMerge_FillsSeriesAndPlaceholderAuthor(t *testing.T) {
	f, svc := mergePair(t)
	unknown, err := f.store.CreateAuthor("Unknown Author")
	require.NoError(t, err)
	require.NoError(t, f.store.SetBookAuthors("library", []database.BookAuthor{{BookID: "library", AuthorID: unknown.ID, Role: "author"}}))
	series, err := f.store.CreateSeries("Star Gates", nil)
	require.NoError(t, err)
	f.edit(t, "library", func(b *database.Book) { b.AuthorID = &unknown.ID })
	f.edit(t, "loose", func(b *database.Book) { b.SeriesID, b.SeriesSequence = &series.ID, new(3) })
	applyMerge(t, svc, "loose")

	real, err := f.store.GetAuthorByName("Real Author")
	require.NoError(t, err)
	library := f.get(t, "library")
	require.Equal(t, real.ID, *library.AuthorID)
	require.Equal(t, map[int]bool{real.ID: true}, authorIDSet(t, f.store, "library"))
	require.Equal(t, series.ID, *library.SeriesID)
	require.Equal(t, 3, *library.SeriesSequence)

	_, err = svc.UndoLastApply("loose", nil)
	require.NoError(t, err)
	library = f.get(t, "library")
	require.Equal(t, unknown.ID, *library.AuthorID)
	require.Equal(t, map[int]bool{unknown.ID: true}, authorIDSet(t, f.store, "library"))
	require.Nil(t, library.SeriesID)
	require.Nil(t, library.SeriesSequence)
}

// Equal audio: the better described copy is kept.
func TestApplyMerge_MetadataBreaksATie(t *testing.T) {
	f := newMatch4Fixture(t)
	f.book(t, "older", "", "organized", f.root, 1, match4Base)
	f.book(t, "described", "", "organized", f.root, 1, match4Base.Add(time.Hour))
	f.edit(t, "described", func(b *database.Book) { b.Description = new("text") })
	require.NoError(t, NewService(f.store).checkMetadataSourceHashDuplicates("older", f.hash, ""))
	require.Equal(t, "described", f.mergedInto(t, "older"))
}

// A stray chapter with full metadata never replaces the whole book.
func TestApplyMerge_MoreFilesBeatBetterMetadata(t *testing.T) {
	f := newMatch4Fixture(t)
	f.book(t, "whole", "", "imported", f.newbooks, 3, match4Base.Add(time.Hour))
	f.book(t, "chapter", "", "imported", f.newbooks, 1, match4Base)
	f.edit(t, "chapter", func(b *database.Book) { b.Description = new("text") })
	require.NoError(t, NewService(f.store).checkMetadataSourceHashDuplicates("chapter", f.hash, ""))
	require.Equal(t, "whole", f.mergedInto(t, "chapter"))
	require.Equal(t, "text", derefStr(f.get(t, "whole").Description))
}

func TestApplyMerge_NothingMergesIntoARetiredBook(t *testing.T) {
	f := newMatch4Fixture(t)
	f.book(t, "trashed", "", "imported", f.newbooks, 3, match4Base)
	f.book(t, "live", "", "imported", f.newbooks, 1, match4Base)
	f.edit(t, "trashed", func(b *database.Book) { b.MarkedForDeletion = new(true) })
	require.NoError(t, NewService(f.store).checkMetadataSourceHashDuplicates("trashed", f.hash, ""))
	require.Empty(t, f.mergedInto(t, "live"))
}

// A version crowned after the merge keeps the crown when the merge is undone.
func TestApplyMerge_UndoLeavesALaterPrimary(t *testing.T) {
	f, svc := mergePair(t)
	applyMerge(t, svc, "loose")
	f.hash = "another-record"
	f.book(t, "crowned", "vg-b", "organized", f.root, 1, match4Base)
	f.edit(t, "crowned", func(b *database.Book) { b.IsPrimaryVersion = new(true) })

	_, err := svc.UndoLastApply("loose", nil)
	require.NoError(t, err)
	require.Empty(t, f.mergedInto(t, "loose"))
	require.False(t, *f.get(t, "loose").IsPrimaryVersion)
}

// A book merged elsewhere since the merge is left there, and the undo says so.
func TestApplyMerge_UndoLeavesALaterMerge(t *testing.T) {
	f, svc := mergePair(t)
	applyMerge(t, svc, "loose")
	f.edit(t, "loose", func(b *database.Book) { b.MergedIntoBookID = new("elsewhere") })
	res, err := svc.UndoLastApply("loose", nil)
	require.NoError(t, err)
	require.Empty(t, res.Unmerged)
	require.Contains(t, res.LeftMerged, "loose")
	require.Equal(t, "elsewhere", f.mergedInto(t, "loose"))
}

// The merge fills fields on a book whose own hand-picked apply may be queued;
// it must not read as a later edit that refuses that apply.
func TestApplyMerge_IsNotALaterEditForAQueuedApply(t *testing.T) {
	_, svc := mergePair(t)
	mark, err := svc.ApplyEditMark("library")
	require.NoError(t, err)
	applyMerge(t, svc, "loose")
	edits, err := svc.ApplyEditsSince("library", mark, "")
	require.NoError(t, err)
	require.Empty(t, edits.Others)
}

// oneFieldFailingStore refuses history rows of one field.
type oneFieldFailingStore struct {
	*database.PebbleStore
	field, changeType string
}

func (s *oneFieldFailingStore) RecordMetadataChange(r *database.MetadataChangeRecord) error {
	if r.Field == s.field && r.ChangeType == s.changeType {
		return errors.New("disk full")
	}
	return s.PebbleStore.RecordMetadataChange(r)
}

// A merge that cannot be undone later is not left standing.
func TestApplyMerge_UnrecordedWritesArePutBack(t *testing.T) {
	for _, tc := range []struct {
		field, changeType, merged string
	}{
		{"apply", database.ChangeTypeApplyMergeSet, ""},
		{"is_primary_version", database.ChangeTypeApplyMerge, ""},
		{"narrator", database.ChangeTypeApplyMerge, "library"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			f, _ := mergePair(t)
			svc := NewService(&oneFieldFailingStore{PebbleStore: f.store, field: tc.field, changeType: tc.changeType})
			applyMerge(t, svc, "loose")
			require.Equal(t, tc.merged, f.mergedInto(t, "loose"))
			require.Empty(t, derefStr(f.get(t, "library").Narrator))
			require.Empty(t, derefStr(f.get(t, "library").Description))
			if tc.merged == "" {
				require.True(t, *f.get(t, "loose").IsPrimaryVersion)
			}
		})
	}
}

// Two applies in one cluster at once must not merge each book into the other.
func TestApplyMerge_ConcurrentAppliesKeepOneCopy(t *testing.T) {
	for range 10 {
		f := newMatch4Fixture(t)
		f.hash = CandidateSourceHash(mergeCandidate)
		f.book(t, "a", "", "organized", f.root, 1, match4Base)
		f.book(t, "b", "", "organized", f.root, 1, match4Base)
		svc := NewService(f.store)
		var wg sync.WaitGroup
		for _, id := range []string{"a", "b"} {
			wg.Go(func() { _, _ = svc.ApplyMetadataCandidate(id, mergeCandidate, nil) })
		}
		wg.Wait()
		merged := 0
		for _, id := range []string{"a", "b"} {
			if f.mergedInto(t, id) != "" {
				merged++
			}
		}
		require.Equal(t, 1, merged)
	}
}
