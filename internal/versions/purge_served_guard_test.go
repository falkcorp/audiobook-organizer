// file: internal/versions/purge_served_guard_test.go
// guid: 7d2c9e41-5b8a-4f36-a1d0-c4e83b6f9a25

package versions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// The trash purge must never delete a file the version's own live book still
// serves. Trashing the ACTIVE version only flips its status: its files stay
// where the book plays them (book.FilePath and its book_file rows), and 14
// days later the purge deleted them, leaving the book pointing at a missing
// file. These tests run on a real Pebble store with real files and assert on
// the file, the version's status, the result and the journal line.

type servedFixture struct {
	t      *testing.T
	store  *database.PebbleStore
	dir    string // the book's folder
	book   *database.Book
	active string // path book.FilePath names
	logBuf *bytes.Buffer
}

func newServedFixture(t *testing.T) *servedFixture {
	t.Helper()
	store, err := database.NewPebbleStoreInMemory(filepath.Join(t.TempDir(), "pebble"))
	if err != nil {
		t.Fatalf("open pebble: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	// The guard asks BookFilesAtPath, which refuses (fail closed) until the
	// async memdb warmup has published. Without this wait the nightly cleanup
	// logs "purging version failed" and skips, and a test sees neither a purge
	// nor a keep (about 1 run in 6 under GOMAXPROCS=2).
	store.WaitForWarmup()

	dir := filepath.Join(t.TempDir(), "Gotham", "Batman Hush")
	active := filepath.Join(dir, "hush.m4b")
	writeServed(t, active)
	book, err := store.CreateBook(&database.Book{ID: "hush", Title: "Batman: Hush", FilePath: active})
	if err != nil {
		t.Fatalf("create book: %v", err)
	}

	buf := &bytes.Buffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	return &servedFixture{t: t, store: store, dir: dir, book: book, active: active, logBuf: buf}
}

func writeServed(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func onDisk(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (f *servedFixture) version(status string, ingestAgo time.Duration) *database.BookVersion {
	f.t.Helper()
	v, err := f.store.CreateBookVersion(&database.BookVersion{
		BookID: f.book.ID, Status: status, Format: "m4b", Source: "imported",
		IngestDate: time.Now().Add(-ingestAgo),
	})
	if err != nil {
		f.t.Fatalf("create version: %v", err)
	}
	return v
}

func (f *servedFixture) row(versionID, path string, track int) {
	f.t.Helper()
	if err := f.store.CreateBookFile(&database.BookFile{
		BookID: f.book.ID, FilePath: path, VersionID: versionID, TrackNumber: track, Format: "m4b",
	}); err != nil {
		f.t.Fatalf("create book file: %v", err)
	}
}

// trashLikeHandler is the OLD handleTrashVersion body: MarkTrashed, persist,
// and when the version was active, promote the newest alt WITHOUT moving any
// file. The handler swaps first now; this is kept to model the state the old
// flow left (a trashed version whose files the book still served), which the
// purge guard must still refuse to delete.
func (f *servedFixture) trashLikeHandler(id string) {
	f.t.Helper()
	v, err := f.store.GetBookVersion(id)
	if err != nil || v == nil {
		f.t.Fatalf("get version: %v", err)
	}
	wasActive := v.Status == database.BookVersionStatusActive
	MarkTrashed(v, time.Now())
	if err := f.store.UpdateBookVersion(v); err != nil {
		f.t.Fatalf("trash: %v", err)
	}
	if wasActive {
		if err := promoteNewestAltForTest(f.store, f.book.ID); err != nil {
			f.t.Fatalf("promote: %v", err)
		}
	}
}

func (f *servedFixture) status(id string) string {
	f.t.Helper()
	v, err := f.store.GetBookVersion(id)
	if err != nil || v == nil {
		f.t.Fatalf("get version: %v", err)
	}
	return v.Status
}

// afterWindow runs the nightly cleanup 40 days on, well past the 14-day window.
func (f *servedFixture) afterWindow() CleanupResult {
	res, _ := servedCleanup(f.store, time.Now().Add(40*day))
	return res
}

// servedCleanup is the nightly cleanup with the permissive guard and the
// clock passed in. Both the result and the error come back: a run in which a
// read failed (the fail-closed cases) must be seen to have failed, not only to
// have deleted nothing (see requireFailedClosed).
func servedCleanup(store TrashedVersionCleaner, now time.Time) (CleanupResult, error) {
	return cleanupTrashedVersionsAt(context.Background(), store, now, testGuard, true)
}

// requireFailedClosed asserts a run whose read failed: the version is counted
// as failed (not kept, not "cannot tell", not purged), and the error wraps the
// injected cause. A run that deleted nothing for some other reason would not
// pass this.
func requireFailedClosed(t *testing.T, res CleanupResult, err, cause error) {
	t.Helper()
	if res.Failed != 1 || res.Purged != 0 || len(res.Kept) != 0 || len(res.CannotTell) != 0 {
		t.Fatalf("result = %+v, want Failed 1 and nothing purged, kept or cannot-tell", res)
	}
	if err == nil || !errors.Is(err, cause) {
		t.Fatalf("err = %v, want an error wrapping the injected %v", err, cause)
	}
}

func (f *servedFixture) requireKept(res CleanupResult, v *database.BookVersion, paths int) {
	f.t.Helper()
	if res.Purged != 0 {
		f.t.Fatalf("purged %d, want 0", res.Purged)
	}
	if len(res.Kept) != 1 || res.Kept[0].BookID != f.book.ID || res.Kept[0].VersionID != v.ID || len(res.Kept[0].Files) != paths {
		f.t.Fatalf("Kept = %+v, want exactly one entry for book %s version %s with %d path(s)", res.Kept, f.book.ID, v.ID, paths)
	}
	for _, n := range res.Kept[0].Files {
		if n.Reason != KeptReason {
			f.t.Fatalf("Kept path %s has reason %q, want %q", n.Path, n.Reason, KeptReason)
		}
	}
	if got := f.status(v.ID); got != database.BookVersionStatusTrash {
		f.t.Fatalf("status = %s, want trash (not purged)", got)
	}
	// One WARN naming the book, the version, the path count and the reason.
	var warns []string
	for line := range strings.SplitSeq(f.logBuf.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, v.ID) {
			warns = append(warns, line)
		}
	}
	if len(warns) != 1 {
		f.t.Fatalf("got %d WARN lines for the kept version, want 1:\n%s", len(warns), f.logBuf.String())
	}
	for _, want := range []string{f.book.ID, v.ID, "book still serves this file"} {
		if !strings.Contains(warns[0], want) {
			f.t.Errorf("WARN line lacks %q: %s", want, warns[0])
		}
	}
}

func TestPurgeKeepsServedFiles_ActiveVersionTrashedWithAlt(t *testing.T) {
	f := newServedFixture(t)
	v1 := f.version(database.BookVersionStatusActive, 90*day)
	f.row(v1.ID, f.active, 1)
	v2 := f.version(database.BookVersionStatusAlt, 30*day)
	altFile := filepath.Join(VersionSlotDir(f.dir, v2.ID), "hush-alt.m4b")
	writeServed(t, altFile)
	f.row(v2.ID, altFile, 1)

	f.trashLikeHandler(v1.ID)
	if got := f.status(v2.ID); got != database.BookVersionStatusActive {
		t.Fatalf("alt not promoted: %s", got)
	}

	res := f.afterWindow()

	if !onDisk(f.active) {
		t.Fatal("the file book.FilePath names was deleted by the purge")
	}
	if !onDisk(altFile) {
		t.Fatal("the promoted version's file was deleted")
	}
	f.requireKept(res, v1, 1)
}

func TestPurgeKeepsServedFiles_ActiveVersionTrashedAsOnlyVersion(t *testing.T) {
	f := newServedFixture(t)
	v1 := f.version(database.BookVersionStatusActive, 90*day)
	f.row(v1.ID, f.active, 1)

	f.trashLikeHandler(v1.ID)
	res := f.afterWindow()

	if !onDisk(f.active) {
		t.Fatal("the book's only file was deleted by the purge")
	}
	f.requireKept(res, v1, 1)
}

// Rule (b): the path is not book.FilePath, but a book_file row of the book's
// ACTIVE version, or a row with no version, names it.
func TestPurgeKeepsServedFiles_NamedByActiveVersionRowOrUnversionedRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		// servedBy returns the version id the serving row carries.
		servedBy func(activeID string) string
	}{
		{"row of the active version", func(activeID string) string { return activeID }},
		{"row with no version", func(string) string { return "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newServedFixture(t)
			active := f.version(database.BookVersionStatusActive, 10*day)
			f.row(active.ID, f.active, 1)

			trashed := f.version(database.BookVersionStatusAlt, 60*day)
			// In the trashed version's own slot, so only the other rows can serve it.
			shared := filepath.Join(VersionSlotDir(f.dir, trashed.ID), "hush-part2.m4b")
			writeServed(t, shared)
			f.row(tc.servedBy(active.ID), shared, 2)
			f.row(trashed.ID, shared, 1)
			f.trashLikeHandler(trashed.ID)
			res := f.afterWindow()
			if !onDisk(shared) {
				t.Fatal("a file the active version's row names was deleted")
			}
			f.requireKept(res, trashed, 1)
		})
	}
}

// The guard holds on the purge-now path too (handlePurgeVersion calls
// PurgeVersion directly, with no window).
func TestPurgeNowKeepsServedFiles(t *testing.T) {
	f := newServedFixture(t)
	v1 := f.version(database.BookVersionStatusActive, 90*day)
	f.row(v1.ID, f.active, 1)
	f.trashLikeHandler(v1.ID)

	v, _ := f.store.GetBookVersion(v1.ID)
	err := PurgeVersion(f.store, v, testGuard)
	var served *BookServesFilesError
	if !errors.As(err, &served) {
		t.Fatalf("PurgeVersion err = %v, want *BookServesFilesError", err)
	}
	if served.VersionID != v1.ID || served.BookID != f.book.ID || len(served.Paths) != 1 || served.Paths[0] != f.active {
		t.Fatalf("error = %+v", served)
	}
	if !onDisk(f.active) {
		t.Fatal("purge-now deleted the file the book serves")
	}
	if got := f.status(v1.ID); got != database.BookVersionStatusTrash {
		t.Fatalf("status = %s, want trash", got)
	}
}

// Control: a trashed alt whose files are only its own still purges.
func TestPurgeStillPurgesAltVersionsOwnFiles(t *testing.T) {
	f := newServedFixture(t)
	active := f.version(database.BookVersionStatusActive, 10*day)
	f.row(active.ID, f.active, 1)

	alt := f.version(database.BookVersionStatusAlt, 30*day)
	altFile := filepath.Join(VersionSlotDir(f.dir, alt.ID), "hush-alt.m4b")
	writeServed(t, altFile)
	f.row(alt.ID, altFile, 1)
	f.trashLikeHandler(alt.ID)

	res := f.afterWindow()

	if res.Purged != 1 || len(res.Kept) != 0 {
		t.Fatalf("result = %+v, want 1 purged, 0 kept", res)
	}
	if onDisk(altFile) {
		t.Fatal("the alt version's own file survived its purge")
	}
	if !onDisk(f.active) {
		t.Fatal("the active version's file was deleted by purging the alt")
	}
	if got := f.status(alt.ID); got != database.BookVersionStatusInactivePurged {
		t.Fatalf("status = %s, want inactive_purged", got)
	}
}

// Control: a book that is itself in the trash serves nothing, so the purge
// deletes the version's files as before.
func TestPurgeStillPurgesWhenBookItselfTrashed(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark func(b *database.Book)
	}{
		{"marked for deletion", func(b *database.Book) { yes := true; b.MarkedForDeletion = &yes }},
		{"library state deleted", func(b *database.Book) { s := "deleted"; b.LibraryState = &s }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newServedFixture(t)
			v1 := f.version(database.BookVersionStatusActive, 90*day)
			f.row(v1.ID, f.active, 1)
			f.trashLikeHandler(v1.ID)
			if _, err := f.store.ModifyBook(f.book.ID, func(b *database.Book) error { tc.mark(b); return nil }); err != nil {
				t.Fatalf("trash book: %v", err)
			}

			res := f.afterWindow()

			if res.Purged != 1 || len(res.Kept) != 0 {
				t.Fatalf("result = %+v, want 1 purged, 0 kept", res)
			}
			if onDisk(f.active) {
				t.Fatal("a trashed book's version file survived the purge")
			}
			if got := f.status(v1.ID); got != database.BookVersionStatusInactivePurged {
				t.Fatalf("status = %s, want inactive_purged", got)
			}
		})
	}
}

