// file: internal/plugins/maintenance/itunes_clone_into_library_test.go
// guid: 2e8b5d10-7c4a-4f93-8a61-d9f3b7c2e045

package maintenance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
)

// icTestDeps drives the op with a cloner that COPIES (tests run where
// reflink may not exist) but otherwise goes through the real organize
// service on the real store, so the PID transfer, the source demotion and
// the primary hand-off are the production code.
type icTestDeps struct {
	fakeDeps
	s    *database.PebbleStore
	root string
}

func (d icTestDeps) plan(book *database.Book, files []database.BookFile) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = filepath.Join(d.root, "Author", book.Title, filepath.Base(f.FilePath))
	}
	return out
}

func (d icTestDeps) PlanLibraryClone(book *database.Book, files []database.BookFile) ([]string, error) {
	return d.plan(book, files), nil
}

func (d icTestDeps) CloneBookIntoLibrary(book *database.Book, files []organizer.CloneFile, opID string) (string, error) {
	log := logger.New("test")
	landing, err := organizer.LandCloneFiles(files, fileops.CopyFileIngestExclusive, log)
	if err != nil {
		return "", err
	}
	src := *book
	if len(files) == 1 {
		src.FilePath = files[0].Source.FilePath
	}
	created, err := organizer.NewService(d.s).CreateOrganizedVersion(&src, landing, opID, log)
	if err != nil {
		return "", err
	}
	return created.ID, nil
}

func (d icTestDeps) LibraryITunesPath(p string) string { return "W:" + p }

type icFixture struct {
	s          *database.PebbleStore
	base, root string
	deps       icTestDeps
	// reflink overrides the mixed kind's clone; nil is a plain exclusive copy.
	reflink func(src, dst string) error
}

func newICFixture(t *testing.T) *icFixture {
	base := t.TempDir()
	root := filepath.Join(base, "books", "audiobook-organizer")
	require.NoError(t, os.MkdirAll(root, 0o755))
	prev := libroot.Dir()
	libroot.SetForTest(t, root)
	t.Cleanup(func() { libroot.SetDirForTest(prev) })
	// In-memory store: the on-disk one fsyncs every write, and the rollback
	// matrix (20 subtests, serialised by the RootDir swap above) spent its
	// time waiting on the disk, not computing. The book files these tests
	// move are real files under base either way.
	s, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	s.WaitForWarmup()
	return &icFixture{s: s, base: base, root: root, deps: icTestDeps{fakeDeps: fakeDeps{store: s}, s: s, root: root}}
}

// book creates a live organized primary in gid whose files are at paths
// (created on disk), each with PID "PID-<i>-<id>" when pids is true.
func (f *icFixture) book(t *testing.T, id, gid, title string, paths []string) {
	t.Helper()
	f.bookBy(t, id, gid, title, nil, "", paths)
}

// bookBy is book with an author id and an ASIN (either may be empty).
func (f *icFixture) bookBy(t *testing.T, id, gid, title string, authorID *int, asin string, paths []string) {
	t.Helper()
	st, g, tru := "organized", gid, true
	c := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	b := &database.Book{ID: id, Title: title, VersionGroupID: &g, LibraryState: &st,
		IsPrimaryVersion: &tru, CreatedAt: &c, FilePath: paths[0], AuthorID: authorID}
	if asin != "" {
		b.ASIN = &asin
	}
	_, err := f.s.CreateBook(b)
	require.NoError(t, err)
	for i, p := range paths {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("audio-"+filepath.Base(p)), 0o644))
		require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: id + "-f" + string(rune('0'+i)), BookID: id,
			FilePath: p, FileSize: 10, ITunesPersistentID: "PID-" + id + string(rune('0'+i))}))
	}
}

func (f *icFixture) itunes(name string) string {
	return filepath.Join(f.base, "books", "itunes", "iTunes Media", "Audiobooks", name)
}

func (f *icFixture) run(t *testing.T, params icParams) *icReport {
	t.Helper()
	// The mixed kind clones outside the cloner above, so it gets the same
	// treatment: a copy that keeps Reflink's "never overwrite" contract. With
	// the real fileops.Reflink this test failed on every filesystem that cannot
	// clone, which is every GitHub-hosted runner.
	reflink := f.reflink
	if reflink == nil {
		reflink = fileops.CopyFileIngestExclusive
	}
	p := &Plugin{deps: f.deps, reflinkFile: reflink}
	rep, err := p.itunesCloneIntoLibrary(context.Background(), params, f.root, &opIDReporter{id: "op-ic-test"})
	require.NoError(t, err)
	return rep
}

func icGroup(t *testing.T, rep *icReport, gid string) icGroupReport {
	t.Helper()
	for _, g := range rep.Groups {
		if g.GroupID == gid {
			return g
		}
	}
	t.Fatalf("group %s not in report", gid)
	return icGroupReport{}
}

