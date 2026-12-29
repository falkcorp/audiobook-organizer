// file: internal/scanner/left_alone_test.go
// guid: bbe99036-a0cb-473a-87ad-0a77df35d4a7

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	"github.com/stretchr/testify/require"
)

// leftAloneFixture is a library with one listed book outside the import folder and
// a copy of its file inside, which every scan leaves alone.
type leftAloneFixture struct {
	copyFixture
	svc      *ScanService
	in       string
	original string
	owner    string
	author   int
	copied   string
}

func newLeftAloneFixture(t *testing.T) *leftAloneFixture {
	t.Helper()
	f := &leftAloneFixture{copyFixture: newCopyFixture(t)}
	f.in = filepath.Join(f.root, "in")
	f.original = f.audio(t, "library/Hush/Hush.mp3", "Hush", "the whole of Hush")
	f.copied = f.audio(t, "in/Hush/Hush.mp3", "Hush", "the whole of Hush")
	author, err := f.store.CreateAuthor("Jeph Loeb")
	require.NoError(t, err)
	f.author = author.ID
	f.owner = f.own(t, database.Book{AuthorID: &author.ID}, f.original)
	roots.SeedForTest(t, roots.ImportRoot{ID: 1, Path: f.in, Enabled: true})
	f.svc = NewScanService(f.store)
	return f
}

// audio writes a tagged file that is old enough to be read at once.
func (f *leftAloneFixture) audio(t *testing.T, rel, album, content string) string {
	t.Helper()
	p := f.put(t, rel, string(id3Frames([2]string{"TALB", album}, [2]string{"TIT2", album}))+content)
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(p, old, old))
	return p
}

func (f *leftAloneFixture) walk(t *testing.T, req ScanRequest) FastScanResult {
	t.Helper()
	r, err := f.svc.PerformFastScan(t.Context(), &req, logger.New("test"))
	require.NoError(t, err)
	return r
}

// scan walks and reads everything the walk queued.
func (f *leftAloneFixture) scan(t *testing.T, ctx context.Context) FastScanResult {
	t.Helper()
	r := f.walk(t, ScanRequest{})
	f.drain(t, ctx, r.IDs)
	return r
}

func (f *leftAloneFixture) drain(t *testing.T, ctx context.Context, ids []string) {
	t.Helper()
	var state PendingProgress
	err := DrainPending(ctx, f.store, "run", ids, &state, func(string) error { return nil }, func(b PendingBatch) error {
		return f.svc.ProcessPending(ctx, &ScanRequest{}, logger.New("test"), b)
	})
	if ctx.Err() == nil {
		require.NoError(t, err)
	}
}

func (f *leftAloneFixture) notes(t *testing.T) map[string]database.ScanLeftAlone {
	t.Helper()
	n, err := f.store.ListScanLeftAlone(t.Context())
	require.NoError(t, err)
	return n
}

// purge deletes a book for good, its records first.
func (f *leftAloneFixture) purge(t *testing.T, id string) {
	t.Helper()
	rows, err := f.store.GetBookFiles(id)
	require.NoError(t, err)
	for _, r := range rows {
		require.NoError(t, f.store.DeleteBookFile(r.ID))
	}
	require.NoError(t, f.store.DeleteBook(id))
}

func (f *leftAloneFixture) change(t *testing.T, id string, change func(*database.Book)) {
	t.Helper()
	_, err := f.store.ModifyBook(id, func(b *database.Book) error { change(b); return nil })
	require.NoError(t, err)
}

func TestLeftAlone_TheSecondScanDoesNotReadTheFolderAgain(t *testing.T) {
	f := newLeftAloneFixture(t)
	first := f.scan(t, t.Context())
	require.Equal(t, 1, first.PendingFolders)
	require.Zero(t, first.LeftAloneFolders)
	require.Equal(t, []string{"Hush.mp3"}, f.notes(t)[filepath.Dir(f.copied)].Files)

	second := f.scan(t, t.Context())
	require.Zero(t, second.PendingFolders, "the copy was queued again")
	require.Zero(t, second.New)
	require.Equal(t, 1, second.LeftAloneFolders)
	require.Equal(t, 1, second.LeftAloneFiles)
	row, err := f.store.GetBookByFilePath(f.copied)
	require.NoError(t, err)
	require.Nil(t, row, "the copy came in as a book")
}

