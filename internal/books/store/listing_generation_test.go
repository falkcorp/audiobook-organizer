// file: internal/books/store/listing_generation_test.go
// version: 1.1.0
// guid: 8d41c6a7-52fb-4e0a-a3d9-7b6e1f90c284
// last-edited: 2026-12-04

package store

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/stretchr/testify/require"
)

// listingWatch asserts, in both directions, that ListingGeneration (the counter a
// cache of the chapter review queue is compared with besides ChapterGeneration)
// moved for a write and did not for a read.
type listingWatch struct {
	t    *testing.T
	s    *PebbleStore
	last uint64
}

func watchListing(t *testing.T, s *PebbleStore) *listingWatch {
	return &listingWatch{t: t, s: s, last: s.ListingGeneration()}
}

func (w *listingWatch) moved(what string) {
	w.t.Helper()
	now := w.s.ListingGeneration()
	require.Greater(w.t, now, w.last, "%s did not move the listing generation", what)
	w.last = now
}

func (w *listingWatch) unmoved(what string) {
	w.t.Helper()
	require.Equal(w.t, w.last, w.s.ListingGeneration(), "%s moved the listing generation", what)
}

// Every writer of a row the queue lists from moves the listing generation, and a
// reader that sees the new generation reads the new row: the bump follows the
// write-through into the memdb the readers use.
func TestListingGeneration_MovesForEveryBookAndFileWriter(t *testing.T) {
	fx := newRetiredFixture(t) // a live memdb, a holder, a shell and a retired version
	s := fx.ps
	w := watchListing(t, s)

	book, err := s.CreateBook(&Book{Title: "Year One", FilePath: "/lib/Gotham/year-one"})
	require.NoError(t, err)
	w.moved("CreateBook")

	seven := 600
	row := fx.create(t, book.ID, BookFile{FilePath: "/lib/Gotham/year-one/01.mp3", FileHash: "lg-hash-1", Duration: &seven})
	w.moved("CreateBookFile")

	core := func() BookFileCore {
		t.Helper()
		all, err := s.GetAllBookFilesCore()
		require.NoError(t, err)
		for _, f := range all {
			if f.ID == row.ID {
				return f
			}
		}
		t.Fatalf("file %s not in GetAllBookFilesCore", row.ID)
		return BookFileCore{}
	}
	_ = core()
	w.unmoved("reading the book files")

	reprobed := 1200
	updated := *row
	updated.Duration = &reprobed
	require.NoError(t, s.UpdateBookFile(row.ID, &updated))
	w.moved("UpdateBookFile (a duration re-probe)")
	require.Equal(t, reprobed, *core().Duration, "a reader that sees the new generation must see the new duration")

	title := "Disc 1"
	_, _, err = s.PatchBookFileFields(book.ID, row.ID, BookFileFieldPatch{Title: &title})
	require.NoError(t, err)
	w.moved("PatchBookFileFields")

	flag := true
	soft := *book
	soft.MarkedForDeletion = &flag
	_, err = s.UpdateBook(book.ID, &soft)
	require.NoError(t, err)
	w.moved("UpdateBook (a soft-delete)")
	rows, err := s.ListBookSearchRows()
	require.NoError(t, err)
	for _, r := range rows {
		require.NotEqual(t, book.ID, r.ID, "a soft-deleted book must be gone by the time the generation moved")
	}

	require.NoError(t, s.DeleteBookFile(row.ID))
	w.moved("DeleteBookFile")

	retired := fx.create(t, fx.shell.ID, BookFile{FilePath: "/lib/Gotham/ret/lg/01.mp3", FileHash: "lg-hash-2"})
	w.moved("CreateBookFile on another book")
	require.NoError(t, fx.retire(t, retired))
	w.moved("RetireBookFiles")

	moveSrc := fx.create(t, fx.holder.ID, BookFile{FilePath: "/lib/Gotham/mv/01.mp3", FileHash: "lg-hash-3"})
	w.moved("CreateBookFile for a move")
	require.NoError(t, s.MoveBookFilesToBook([]string{moveSrc.ID}, fx.holder.ID, fx.shell.ID))
	w.moved("MoveBookFilesToBook (a merge repoints files)")

	_, err = s.CreateAuthor("Selina Kyle")
	require.NoError(t, err)
	w.moved("CreateAuthor (the author name a listing shows)")

	require.NoError(t, s.DeleteBook(book.ID))
	w.moved("DeleteBook")
}

