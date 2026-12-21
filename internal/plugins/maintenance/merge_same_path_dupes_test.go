// file: internal/plugins/maintenance/merge_same_path_dupes_test.go
// guid: 5d2e8a41-9c3b-4f7e-8a10-2b6c4d9e1f30

package maintenance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
	"github.com/stretchr/testify/require"
)

type mergeFakeStore struct {
	books       []database.BookCore
	rows        map[string][]database.BookFile // bookID → rows
	getFilesErr error                          // when non-nil, GetBookFiles fails for every book
}

func (f *mergeFakeStore) GetAllBooksCore(limit, offset int) ([]database.BookCore, error) {
	if offset >= len(f.books) {
		return nil, nil
	}
	end := min(offset+limit, len(f.books))
	return f.books[offset:end], nil
}
func (f *mergeFakeStore) GetBookFiles(bookID string) ([]database.BookFile, error) {
	if f.getFilesErr != nil {
		return nil, f.getFilesErr
	}
	return f.rows[bookID], nil
}

// GetBookByID and GetBooksByVersionGroup serve the re-read the apply does with
// a group's books held (recheckSamePathGroup, booklock.HoldGroups).
func (f *mergeFakeStore) GetBookByID(id string) (*database.Book, error) {
	for i := range f.books {
		if f.books[i].ID == id {
			b := f.books[i].ToBook()
			return &b, nil
		}
	}
	return nil, nil
}

func (f *mergeFakeStore) GetBooksByVersionGroup(groupID string) ([]database.Book, error) {
	var out []database.Book
	for i := range f.books {
		if g := f.books[i].VersionGroupID; g != nil && *g == groupID {
			out = append(out, f.books[i].ToBook())
		}
	}
	return out, nil
}

// recordingMerge captures every merge call so a test can assert what was merged
// and, just as importantly, that nothing else was.
type recordingMerge struct {
	calls [][]string // each call's bookIDs, primary first
}

func (m *recordingMerge) fn(bookIDs []string, primaryID string) (int, error) {
	m.calls = append(m.calls, append([]string{primaryID}, diff(bookIDs, primaryID)...))
	return len(bookIDs) - 1, nil
}

func diff(ids []string, primary string) []string {
	var out []string
	for _, id := range ids {
		if id != primary {
			out = append(out, id)
		}
	}
	return out
}

// Two single-file records on the same file with matching hashes merge, keeping the
// metadata-bearing record as primary.
func TestMergeSamePath_MergesHashConfirmedDuplicate(t *testing.T) {
	path := "/lib/Author/Book.m4b"
	store := &mergeFakeStore{
		books: []database.BookCore{
			{ID: "shell", FilePath: path},                                      // bare rescanned shell
			{ID: "meta", FilePath: path, MetadataReviewStatus: new("matched")}, // the applied record
		},
		rows: map[string][]database.BookFile{
			"shell": {{ID: "r1", BookID: "shell", FilePath: path, FileHash: "HASH-A"}},
			"meta":  {{ID: "r2", BookID: "meta", FilePath: path, FileHash: "HASH-A"}},
		},
	}
	m := &recordingMerge{}
	params := mergeSamePathParams{Apply: true}
	plan, err := planMergeSamePathDupesVia(context.Background(), store, m.fn, params, t6g5MergeEnv(context.Background(), params.Apply, &fakeReporter{}))
	require.NoError(t, err)
	require.Equal(t, 1, plan.SharedPaths)
	require.Equal(t, 1, plan.Mergeable)
	require.Equal(t, 1, plan.Merged)
	require.Equal(t, 1, plan.RecordsMerged)
	require.Len(t, m.calls, 1)
	require.Equal(t, "meta", m.calls[0][0], "the metadata-bearing record must be primary")
	require.ElementsMatch(t, []string{"meta", "shell"}, m.calls[0])
}