// errPebbleBusy is the injected read failure the fail-closed tests look for in
// the error the cleanup returns.
var errPebbleBusy = errors.New("transient: pebble busy")

// failingVersionsStore makes reading the book's versions fail.
type failingVersionsStore struct {
	*database.PebbleStore
}

func (failingVersionsStore) GetBookVersionsByBookID(string) ([]database.BookVersion, error) {
	return nil, errPebbleBusy
}

// Fail closed: when the guard cannot tell what the book serves, nothing is
// deleted and the version is not purged.
func TestPurgeFailsClosedWhenVersionsCannotBeRead(t *testing.T) {
	f := newServedFixture(t)
	v1 := f.version(database.BookVersionStatusActive, 90*day)
	f.row(v1.ID, f.active, 1)
	f.trashLikeHandler(v1.ID)

	res, err := servedCleanup(failingVersionsStore{f.store}, time.Now().Add(40*day))

	requireFailedClosed(t, res, err, errPebbleBusy)
	if !onDisk(f.active) {
		t.Fatal("a read error let the purge delete the file")
	}
	if got := f.status(v1.ID); got != database.BookVersionStatusTrash {
		t.Fatalf("status = %s, want trash", got)
	}
}

// ---- multi-file books, symlinks, hard links, other books ----

// setBookFilePath re-points the fixture book's FilePath.
func (f *servedFixture) setBookFilePath(p string) {
	f.t.Helper()
	f.book.FilePath = p
	if _, err := f.store.UpdateBook(f.book.ID, f.book); err != nil {
		f.t.Fatalf("update book: %v", err)
	}
}