func TestLeftAlone_AnythingTheDecisionRestedOnReadsTheFolderAgain(t *testing.T) {
	yes := true
	for name, change := range map[string]func(t *testing.T, f *leftAloneFixture){
		"a new file": func(t *testing.T, f *leftAloneFixture) { f.audio(t, "in/Hush/Robin.mp3", "Robin", "another book") },
		"the file has another size": func(t *testing.T, f *leftAloneFixture) {
			f.audio(t, "in/Hush/Hush.mp3", "Hush", "the whole of Hush, again")
		},
		"the file has another time": func(t *testing.T, f *leftAloneFixture) {
			at := time.Now().Add(-24 * time.Hour)
			require.NoError(t, os.Chtimes(f.copied, at, at))
		},
		"the book is trashed": func(t *testing.T, f *leftAloneFixture) {
			f.change(t, f.owner, func(b *database.Book) { b.MarkedForDeletion = &yes })
		},
		"the book is hidden": func(t *testing.T, f *leftAloneFixture) {
			f.change(t, f.owner, func(b *database.Book) { b.IsPrimaryVersion = new(false) })
		},
		"the book is merged": func(t *testing.T, f *leftAloneFixture) {
			f.change(t, f.owner, func(b *database.Book) { b.MergedIntoBookID = new("other") })
		},
		"the book has another title": func(t *testing.T, f *leftAloneFixture) {
			f.change(t, f.owner, func(b *database.Book) { b.Title = "Knightfall" })
		},
		"the author has another name": func(t *testing.T, f *leftAloneFixture) {
			require.NoError(t, f.store.UpdateAuthorName(f.author, "Jeph Loeb Jr."))
		},
		"the book is purged":      func(t *testing.T, f *leftAloneFixture) { f.purge(t, f.owner) },
		"the book's file is gone": func(t *testing.T, f *leftAloneFixture) { require.NoError(t, os.Remove(f.original)) },
		"the book gained a file": func(t *testing.T, f *leftAloneFixture) {
			require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: f.owner, FilePath: filepath.Join(f.root, "library/Hush/2.mp3"), TrackNumber: 2}))
		},
		"another version is listed": func(t *testing.T, f *leftAloneFixture) {
			f.change(t, f.owner, func(b *database.Book) { b.VersionGroupID = new("group") })
		},
		"an import path": func(t *testing.T, f *leftAloneFixture) {
			roots.SeedForTest(t, roots.ImportRoot{ID: 1, Path: f.in, Enabled: true}, roots.ImportRoot{ID: 2, Path: t.TempDir(), Enabled: true})
		},
		"a setting": func(t *testing.T, _ *leftAloneFixture) {
			config.SetForTest(func(c *config.Config) { c.MinBookSizeBytes = 1 })
		},
		"older rules": func(t *testing.T, f *leftAloneFixture) {
			f.rewrite(t, func(n *database.ScanLeftAlone) { n.Rules = "older" })
		},
		"a note past its age": func(t *testing.T, f *leftAloneFixture) {
			f.rewrite(t, func(n *database.ScanLeftAlone) {
				n.JudgedAt = time.Now().Add(-leftAloneMaxAge - leftAloneSpread*24*time.Hour)
			})
		},
		"a lost note": func(t *testing.T, f *leftAloneFixture) {
			require.NoError(t, f.store.DeleteScanLeftAlone(t.Context(), filepath.Dir(f.copied)))
		},
		"an unreadable note": func(t *testing.T, f *leftAloneFixture) {
			require.NoError(t, f.store.SetRaw("scan_left_alone:"+database.ScanPendingID(filepath.Dir(f.copied)), []byte("{")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLeftAloneFixture(t)
			f.scan(t, t.Context())
			require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders)
			change(t, f)
			require.Equal(t, 1, f.walk(t, ScanRequest{}).PendingFolders, "the folder was not queued")
		})
	}
}