// Dry run reports the mergeable group but merges nothing.
func TestMergeSamePath_DryRunMergesNothing(t *testing.T) {
	path := "/lib/Author/Book.m4b"
	store := &mergeFakeStore{
		books: []database.BookCore{
			{ID: "a", FilePath: path}, {ID: "b", FilePath: path},
		},
		rows: map[string][]database.BookFile{
			"a": {{ID: "r1", BookID: "a", FilePath: path, FileHash: "H"}},
			"b": {{ID: "r2", BookID: "b", FilePath: path, FileHash: "H"}},
		},
	}
	m := &recordingMerge{}
	params := mergeSamePathParams{}
	plan, err := planMergeSamePathDupesVia(context.Background(), store, m.fn, params, t6g5MergeEnv(context.Background(), params.Apply, &fakeReporter{})) // Apply defaults false
	require.NoError(t, err)
	require.Equal(t, 1, plan.Mergeable)
	require.Equal(t, 0, plan.Merged)
	require.Empty(t, m.calls, "DRY RUN MUST NOT MERGE")
}

// A stored-hash disagreement across records on the same path is refused, not merged.
func TestMergeSamePath_RefusesHashMismatch(t *testing.T) {
	path := "/lib/Author/Book.m4b"
	store := &mergeFakeStore{
		books: []database.BookCore{{ID: "a", FilePath: path}, {ID: "b", FilePath: path}},
		rows: map[string][]database.BookFile{
			"a": {{ID: "r1", BookID: "a", FilePath: path, FileHash: "H1"}},
			"b": {{ID: "r2", BookID: "b", FilePath: path, FileHash: "H2"}},
		},
	}
	m := &recordingMerge{}
	params := mergeSamePathParams{Apply: true}
	plan, err := planMergeSamePathDupesVia(context.Background(), store, m.fn, params, t6g5MergeEnv(context.Background(), params.Apply, &fakeReporter{}))
	require.NoError(t, err)
	require.Equal(t, 1, plan.HashMismatch)
	require.Equal(t, 0, plan.Mergeable)
	require.Empty(t, m.calls)
}

// A record with no stored hash for the shared file cannot be vouched for; the group
// is left for review rather than merged blind.
func TestMergeSamePath_RefusesUnverifiedHash(t *testing.T) {
	path := "/lib/Author/Book.m4b"
	store := &mergeFakeStore{
		books: []database.BookCore{{ID: "a", FilePath: path}, {ID: "b", FilePath: path}},
		rows: map[string][]database.BookFile{
			"a": {{ID: "r1", BookID: "a", FilePath: path, FileHash: "H"}},
			"b": {{ID: "r2", BookID: "b", FilePath: path}}, // no hash
		},
	}
	m := &recordingMerge{}
	params := mergeSamePathParams{Apply: true}
	plan, err := planMergeSamePathDupesVia(context.Background(), store, m.fn, params, t6g5MergeEnv(context.Background(), params.Apply, &fakeReporter{}))
	require.NoError(t, err)
	require.Equal(t, 1, plan.UnverifiedHash)
	require.Equal(t, 0, plan.Mergeable)
	require.Empty(t, m.calls)
}

// A directory book (FilePath is a directory, not an audio file) is never grouped,
// so same-directory records are out of scope — this op is same-file only.
func TestMergeSamePath_IgnoresDirectoryPaths(t *testing.T) {
	dirPath := "/lib/Author/Book" // no audio extension
	store := &mergeFakeStore{
		books: []database.BookCore{{ID: "a", FilePath: dirPath}, {ID: "b", FilePath: dirPath}},
		rows:  map[string][]database.BookFile{},
	}
	m := &recordingMerge{}
	params := mergeSamePathParams{Apply: true}
	plan, err := planMergeSamePathDupesVia(context.Background(), store, m.fn, params, t6g5MergeEnv(context.Background(), params.Apply, &fakeReporter{}))
	require.NoError(t, err)
	require.Equal(t, 0, plan.SharedPaths, "directory paths must not be grouped")
	require.Empty(t, m.calls)
}

// A soft-deleted record must not pull a live book into a merge, nor count as a
// duplicate: only one live record remains at the path.
func TestMergeSamePath_ExcludesSoftDeleted(t *testing.T) {
	path := "/lib/Author/Book.m4b"
	store := &mergeFakeStore{
		books: []database.BookCore{
			{ID: "live", FilePath: path},
			{ID: "trashed", FilePath: path, MarkedForDeletion: new(true)},
		},
		rows: map[string][]database.BookFile{
			"live":    {{ID: "r1", BookID: "live", FilePath: path, FileHash: "H"}},
			"trashed": {{ID: "r2", BookID: "trashed", FilePath: path, FileHash: "H"}},
		},
	}
	m := &recordingMerge{}
	params := mergeSamePathParams{Apply: true}
	plan, err := planMergeSamePathDupesVia(context.Background(), store, m.fn, params, t6g5MergeEnv(context.Background(), params.Apply, &fakeReporter{}))
	require.NoError(t, err)
	require.Equal(t, 0, plan.SharedPaths, "a soft-deleted record leaves only one live book at the path")
	require.Empty(t, m.calls)
}