// The active version decides which of a book's files the queue counts, and the
// version rows are not mirrored in the memdb, so their writers bump it themselves.
func TestListingGeneration_MovesForTheVersionWriters(t *testing.T) {
	fx := newRetiredFixture(t)
	s := fx.ps
	w := watchListing(t, s)

	active, err := s.CreateBookVersion(&BookVersion{BookID: fx.holder.ID, Status: BookVersionStatusActive, Format: "m4b", Source: "manual"})
	require.NoError(t, err)
	w.moved("CreateBookVersion")
	ids, err := s.ActiveVersionIDs()
	require.NoError(t, err)
	require.Equal(t, map[string]string{fx.holder.ID: active.ID}, ids, "the shell has no active version and the retired one is not active")
	w.unmoved("ActiveVersionIDs")

	alt := *active
	alt.Status = BookVersionStatusAlt
	require.NoError(t, s.UpdateBookVersion(&alt))
	w.moved("UpdateBookVersion (the active version swapped out)")
	ids, err = s.ActiveVersionIDs()
	require.NoError(t, err)
	require.Empty(t, ids)

	require.NoError(t, s.DeleteBookVersion(active.ID))
	w.unmoved("DeleteBookVersion of a version that is no longer the active one")

	again, err := s.CreateBookVersion(&BookVersion{BookID: fx.holder.ID, Status: BookVersionStatusActive, Format: "m4b", Source: "manual"})
	require.NoError(t, err)
	w.moved("CreateBookVersion of the active version again")
	require.NoError(t, s.DeleteBookVersion(again.ID))
	w.moved("DeleteBookVersion of the active version")
	require.NoError(t, s.DeleteBookVersion(again.ID))
	w.unmoved("a delete of a version that is already gone")
}

// ---- only a listed field moves it (listing_fields.go) -------------------------

// fileFixture is one live file of one book, with the counters at rest.
func fileFixture(t *testing.T) (*retiredFixture, *Book, *BookFile, *listingWatch) {
	t.Helper()
	fx := newRetiredFixture(t)
	author, err := fx.ps.CreateAuthor("Selina Kyle")
	require.NoError(t, err)
	book, err := fx.ps.CreateBook(&Book{Title: "Year One", FilePath: "/lib/Gotham/year-one", AuthorID: &author.ID})
	require.NoError(t, err)
	secs := 600
	row := fx.create(t, book.ID, BookFile{FilePath: "/lib/Gotham/year-one/01.mp3", FileHash: "lf-hash-1", Duration: &secs, Title: "Disc 1"})
	return fx, book, row, watchListing(t, fx.ps)
}

// A library scan writes the scan-cache stamp for every file it visits, and an
// AcoustID, hash or tag pass writes columns the queue never reads. None of them may
// move the counter, or a cache of the queue is rebuilding for the whole scan.
func TestListingGeneration_IgnoresWritesTheQueueCannotSee(t *testing.T) {
	fx, book, row, w := fileFixture(t)
	s := fx.ps

	stamped, err := s.UpdateBookFileScanCache(row.FilePath, 1700000000, 4096)
	require.NoError(t, err)
	require.True(t, stamped, "the stamp must reach the row, or this proves nothing")
	w.unmoved("a scan-cache stamp")

	other := *row
	other.FileHash, other.FileSize, other.BitrateKbps, other.AcoustIDFingerprint = "lf-hash-2", 123456, 64, []byte("fp")
	require.NoError(t, s.UpdateBookFile(row.ID, &other))
	w.unmoved("an UpdateBookFile that changed only a hash, size, bitrate and fingerprint")

	batch := other
	batch.FileSize = 999
	require.NoError(t, s.BatchUpsertBookFiles([]*BookFile{&batch}))
	w.unmoved("a BatchUpsertBookFiles whose rows differ in no listed field")

	upd := *book
	upd.Description = new("A new description")
	_, err = s.UpdateBook(book.ID, &upd)
	require.NoError(t, err)
	w.unmoved("an UpdateBook that changed no listed field (it reloads the book's files too)")

	_, err = s.CreateSeries("Gotham Central", nil)
	require.NoError(t, err)
	w.unmoved("CreateSeries")
	_, err = s.CreateNarrator("Alfred Pennyworth")
	require.NoError(t, err)
	w.unmoved("CreateNarrator")
	_, err = s.CreateWork(&Work{Title: "Year One"})
	require.NoError(t, err)
	w.unmoved("CreateWork")
	extra, err := s.CreateAuthor("Barbara Gordon")
	require.NoError(t, err)
	w.moved("CreateAuthor (a new row a book could name)")
	require.NoError(t, s.SetBookAuthors(book.ID, []BookAuthor{{BookID: book.ID, AuthorID: extra.ID}}))
	w.unmoved("SetBookAuthors (credits are not what the listing names)")
}