func (f *leftAloneFixture) rewrite(t *testing.T, change func(*database.ScanLeftAlone)) {
	t.Helper()
	for _, n := range f.notes(t) {
		change(&n)
		require.NoError(t, f.store.PutScanLeftAlone(t.Context(), n))
	}
}

// A file removed from a folder where another is left alone.
func TestLeftAlone_ARemovedFile(t *testing.T) {
	f := newLeftAloneFixture(t)
	second := f.audio(t, "in/Hush/Hush copy.mp3", "Hush", "the whole of Hush")
	f.scan(t, t.Context())
	require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders)
	require.NoError(t, os.Remove(second))
	require.Equal(t, 1, f.walk(t, ScanRequest{}).PendingFolders)
}

// The files of a trashed book are left alone until the book is restored.
func TestLeftAlone_ARestoredBook(t *testing.T) {
	f := newLeftAloneFixture(t)
	yes := true
	mine := f.audio(t, "in/Robin/Robin.mp3", "Robin", "Robin's year one")
	id := f.own(t, database.Book{Title: "Robin", MarkedForDeletion: &yes}, mine)
	f.scan(t, t.Context())
	require.Contains(t, f.notes(t), filepath.Dir(mine))
	require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders)

	f.change(t, id, func(b *database.Book) { b.MarkedForDeletion = nil })
	require.Equal(t, []string{database.ScanPendingID(filepath.Dir(mine))}, f.walk(t, ScanRequest{}).IDs)
}

// When the listed book is gone for good, its copy comes in with the next scan.
func TestLeftAlone_ThePurgedBooksCopyIsImported(t *testing.T) {
	f := newLeftAloneFixture(t)
	f.scan(t, t.Context())
	f.purge(t, f.owner)
	require.NoError(t, os.Remove(f.original))
	f.scan(t, t.Context())
	row, err := f.store.GetBookByFilePath(f.copied)
	require.NoError(t, err)
	require.NotNil(t, row, "the only copy left was not imported")
	require.Empty(t, f.notes(t), "the note outlived the decision")
}

func TestLeftAlone_AFullOrNamedScanReadsTheFolder(t *testing.T) {
	f := newLeftAloneFixture(t)
	f.scan(t, t.Context())
	require.Equal(t, 1, f.walk(t, ScanRequest{ForceUpdate: new(true)}).PendingFolders)
	require.Equal(t, 1, f.walk(t, ScanRequest{FolderPath: &f.in}).PendingFolders)
}