func TestITunesClone_VersionApplyAndRollback(t *testing.T) {
	f := newICFixture(t)
	src := f.itunes("Book T.m4b")
	f.book(t, "T", "vg-t", "Book T", []string{src})
	before, err := os.ReadFile(src)
	require.NoError(t, err)

	// Dry run: planned, nothing written.
	rep := f.run(t, icParams{})
	g := icGroup(t, rep, "vg-t")
	require.Equal(t, icDecisionClone, g.Decision, g.Reason+g.Error)
	require.Equal(t, icKindVersion, g.Kind)
	dest := filepath.Join(f.root, "Author", "Book T", "Book T.m4b")
	require.Equal(t, []string{dest}, g.Destinations)
	_, err = os.Stat(dest)
	require.True(t, os.IsNotExist(err), "dry run wrote a file")

	// Apply.
	rep = f.run(t, icParams{Apply: true, GroupIDs: []string{"vg-t"}})
	g = icGroup(t, rep, "vg-t")
	require.Equal(t, icOutcomeApplied, g.Outcome, g.Error)
	cloneID := g.CloneBookID
	require.NotEmpty(t, cloneID)

	owner, err := f.s.GetBookFileByPID("PID-T0")
	require.NoError(t, err)
	require.Equal(t, cloneID, owner.BookID, "the library copy owns the PID")
	require.Equal(t, dest, owner.FilePath)
	clone, err := f.s.GetBookByID(cloneID)
	require.NoError(t, err)
	require.Equal(t, "organized", *clone.LibraryState)
	require.True(t, *clone.IsPrimaryVersion, "the library copy is crowned")
	tb, err := f.s.GetBookByID("T")
	require.NoError(t, err)
	require.Equal(t, "organized_source", *tb.LibraryState)
	require.False(t, *tb.IsPrimaryVersion)
	after, err := os.ReadFile(src)
	require.NoError(t, err)
	require.Equal(t, before, after, "the iTunes file is untouched")

	// Rollback from the record.
	rep = f.run(t, icParams{Rollback: true, GroupIDs: []string{"vg-t"}})
	g = icGroup(t, rep, "vg-t")
	require.Equal(t, icOutcomeRolled, g.Outcome, g.Error)
	owner, err = f.s.GetBookFileByPID("PID-T0")
	require.NoError(t, err)
	require.Equal(t, "T", owner.BookID, "the PID is back on the source row")
	gone, err := f.s.GetBookByID(cloneID)
	require.NoError(t, err)
	require.True(t, gone == nil || gone.IsSoftDeleted(), "clone book removed")
	_, err = os.Stat(dest)
	require.True(t, os.IsNotExist(err), "clone file removed")
	tb, err = f.s.GetBookByID("T")
	require.NoError(t, err)
	require.Equal(t, "organized", *tb.LibraryState)
	require.True(t, *tb.IsPrimaryVersion)
	after, err = os.ReadFile(src)
	require.NoError(t, err)
	require.Equal(t, before, after)

	// The record is cleared: a second rollback has nothing to undo.
	rep = f.run(t, icParams{Rollback: true, GroupIDs: []string{"vg-t"}})
	require.Equal(t, "no_clone_record", icGroup(t, rep, "vg-t").Reason)
}

func TestITunesClone_MixedCompletesInPlaceAndRollsBack(t *testing.T) {
	f := newICFixture(t)
	lib := filepath.Join(f.root, "Author", "Book M", "01.mp3")
	it := f.itunes("02.mp3")
	f.book(t, "M", "vg-m", "Book M", []string{lib, it})

	rep := f.run(t, icParams{Apply: true, GroupIDs: []string{"vg-m"}})
	g := icGroup(t, rep, "vg-m")
	require.Equal(t, icKindMixed, g.Kind)
	require.Equal(t, icOutcomeApplied, g.Outcome, g.Reason+g.Error)
	dest := filepath.Join(f.root, "Author", "Book M", "02.mp3")
	rows, err := f.s.GetBookFiles("M")
	require.NoError(t, err)
	paths := map[string]string{}
	for _, r := range rows {
		paths[r.ID] = r.FilePath
	}
	require.Equal(t, dest, paths["M-f1"])
	require.Equal(t, lib, paths["M-f0"])
	_, err = os.Stat(it)
	require.NoError(t, err, "the iTunes file is still there")

	rep = f.run(t, icParams{Rollback: true, GroupIDs: []string{"vg-m"}})
	require.Equal(t, icOutcomeRolled, icGroup(t, rep, "vg-m").Outcome)
	rows, err = f.s.GetBookFiles("M")
	require.NoError(t, err)
	for _, r := range rows {
		if r.ID == "M-f1" {
			require.Equal(t, it, r.FilePath)
		}
	}
	_, err = os.Stat(dest)
	require.True(t, os.IsNotExist(err))
}