// Each listed field, written alone, moves it.
func TestListingGeneration_MovesForEachListedField(t *testing.T) {
	fx, book, row, w := fileFixture(t)
	s := fx.ps

	renamed := *book
	renamed.Title = "Year Two"
	_, err := s.UpdateBook(book.ID, &renamed)
	require.NoError(t, err)
	w.moved("a book title change")

	other, err := s.CreateAuthor("Barbara Gordon")
	require.NoError(t, err)
	w.moved("CreateAuthor")
	reauthored := renamed
	reauthored.AuthorID = &other.ID
	_, err = s.UpdateBook(book.ID, &reauthored)
	require.NoError(t, err)
	w.moved("a book's author_id change")

	require.NoError(t, s.UpdateAuthorName(other.ID, "Barbara Gordon-Wayne"))
	w.moved("an author rename (the name beside the book)")

	for _, tc := range []struct {
		name string
		edit func(f *BookFile)
	}{
		{"duration", func(f *BookFile) { v := 9000; f.Duration = &v }},
		{"title", func(f *BookFile) { f.Title = "Disc 2" }},
		{"file path", func(f *BookFile) { f.FilePath = "/lib/Gotham/year-one/02.mp3" }},
		{"original filename", func(f *BookFile) { f.OriginalFilename = "Disc 1.mp3" }},
		{"version id", func(f *BookFile) { f.VersionID = "v-other" }},
	} {
		cur := *row
		tc.edit(&cur)
		require.NoError(t, s.UpdateBookFile(row.ID, &cur), tc.name)
		w.moved("a book file's " + tc.name)
		row = &cur
	}

	// The retired flag is written only by RetireBookFiles (UpdateBookFile keeps it).
	shellFile := fx.create(t, fx.shell.ID, BookFile{FilePath: "/lib/Gotham/ret/lf/01.mp3", FileHash: "lf-hash-9"})
	w.moved("CreateBookFile")
	require.NoError(t, fx.retire(t, shellFile))
	w.moved("a book file's retired flag")

	softDeleted := reauthored
	softDeleted.MarkedForDeletion = new(true)
	_, err = s.UpdateBook(book.ID, &softDeleted)
	require.NoError(t, err)
	w.moved("a soft-delete")
	restored := reauthored
	restored.MarkedForDeletion = new(false)
	_, err = s.UpdateBook(book.ID, &restored)
	require.NoError(t, err)
	w.moved("a restore")

	require.NoError(t, s.DeleteAuthor(other.ID))
	w.moved("an author delete")
}