// Without a decision on every file there is no note.
func TestLeftAlone_NothingUnfinishedIsNoted(t *testing.T) {
	t.Run("a busy file", func(t *testing.T) {
		f := newLeftAloneFixture(t)
		old := scanLockWait
		scanLockWait = 50 * time.Millisecond
		t.Cleanup(func() { scanLockWait = old })
		mine := f.audio(t, "in/Hush/Robin.mp3", "Robin", "Robin's year one")
		id := f.own(t, database.Book{Title: "Robin"}, mine)
		hold, err := scanlock.Books.LockSet(t.Context(), []string{id})
		require.NoError(t, err)
		f.scan(t, t.Context())
		hold.Release()
		require.Empty(t, f.notes(t))
		require.Equal(t, 1, f.walk(t, ScanRequest{}).PendingFolders)
	})
	t.Run("a failed save", func(t *testing.T) {
		f := newLeftAloneFixture(t)
		f.audio(t, "in/Hush/Robin.mp3", "Robin", "Robin's year one")
		orig := saveBook
		saveBook = func(ctx context.Context, b *Book) (*ownershipSkip, error) {
			if filepath.Base(b.FilePath) == "Robin.mp3" {
				return nil, errors.New("disk full")
			}
			return orig(ctx, b)
		}
		t.Cleanup(func() { saveBook = orig })
		f.scan(t, t.Context())
		require.Empty(t, f.notes(t))
	})
	t.Run("a file that is still arriving", func(t *testing.T) {
		f := newLeftAloneFixture(t)
		t.Cleanup(SetArrivalQuietForTesting(time.Hour))
		now := time.Now()
		require.NoError(t, os.Chtimes(f.audio(t, "in/Hush/Robin.mp3", "Robin", "Robin's year one"), now, now))
		f.scan(t, t.Context())
		require.Empty(t, f.notes(t))
	})
	t.Run("an unfinished torrent", func(t *testing.T) {
		f := newLeftAloneFixture(t)
		f.audio(t, "in/Hush/Robin.mp3", "Robin", "Robin's year one")
		r := f.walk(t, ScanRequest{})
		ctx, d, _ := withScanDeferrals(t.Context())
		d.fetchOnce.Do(func() {})
		d.install([]string{filepath.Join(f.in, "Hush", "Robin.mp3")}, func() []string { return nil }, logger.New("test"))
		f.drain(t, ctx, r.IDs)
		require.Empty(t, f.notes(t))
	})
	t.Run("a cancelled scan", func(t *testing.T) {
		f := newLeftAloneFixture(t)
		r := f.walk(t, ScanRequest{})
		ctx, cancel := context.WithCancel(t.Context())
		orig := saveBook
		saveBook = func(c context.Context, b *Book) (*ownershipSkip, error) {
			s, err := orig(c, b)
			cancel()
			return s, err
		}
		t.Cleanup(func() { saveBook = orig })
		f.drain(t, ctx, r.IDs)
		require.Empty(t, f.notes(t))
	})
	t.Run("a flagged file", func(t *testing.T) {
		f := newLeftAloneFixture(t)
		f.scan(t, t.Context())
		l := loadLeftAlone(t.Context(), f.store, f.svc.config(), logger.New("test"))
		folder := filepath.Dir(f.copied)
		file := database.ScanPendingFile{Path: f.copied, Reason: "new"}
		require.True(t, l.holds(folder, l.notes[folder].Listing, []database.ScanPendingFile{file}))
		file.Reason = "dirty"
		require.False(t, l.holds(folder, l.notes[folder].Listing, []database.ScanPendingFile{file}))
	})
}

func readSmallFilesInFull(t *testing.T) {
	t.Helper()
	prev := config.Get().MinBookSizeBytes
	config.SetForTest(func(c *config.Config) { c.MinBookSizeBytes = 0 })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.MinBookSizeBytes = prev }) })
}

// A copy held back beside a book's own file does not keep that file from being
// read, whoever lists the book (issue 5986).
func TestLeftAlone_TheBooksOwnFileIsReadBesideACopy(t *testing.T) {
	for name, listed := range map[string]bool{"a listed book": true, "a hidden version": false} {
		t.Run(name, func(t *testing.T) {
			f := newLeftAloneFixture(t)
			readSmallFilesInFull(t)
			mine := f.audio(t, "in/Robin/Robin.mp3", "Robin", "Robin's year one")
			id := f.own(t, database.Book{Title: "Robin", IsPrimaryVersion: &listed}, mine)
			rows, err := f.store.GetBookFiles(id)
			require.NoError(t, err)
			info, err := os.Stat(mine)
			require.NoError(t, err)
			rows[0].FileSize = info.Size()
			require.NoError(t, f.store.UpdateBookFile(rows[0].ID, &rows[0]))
			f.scan(t, t.Context())
			require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders, "the own file has its stamp")

			copied := f.audio(t, "in/Robin/Robin_copy1.mp3", "Robin", "Robin's year one")
			f.scan(t, t.Context())
			folder := filepath.Dir(mine)
			require.Contains(t, f.notes(t), folder, "only the copy is left alone")
			require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders)

			f.audio(t, "in/Robin/Robin.mp3", "Robin", "Robin's year one, with other tags")
			changed := time.Now().Add(-240 * time.Hour).Truncate(time.Second)
			require.NoError(t, os.Chtimes(mine, changed, changed))
			require.NoError(t, f.store.MarkNeedsRescan(id))
			require.Equal(t, 1, f.scan(t, t.Context()).PendingFolders)
			rows, err = f.store.GetBookFiles(id)
			require.NoError(t, err)
			require.Len(t, rows, 1, "the copy was added")
			require.Equal(t, changed.Unix(), *rows[0].LastScanMtime)
			hash, err := ComputeFileHash(mine)
			require.NoError(t, err)
			require.Equal(t, hash, rows[0].FileHash)
			b, err := f.store.GetBookByID(id)
			require.NoError(t, err)
			require.False(t, b.NeedsRescan != nil && *b.NeedsRescan)
			require.Equal(t, mine, b.FilePath)
			atCopy, err := f.store.GetBookByFilePath(copied)
			require.NoError(t, err)
			require.Nil(t, atCopy)

			// The note was about the book as it stood before; one more read settles it.
			f.scan(t, t.Context())
			require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders)
		})
	}
}