// Primary election prefers the organized record when neither is a metadata match,
// then falls back to the oldest by CreatedAt.
func TestElectPrimary_PrefersOrganizedThenOldest(t *testing.T) {
	older := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	group := []database.BookCore{
		{ID: "z-new-plain", CreatedAt: &newer},
		{ID: "a-organized", LibraryState: new("organized"), CreatedAt: &newer},
		{ID: "m-old-plain", CreatedAt: &older},
	}
	require.Equal(t, "a-organized", electPrimary(group).ID)

	// With no organized record, the oldest wins.
	group2 := []database.BookCore{
		{ID: "z", CreatedAt: &newer},
		{ID: "a", CreatedAt: &older},
	}
	require.Equal(t, "a", electPrimary(group2).ID)

	// A metadata match beats an organized record.
	group3 := []database.BookCore{
		{ID: "organized", LibraryState: new("organized"), CreatedAt: &older},
		{ID: "matched", MetadataReviewStatus: new("matched"), CreatedAt: &newer},
	}
	require.Equal(t, "matched", electPrimary(group3).ID)
}

// A GetBookFiles read failure is an I/O signal, not "no hash recorded": it must
// land in the read-error bucket (so an unhealthy store cannot masquerade as a
// clean "nothing to merge" dry run), never in unverified-hash, and never merge.
func TestMergeSamePath_ReadErrorIsItsOwnBucket(t *testing.T) {
	path := "/lib/Author/Book.m4b"
	store := &mergeFakeStore{
		books: []database.BookCore{{ID: "a", FilePath: path}, {ID: "b", FilePath: path}},
		rows: map[string][]database.BookFile{
			"a": {{ID: "r1", BookID: "a", FilePath: path, FileHash: "H"}},
			"b": {{ID: "r2", BookID: "b", FilePath: path, FileHash: "H"}},
		},
		getFilesErr: fmt.Errorf("pebble: closed"),
	}
	m := &recordingMerge{}
	params := mergeSamePathParams{Apply: true}
	plan, err := planMergeSamePathDupesVia(context.Background(), store, m.fn, params, t6g5MergeEnv(context.Background(), params.Apply, &fakeReporter{}))
	require.NoError(t, err)
	require.Equal(t, 1, plan.ReadError, "a store read failure is its own bucket")
	require.Equal(t, 0, plan.UnverifiedHash, "a read failure must NOT be counted as 'no hash'")
	require.Equal(t, 0, plan.Mergeable)
	require.Empty(t, m.calls)
}

// Mergeable groups beyond the per-run cap are DEFERRED, not silently dropped:
// they must be counted in Capped and appear in the report (plan.all) so an
// operator can see every group that was eligible but held back.
func TestMergeSamePath_CappedGroupsAreReportedNotDropped(t *testing.T) {
	mk := func(id, path string) database.BookCore {
		return database.BookCore{ID: id, FilePath: path}
	}
	store := &mergeFakeStore{
		books: []database.BookCore{
			mk("a1", "/lib/A.m4b"), mk("a2", "/lib/A.m4b"),
			mk("b1", "/lib/B.m4b"), mk("b2", "/lib/B.m4b"),
			mk("c1", "/lib/C.m4b"), mk("c2", "/lib/C.m4b"),
		},
		rows: map[string][]database.BookFile{
			"a1": {{FilePath: "/lib/A.m4b", FileHash: "HA"}}, "a2": {{FilePath: "/lib/A.m4b", FileHash: "HA"}},
			"b1": {{FilePath: "/lib/B.m4b", FileHash: "HB"}}, "b2": {{FilePath: "/lib/B.m4b", FileHash: "HB"}},
			"c1": {{FilePath: "/lib/C.m4b", FileHash: "HC"}}, "c2": {{FilePath: "/lib/C.m4b", FileHash: "HC"}},
		},
	}
	m := &recordingMerge{}
	params := mergeSamePathParams{Apply: true, Max: 1}
	plan, err := planMergeSamePathDupesVia(context.Background(), store, m.fn, params, t6g5MergeEnv(context.Background(), params.Apply, &fakeReporter{}))
	require.NoError(t, err)
	require.Equal(t, 3, plan.Mergeable, "all three groups pass the hash gate")
	require.Equal(t, 1, plan.CappedAt)
	require.Equal(t, 2, plan.Capped, "two groups deferred by the cap")
	require.Len(t, m.calls, 1, "only one group merged under the cap")
	// The two deferred groups must be visible in the full report, not absent.
	capped := 0
	for _, d := range plan.all {
		if d.Bucket == "capped" {
			capped++
		}
	}
	require.Equal(t, 2, capped, "capped groups must appear in the report")
}

