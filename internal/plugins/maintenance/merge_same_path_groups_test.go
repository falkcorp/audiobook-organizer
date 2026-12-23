// file: internal/plugins/maintenance/merge_same_path_groups_test.go
// guid: 313a71fc-d9a1-4a34-a4c8-3d2245a137d7

package maintenance

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
)

// approvedFixture is a two-track book on disk recorded by "keep" and "dup".
func approvedFixture(t *testing.T) (store *mergeFakeStore, one, two string) {
	t.Helper()
	dir := t.TempDir()
	one, two = filepath.Join(dir, "1.mp3"), filepath.Join(dir, "2.mp3")
	for _, p := range []string{one, two} {
		require.NoError(t, os.WriteFile(p, []byte("audio"), 0o644))
	}
	row := func(id, book, path string) database.BookFile {
		return database.BookFile{ID: id, BookID: book, FilePath: path}
	}
	return &mergeFakeStore{
		books: []database.BookCore{{ID: "keep", FilePath: dir}, {ID: "dup", FilePath: one}},
		rows: map[string][]database.BookFile{
			"keep": {row("k1", "keep", one), row("k2", "keep", two)},
			"dup":  {row("d1", "dup", one), row("d2", "dup", two)},
		},
	}, one, two
}

func runApproved(t *testing.T, store *mergeFakeStore, apply bool, groups ...mergeSamePathGroup) (mergeSamePathPlan, *recordingMerge) {
	t.Helper()
	m := &recordingMerge{}
	plan, err := planMergeSamePathDupesVia(context.Background(), store, m.fn, mergeSamePathParams{Apply: apply, Groups: groups},
		t6g5MergeEnv(context.Background(), apply, &fakeReporter{}))
	require.NoError(t, err)
	return plan, m
}

var keepDup = mergeSamePathGroup{KeepID: "keep", RetireIDs: []string{"dup"}}

func TestMergeSamePathGroups_MergesMultiFileBooksIntoTheNamedOne(t *testing.T) {
	store, one, _ := approvedFixture(t)
	// An unlisted third entry on the same files stays out of it.
	store.books = append(store.books, database.BookCore{ID: "other", FilePath: one})
	store.rows["other"] = []database.BookFile{{ID: "o1", BookID: "other", FilePath: one}}

	plan, m := runApproved(t, store, false, keepDup)
	require.Equal(t, 1, plan.Mergeable)
	require.Empty(t, m.calls, "a dry run merged")

	plan, m = runApproved(t, store, true, keepDup)
	require.Equal(t, [][]string{{"keep", "dup"}}, m.calls)
	require.Equal(t, 1, plan.Merged)
	require.Equal(t, 1, plan.RecordsMerged)
}

func TestMergeSamePathGroups_HoldsWhatCouldLoseAudio(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, s *mergeFakeStore, one, two string)
		why    string
	}{
		"the retired book has a file the kept one lacks": {func(_ *testing.T, s *mergeFakeStore, _, _ string) {
			s.rows["keep"] = s.rows["keep"][:1]
		}, "does not"},
		"a hash twin under another path is not the same file": {func(_ *testing.T, s *mergeFakeStore, _, two string) {
			s.rows["keep"][1].FilePath = two + ".gone"
			s.rows["keep"][1].FileHash, s.rows["dup"][1].FileHash = "H", "H"
		}, "does not"},
		"the kept book marks the file missing": {func(_ *testing.T, s *mergeFakeStore, _, _ string) {
			s.rows["keep"][1].Missing = true
		}, "marks it missing"},
		"nothing they share is on disk": {func(t *testing.T, _ *mergeFakeStore, one, two string) {
			require.NoError(t, os.Remove(one))
			require.NoError(t, os.Remove(two))
		}, "shares no file on disk"},
		"the retired book has unrecorded audio at its own path": {func(t *testing.T, s *mergeFakeStore, one, _ string) {
			extra := one + ".m4b"
			require.NoError(t, os.WriteFile(extra, []byte("whole"), 0o644))
			s.books[1].FilePath = extra
		}, "own path"},
		"a record names a folder": {func(_ *testing.T, s *mergeFakeStore, one, _ string) {
			s.rows["dup"][1].FilePath = filepath.Dir(one)
		}, "is not a file"},
		"the kept book is in the trash": {func(_ *testing.T, s *mergeFakeStore, _, _ string) {
			s.books[0].MarkedForDeletion = new(true)
		}, "in the trash"},
		"the kept book is itself merged away": {func(_ *testing.T, s *mergeFakeStore, _, _ string) {
			s.books[0].MergedIntoBookID = new("elsewhere")
		}, "marked merged into elsewhere"},
		"the retired book is merged into a third": {func(_ *testing.T, s *mergeFakeStore, _, _ string) {
			s.books[1].MergedIntoBookID = new("elsewhere")
		}, "marked merged into elsewhere"},
		"a book is gone": {func(_ *testing.T, s *mergeFakeStore, _, _ string) {
			s.books = s.books[:1]
		}, "does not exist"},
	} {
		t.Run(name, func(t *testing.T) {
			store, one, two := approvedFixture(t)
			tc.change(t, store, one, two)
			plan, m := runApproved(t, store, true, keepDup)
			require.Empty(t, m.calls)
			require.Equal(t, 1, plan.Held)
			require.Contains(t, plan.all[0].Reason, tc.why)
		})
	}
}