func (f *servedFixture) requireAllOnDisk(paths ...string) {
	f.t.Helper()
	for _, p := range paths {
		if !onDisk(p) {
			f.t.Fatalf("SERVED FILE DELETED: %s", p)
		}
	}
}

// A multi-file book's FilePath is its containing FOLDER, not a file, so an
// exact match never fires: every track of the trashed active version sits
// inside the folder the book still plays.
func TestPurgeKeepsServedFiles_MultiFileBookFolderFilePath(t *testing.T) {
	for _, withAlt := range []bool{false, true} {
		for _, mode := range []string{"nightly-cleanup", "purge-now"} {
			name := mode + "/only-version"
			if withAlt {
				name = mode + "/with-alt"
			}
			t.Run(name, func(t *testing.T) {
				f := newServedFixture(t)
				f.setBookFilePath(f.dir)
				v1 := f.version(database.BookVersionStatusActive, 90*day)
				p1, p2 := filepath.Join(f.dir, "01.mp3"), filepath.Join(f.dir, "02.mp3")
				writeServed(t, p1)
				writeServed(t, p2)
				f.row(v1.ID, p1, 1)
				f.row(v1.ID, p2, 2)
				var altFile string
				if withAlt {
					v2 := f.version(database.BookVersionStatusAlt, 30*day)
					altFile = filepath.Join(VersionSlotDir(filepath.Dir(f.dir), v2.ID), "alt.m4b")
					writeServed(t, altFile)
					f.row(v2.ID, altFile, 1)
				}
				f.trashLikeHandler(v1.ID)

				if mode == "nightly-cleanup" {
					res := f.afterWindow()
					f.requireAllOnDisk(p1, p2)
					f.requireKept(res, v1, 2)
				} else {
					v, _ := f.store.GetBookVersion(v1.ID)
					var served *BookServesFilesError
					if err := PurgeVersion(f.store, v, testGuard); !errors.As(err, &served) || len(served.Paths) != 2 {
						t.Fatalf("PurgeVersion err = %v, want *BookServesFilesError with 2 paths", err)
					}
					f.requireAllOnDisk(p1, p2)
					if got := f.status(v1.ID); got != database.BookVersionStatusTrash {
						t.Fatalf("status = %s, want trash", got)
					}
				}
				if withAlt {
					f.requireAllOnDisk(altFile)
				}
			})
		}
	}
}

// Control: with a folder FilePath, a trashed alt whose files sit in its
// .versions/ slot (beside or under the folder) is not served and still purges.
func TestPurgeStillPurgesAltSlotFilesOfFolderBook(t *testing.T) {
	for name, slotBase := range map[string]func(dir string) string{
		"slot beside the folder": func(dir string) string { return filepath.Dir(dir) },
		"slot under the folder":  func(dir string) string { return dir },
	} {
		t.Run(name, func(t *testing.T) {
			f := newServedFixture(t)
			f.setBookFilePath(f.dir)
			active := f.version(database.BookVersionStatusActive, 10*day)
			p1 := filepath.Join(f.dir, "01.mp3")
			writeServed(t, p1)
			f.row(active.ID, p1, 1)
			alt := f.version(database.BookVersionStatusAlt, 30*day)
			altFile := filepath.Join(VersionSlotDir(slotBase(f.dir), alt.ID), "alt.m4b")
			writeServed(t, altFile)
			f.row(alt.ID, altFile, 1)
			f.trashLikeHandler(alt.ID)

			res := f.afterWindow()

			if res.Purged != 1 || len(res.Kept) != 0 {
				t.Fatalf("result = %+v, want 1 purged", res)
			}
			if onDisk(altFile) {
				t.Fatal("the alt's own slot file survived its purge")
			}
			f.requireAllOnDisk(p1)
		})
	}
}