// The own files of a book of several parts are read as that book, whatever the
// copy is called, and one that cannot be read keeps its folder.
func TestLeftAlone_ABookOfPartsBesideACopy(t *testing.T) {
	f := newLeftAloneFixture(t)
	readSmallFilesInFull(t)
	one := f.audio(t, "in/Robin/Robin - 01.mp3", "Robin", "Robin's year one")
	two := f.audio(t, "in/Robin/Robin - 02.mp3", "Robin", "Robin's year two")
	id := f.own(t, database.Book{Title: "Robin"}, one, two)
	f.scan(t, t.Context())
	f.audio(t, "in/Robin/A copy of Robin - 01.mp3", "Robin", "Robin's year one")
	f.scan(t, t.Context())

	f.audio(t, "in/Robin/Robin - 02.mp3", "Robin", "Robin's year two, with other tags")
	orig, fail := saveBook, true
	saveBook = func(ctx context.Context, b *Book) (*ownershipSkip, error) {
		if fail && b.besideHeld {
			return nil, errors.New("disk full")
		}
		return orig(ctx, b)
	}
	t.Cleanup(func() { saveBook = orig })
	f.scan(t, t.Context())
	require.Equal(t, 1, f.walk(t, ScanRequest{}).PendingFolders, "a failed read was taken for a decision")

	fail = false
	f.scan(t, t.Context())
	rows, err := f.store.GetBookFiles(id)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, r := range rows {
		info, err := os.Stat(r.FilePath)
		require.NoError(t, err)
		require.Equal(t, info.Size(), *r.LastScanSize, r.FilePath)
	}
	b, err := f.store.GetBookByID(id)
	require.NoError(t, err)
	require.Equal(t, "Robin", b.Title)
	f.scan(t, t.Context())
	require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders)
}

// A book stored at its folder keeps that path.
func TestLeftAlone_ABookAtItsFolderBesideACopy(t *testing.T) {
	for name, parts := range map[string]int{"one file": 1, "two files": 2, "a numbered sequence": 4} {
		t.Run(name, func(t *testing.T) {
			f := newLeftAloneFixture(t)
			readSmallFilesInFull(t)
			var files []string
			for i := range parts {
				files = append(files, f.audio(t, fmt.Sprintf("in/Robin/Robin - %02d.mp3", i+1), "Robin", fmt.Sprintf("Robin's part %d", i+1)))
			}
			folder := filepath.Dir(files[0])
			id := f.own(t, database.Book{Title: "Robin", FilePath: folder}, files...)
			f.audio(t, "in/Robin/A copy of Robin - 01.mp3", "Robin", "Robin's part 1")
			require.NoError(t, f.store.MarkNeedsRescan(id))
			f.scan(t, t.Context())
			b, err := f.store.GetBookByID(id)
			require.NoError(t, err)
			require.Equal(t, folder, b.FilePath)
			require.False(t, b.NeedsRescan != nil && *b.NeedsRescan)
			rows, err := f.store.GetBookFiles(id)
			require.NoError(t, err)
			require.Len(t, rows, parts)
			for _, r := range rows {
				require.NotNil(t, r.LastScanMtime, r.FilePath)
			}
			f.scan(t, t.Context())
			require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders)
		})
	}
}