// A clone that fails part-way leaves the book exactly as it was: the files
// already cloned are removed, no row is repointed, and the group reports
// failed with the reason.
func TestITunesClone_MixedCloneFailureLeavesNothingBehind(t *testing.T) {
	f := newICFixture(t)
	lib := filepath.Join(f.root, "Author", "Book F", "01.mp3")
	it2, it3 := f.itunes("02.mp3"), f.itunes("03.mp3")
	f.book(t, "F", "vg-f", "Book F", []string{lib, it2, it3})

	calls := 0
	f.reflink = func(src, dst string) error {
		calls++
		if calls == 2 {
			return fmt.Errorf("%w: forced", fileops.ErrReflinkUnsupported)
		}
		return fileops.CopyFileIngestExclusive(src, dst)
	}
	rep := f.run(t, icParams{Apply: true, GroupIDs: []string{"vg-f"}})
	g := icGroup(t, rep, "vg-f")
	require.Equal(t, icOutcomeFailed, g.Outcome)
	require.Contains(t, g.Error, "reflink")
	require.Equal(t, 2, calls, "stopped at the first failure")

	for _, name := range []string{"02.mp3", "03.mp3"} {
		_, err := os.Stat(filepath.Join(f.root, "Author", "Book F", name))
		require.True(t, os.IsNotExist(err), "%s was left in the library after a failed clone", name)
	}
	rows, err := f.s.GetBookFiles("F")
	require.NoError(t, err)
	got := map[string]string{}
	for _, r := range rows {
		got[r.ID] = r.FilePath
	}
	require.Equal(t, map[string]string{"F-f0": lib, "F-f1": it2, "F-f2": it3}, got)
}

// A clone that cannot be removed after a failed mixed apply is reported in the
// group result, not dropped: left on disk with no row, the next scan would take
// it for a new book.
func TestITunesClone_MixedCleanupFailureIsReported(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a read-only folder does not stop root from removing a file")
	}
	f := newICFixture(t)
	lib := filepath.Join(f.root, "Author", "Book G", "01.mp3")
	it2, it3 := f.itunes("02.mp3"), f.itunes("03.mp3")
	f.book(t, "G", "vg-g", "Book G", []string{lib, it2, it3})

	dir := filepath.Join(f.root, "Author", "Book G")
	calls := 0
	f.reflink = func(src, dst string) error {
		calls++
		if calls == 2 {
			// Lock the folder so the first clone cannot be removed.
			require.NoError(t, os.Chmod(dir, 0o555))
			return fmt.Errorf("%w: forced", fileops.ErrReflinkUnsupported)
		}
		return fileops.CopyFileIngestExclusive(src, dst)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	g := icGroup(t, f.run(t, icParams{Apply: true, GroupIDs: []string{"vg-g"}}), "vg-g")
	require.Equal(t, icOutcomeFailed, g.Outcome)
	require.Contains(t, g.Error, "reflink")
	require.Contains(t, g.Error, "clone files left on disk")
	require.Contains(t, g.Error, "02.mp3")
}

// A mixed book whose library file is not where the planner would put it is
// a conflict: reported, never written.
func TestITunesClone_MixedConflictIsReportOnly(t *testing.T) {
	f := newICFixture(t)
	lib := filepath.Join(f.root, "Elsewhere", "01.mp3")
	f.book(t, "M", "vg-m", "Book M", []string{lib, f.itunes("02.mp3")})
	rep := f.run(t, icParams{Apply: true, GroupIDs: []string{"vg-m"}})
	g := icGroup(t, rep, "vg-m")
	require.Equal(t, icDecisionSkip, g.Decision)
	require.Equal(t, "mixed_library_files_not_at_planned_path", g.Reason)
	require.Empty(t, g.Outcome)
}

func TestITunesClone_Refusals(t *testing.T) {
	f := newICFixture(t)
	// Destination already exists.
	f.book(t, "E", "vg-e", "Book E", []string{f.itunes("Book E.m4b")})
	occupied := filepath.Join(f.root, "Author", "Book E", "Book E.m4b")
	require.NoError(t, os.MkdirAll(filepath.Dir(occupied), 0o755))
	require.NoError(t, os.WriteFile(occupied, []byte("someone else"), 0o644))
	// Owner-curated.
	f.book(t, "D", "vg-d", "Doctor Who - The Daleks", []string{f.itunes("Doctor Who - The Daleks.m4b")})

	rep := f.run(t, icParams{Apply: true, GroupIDs: []string{"vg-e", "vg-d"}})
	require.Equal(t, "destination_conflict_cloned_beside", icGroup(t, rep, "vg-e").Reason)
	require.Equal(t, "owner_manual_only", icGroup(t, rep, "vg-d").Reason)
	b, err := os.ReadFile(occupied)
	require.NoError(t, err)
	require.Equal(t, "someone else", string(b))

	// Apply without ids refuses.
	p := &Plugin{deps: f.deps}
	_, err = p.itunesCloneIntoLibrary(context.Background(), icParams{Apply: true}, f.root, &opIDReporter{id: "x"})
	require.ErrorContains(t, err, "group_ids")
}