// A file of the version's own book outside any .versions/ slot is KEPT even
// when it is neither book.FilePath nor under a folder FilePath. Trashing never
// moves files, and the player streams the book's rows with no version filter,
// so a sibling row outside a slot is still played. Only slot files are purged.
func TestPurgeKeepsNonSlotRowOfSingleFileBook(t *testing.T) {
	f := newServedFixture(t)
	active := f.version(database.BookVersionStatusActive, 10*day)
	f.row(active.ID, f.active, 1)
	alt := f.version(database.BookVersionStatusAlt, 30*day)
	sibling := filepath.Join(f.dir, "hush-alt.m4b")
	writeServed(t, sibling)
	f.row(alt.ID, sibling, 1)
	f.trashLikeHandler(alt.ID)

	res := f.afterWindow()

	f.requireAllOnDisk(sibling, f.active)
	f.requireKept(res, alt, 1)
}

// Stale Book.FilePath (most prod books): FilePath names a file that no longer
// exists and the played file is a _copyN row of the version. Trashing flips the
// version out of "active", so only a rule on the version's own non-slot rows
// keeps it.
func TestPurgeKeepsOwnRows_StaleFilePath(t *testing.T) {
	for _, mode := range []string{"nightly-cleanup", "purge-now"} {
		t.Run(mode, func(t *testing.T) {
			f := newServedFixture(t)
			if err := os.Remove(f.active); err != nil { // FilePath is stale
				t.Fatal(err)
			}
			real := filepath.Join(f.dir, "hush_copy1.m4b")
			writeServed(t, real)
			v1 := f.version(database.BookVersionStatusActive, 90*day)
			f.row(v1.ID, real, 1)
			f.trashLikeHandler(v1.ID)

			if mode == "nightly-cleanup" {
				res := f.afterWindow()
				f.requireAllOnDisk(real)
				f.requireKept(res, v1, 1)
				return
			}
			v, _ := f.store.GetBookVersion(v1.ID)
			var served *BookServesFilesError
			if err := PurgeVersion(f.store, v, testGuard); !errors.As(err, &served) {
				t.Fatalf("PurgeVersion err = %v, want *BookServesFilesError", err)
			}
			f.requireAllOnDisk(real)
		})
	}
}

// Same, multi-file, FilePath a stale folder from before a rename.
func TestPurgeKeepsOwnRows_StaleFolderFilePath(t *testing.T) {
	f := newServedFixture(t)
	f.setBookFilePath(filepath.Join(filepath.Dir(f.dir), "Batman Hush (old name)"))
	v1 := f.version(database.BookVersionStatusActive, 90*day)
	p1, p2 := filepath.Join(f.dir, "01.mp3"), filepath.Join(f.dir, "02.mp3")
	writeServed(t, p1)
	writeServed(t, p2)
	f.row(v1.ID, p1, 1)
	f.row(v1.ID, p2, 2)
	f.trashLikeHandler(v1.ID)

	res := f.afterWindow()

	f.requireAllOnDisk(p1, p2)
	f.requireKept(res, v1, 2)
}

// book.FilePath recorded through a symlinked root; rows recorded with the
// real path (or the other way round).
func TestPurgeKeepsServedFiles_SymlinkedRoot(t *testing.T) {
	f := newServedFixture(t)
	link := filepath.Join(t.TempDir(), "lib-link")
	if err := os.Symlink(f.dir, link); err != nil {
		t.Fatal(err)
	}
	v1 := f.version(database.BookVersionStatusActive, 90*day)
	// The played file sits in the version's slot (a promoted alt), so only the
	// symlinked FilePath serves it once the version is trashed.
	slotFile := filepath.Join(VersionSlotDir(f.dir, v1.ID), "hush.m4b")
	writeServed(t, slotFile)
	f.setBookFilePath(filepath.Join(link, VersionsDirName, v1.ID, "hush.m4b"))
	f.row(v1.ID, slotFile, 1)
	f.trashLikeHandler(v1.ID)

	res := f.afterWindow()

	f.requireAllOnDisk(slotFile)
	f.requireKept(res, v1, 1)
}

// The same file under another name (a hard link) is the same file.
func TestPurgeKeepsServedFiles_HardLink(t *testing.T) {
	f := newServedFixture(t)
	active := f.version(database.BookVersionStatusActive, 10*day)
	f.row(active.ID, f.active, 1)
	alt := f.version(database.BookVersionStatusAlt, 30*day)
	link := filepath.Join(VersionSlotDir(f.dir, alt.ID), "hush-link.m4b")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(f.active, link); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}
	f.row(alt.ID, link, 1) // the trashed version's slot row is a hard link of the played file
	f.trashLikeHandler(alt.ID)

	res := f.afterWindow()

	f.requireAllOnDisk(link, f.active)
	f.requireKept(res, alt, 1)
}