// The merge joins its books' version groups and leaves only the kept book main,
// so an unlisted main version would vanish from Audiobookshelf.
func TestMergeSamePathGroups_HoldsWhenAnotherMainVersionWouldBeHidden(t *testing.T) {
	for name, tc := range map[string]struct {
		main    *bool
		trashed bool
		held    int
	}{
		"main":       {main: new(true), held: 1},
		"mark unset": {held: 1},
		"not main":   {main: new(false)},
		"trashed":    {main: new(true), trashed: true},
	} {
		t.Run(name, func(t *testing.T) {
			store, _, _ := approvedFixture(t)
			store.books[1].VersionGroupID = new("g")
			store.books = append(store.books, database.BookCore{ID: "other", VersionGroupID: new("g"),
				IsPrimaryVersion: tc.main, MarkedForDeletion: new(tc.trashed)})
			plan, m := runApproved(t, store, true, keepDup)
			require.Equal(t, tc.held, plan.Held)
			require.Len(t, m.calls, 1-tc.held)
			if tc.held == 1 {
				require.Contains(t, plan.all[0].Reason, "main-version mark from other")
			}
		})
	}
}

// A dead record on the retired book costs nothing: there is no file behind it.
func TestMergeSamePathGroups_ADeadExtraRecordDoesNotHold(t *testing.T) {
	store, one, _ := approvedFixture(t)
	store.rows["dup"] = append(store.rows["dup"], database.BookFile{ID: "d3", BookID: "dup", FilePath: one + ".gone", Missing: true})
	plan, _ := runApproved(t, store, false, keepDup)
	require.Equal(t, 1, plan.Mergeable)
}

func TestMergeSamePathGroups_ReportsDetailsTheKeptBookLacks(t *testing.T) {
	store, _, _ := approvedFixture(t)
	store.books[1].CoverURL, store.books[1].ASIN = new("/covers/x.jpg"), new("B00X")
	store.books[1].SeriesID = new(7)
	plan, _ := runApproved(t, store, false, keepDup)
	require.Equal(t, 1, plan.KeptLacks)
	require.Equal(t, []string{"asin", "cover_url", "series"}, plan.all[0].KeptLacks)
}

// The check runs again with the books held: a file record the kept book loses
// between the plan and the merge stops that merge.
func TestMergeSamePathGroups_RechecksBeforeEachMerge(t *testing.T) {
	store, one, _ := approvedFixture(t)
	store.books = append(store.books, database.BookCore{ID: "keep2"}, database.BookCore{ID: "dup2"})
	store.rows["keep2"] = []database.BookFile{{ID: "x1", BookID: "keep2", FilePath: one}}
	store.rows["dup2"] = []database.BookFile{{ID: "x2", BookID: "dup2", FilePath: one}}
	var calls int
	merge := func(ids []string, _ string) (int, error) {
		calls++
		store.rows["keep2"] = nil
		return len(ids) - 1, nil
	}
	plan, err := planMergeSamePathDupesVia(context.Background(), store, merge,
		mergeSamePathParams{Apply: true, Groups: []mergeSamePathGroup{keepDup, {KeepID: "keep2", RetireIDs: []string{"dup2"}}}},
		t6g5MergeEnv(context.Background(), true, &fakeReporter{}))
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, 1, plan.Changed)
}