func TestICTitleMatching(t *testing.T) {
	require.Equal(t, icTitle{full: "02 chaos vector", base: "chaos vector"}, icTitleForms("02 - Chaos Vector"))
	require.Equal(t, icTitle{}, icTitleForms("01"))
	require.Empty(t, icTitleForms("01").keys())
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"Chaos Vector", "02 - Chaos Vector", true},
		{"Champion of Deania: A Cultivating Gamelit Harem Adventure (Spellheart Book 6)", "Champion of Deania", true},
		{"Shadow Sun Survival: Shadow Sun, Book 1", "Shadow Sun Survival (Unabridged)", true},
		{"The Tower's Price", "Tower's Price", true},
		// Different colon subtitles under one base are a series prefix.
		{"The Land: Founding (Chaos Seeds) (Volume 1)", "The Land: Predators: A LitRPG Saga", false},
		{"Jack Reacher 4: The Visitor (Jeff Harding)", "Jack Reacher 4: Running Blind (Johnathan McClain)", false},
		// A filename-derived " - Unknown Author" (and what follows) is not part
		// of the title.
		{"Deadeye Dick", "Deadeye Dick - Unknown Author", true},
		{"Deadeye Dick", "Deadeye Dick - unknown author - read by narrator", true},
		{"Point of Entry", "Point of Entry \u2013 Unknown Author", true},
		{"Deadeye Dick - Unknown Author", "Breakfast of Champions - Unknown Author", false},
		{"Unknown Author", "Unknown Author", true},
		{"01", "01", false},
		{"Elantris", "Warbreaker", false},
	} {
		require.Equal(t, tc.want, icTitlesMatch(icTitleForms(tc.a), icTitleForms(tc.b)), tc.a+" / "+tc.b)
		require.Equal(t, tc.want, icTitlesMatch(icTitleForms(tc.b), icTitleForms(tc.a)), tc.b+" / "+tc.a)
	}
}

// The same book organized in the library under ANOTHER group is found by
// author+title or by ASIN, and the group is skipped with nothing written.
// A copy with no file under the root, a different author, and a bare-number
// title are not matches.
func TestITunesClone_SkipsBookAlreadyInLibrary(t *testing.T) {
	f := newICFixture(t)
	a7, a8, a9 := 7, 8, 9
	lib := func(name string) string { return filepath.Join(f.root, "Elsewhere", name) }

	f.bookBy(t, "S", "vg-s", "02 - Chaos Vector", &a7, "", []string{f.itunes("02 - Chaos Vector.m4b")})
	f.bookBy(t, "L", "vg-l", "Chaos Vector", &a7, "", []string{lib("Chaos Vector.m4b")})

	f.bookBy(t, "A", "vg-a", "Book A", &a8, "b0asin", []string{f.itunes("Book A.m4b")})
	f.bookBy(t, "LA", "vg-la", "Some Other Title", &a9, " B0ASIN ", []string{lib("Other.m4b")})

	// Same title and author, but its only file is in iTunes: not a library copy.
	f.bookBy(t, "N", "vg-n", "Book N", &a7, "", []string{f.itunes("Book N.m4b")})
	f.bookBy(t, "N2", "vg-n2", "Book N", &a7, "", []string{f.itunes("Book N copy.m4b")})
	// Same title, different author.
	f.bookBy(t, "D", "vg-d", "Chaos Vector", &a9, "", []string{f.itunes("Chaos Vector by 9.m4b")})
	// A copy under the "Unknown Author" row, and one with no author: title
	// alone, reported as possibly_in_library.
	unknown, err := f.s.CreateAuthor(database.UnknownAuthorName)
	require.NoError(t, err)
	f.bookBy(t, "U", "vg-u", "Deadeye Dick", &a7, "", []string{f.itunes("Deadeye Dick.m4b")})
	f.bookBy(t, "LU", "vg-lu", "Deadeye Dick", &unknown.ID, "", []string{lib("Deadeye Dick.m4b")})
	f.bookBy(t, "V", "vg-v", "Voidwalker: BK01", &a8, "", []string{f.itunes("Voidwalker BK01.m4b")})
	f.bookBy(t, "LV", "vg-lv", "Voidwalker", nil, "", []string{lib("Voidwalker.m4b")})
	// Different subtitles under one base, same author: not the same book.
	f.bookBy(t, "J", "vg-j", "The Land: Founding", &a9, "", []string{f.itunes("The Land Founding.m4b")})
	f.bookBy(t, "LJ", "vg-lj", "The Land: Predators", &a9, "", []string{lib("The Land Predators.m4b")})
	// Bare-number titles by one author never match each other.
	f.bookBy(t, "Z", "vg-z", "01", &a8, "", []string{f.itunes("01.m4b")})
	f.bookBy(t, "Z2", "vg-z2", "01", &a8, "", []string{lib("01.m4b")})

	rep := f.run(t, icParams{Apply: true, GroupIDs: []string{"vg-s", "vg-a", "vg-n", "vg-d", "vg-z", "vg-u", "vg-v", "vg-j"}})

	for gid, want := range map[string][2]string{
		"vg-s": {"already_in_library", "L"}, "vg-a": {"already_in_library", "LA"},
		"vg-u": {"possibly_in_library", "LU"}, "vg-v": {"possibly_in_library", "LV"},
	} {
		g := icGroup(t, rep, gid)
		require.Equal(t, icDecisionSkip, g.Decision, gid)
		require.Equal(t, want[0], g.Reason, gid+" "+g.Error)
		require.Equal(t, []string{want[1]}, g.LibraryCopies, gid)
		require.Empty(t, g.Outcome, gid+": nothing written")
	}
	_, err = os.Stat(filepath.Join(f.root, "Author", "02 - Chaos Vector"))
	require.True(t, os.IsNotExist(err), "a skipped group wrote a clone")
	for _, gid := range []string{"vg-n", "vg-d", "vg-z", "vg-j"} {
		g := icGroup(t, rep, gid)
		require.Equal(t, icOutcomeApplied, g.Outcome, gid+" "+g.Reason+g.Error)
	}
}