// A delete moves it whether or not the book had a stored chapter set: the book
// leaves the listing either way (a book with no stored set is listed as
// synthesized), and this one counter is what a cached queue learns of it from.
func TestListingGeneration_DeleteBookMovesItWhetherOrNotASetExisted(t *testing.T) {
	s := newProvenanceStore(t)
	mkCascadeBook(t, s, "bk-with", "Year One")
	mkCascadeBook(t, s, "bk-without", "Hush")
	require.NoError(t, s.SaveChaptersForBook("bk-with", taggedBatman(chaptersource.Detected)))
	w := watchListing(t, s)

	require.NoError(t, s.DeleteBook("bk-without"))
	w.moved("deleting a book that had no chapter set")
	require.NoError(t, s.DeleteBook("bk-with"))
	w.moved("deleting a book that had a chapter set")
	got, err := s.GetChaptersForBook("bk-with")
	require.NoError(t, err)
	require.Nil(t, got, "the deleted book's chapters must be gone by the time the generation moved")
	require.NoError(t, s.ScanChapterSets(func(id string, _ []Chapter) error {
		t.Errorf("a scan after the delete still visits %s", id)
		return nil
	}))
}

// A write that cannot be compared with the row it replaces moves the counter: the
// old row is not in hand when the write-through is buffered for the warmup replay
// or memdb is not published. Fail toward freshness.
func TestListingGeneration_AWriteItCannotCompareMovesIt(t *testing.T) {
	fx, _, row, w := fileFixture(t)
	s := fx.ps

	_, err := s.UpdateBookFileScanCache(row.FilePath, 1, 1)
	require.NoError(t, err)
	w.unmoved("a stamp the memdb can compare")

	s.beginMemWarmupBuffering()
	_, err = s.UpdateBookFileScanCache(row.FilePath, 2, 2)
	require.NoError(t, err)
	w.moved("a stamp buffered for the warmup replay")
	s.endMemWarmupBuffering()

	mem := s.memPtr.Load()
	s.memPtr.Store(nil)
	t.Cleanup(func() { s.memPtr.Store(mem) })
	_, err = s.UpdateBookFileScanCache(row.FilePath, 3, 3)
	require.NoError(t, err)
	w.moved("a stamp with no memdb published")
}

// The version writers move it only when the active version changes: that index is
// the only thing about a version the queue reads.
func TestListingGeneration_VersionWritesThatLeaveTheActiveIndexAloneDoNotMoveIt(t *testing.T) {
	fx := newRetiredFixture(t)
	s := fx.ps
	w := watchListing(t, s)

	alt, err := s.CreateBookVersion(&BookVersion{BookID: fx.holder.ID, Status: BookVersionStatusAlt, Format: "mp3", Source: "manual"})
	require.NoError(t, err)
	w.unmoved("CreateBookVersion of an alternate")
	rewritten := *alt
	rewritten.Format = "m4a"
	require.NoError(t, s.UpdateBookVersion(&rewritten))
	w.unmoved("UpdateBookVersion of an alternate")
	require.NoError(t, s.DeleteBookVersion(alt.ID))
	w.unmoved("DeleteBookVersion of an alternate")

	active, err := s.CreateBookVersion(&BookVersion{BookID: fx.holder.ID, Status: BookVersionStatusActive, Format: "m4b", Source: "manual"})
	require.NoError(t, err)
	w.moved("CreateBookVersion of the active version")
	same := *active
	same.Format = "m4a"
	require.NoError(t, s.UpdateBookVersion(&same))
	w.unmoved("a rewrite of the active version that keeps it active")
}

// UpdateBook reloads the book's file rows into the memdb. When what it reloads
// differs from what the memdb held in a listed field (a file write that never got
// through, say) the listing changed, even though the book row itself did not.
func TestListingGeneration_ABookWriteThatReloadsDifferentFilesMovesIt(t *testing.T) {
	fx, book, row, w := fileFixture(t)
	s := fx.ps

	upd := *book
	upd.Description = new("A new description")
	_, err := s.UpdateBook(book.ID, &upd)
	require.NoError(t, err)
	w.unmoved("an UpdateBook that reloads the files the memdb already holds")

	// Make the memdb disagree with Pebble about the file's duration.
	txn := s.memPtr.Load().db.Txn(true)
	stale := *row
	secs := 1
	stale.Duration = &secs
	require.NoError(t, txn.Insert(memTableBookFiles, &stale))
	txn.Commit()

	upd.Description = new("Another description")
	_, err = s.UpdateBook(book.ID, &upd)
	require.NoError(t, err)
	w.moved("an UpdateBook that reloads a file whose listed field differs from the memdb's")
}