// otherBook creates a second live book at path with one active-version row
// (versioned) or one unversioned row.
func (f *servedFixture) otherBook(id, path string, versioned bool, setFilePath bool) *database.Book {
	f.t.Helper()
	fp := ""
	if setFilePath {
		fp = path
	}
	b, err := f.store.CreateBook(&database.Book{ID: id, Title: "Batman: Year One", FilePath: fp})
	if err != nil {
		f.t.Fatalf("create other book: %v", err)
	}
	vid := ""
	if versioned {
		ov, err := f.store.CreateBookVersion(&database.BookVersion{BookID: id, Status: database.BookVersionStatusActive, Format: "m4b", Source: "imported"})
		if err != nil {
			f.t.Fatal(err)
		}
		vid = ov.ID
	}
	if err := f.store.CreateBookFile(&database.BookFile{BookID: id, FilePath: path, VersionID: vid, TrackNumber: 1, Format: "m4b"}); err != nil {
		f.t.Fatal(err)
	}
	return b
}

// trashedAltNaming trashes an alt of the fixture book whose row names path.
// altWithSlotFile creates the fixture's active version and an alt whose single
// row names name inside the alt's OWN slot (.versions/{alt}/), and returns the
// alt and the file's path. Nothing is trashed yet.
func (f *servedFixture) altWithSlotFile(name string) (*database.BookVersion, string) {
	f.t.Helper()
	active := f.version(database.BookVersionStatusActive, 10*day)
	f.row(active.ID, f.active, 1)
	v := f.version(database.BookVersionStatusAlt, 30*day)
	path := filepath.Join(VersionSlotDir(f.dir, v.ID), name)
	writeServed(f.t, path)
	f.row(v.ID, path, 1)
	return v, path
}

func (f *servedFixture) trashedAltNaming(path string) *database.BookVersion {
	f.t.Helper()
	active := f.version(database.BookVersionStatusActive, 10*day)
	f.row(active.ID, f.active, 1)
	v := f.version(database.BookVersionStatusAlt, 30*day)
	f.row(v.ID, path, 1)
	f.trashLikeHandler(v.ID)
	return v
}

// Deluge and import folders are shared: a file another LIVE book serves is
// kept, whichever way that book names it.
func TestPurgeKeepsServedFiles_ServedByAnotherLiveBook(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(f *servedFixture, shared string)
	}{
		{"FilePath and active-version row", func(f *servedFixture, shared string) { f.otherBook("other", shared, true, true) }},
		{"active-version row only", func(f *servedFixture, shared string) { f.otherBook("other", shared, true, false) }},
		{"unversioned row only", func(f *servedFixture, shared string) { f.otherBook("other", shared, false, false) }},
		{"FilePath is the containing folder", func(f *servedFixture, shared string) {
			if _, err := f.store.CreateBook(&database.Book{ID: "other", Title: "Batman: Year One", FilePath: filepath.Dir(shared)}); err != nil {
				f.t.Fatal(err)
			}
		}},
	} {
		for _, mode := range []string{"nightly-cleanup", "purge-now"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				f := newServedFixture(t)
				shared := filepath.Join(t.TempDir(), "deluge", "shared.m4b")
				writeServed(t, shared)
				tc.make(f, shared)
				v := f.trashedAltNaming(shared)
				// The own book's non-slot rows are always kept; trash it so only
				// the other-book rules can serve the file.
				f.trashBook()

				if mode == "nightly-cleanup" {
					res := f.afterWindow()
					f.requireAllOnDisk(shared)
					f.requireKept(res, v, 1)
					return
				}
				got, _ := f.store.GetBookVersion(v.ID)
				var served *BookServesFilesError
				if err := PurgeVersion(f.store, got, testGuard); !errors.As(err, &served) {
					t.Fatalf("PurgeVersion err = %v, want *BookServesFilesError", err)
				}
				f.requireAllOnDisk(shared)
			})
		}
	}
}

// Another book that is itself trashed, or names the file only through a
// trashed or purged version, does not serve it: the guard does not hold the
// version back, it still purges (Purged 1, nothing in Kept).
//
// What the purge does with the FILE differs from the hotfix this test came in
// with, on purpose: that hotfix deleted it, but a trashed book is restorable and
// wants its audio back, and a row that still names the path is an owner (the
// rule the book purge applies, see otherOwnerOf). So the file stays on disk, the
// version ends purged, and the file is reported as kept on the version and in
// CleanupResult.KeptFiles, with the version's other files removed.
func TestPurgeStillPurgesWhenOtherBookDoesNotServe(t *testing.T) {
	for name, setup := range map[string]func(f *servedFixture, shared string){
		"other book trashed": func(f *servedFixture, shared string) {
			f.otherBook("other", shared, true, true)
			if _, err := f.store.ModifyBook("other", func(b *database.Book) error { yes := true; b.MarkedForDeletion = &yes; return nil }); err != nil {
				f.t.Fatal(err)
			}
		},
		"other book names it through a purged version": func(f *servedFixture, shared string) {
			if _, err := f.store.CreateBook(&database.Book{ID: "other", Title: "Batman: Year One"}); err != nil {
				f.t.Fatal(err)
			}
			ov, err := f.store.CreateBookVersion(&database.BookVersion{BookID: "other", Status: database.BookVersionStatusActive, Format: "m4b", Source: "imported"})
			if err != nil {
				f.t.Fatal(err)
			}
			if err := f.store.CreateBookFile(&database.BookFile{BookID: "other", FilePath: shared, VersionID: ov.ID, TrackNumber: 1}); err != nil {
				f.t.Fatal(err)
			}
			ov.Status = database.BookVersionStatusInactivePurged
			if err := f.store.UpdateBookVersion(ov); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newServedFixture(t)
			v, shared := f.altWithSlotFile("shared.m4b") // in the version's real slot
			setup(f, shared)
			f.trashLikeHandler(v.ID)

			res := f.afterWindow()

			if res.Purged != 1 || len(res.Kept) != 0 || !onDisk(shared) {
				t.Fatalf("result = %+v, shared on disk = %v, want purged with the shared file left alone", res, onDisk(shared))
			}
			if len(res.KeptFiles) != 1 || res.KeptFiles[0].VersionID != v.ID || len(res.KeptFiles[0].Files) != 1 || res.KeptFiles[0].Files[0].Path != shared {
				t.Fatalf("KeptFiles = %+v, want the shared file reported as kept for version %s", res.KeptFiles, v.ID)
			}
		})
	}
}