// A "library copy" in another group whose row is not flagged Missing but whose
// file is gone from disk is no copy: the iTunes file is the only real one, so
// the group is cloned, not skipped as already_in_library (2026-12-12 survey:
// 67 of 300 sampled library twins of iTunes books were absent on disk).
func TestITunesClone_GhostLibraryCopyDoesNotBlockTheClone(t *testing.T) {
	f := newICFixture(t)
	a7 := 7
	ghost := filepath.Join(f.root, "Elsewhere", "Chaos Vector.m4b")
	f.bookBy(t, "S", "vg-s", "Chaos Vector", &a7, "", []string{f.itunes("Chaos Vector.m4b")})
	f.bookBy(t, "L", "vg-l", "Chaos Vector", &a7, "", []string{ghost})
	require.NoError(t, os.Remove(ghost))

	rep := f.run(t, icParams{Apply: true, GroupIDs: []string{"vg-s"}})
	g := icGroup(t, rep, "vg-s")
	require.Equal(t, icOutcomeApplied, g.Outcome, g.Reason+g.Error)
	require.Empty(t, g.LibraryCopies)
}

// A held group whose primary's files are gone and whose iTunes source is NOT
// the primary: the clone must still be crowned (ABS lists only a primary),
// and rollback must give the old primary its flag back.
func TestITunesClone_CrownsCloneOverDeadPrimary(t *testing.T) {
	f := newICFixture(t)
	dead := filepath.Join(f.root, "Author", "Old Copy", "Old.m4b")
	f.book(t, "P", "vg-p", "Book P", []string{dead})
	require.NoError(t, os.Remove(dead))
	_, err := f.s.ModifyBookFile("P", "P-f0", func(bf *database.BookFile) error {
		bf.Missing = true
		return nil
	})
	require.NoError(t, err)
	f.book(t, "S", "vg-p", "Book P", []string{f.itunes("Book P.m4b")})
	_, err = f.s.ModifyBook("S", func(b *database.Book) error {
		no := false
		b.IsPrimaryVersion = &no
		return nil
	})
	require.NoError(t, err)
	// The source has a chapter table, as the prod sources did: without the
	// copy the clone ranks below it and the election holds the group.
	chs := []database.Chapter{{ID: 0, StartSec: 0, EndSec: 60, Title: "One", Source: chaptersource.Unknown}, {ID: 1, StartSec: 60, EndSec: 120, Title: "Two", Source: chaptersource.Unknown}}
	require.NoError(t, f.s.SaveChaptersForBook("S", chs))

	rep := f.run(t, icParams{Apply: true, GroupIDs: []string{"vg-p"}})
	g := icGroup(t, rep, "vg-p")
	require.Equal(t, icOutcomeApplied, g.Outcome, g.Reason+g.Error)
	clone, err := f.s.GetBookByID(g.CloneBookID)
	require.NoError(t, err)
	require.True(t, clone.IsPrimaryVersion != nil && *clone.IsPrimaryVersion, "the clone is crowned")
	p, err := f.s.GetBookByID("P")
	require.NoError(t, err)
	require.False(t, *p.IsPrimaryVersion, "the dead primary is demoted")
	got, err := f.s.GetChaptersForBook(g.CloneBookID)
	require.NoError(t, err)
	require.Equal(t, chs, got, "the clone carries the source's chapters")
	cloneID := g.CloneBookID

	rep = f.run(t, icParams{Rollback: true, GroupIDs: []string{"vg-p"}})
	require.Equal(t, icOutcomeRolled, icGroup(t, rep, "vg-p").Outcome, icGroup(t, rep, "vg-p").Error)
	p, err = f.s.GetBookByID("P")
	require.NoError(t, err)
	require.True(t, *p.IsPrimaryVersion, "rollback restores the old primary's flag")
	s, err := f.s.GetBookByID("S")
	require.NoError(t, err)
	require.False(t, *s.IsPrimaryVersion)
	require.Equal(t, "organized", *s.LibraryState)
	got, err = f.s.GetChaptersForBook(cloneID)
	require.NoError(t, err)
	require.Empty(t, got, "rollback removes the clone's chapters")
}