// A merge (soft-delete) must not proceed on an apply run when its audit report
// cannot be written: preflightReportPath fails, and the caller refuses.
func TestPreflightReportPath_RefusesUnwritablePath(t *testing.T) {
	// Parent is a FILE, so the report directory cannot be inspected or opened.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))
	err := preflightReportPath(filepath.Join(blocker, "report.tsv"))
	require.Error(t, err, "a report path whose parent is a file must fail preflight")

	// A plain name in an existing directory preflights cleanly and leaves a file
	// behind. A directory that is not there is refused, not created: the report
	// directory is the resolver's to make.
	missing := filepath.Join(t.TempDir(), "sub", "report.tsv")
	require.Error(t, preflightReportPath(missing))
	_, missErr := os.Stat(filepath.Dir(missing))
	require.True(t, os.IsNotExist(missErr), "preflight must not create directories")

	ok := filepath.Join(t.TempDir(), "report.tsv")
	require.NoError(t, preflightReportPath(ok))
	_, statErr := os.Stat(ok)
	require.NoError(t, statErr, "preflight should have created the file")
}

// samePathMergeDeps records the operation id each merge is journaled under.
type samePathMergeDeps struct {
	fakeDeps
	opIDs *[]string
}

func (d samePathMergeDeps) MergeBooks(opID string, bookIDs []string, _ string) (int, error) {
	*d.opIDs = append(*d.opIDs, opID)
	return len(bookIDs) - 1, nil
}

// The op's own Run passes the registry's run id to every merge, so the merge's
// undo pointer lands under the operation the Operations page reverts. Dropping
// the registry.ReporterOpID lookup (or passing "") fails here; the plan tests
// above call planMergeSamePathDupesVia directly and never see the id.
func TestMergeSamePathRun_MergesUnderTheRunID(t *testing.T) {
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	path := "/lib/Author/Book.m4b"
	for _, id := range []string{"a", "b"} {
		_, err := st.CreateBook(&database.Book{ID: id, Title: "Book", FilePath: path})
		require.NoError(t, err)
		require.NoError(t, st.CreateBookFile(&database.BookFile{BookID: id, FilePath: path, FileHash: "H"}))
	}
	var opIDs []string
	p := New(samePathMergeDeps{store: st, root: t.TempDir(), opIDs: &opIDs})
	require.NoError(t, p.runMergeSamePathDupes(context.Background(),
		[]byte(`{"apply":true}`), &opIDReporter{id: "op-same-path-run"}))
	require.Equal(t, []string{"op-same-path-run"}, opIDs)
}