// failingAtPathStore makes the other-books lookup fail.
type failingAtPathStore struct {
	*database.PebbleStore
	err error
}

func (s failingAtPathStore) BookFilesAtPath(string) ([]database.BookFile, error) { return nil, s.err }

type failingByFilePathStore struct{ *database.PebbleStore }

func (failingByFilePathStore) GetBookByFilePath(string) (*database.Book, error) {
	return nil, errPebbleBusy
}

// Fail closed: when the guard cannot tell whether another book serves a file,
// nothing is deleted and the version is not purged.
func TestPurgeFailsClosedWhenOtherBooksCannotBeRead(t *testing.T) {
	rowErr := fmt.Errorf("transient: %w", errPebbleBusy)
	for name, tc := range map[string]struct {
		wrap  func(*database.PebbleStore) TrashedVersionCleaner
		cause error
	}{
		"index unavailable": {func(s *database.PebbleStore) TrashedVersionCleaner {
			return failingAtPathStore{s, database.ErrBookFilesAtPathUnavailable}
		}, database.ErrBookFilesAtPathUnavailable},
		"row lookup error": {func(s *database.PebbleStore) TrashedVersionCleaner {
			return failingAtPathStore{s, rowErr}
		}, rowErr},
		"book-by-path error": {func(s *database.PebbleStore) TrashedVersionCleaner { return failingByFilePathStore{s} }, errPebbleBusy},
	} {
		t.Run(name, func(t *testing.T) {
			f := newServedFixture(t)
			v, own := f.altWithSlotFile("alt.m4b")
			f.trashLikeHandler(v.ID)

			res, err := servedCleanup(tc.wrap(f.store), time.Now().Add(40*day))

			requireFailedClosed(t, res, err, tc.cause)
			f.requireAllOnDisk(own, f.active)
			if got := f.status(v.ID); got != database.BookVersionStatusTrash {
				t.Fatalf("status = %s, want trash", got)
			}
		})
	}
}

// trashBook soft-deletes the fixture book.
func (f *servedFixture) trashBook() {
	f.t.Helper()
	if _, err := f.store.ModifyBook(f.book.ID, func(b *database.Book) error { yes := true; b.MarkedForDeletion = &yes; return nil }); err != nil {
		f.t.Fatalf("trash book: %v", err)
	}
}

// A trashed own book serves nothing itself, but a file ANOTHER live book
// serves is still kept.
func TestPurgeKeepsFileAnotherLiveBookServes_WhenOwnBookTrashed(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(f *servedFixture, shared string)
	}{
		{"row of its active version", func(f *servedFixture, shared string) { f.otherBook("other", shared, true, false) }},
		{"FilePath is the file", func(f *servedFixture, shared string) { f.otherBook("other", shared, true, true) }},
		{"FilePath is a folder two levels up", func(f *servedFixture, shared string) {
			if _, err := f.store.CreateBook(&database.Book{ID: "other", Title: "Batman: Year One", FilePath: filepath.Dir(filepath.Dir(shared))}); err != nil {
				f.t.Fatal(err)
			}
		}},
	} {
		for _, mode := range []string{"nightly-cleanup", "purge-now"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				f := newServedFixture(t)
				shared := filepath.Join(t.TempDir(), "deluge", "torrent", "shared.m4b")
				writeServed(t, shared)
				tc.make(f, shared)
				v := f.trashedAltNaming(shared)
				f.trashBook()

				if mode == "nightly-cleanup" {
					res := f.afterWindow()
					f.requireAllOnDisk(shared)
					f.requireKept(res, v, 1)
					return
				}
				got, _ := f.store.GetBookVersion(v.ID)
				var served *BookServesFilesError
				if err := PurgeVersion(f.store, got, testGuard); !errors.As(err, &served) {
					t.Fatalf("PurgeVersion err = %v, want *BookServesFilesError", err)
				}
				f.requireAllOnDisk(shared)
			})
		}
	}
}

// Control: a trashed own book with no other owner of the file purges normally,
// even when its own FilePath and active row name the file.
func TestPurgeStillPurgesWhenOwnBookTrashedAndNoOtherOwner(t *testing.T) {
	f := newServedFixture(t)
	v1 := f.version(database.BookVersionStatusActive, 90*day)
	f.row(v1.ID, f.active, 1)
	f.trashLikeHandler(v1.ID)
	f.trashBook()
	// A live book elsewhere that does not name the file must not matter.
	other := filepath.Join(t.TempDir(), "elsewhere", "other.m4b")
	writeServed(t, other)
	f.otherBook("other", other, true, true)

	res := f.afterWindow()

	if res.Purged != 1 || len(res.Kept) != 0 || onDisk(f.active) {
		t.Fatalf("result = %+v, file on disk = %v, want purged and deleted", res, onDisk(f.active))
	}
}

// The other-book folder check walks every ancestor, not just the parent.
func TestPurgeKeepsFile_WhenAnotherBookFolderIsAnyAncestor(t *testing.T) {
	for _, levels := range []int{1, 2, 3} {
		for _, mode := range []string{"nightly-cleanup", "purge-now"} {
			t.Run(fmt.Sprintf("%d levels up/%s", levels, mode), func(t *testing.T) {
				f := newServedFixture(t)
				base := filepath.Join(t.TempDir(), "Gotham")
				deep := filepath.Join(base, "A", "B", "C")
				shared := filepath.Join(deep, "shared.m4b")
				writeServed(t, shared)
				folder := deep
				for i := 1; i < levels; i++ {
					folder = filepath.Dir(folder)
				}
				if _, err := f.store.CreateBook(&database.Book{ID: "other", Title: "Batman: Year One", FilePath: folder}); err != nil {
					t.Fatal(err)
				}
				v := f.trashedAltNaming(shared)
				f.trashBook() // only the other-book rules may serve it

				if mode == "nightly-cleanup" {
					res := f.afterWindow()
					f.requireAllOnDisk(shared)
					f.requireKept(res, v, 1)
					return
				}
				got, _ := f.store.GetBookVersion(v.ID)
				var served *BookServesFilesError
				if err := PurgeVersion(f.store, got, testGuard); !errors.As(err, &served) {
					t.Fatalf("PurgeVersion err = %v, want *BookServesFilesError", err)
				}
				f.requireAllOnDisk(shared)
			})
		}
	}
}