// repair finishes a clone applied before the chapter copy existed: the
// clone has no chapters, is not primary, and its record has no prior flags
// (the prod state of 67 groups on 2026-09-24). Repair copies the chapters,
// crowns the clone, and records the flags so rollback still restores them.
func TestITunesClone_RepairFinishesAnOldClone(t *testing.T) {
	f := newICFixture(t)
	dead := filepath.Join(f.root, "Author", "Old Copy", "Old.m4b")
	f.book(t, "P", "vg-p", "Book P", []string{dead})
	require.NoError(t, os.Remove(dead))
	_, err := f.s.ModifyBookFile("P", "P-f0", func(bf *database.BookFile) error {
		bf.Missing = true
		return nil
	})
	require.NoError(t, err)
	f.book(t, "S", "vg-p", "Book P", []string{f.itunes("Book P.m4b")})
	setPrimary := func(id string, v bool) {
		_, err := f.s.ModifyBook(id, func(b *database.Book) error {
			b.IsPrimaryVersion = &v
			return nil
		})
		require.NoError(t, err)
	}
	setPrimary("S", false)
	chs := []database.Chapter{{ID: 0, StartSec: 0, EndSec: 60, Title: "One", Source: chaptersource.Unknown}}
	require.NoError(t, f.s.SaveChaptersForBook("S", chs))

	g := icGroup(t, f.run(t, icParams{Apply: true, GroupIDs: []string{"vg-p"}}), "vg-p")
	require.Equal(t, icOutcomeApplied, g.Outcome, g.Error)
	cloneID := g.CloneBookID

	// Rewind to the pre-fix state.
	require.NoError(t, f.s.SaveChaptersForBook(cloneID, nil))
	setPrimary(cloneID, false)
	setPrimary("P", true)
	run := &icRunner{store: icStore{OpsStore: f.s, ChapterReader: f.s}}
	rec, err := run.loadRecord("vg-p")
	require.NoError(t, err)
	rec.PriorPrimaries = nil
	require.NoError(t, run.saveRecord(rec))

	g = icGroup(t, f.run(t, icParams{Repair: true, GroupIDs: []string{"vg-p"}}), "vg-p")
	require.Equal(t, icOutcomeFixed, g.Outcome, g.Error)
	clone, err := f.s.GetBookByID(cloneID)
	require.NoError(t, err)
	require.True(t, *clone.IsPrimaryVersion, "repair crowns the clone")
	got, err := f.s.GetChaptersForBook(cloneID)
	require.NoError(t, err)
	require.Equal(t, chs, got)
	rec, err = run.loadRecord("vg-p")
	require.NoError(t, err)
	require.Equal(t, "true", rec.PriorPrimaries["P"], "flags recorded as they stood before the hand-off")

	// A second repair is a no-op that still succeeds.
	require.Equal(t, icOutcomeFixed, icGroup(t, f.run(t, icParams{Repair: true, GroupIDs: []string{"vg-p"}}), "vg-p").Outcome)

	g = icGroup(t, f.run(t, icParams{Rollback: true, GroupIDs: []string{"vg-p"}}), "vg-p")
	require.Equal(t, icOutcomeRolled, g.Outcome, g.Error)
	p, err := f.s.GetBookByID("P")
	require.NoError(t, err)
	require.True(t, *p.IsPrimaryVersion, "rollback restores the old primary")

	// Repair without ids refuses; repair and apply are exclusive.
	pl := &Plugin{deps: f.deps}
	_, err = pl.itunesCloneIntoLibrary(context.Background(), icParams{Repair: true}, f.root, &opIDReporter{id: "x"})
	require.ErrorContains(t, err, "group_ids")
	_, err = pl.itunesCloneIntoLibrary(context.Background(), icParams{Repair: true, Apply: true, GroupIDs: []string{"vg-p"}}, f.root, &opIDReporter{id: "x"})
	require.ErrorContains(t, err, "exclusive")
}

func TestITunesClone_DiscoveryUsesFilesInAnyState(t *testing.T) {
	f := newICFixture(t)
	states := []string{"imported", "organized_source", "suspicious", "organized", ""}
	var ids []string
	for i, state := range states {
		id := fmt.Sprintf("source-%d", i)
		gid := "vg-" + id
		ids = append(ids, gid)
		f.book(t, id, gid, id, []string{f.itunes(id + ".m4b")})
		_, err := f.s.ModifyBook(id, func(b *database.Book) error {
			b.LibraryState = &state
			if state == "" {
				b.LibraryState = nil
			}
			b.FilePath = filepath.Join(f.base, "stale", id)
			return nil
		})
		require.NoError(t, err)
	}
	// A stale Missing flag on an existing library sibling still protects it.
	f.book(t, "already", "protected", "Already", []string{f.itunes("already.m4b")})
	f.book(t, "lib", "protected", "Existing", []string{filepath.Join(f.root, "library.m4b")})
	_, err := f.s.ModifyBookFile("lib", "lib-f0", func(row *database.BookFile) error { row.Missing = true; return nil })
	require.NoError(t, err)
	gone := f.itunes("gone.m4b")
	f.book(t, "absent", "absent", "Absent", []string{gone})
	require.NoError(t, os.Remove(gone))
	f.book(t, "outside", "outside", "Outside", []string{filepath.Join(f.base, "newbooks", "title.m4b")})
	preview := f.run(t, icParams{})
	require.Equal(t, len(ids), preview.Candidates, "%+v", preview.Groups)
	for _, id := range ids {
		require.Equal(t, icDecisionClone, icGroup(t, preview, id).Decision)
	}
	applied := f.run(t, icParams{Apply: true, GroupIDs: ids})
	for _, id := range ids {
		g := icGroup(t, applied, id)
		require.Equal(t, icOutcomeApplied, g.Outcome, g.Error)
		clone, err := f.s.GetBookByID(g.CloneBookID)
		require.NoError(t, err)
		require.Equal(t, "organized", derefString(clone.LibraryState))
		require.Equal(t, g.SourceBookID, clone.Title)
	}
	require.Zero(t, f.run(t, icParams{}).Candidates)
}