// The resume hazard: an apply of max=2 over three mergeable groups merged one
// and was interrupted. A merged group leaves the plan, so a plain re-run would
// merge the NEXT two, three in all. The resume restores the one group it spent
// (here through the checkpoint merged into params, as HEAD's registry does) and
// merges ONE more.
func TestMergeSamePath_AResumedApplyTakesOnlyWhatMaxHasLeft(t *testing.T) {
	mk := func(id, path string) database.BookCore { return database.BookCore{ID: id, FilePath: path} }
	store := &mergeFakeStore{
		books: []database.BookCore{
			mk("a1", "/lib/A.m4b"), mk("a2", "/lib/A.m4b"),
			mk("b1", "/lib/B.m4b"), mk("b2", "/lib/B.m4b"),
			mk("c1", "/lib/C.m4b"), mk("c2", "/lib/C.m4b"),
		},
		rows: map[string][]database.BookFile{
			"a1": {{FilePath: "/lib/A.m4b", FileHash: "HA"}}, "a2": {{FilePath: "/lib/A.m4b", FileHash: "HA"}},
			"b1": {{FilePath: "/lib/B.m4b", FileHash: "HB"}}, "b2": {{FilePath: "/lib/B.m4b", FileHash: "HB"}},
			"c1": {{FilePath: "/lib/C.m4b", FileHash: "HC"}}, "c2": {{FilePath: "/lib/C.m4b", FileHash: "HC"}},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	merges := 0
	mergeFn := func(ids []string, primary string) (int, error) {
		merges++
		for i := range store.books { // the losers go to the trash, as merge.Service does
			for _, id := range ids {
				if id != primary && store.books[i].ID == id {
					store.books[i].MarkedForDeletion = new(true)
				}
			}
		}
		cancel() // the restart lands after the first merge
		return len(ids) - 1, nil
	}
	rep := &capReporter{}
	params := mergeSamePathParams{Apply: true, Max: 2}
	env := t6g5MergeEnv(ctx, true, rep)
	env.Resume = runcap.Resume{Save: rep.Checkpoint}
	_, err := planMergeSamePathDupesVia(ctx, store, mergeFn, params, env)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, merges)

	resume, err := (&ckptHeadRun{t: t, raw: resumedParams(t, `{"apply":true,"max":2}`, rep.checkpoint())}).resume()
	require.NoError(t, err)
	require.Equal(t, 1, resume.Applied)
	env = t6g5MergeEnv(context.Background(), true, rep)
	env.Resume = resume
	cancel = func() {}
	plan, err := planMergeSamePathDupesVia(context.Background(), store, mergeFn, params, env)
	require.NoError(t, err)
	require.Equal(t, 2, plan.Mergeable, "the merged group no longer qualifies")
	require.Equal(t, 1, plan.Merged, "max 2, one spent before the restart")
	require.Equal(t, 1, plan.Capped)
	require.Equal(t, 2, merges, "two groups over both attempts")
}

// trashingMergeDeps merges by putting the losers in the trash (as merge.Service
// does), and runs after once per merge.
type trashingMergeDeps struct {
	fakeDeps
	st    *database.PebbleStore
	after func()
}

func (d trashingMergeDeps) MergeBooks(_ string, bookIDs []string, primaryID string) (int, error) {
	n := 0
	for _, id := range bookIDs {
		if id == primaryID {
			continue
		}
		if _, err := d.st.ModifyBook(id, func(b *database.Book) error { b.MarkedForDeletion = new(true); return nil }); err != nil {
			return n, err
		}
		n++
	}
	d.after()
	return n, nil
}

// The report hazard, through HEAD's shell: the per-group report is the only full
// record of which losers were trashed. An apply interrupted after its first
// merge still writes it, and the resumed attempt appends to it rather than
// overwrite the line that records that merge.
func TestMergeSamePathRun_AResumedApplyKeepsTheFirstAttemptsReport(t *testing.T) {
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	for _, g := range []string{"A", "B", "C"} {
		path := "/lib/" + g + ".m4b"
		for _, n := range []string{"1", "2"} {
			id := g + n
			_, err := st.CreateBook(&database.Book{ID: id, Title: "Book " + g, FilePath: path})
			require.NoError(t, err)
			require.NoError(t, st.CreateBookFile(&database.BookFile{BookID: id, FilePath: path, FileHash: "H" + g}))
		}
	}
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := cancel
	deps := trashingMergeDeps{fakeDeps: fakeDeps{store: st, root: root}, st: st, after: func() { stop() }}
	rep := &capReporter{opIDReporter: opIDReporter{id: "op-same-path-resume"}}
	const params = `{"apply":true,"max":2}`
	err = New(deps).runMergeSamePathDupes(ctx, []byte(params), rep)
	require.ErrorIs(t, err, context.Canceled)

	reportPath := filepath.Join(root, ".reports", "merge-same-path-dupes-op-same-path-resume.tsv")
	first, err := os.ReadFile(reportPath)
	require.NoError(t, err, "an interrupted apply still writes its report")
	require.Contains(t, string(first), "merged\t")

	stop = func() {}
	require.NoError(t, New(deps).runMergeSamePathDupes(context.Background(),
		resumedParams(t, params, rep.checkpoint()), rep))
	now, err := os.ReadFile(reportPath)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(now), string(first)), "the resume overwrote the first attempt's report:\n%s", now)
	require.Equal(t, 2, strings.Count(string(now), "merged\t"), "one merge per attempt, max 2 over both:\n%s", now)
}