// A note stops holding once a listed book records one of its files.
func TestLeftAlone_AListedBookTakesTheFile(t *testing.T) {
	f := newLeftAloneFixture(t)
	f.scan(t, t.Context())
	require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders)
	f.own(t, database.Book{Title: "Robin"}, f.copied)
	require.Equal(t, 1, f.walk(t, ScanRequest{}).PendingFolders)
}

// A file whose record is lost is new again, although the folder looks the same.
func TestLeftAlone_AReadFileThatLostItsRecord(t *testing.T) {
	f := newLeftAloneFixture(t)
	mine := f.audio(t, "in/Hush/Robin.mp3", "Robin", "Robin's year one")
	id := f.own(t, database.Book{Title: "Robin"}, mine)
	f.scan(t, t.Context())
	require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders)
	f.purge(t, id)
	require.Equal(t, 1, f.walk(t, ScanRequest{}).PendingFolders)
}

func TestLeftAlone_TheNoteOfARemovedFolderGoes(t *testing.T) {
	f := newLeftAloneFixture(t)
	f.audio(t, "in/Robin/Robin.mp3", "Robin", "Robin's year one")
	f.scan(t, t.Context())
	require.Len(t, f.notes(t), 1)
	require.NoError(t, os.RemoveAll(filepath.Dir(f.copied)))
	f.walk(t, ScanRequest{})
	require.Empty(t, f.notes(t))
}

// Workers of one scan that wait for each other do not use up the time meant for an
// apply. On 2026-12-28 they did, and 64 files were put off.
func TestScanBookLock_WaitingForTheScansOwnWorkersIsNotBusy(t *testing.T) {
	f := newScanLockFixture(t, "")
	old := scanLockWait
	scanLockWait = 40 * time.Millisecond
	t.Cleanup(func() { scanLockWait = old })
	p := f.file(t, "a/book.m4b", "x-data")
	x, err := f.store.CreateBook(&database.Book{Title: "Before", FilePath: p, Format: "m4b"})
	require.NoError(t, err)
	hold, outcome := lockScanBookSet(t.Context(), t.Context(), []string{x.ID}, 0, p)
	require.Equal(t, scanLockHeld, outcome)
	time.AfterFunc(10*scanLockWait, hold.Release)
	wait, cancel := context.WithTimeout(t.Context(), scanLockWait)
	defer cancel()
	second, outcome := lockScanBookSet(t.Context(), wait, []string{x.ID}, 1, p)
	require.Equal(t, scanLockHeld, outcome)
	second.Release()
	require.False(t, heldByScanner([]string{x.ID}))
}

// The skip list takes a file out of the scan or gives it back.
func TestLeftAlone_TheSkipListChanges(t *testing.T) {
	f := newLeftAloneFixture(t)
	second := f.audio(t, "in/Hush/Hush copy.mp3", "Hush", "the whole of Hush")
	info, err := os.Stat(second)
	require.NoError(t, err)
	f.scan(t, t.Context())
	require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders)

	require.NoError(t, f.store.AddScanSkips([]database.ScanSkip{{Path: second, Size: info.Size()}}))
	require.Equal(t, 1, f.scan(t, t.Context()).PendingFolders, "a file was put on the skip list")
	require.Zero(t, f.walk(t, ScanRequest{}).PendingFolders)

	require.NoError(t, f.store.RemoveScanSkips([]string{second}))
	require.Equal(t, 1, f.walk(t, ScanRequest{}).PendingFolders, "a file was taken off the skip list")
}