func TestITunesClone_BestPresentVersionWithoutOrganizedMember(t *testing.T) {
	f := newICFixture(t)
	for _, id := range []string{"other.mp3", "best.m4b", "ghost.m4b"} {
		f.book(t, id, "group", id, []string{f.itunes(id)})
		_, err := f.s.ModifyBook(id, func(b *database.Book) error { state := "imported"; b.LibraryState = &state; return nil })
		require.NoError(t, err)
	}
	require.NoError(t, os.Remove(f.itunes("ghost.m4b")))
	g := icGroup(t, f.run(t, icParams{}), "group")
	require.Equal(t, "best.m4b", g.SourceBookID)
	require.Equal(t, icDecisionClone, g.Decision, g.Error)
}

func TestITunesClone_SingletonGetsGroupAndRollsBack(t *testing.T) {
	f := newICFixture(t)
	f.book(t, "solo", "", "Solo", []string{f.itunes("solo.m4b")})
	_, err := f.s.ModifyBook("solo", func(b *database.Book) error {
		b.VersionGroupID, b.LibraryState, b.IsPrimaryVersion = nil, nil, nil
		return nil
	})
	require.NoError(t, err)
	preview := f.run(t, icParams{})
	require.Len(t, preview.Groups, 1)
	key := preview.Groups[0].GroupID
	require.Equal(t, "book:solo", key)
	ids := []string{key}
	g := icGroup(t, f.run(t, icParams{Apply: true, GroupIDs: ids}), key)
	require.Equal(t, icOutcomeApplied, g.Outcome, g.Error)
	require.NotEmpty(t, g.NewGroupID)
	for _, id := range []string{"solo", g.CloneBookID} {
		b, err := f.s.GetBookByID(id)
		require.NoError(t, err)
		require.Equal(t, g.NewGroupID, derefString(b.VersionGroupID))
	}
	require.Zero(t, f.run(t, icParams{}).Candidates)
	require.Equal(t, icDecisionSkip, icGroup(t, f.run(t, icParams{Apply: true, GroupIDs: ids}), key).Decision)
	require.Equal(t, icOutcomeFixed, icGroup(t, f.run(t, icParams{Repair: true, GroupIDs: ids}), key).Outcome)
	undo := icGroup(t, f.run(t, icParams{Rollback: true, GroupIDs: ids}), key)
	require.Equal(t, icOutcomeRolled, undo.Outcome, undo.Error)
	require.Empty(t, undo.Error)
	b, err := f.s.GetBookByID("solo")
	require.NoError(t, err)
	require.Nil(t, b.VersionGroupID)
	require.Nil(t, b.LibraryState)
	require.Nil(t, b.IsPrimaryVersion)
	require.Equal(t, icDecisionClone, icGroup(t, f.run(t, icParams{}), key).Decision)
}