// The ancestor walk stops at the library root (a book at the root would claim
// everything) and does not reach through a .versions/ slot.
func TestPurgeAncestorWalkStops(t *testing.T) {
	t.Run("library root", func(t *testing.T) {
		f := newServedFixture(t)
		root := t.TempDir()
		prev := libroot.Dir()
		config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(root) })
		t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })
		shared := filepath.Join(root, "Gotham", "shared.m4b")
		writeServed(t, shared)
		if _, err := f.store.CreateBook(&database.Book{ID: "rootbook", Title: "Batman: Year One", FilePath: root}); err != nil {
			t.Fatal(err)
		}
		f.trashedAltNaming(shared)
		f.trashBook() // only the other-book rules may serve it

		res := f.afterWindow()

		if res.Purged != 1 || onDisk(shared) {
			t.Fatalf("result = %+v, on disk = %v: a book at the library root must not claim every file", res, onDisk(shared))
		}
	})
	t.Run("versions slot", func(t *testing.T) {
		f := newServedFixture(t)
		v, shared := f.altWithSlotFile("alt.m4b") // in the version's real slot
		// Another live book's FilePath is the folder holding the .versions/ dir.
		if _, err := f.store.CreateBook(&database.Book{ID: "other", Title: "Batman: Year One", FilePath: f.dir}); err != nil {
			t.Fatal(err)
		}
		f.trashLikeHandler(v.ID)

		res := f.afterWindow()

		if res.Purged != 1 || onDisk(shared) {
			t.Fatalf("result = %+v, on disk = %v: a slot file is not served by the folder above .versions/", res, onDisk(shared))
		}
	})
}

// failingAtPathPrefixStore fails GetBookByFilePath for one path only.
type failingAtPathPrefixStore struct {
	*database.PebbleStore
	path string
}

func (s failingAtPathPrefixStore) GetBookByFilePath(p string) (*database.Book, error) {
	if p == s.path {
		return nil, errPebbleBusy
	}
	return s.PebbleStore.GetBookByFilePath(p)
}

// Fail closed on a read error at a distant ancestor.
func TestPurgeFailsClosedOnAncestorReadError(t *testing.T) {
	f := newServedFixture(t)
	deep := filepath.Join(t.TempDir(), "Gotham", "A", "B")
	shared := filepath.Join(deep, "shared.m4b")
	writeServed(t, shared)
	v := f.trashedAltNaming(shared)
	f.trashBook() // only the other-book rules may serve it

	res, err := servedCleanup(failingAtPathPrefixStore{f.store, canonPath(filepath.Dir(deep))}, time.Now().Add(40*day))

	requireFailedClosed(t, res, err, errPebbleBusy)
	f.requireAllOnDisk(shared)
	if got := f.status(v.ID); got != database.BookVersionStatusTrash {
		t.Fatalf("status = %s, want trash", got)
	}
}

// The player streams a live book's rows whatever their version's status, so a
// row of an ALT (or any non-trashed, non-purged) version of another book keeps
// the file.
func TestPurgeKeepsFile_NamedByAnotherBooksAltVersionRow(t *testing.T) {
	for _, status := range []string{
		database.BookVersionStatusAlt,
		database.BookVersionStatusPending,
		database.BookVersionStatusBlockedForRedownload,
	} {
		t.Run(status, func(t *testing.T) {
			f := newServedFixture(t)
			shared := filepath.Join(t.TempDir(), "deluge", "shared.m4b")
			writeServed(t, shared)
			if _, err := f.store.CreateBook(&database.Book{ID: "other", Title: "Batman: Year One"}); err != nil {
				t.Fatal(err)
			}
			ov, err := f.store.CreateBookVersion(&database.BookVersion{BookID: "other", Status: status, Format: "m4b", Source: "imported"})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.store.CreateBookFile(&database.BookFile{BookID: "other", FilePath: shared, VersionID: ov.ID, TrackNumber: 1}); err != nil {
				t.Fatal(err)
			}
			v := f.trashedAltNaming(shared)
			f.trashBook() // only the other-book rules may serve it

			res := f.afterWindow()

			f.requireAllOnDisk(shared)
			f.requireKept(res, v, 1)
		})
	}
}

// A .versions directory that is not THIS version's slot (a copied library tree
// in an import folder) is no slot: the version's row there is a file the book
// plays, whatever a stale FilePath says.
func TestPurgeKeepsOwnRow_UnderForeignVersionsDir(t *testing.T) {
	f := newServedFixture(t)
	if err := os.Remove(f.active); err != nil { // FilePath is stale
		t.Fatal(err)
	}
	real := filepath.Join(t.TempDir(), "deluge", "Library Backup", VersionsDirName, "01OLD", "hush.m4b")
	writeServed(t, real)
	v1 := f.version(database.BookVersionStatusActive, 90*day)
	f.row(v1.ID, real, 1)
	f.trashLikeHandler(v1.ID)

	res := f.afterWindow()

	f.requireAllOnDisk(real)
	f.requireKept(res, v1, 1)
}