func TestMergeSamePathGroups_RefusesAMalformedList(t *testing.T) {
	store, _, _ := approvedFixture(t)
	for name, p := range map[string]mergeSamePathParams{
		"no keep":           {Groups: []mergeSamePathGroup{{RetireIDs: []string{"dup"}}}},
		"nothing to retire": {Groups: []mergeSamePathGroup{{KeepID: "keep"}}},
		"named twice":       {Groups: []mergeSamePathGroup{keepDup, {KeepID: "dup", RetireIDs: []string{"keep"}}}},
		"with a path scope": {Groups: []mergeSamePathGroup{keepDup}, PathPrefix: "/lib"},
	} {
		m := &recordingMerge{}
		_, err := planMergeSamePathDupesVia(context.Background(), store, m.fn, p, t6g5MergeEnv(context.Background(), true, &fakeReporter{}))
		require.Error(t, err, name)
		require.Empty(t, m.calls, name)
	}
}

// The list is its own cap: an approved list longer than the search's default
// sample is not cut short.
func TestMergeSamePathGroups_TheListIsItsOwnCap(t *testing.T) {
	store, one, _ := approvedFixture(t)
	store.books = nil
	var groups []mergeSamePathGroup
	for i := range mergeSamePathDefaultMax + 5 {
		k, d := "k"+string(rune('a'+i%26))+string(rune('a'+i/26)), "d"+string(rune('a'+i%26))+string(rune('a'+i/26))
		store.books = append(store.books, database.BookCore{ID: k}, database.BookCore{ID: d})
		store.rows[k] = []database.BookFile{{BookID: k, FilePath: one}}
		store.rows[d] = []database.BookFile{{BookID: d, FilePath: one}}
		groups = append(groups, mergeSamePathGroup{KeepID: k, RetireIDs: []string{d}})
	}
	plan, _ := runApproved(t, store, true, groups...)
	require.Equal(t, len(groups), plan.Merged)
	require.Zero(t, plan.Capped)
}

// An apply through a real store and the real merge: the kept book ends with the
// retired one's cover, a locked field and a value it had stay, the retired book
// is in the trash with its file records, and both rows have history.
func TestMergeSamePathGroups_FillsTheKeptBookThenMerges(t *testing.T) {
	st := newRepairPebble(t)
	dir := t.TempDir()
	one := filepath.Join(dir, "1.mp3")
	require.NoError(t, os.WriteFile(one, []byte("audio"), 0o644))
	for _, b := range []*database.Book{
		{ID: "keep", Title: "Book", FilePath: dir, Publisher: new("Kept")},
		{ID: "dup", Title: "Book", FilePath: one, Publisher: new("Other"), CoverURL: new("/covers/x.jpg"), Description: new("text")},
	} {
		_, err := st.CreateBook(b)
		require.NoError(t, err)
		require.NoError(t, st.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: one}))
	}
	require.NoError(t, st.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: "keep", Field: "description", OverrideLocked: true}))

	r, _ := t6g5RunNativeDiff(t, st, New(fakeDeps{store: st, root: dir}), tasks.ModeLive, "maintenance.merge-same-path-dupes", t6g5ScanKey,
		`{"groups":[{"keep_id":"keep","retire_ids":["dup"]}],"reportPath":"`+filepath.Join(dir, ".reports", "r.tsv")+`"}`, t6g5MergeThroughStore(st))
	require.NoError(t, r.err)
	r.requireWriter(t)

	keep, err := st.GetBookByID("keep")
	require.NoError(t, err)
	require.Equal(t, "/covers/x.jpg", *keep.CoverURL)
	require.Equal(t, "Kept", *keep.Publisher)
	require.Nil(t, keep.Description, "a locked field was filled")
	dup, err := st.GetBookByID("dup")
	require.NoError(t, err)
	require.True(t, dup.IsSoftDeleted())
	rows, err := st.GetBookFiles("dup")
	require.NoError(t, err)
	require.Len(t, rows, 1, "the retired book lost its file records")
	hist, err := st.GetBookChangeHistory("keep", 10)
	require.NoError(t, err)
	require.NotEmpty(t, hist)
	require.FileExists(t, one)
}