func TestITunesClone_MissingSiblingsStayOnSource(t *testing.T) {
	f := newICFixture(t)
	paths := []string{f.itunes("01.mp3"), f.itunes("02.mp3"), f.itunes("03.mp3")}
	f.book(t, "S", "group", "Parts", paths)
	require.NoError(t, os.Remove(paths[0]))
	require.NoError(t, os.Remove(paths[2]))
	for _, id := range []string{"S-f0", "S-f1"} {
		_, err := f.s.ModifyBookFile("S", id, func(row *database.BookFile) error { row.Missing = true; return nil })
		require.NoError(t, err)
	}
	preview := f.run(t, icParams{})
	require.Equal(t, 2, preview.MissingRows)
	g := icGroup(t, f.run(t, icParams{Apply: true, GroupIDs: []string{"group"}}), "group")
	require.Equal(t, icOutcomeApplied, g.Outcome, g.Error)
	require.Equal(t, 2, g.MissingRows)
	rows, err := f.s.GetBookFiles(g.CloneBookID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.False(t, rows[0].Missing)
	require.Equal(t, "PID-S1", rows[0].ITunesPersistentID)
	src, err := f.s.GetBookFiles("S")
	require.NoError(t, err)
	require.Len(t, src, 3)
	require.True(t, src[0].Missing)
	require.True(t, src[1].Missing)
	require.Equal(t, "PID-S0", src[0].ITunesPersistentID)
	require.Equal(t, "PID-S2", src[2].ITunesPersistentID)
}

func TestITunesClone_AdoptsOnlyEqualHashesAndRollsBackCreatedFiles(t *testing.T) {
	f := newICFixture(t)
	paths := []string{f.itunes("01.mp3"), f.itunes("02.mp3"), f.itunes("03.mp3")}
	f.book(t, "S", "group", "Parts", paths)
	_, err := f.s.ModifyBookFile("S", "S-f0", func(row *database.BookFile) error { row.ITunesPersistentID = ""; return nil })
	require.NoError(t, err)
	dir := filepath.Join(f.root, "Author", "Parts")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	originals := map[string]string{"01.mp3": "audio-01.mp3", "02.mp3": "other-02.mp3", "02_copy1.mp3": "occupied", "03.mp3": "different size"}
	for name, data := range originals {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644))
	}
	adopted := filepath.Join(dir, "01.mp3")
	before, err := os.Stat(adopted)
	require.NoError(t, err)
	beside := []string{filepath.Join(dir, "02_copy2.mp3"), filepath.Join(dir, "03_copy1.mp3")}
	preview := f.run(t, icParams{})
	require.Equal(t, 1, preview.Adopted)
	require.Equal(t, int64(2*len("audio-02.mp3")), preview.Bytes)
	require.Equal(t, append([]string{adopted}, beside...), icGroup(t, preview, "group").Destinations)
	for _, p := range beside {
		require.NoFileExists(t, p)
	}
	g := icGroup(t, f.run(t, icParams{Apply: true, GroupIDs: []string{"group"}}), "group")
	require.Equal(t, icOutcomeApplied, g.Outcome, g.Error)
	require.Equal(t, "destination_conflict_cloned_beside", g.Reason)
	rec, err := (&icRunner{store: icStore{OpsStore: f.s}}).loadRecord("group")
	require.NoError(t, err)
	require.Len(t, rec.Pairs, 3)
	for _, pair := range rec.Pairs {
		require.Equal(t, pair.ClonePath == adopted, pair.Adopted)
		require.FileExists(t, pair.ClonePath)
	}
	undo := icGroup(t, f.run(t, icParams{Rollback: true, GroupIDs: []string{"group"}}), "group")
	require.Equal(t, icOutcomeRolled, undo.Outcome, undo.Error)
	after, err := os.Stat(adopted)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
	for name, data := range originals {
		got, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		require.Equal(t, data, string(got))
	}
	for _, p := range beside {
		require.NoFileExists(t, p)
	}
}

func TestITunesClone_RefusesDestinationThroughSymlinkIntoITunes(t *testing.T) {
	f := newICFixture(t)
	src := f.itunes("book.m4b")
	f.book(t, "S", "group", "Escape", []string{src})
	require.NoError(t, os.Symlink(filepath.Dir(src), filepath.Join(f.root, "Author")))
	g := icGroup(t, f.run(t, icParams{Apply: true, GroupIDs: []string{"group"}}), "group")
	require.Equal(t, icDecisionSkip, g.Decision)
	require.Contains(t, g.Error, "unsafe clone destination")
	require.NoFileExists(t, f.itunes("Escape/book.m4b"))
}

// A file already at the destination is adopted only when no other book outside
// the trash records it: the clone would be a second entry for the same file.
// The other book's title differs, so the title and ASIN check cannot see it.
func TestITunesClone_SkipsAFileAnotherBookAlreadyRecords(t *testing.T) {
	for name, tc := range map[string]struct {
		trash   bool
		skipped bool
	}{"live owner": {false, true}, "trashed owner": {true, false}} {
		t.Run(name, func(t *testing.T) {
			f := newICFixture(t)
			f.book(t, "S", "group", "Parts", []string{f.itunes("01.mp3")})
			there := filepath.Join(f.root, "Author", "Parts", "01.mp3")
			require.NoError(t, os.MkdirAll(filepath.Dir(there), 0o755))
			require.NoError(t, os.WriteFile(there, []byte("audio-01.mp3"), 0o644))
			f.book(t, "OWNER", "other-group", "Quite Another Title", []string{there})
			if tc.trash {
				_, err := f.s.ModifyBook("OWNER", func(b *database.Book) error { b.MarkedForDeletion = new(true); return nil })
				require.NoError(t, err)
			}
			g := icGroup(t, f.run(t, icParams{Apply: true, GroupIDs: []string{"group"}}), "group")
			if !tc.skipped {
				require.Equal(t, icOutcomeApplied, g.Outcome, g.Error)
				return
			}
			require.Equal(t, "already_in_library", g.Reason, g.Error)
			require.Equal(t, []string{"OWNER"}, g.LibraryCopies)
			require.Empty(t, g.CloneBookID)
		})
	}
}