// The version's slot directory is a symlink out to the book's folder: the row
// path has .versions/{id} in it, but os.Remove would follow the link and delete
// the real played file. Not a slot.
func TestPurgeKeepsOwnRow_SymlinkedSlotDirEscapes(t *testing.T) {
	f := newServedFixture(t)
	if err := os.Remove(f.active); err != nil { // FilePath is stale
		t.Fatal(err)
	}
	real := filepath.Join(f.dir, "hush_copy1.m4b")
	writeServed(t, real)
	v1 := f.version(database.BookVersionStatusActive, 90*day)
	slot := VersionSlotDir(f.dir, v1.ID)
	if err := os.MkdirAll(filepath.Dir(slot), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.dir, slot); err != nil {
		t.Fatal(err)
	}
	f.row(v1.ID, filepath.Join(slot, "hush_copy1.m4b"), 1)
	f.trashLikeHandler(v1.ID)

	res := f.afterWindow()

	f.requireAllOnDisk(real)
	// Two kept paths: the row through the link, and the slot link itself (the
	// slot walk reports a symlinked slot directory as one entry).
	f.requireKept(res, v1, 2)
}

// A live own book's slot file that another live book plays through an alt
// version's row is kept.
func TestPurgeKeepsSlotFile_ServedByOtherBookWhileOwnBookLive(t *testing.T) {
	f := newServedFixture(t)
	v, slotFile := f.altWithSlotFile("alt.m4b")
	if _, err := f.store.CreateBook(&database.Book{ID: "other", Title: "Batman: Year One"}); err != nil {
		t.Fatal(err)
	}
	ov, err := f.store.CreateBookVersion(&database.BookVersion{BookID: "other", Status: database.BookVersionStatusAlt, Format: "m4b", Source: "imported"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateBookFile(&database.BookFile{BookID: "other", FilePath: slotFile, VersionID: ov.ID, TrackNumber: 1}); err != nil {
		t.Fatal(err)
	}
	f.trashLikeHandler(v.ID)

	res := f.afterWindow()

	f.requireAllOnDisk(slotFile)
	f.requireKept(res, v, 1)
}

// When none of the files the book serves exists on disk (FilePath gone, no row
// of the active version on disk) the guard has nothing to compare against, and
// the purge refuses instead of treating "nothing served" as the answer: the
// state the twin-path swap left, where the only copy had been moved into the
// trashed version's slot. The trashed version stays in the trash, restorable,
// and its file stays on disk.
func TestPurgeRefusesWhenNothingTheBookServesExists(t *testing.T) {
	for _, mode := range []string{"purge", "nightly-cleanup"} {
		t.Run(mode, func(t *testing.T) {
			f := newServedFixture(t)
			if err := os.Remove(f.active); err != nil { // the file FilePath names is gone
				t.Fatal(err)
			}
			v := f.version(database.BookVersionStatusAlt, 30*day)
			slotFile := filepath.Join(VersionSlotDir(f.dir, v.ID), "hush-alt.m4b")
			writeServed(t, slotFile)
			f.row(v.ID, slotFile, 1)
			// A trashed version, with no other version active: the book's
			// active rows are none.
			f.trashLikeHandler(v.ID)

			var res CleanupResult
			if mode == "purge" {
				ver, _ := f.store.GetBookVersion(v.ID)
				err := PurgeVersion(f.store, ver, testGuard)
				var ns *NothingServedError
				if !errors.Is(err, ErrPurgeNothingServed) || !errors.As(err, &ns) || !strings.Contains(err.Error(), "serves nothing that exists on disk") {
					t.Fatalf("PurgeVersion err = %v, want a *NothingServedError saying the book serves nothing that exists", err)
				}
				if errors.Is(err, ErrPurgeCannotTell) {
					t.Fatalf("PurgeVersion err = %v matches ErrPurgeCannotTell: it is the book's path that is wrong, not a drive", err)
				}
				if ns.BookPath != f.active || len(ns.Files) == 0 || ns.Files[0].Path != f.active {
					t.Errorf("NothingServedError path = %q files = %+v, want the book's path %s first", ns.BookPath, ns.Files, f.active)
				}
			} else {
				res = f.afterWindow()
				if res.Purged != 0 || len(res.NothingServed) != 1 || res.NothingServed[0].VersionID != v.ID {
					t.Fatalf("result = %+v, want nothing purged and the version listed under NothingServed", res)
				}
				if len(res.CannotTell) != 0 || res.Failed != 0 {
					t.Fatalf("result = %+v, want it filed under NothingServed only, not CannotTell or Failed", res)
				}
				if got := res.NothingServed[0]; got.BookPath != f.active || got.BookID != f.book.ID {
					t.Errorf("NothingServed entry = %+v, want the book %s and its path %s", got, f.book.ID, f.active)
				}
			}
			if !onDisk(slotFile) {
				t.Fatal("the trashed version's file was deleted although nothing the book serves exists")
			}
			if got := f.status(v.ID); got != database.BookVersionStatusTrash {
				t.Fatalf("status = %s, want trash (restorable)", got)
			}
		})
	}
}

// The control for the test above: the same trashed version is purged once the
// book serves a file that exists.
func TestPurgeProceedsWhenTheBookServesAFileThatExists(t *testing.T) {
	f := newServedFixture(t)
	v := f.version(database.BookVersionStatusAlt, 30*day)
	slotFile := filepath.Join(VersionSlotDir(f.dir, v.ID), "hush-alt.m4b")
	writeServed(t, slotFile)
	f.row(v.ID, slotFile, 1)
	f.trashLikeHandler(v.ID)

	ver, _ := f.store.GetBookVersion(v.ID)
	if err := PurgeVersion(f.store, ver, testGuard); err != nil {
		t.Fatal(err)
	}
	if onDisk(slotFile) {
		t.Error("the trashed version's own file survived")
	}
	if !onDisk(f.active) {
		t.Error("the file the book plays was deleted")
	}
}
