// file: internal/server/auto_organize_pipeline_test.go
// guid: 6c30f8a4-97b1-4de2-8f05-c4e2b16a73d9

package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
)

// The post-scan auto-organize hook used to run its own copy of the organize
// database logic: OrganizeOneBook (a file operation with NO database work)
// followed by a hand-written FilePath update. It never created the organized
// version row, never transitioned LibraryState, and wrote no undo records --
// while PerformOrganize had been doing all three correctly the whole time.
//
// It was an inline closure, so no test could reach it. These tests exist
// because it is now a named method.

func autoOrganizeTestStore(t *testing.T) *database.PebbleStore {
	t.Helper()
	store, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestAutoOrganizeResolvesScannedBooksToIDs pins the resolution half: a scanned
// book that IS in the database contributes its ID, and one that is not is
// counted rather than silently dropped. The counters exist because a bare
// `continue` once hid 588 multi-file routing failures in production.
func TestAutoOrganizeResolvesScannedBooksToIDs(t *testing.T) {
	store := autoOrganizeTestStore(t)

	dir := t.TempDir()
	known := filepath.Join(dir, "known.m4b")
	unknown := filepath.Join(dir, "unknown.m4b")
	require.NoError(t, os.WriteFile(known, []byte("a"), 0o644))
	require.NoError(t, os.WriteFile(unknown, []byte("b"), 0o644))

	book, err := store.CreateBook(&database.Book{FilePath: known, Title: "Known"})
	require.NoError(t, err)

	// RootDir empty => the hook must bail before touching the organize service,
	// which is also what keeps this test from needing one.
	oldRoot, oldAuto := libroot.Dir(), config.Get().AutoOrganize
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) { c.AutoOrganize = oldAuto; libroot.SetDirForTest(oldRoot) })
	})
	config.SetForTest(func(c *config.Config) {
		c.AutoOrganize = true
		libroot.SetForTest(t, "")
	})

	srv := &Server{store: store}
	// organizeService is deliberately nil: with RootDir unset the hook must
	// return before ever reaching it. If it does not, this panics -- which is
	// the assertion.
	srv.autoOrganizeScannedBooks(context.Background(),
		[]scanner.Book{{FilePath: known}, {FilePath: unknown}}, logger.New("test"))

	// The book must be untouched -- no organize ran.
	after, err := store.GetBookByID(book.ID)
	require.NoError(t, err)
	require.Equal(t, known, after.FilePath, "no organize should have run with RootDir unset")
}

// TestAutoOrganizeSkipsWhenDisabled is the other guard on the same early return.
func TestAutoOrganizeSkipsWhenDisabled(t *testing.T) {
	store := autoOrganizeTestStore(t)

	oldRoot, oldAuto := libroot.Dir(), config.Get().AutoOrganize
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) { c.AutoOrganize = oldAuto; libroot.SetDirForTest(oldRoot) })
	})
	config.SetForTest(func(c *config.Config) { c.AutoOrganize = false })
	cowV1 := t.TempDir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(cowV1) })

	srv := &Server{store: store}
	// Again nil organizeService: disabled must mean "return", not "call".
	srv.autoOrganizeScannedBooks(context.Background(),
		[]scanner.Book{{FilePath: "/nonexistent/x.m4b"}}, logger.New("test"))
}

// TestAutoOrganizeHandsWorkToTheRealPipeline is the point of the change. It
// asserts the hook delegates to PerformOrganize rather than hand-rolling a
// FilePath update -- verified through the organize service's own recorded
// behaviour rather than by inspecting the call.
func TestAutoOrganizeHandsWorkToTheRealPipeline(t *testing.T) {
	if testing.Short() {
		t.Skip("touches the filesystem and the full organize pipeline")
	}
	store := autoOrganizeTestStore(t)

	src := t.TempDir()
	root := t.TempDir()
	bookPath := filepath.Join(src, "Some Author - Some Title.m4b")
	require.NoError(t, os.WriteFile(bookPath, []byte("audio-bytes"), 0o644))

	// A resolvable author is REQUIRED, not decoration: organize defers any book
	// without one rather than baking "Unknown Author" into the target path (the
	// 2026-08-11 mass-reorganize mechanism). Without this the book is deferred
	// and the test would be asserting nothing.
	author, err := store.CreateAuthor("Some Author")
	require.NoError(t, err)

	// So is a measured duration: the hook holds back a book whose audio is not
	// known to read (Request.RequireReadableAudio), and no duration is that.
	duration := 3600
	book, err := store.CreateBook(&database.Book{
		FilePath: bookPath, Title: "Some Title", AuthorID: &author.ID, Duration: &duration, MetadataReviewStatus: new("matched"),
	})
	require.NoError(t, err)

	oldRoot, oldAuto := libroot.Dir(), config.Get().AutoOrganize
	oldStrategy := config.Get().OrganizationStrategy
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) {
			c.AutoOrganize = oldAuto
			libroot.SetDirForTest(oldRoot)
			c.OrganizationStrategy = oldStrategy
		})
	})
	config.SetForTest(func(c *config.Config) {
		c.AutoOrganize = true
		libroot.SetForTest(t, root)
	})
	// Explicit "copy" rather than the "auto" default: auto tries reflink then
	// hardlink first, and which one succeeds depends on the filesystem the
	// temp dir lands on, which would make this test's behaviour machine-specific.
	config.SetForTest(func(c *config.Config) { c.OrganizationStrategy = "copy" })

	srv := &Server{store: store, organizeService: newOrganizeServiceForTest(t, store)}
	srv.autoOrganizeScannedBooks(context.Background(),
		[]scanner.Book{{FilePath: bookPath}}, logger.New("test"))

	after, err := store.GetBookByID(book.ID)
	require.NoError(t, err)
	require.NotNil(t, after)

	// The old hand-rolled path repointed this single row at the organized copy
	// and left LibraryState nil forever. The real pipeline either transitions
	// the state or creates a version row -- either proves delegation happened.
	movedInPlace := after.FilePath != bookPath
	stateSet := after.LibraryState != nil && *after.LibraryState != "" && *after.LibraryState != "imported"
	versioned := after.VersionGroupID != nil && *after.VersionGroupID != ""

	if !movedInPlace && !stateSet && !versioned {
		t.Fatalf("the hook did not reach the organize pipeline: FilePath unchanged (%s), "+
			"LibraryState=%v, VersionGroupID=%v -- this is the hand-rolled behaviour the "+
			"change removes", after.FilePath, after.LibraryState, after.VersionGroupID)
	}
	t.Logf("delegated: movedInPlace=%v stateSet=%v versioned=%v (LibraryState=%v)",
		movedInPlace, stateSet, versioned, after.LibraryState)
}

// TestAutoOrganizeHoldsBackABookWhoseAudioIsNotKnownToRead: the hook copies
// whatever a scan just created into the library, so a book with no measured
// duration (a file of a torrent still downloading, a file whose audio does not
// read) must be held back and tried again later, while a book with a measured
// duration in the same call is organized. The twin is what makes the held-back
// assertion mean something: a harness that organized nothing at all would pass
// the first half on its own.
func TestAutoOrganizeHoldsBackABookWhoseAudioIsNotKnownToRead(t *testing.T) {
	if testing.Short() {
		t.Skip("touches the filesystem and the full organize pipeline")
	}
	store := autoOrganizeTestStore(t)

	src, root := t.TempDir(), t.TempDir()
	author, err := store.CreateAuthor("Some Author")
	require.NoError(t, err)

	mk := func(file, title string, duration *int) *database.Book {
		p := filepath.Join(src, file)
		require.NoError(t, os.WriteFile(p, []byte("audio-bytes-"+file), 0o644))
		b, cerr := store.CreateBook(&database.Book{FilePath: p, Title: title, AuthorID: &author.ID, Duration: duration, MetadataReviewStatus: new("matched")})
		require.NoError(t, cerr)
		return b
	}
	measured := 3600
	good := mk("Batman Year One.m4b", "Batman Year One", &measured)
	partial := mk("Hush.m4b", "Hush", nil)

	oldCfg := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(oldCfg) })
	config.SetForTest(func(c *config.Config) {
		c.AutoOrganize = true
		libroot.SetForTest(t, root)
		c.OrganizationStrategy = "copy"
	})

	srv := &Server{store: store, organizeService: newOrganizeServiceForTest(t, store)}
	srv.autoOrganizeScannedBooks(context.Background(),
		[]scanner.Book{{FilePath: good.FilePath}, {FilePath: partial.FilePath}}, logger.New("test"))

	organizedGood, err := store.GetBookByID(good.ID)
	require.NoError(t, err)
	require.NotNil(t, organizedGood)
	goodTouched := organizedGood.FilePath != good.FilePath || organizedGood.VersionGroupID != nil ||
		(organizedGood.LibraryState != nil && *organizedGood.LibraryState != "" && *organizedGood.LibraryState != "imported")
	require.True(t, goodTouched, "the twin with a measured duration must reach the organize pipeline, "+
		"or this test cannot tell a held-back book from a pipeline that did nothing")

	heldBack, err := store.GetBookByID(partial.ID)
	require.NoError(t, err)
	require.NotNil(t, heldBack)
	require.Equal(t, partial.FilePath, heldBack.FilePath, "a book with no duration must not be moved")
	require.Nil(t, heldBack.VersionGroupID, "a book with no duration must not be version-linked to a library copy")

	entries, err := filepath.Glob(filepath.Join(root, "*", "*", "*"))
	require.NoError(t, err)
	for _, e := range entries {
		require.NotContains(t, e, "Hush", "a library copy of the held-back book exists: %s", e)
	}
}

// TestScanOrganizesAMultiFileBookWithReadableAudio drives the real scan into the
// hook for a MULTI-file book. The audio gate looks at the book's duration, and a
// multi-file book gets that from the scan's own probe; if the scan left it
// empty, the gate would hold back most audiobooks. Every other test of the gate
// sets a duration by hand, so this is the one that proves a freshly scanned
// folder of segments clears it.
func TestScanOrganizesAMultiFileBookWithReadableAudio(t *testing.T) {
	if testing.Short() {
		t.Skip("scans a directory and runs the full organize pipeline")
	}
	store := autoOrganizeTestStore(t)

	folder := filepath.Join(t.TempDir(), "Some Author", "Batman Year One")
	for _, n := range []string{"01 - part one.mp3", "02 - part two.mp3", "03 - part three.mp3"} {
		tooltest.WriteSilentAudio(t, filepath.Join(folder, n), 3)
	}

	scanner.SetStore(store)
	t.Cleanup(func() { scanner.SetStore(nil) })
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	root := t.TempDir()
	config.SetForTest(func(c *config.Config) {
		libroot.SetForTest(t, root)
		c.AutoOrganize = true
		c.OrganizationStrategy = "copy"
		c.SupportedExtensions = []string{".mp3"}
	})

	srv := &Server{store: store, organizeService: newOrganizeServiceForTest(t, store)}
	svc := scanner.NewScanService(store)
	svc.AutoOrganizeFn = srv.autoOrganizeScannedBooks
	scan := func() []database.BookCore {
		require.NoError(t, svc.PerformScan(context.Background(),
			&scanner.ScanRequest{FolderPath: &folder}, logger.New("test")))
		books, err := store.GetAllBooksCore(0, 0)
		require.NoError(t, err)
		return books
	}
	books := scan()
	require.Len(t, books, 1, "a book nobody matched yet was copied into the library")
	_, err := store.ModifyBook(books[0].ID, func(b *database.Book) error { b.MetadataReviewStatus = new("matched"); return nil })
	require.NoError(t, err)

	books = scan()
	var scanned, copied *database.Book
	for i := range books {
		full, gerr := store.GetBookByID(books[i].ID)
		require.NoError(t, gerr)
		if strings.HasPrefix(full.FilePath, root) {
			copied = full
		} else {
			scanned = full
		}
	}
	require.NotNil(t, scanned, "the scan must have made a book for the folder")
	require.NotNil(t, scanned.Duration, "a multi-file book's duration comes from the scan's own probe")
	require.Positive(t, *scanned.Duration)
	require.NotNil(t, copied, "a freshly scanned multi-file book with readable audio must reach the library, "+
		"not be held back as unreadable_audio; books=%d", len(books))
}

// TestHeldBackBookIsConsideredAgainByTheNextScan pins what "tried again on the
// next run" means for the audio gate. A held-back book is not stranded behind
// the scan cache: the scan walks the folder every run and hands the book to the
// hook again, so it is organized as soon as something fills in its duration (the
// duration backfill, or a rescan). Without the hook seeing it a second time the
// hold-back would be permanent.
func TestHeldBackBookIsConsideredAgainByTheNextScan(t *testing.T) {
	if testing.Short() {
		t.Skip("scans a directory and runs the full organize pipeline")
	}
	store := autoOrganizeTestStore(t)
	folder := filepath.Join(t.TempDir(), "Some Author", "Batman Year One")
	for _, n := range []string{"01 - part one.mp3", "02 - part two.mp3", "03 - part three.mp3"} {
		tooltest.WriteSilentAudio(t, filepath.Join(folder, n), 3)
	}
	scanner.SetStore(store)
	t.Cleanup(func() { scanner.SetStore(nil) })
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	root := t.TempDir()
	config.SetForTest(func(c *config.Config) {
		libroot.SetForTest(t, root)
		c.AutoOrganize = false // first scan only creates the book
		c.SupportedExtensions = []string{".mp3"}
		// Pinned, not inherited: with a rescan-age window a file written seconds
		// ago is re-read (and its duration recomputed) on every scan, which would
		// hide the very state this test holds the book in.
		c.MinRescanAgeHours = -1 // documented "disabled"
	})

	srv := &Server{store: store, organizeService: newOrganizeServiceForTest(t, store)}
	svc := scanner.NewScanService(store)
	seen := 0
	// The files here ARE readable, and the audio gate measures a row with a
	// failure on record again (a transient fault is not a verdict), which would
	// release the book on the first hook run. The held state this test needs is
	// a file that keeps failing, so the probe the gate uses keeps reporting 0 s.
	t.Cleanup(bookfileaudio.SetProbeForTesting(func(string) (*mediainfo.MediaInfo, error) {
		return &mediainfo.MediaInfo{}, nil
	}))
	// Whether a scan re-reads an unchanged file (and so refills its duration)
	// depends on scan-cache state shared across the package's tests, so the test
	// does not rely on it (nor on whether the scan grouped the folder as one
	// book of several files or as a lone file): while holdDuration is set, the
	// book's duration is cleared right before the hook runs, which is the state the gate holds back
	// whatever the scan did. What is under test is that the hook is offered the
	// book again by every scan, and that it is organized once a duration exists.
	holdDuration := true
	svc.AutoOrganizeFn = func(ctx context.Context, b []scanner.Book, l logger.Logger) {
		seen += len(b)
		if holdDuration {
			all, err := store.GetAllBooksCore(0, 0)
			require.NoError(t, err)
			for i := range all {
				full, gerr := store.GetBookByID(all[i].ID)
				require.NoError(t, gerr)
				// A book the scan left without a book_file row (a lone file)
				// gets one, with a probed duration, from the hook itself; make
				// that row now so the hook has nothing left to fill in.
				_, eerr := srv.ensureSingleFileBookFile(full)
				require.NoError(t, eerr)
				full, gerr = store.GetBookByID(all[i].ID)
				require.NoError(t, gerr)
				full.Duration = nil
				_, uerr := store.UpdateBook(full.ID, full)
				require.NoError(t, uerr)
				// The gate decides from the book's files, not from Book.Duration:
				// put every present file in the state a failed probe leaves.
				files, ferr := store.GetBookFiles(full.ID)
				require.NoError(t, ferr)
				for j := range files {
					files[j].Duration = nil
					files[j].Scan.DurationOK = database.StageStatus{}
					files[j].RecordDurationProbeFailure("ffprobe: exit status 1")
					require.NoError(t, store.UpdateBookFile(files[j].ID, &files[j]))
				}
			}
		}
		srv.autoOrganizeScannedBooks(ctx, b, l)
	}
	scan := func() {
		require.NoError(t, svc.PerformScan(context.Background(),
			&scanner.ScanRequest{FolderPath: &folder}, logger.New("test")))
	}
	copiesInRoot := func() int {
		books, err := store.GetAllBooksCore(0, 0)
		require.NoError(t, err)
		n := 0
		for i := range books {
			if strings.HasPrefix(books[i].FilePath, root) {
				n++
			}
		}
		return n
	}

	scan()
	books, err := store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, books, 1)
	_, err = store.ModifyBook(books[0].ID, func(b *database.Book) error { b.MetadataReviewStatus = new("matched"); return nil })
	require.NoError(t, err)

	config.SetForTest(func(c *config.Config) { c.AutoOrganize = true; c.OrganizationStrategy = "copy" })
	seen = 0
	scan()
	require.Equal(t, 1, seen, "an unchanged book must still reach the hook")
	require.Zero(t, copiesInRoot(), "no duration: held back, not copied into the library")

	seen = 0
	scan()
	require.Equal(t, 1, seen, "and it reaches the hook again on every later scan")
	require.Zero(t, copiesInRoot())

	holdDuration = false
	dur := 3600
	book, err := store.GetBookByID(books[0].ID)
	require.NoError(t, err)
	book.Duration = &dur // what the duration backfill does, to the book and its files
	_, err = store.UpdateBook(book.ID, book)
	require.NoError(t, err)
	files, err := store.GetBookFiles(book.ID)
	require.NoError(t, err)
	for i := range files {
		require.NoError(t, files[i].SetMeasuredDuration(1200))
		require.NoError(t, store.UpdateBookFile(files[i].ID, &files[i]))
	}
	scan()
	require.Equal(t, 1, copiesInRoot(), "once its duration is known the next scan organizes it")
}

// TestHeldBackBookWithATransientProbeFailureIsReleasedByTheHook is the end to
// end of the gap this change closes. A book whose file read fine, but whose
// duration probe failed once while the scan made its row (an ffprobe hiccup),
// is on record as a ProbeFailed row. The scan skips an unchanged file and the
// backfill is manual, so nothing used to measure it again and the hook held the
// book until its bytes changed. The hook's own gate now does, and the book goes
// through the pipeline; the control, whose failures reached the attempt ceiling
// (a settled fault), is still held.
func TestHeldBackBookWithATransientProbeFailureIsReleasedByTheHook(t *testing.T) {
	if testing.Short() {
		t.Skip("touches the filesystem, ffmpeg/ffprobe and the full organize pipeline")
	}
	store := autoOrganizeTestStore(t)
	src, root := t.TempDir(), t.TempDir()
	author, err := store.CreateAuthor("Some Author")
	require.NoError(t, err)

	mk := func(file, title string, failedProbes int) *database.Book {
		p := filepath.Join(src, file)
		tooltest.WriteSilentAudio(t, p, 3)
		b, cerr := store.CreateBook(&database.Book{FilePath: p, Title: title, AuthorID: &author.ID, MetadataReviewStatus: new("matched")})
		require.NoError(t, cerr)
		f := &database.BookFile{BookID: b.ID, FilePath: p, TrackNumber: 1, Format: "mp3"}
		for range failedProbes {
			f.RecordDurationProbeFailure("probe returned 0s")
		}
		require.NoError(t, store.CreateBookFile(f))
		return b
	}
	transient := mk("Batman Year One.mp3", "Batman Year One", 1)
	settled := mk("Hush.mp3", "Hush", database.DeepScanMaxAttempts)

	oldCfg := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(oldCfg) })
	config.SetForTest(func(c *config.Config) {
		c.AutoOrganize = true
		libroot.SetForTest(t, root)
		c.OrganizationStrategy = "copy"
	})

	srv := &Server{store: store, organizeService: newOrganizeServiceForTest(t, store)}
	srv.autoOrganizeScannedBooks(context.Background(),
		[]scanner.Book{{FilePath: transient.FilePath}, {FilePath: settled.FilePath}}, logger.New("test"))

	got, err := store.GetBookByID(transient.ID)
	require.NoError(t, err)
	touched := got.FilePath != transient.FilePath || got.VersionGroupID != nil ||
		(got.LibraryState != nil && *got.LibraryState != "" && *got.LibraryState != "imported")
	require.True(t, touched, "the book whose probe failed once must be measured again and reach the organize pipeline")
	files, err := store.GetBookFiles(transient.ID)
	require.NoError(t, err)
	require.NotEmpty(t, files)
	_, known := files[0].DurationSec()
	require.True(t, known, "the successful re-measurement is stored on the row")

	held, err := store.GetBookByID(settled.ID)
	require.NoError(t, err)
	require.Equal(t, settled.FilePath, held.FilePath, "a row at the attempt ceiling is a settled fault: not moved")
	require.Nil(t, held.VersionGroupID)
}

// The scan hands every book it looked at to the hook, those it left alone
// included. A trashed one without a file row used to get that row here, and so
// did a hidden one and one that was organized before.
func TestAutoOrganizeWritesNothingToABookItDoesNotPlace(t *testing.T) {
	store := autoOrganizeTestStore(t)
	p := filepath.Join(t.TempDir(), "Some Author", "Hush.mp3")
	tooltest.WriteSilentAudio(t, p, 3)
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	root := t.TempDir()
	config.SetForTest(func(c *config.Config) {
		libroot.SetForTest(t, root)
		c.AutoOrganize = true
		c.OrganizationStrategy = "copy"
		c.SupportedExtensions = []string{".mp3"}
	})
	for _, trash := range []database.Book{
		{MarkedForDeletion: new(true)}, {LibraryState: new("deleted")},
		{IsPrimaryVersion: new(false)}, {LibraryState: new("organized_source")},
		{MergedIntoBookID: new("another-book")},
	} {
		trash.Title, trash.FilePath, trash.Duration = "Hush", p, new(3)
		row, err := store.CreateBook(&trash)
		require.NoError(t, err)
		before, err := store.GetBookByID(row.ID)
		require.NoError(t, err)

		srv := &Server{store: store, organizeService: newOrganizeServiceForTest(t, store)}
		srv.autoOrganizeScannedBooks(context.Background(), []scanner.Book{{FilePath: p}}, logger.New("test"))

		after, err := store.GetBookByID(row.ID)
		require.NoError(t, err)
		require.Equal(t, before, after)
		files, err := store.GetBookFiles(row.ID)
		require.NoError(t, err)
		require.Empty(t, files)
		entries, err := os.ReadDir(root)
		require.NoError(t, err)
		require.Empty(t, entries, "nothing was copied into the library")
		require.NoError(t, store.DeleteBook(row.ID))
	}
}

// TestAutoOrganizeLeavesOlderBooksWhereTheyAre: a scan reads the folder of a
// book that was imported long ago and never got a library copy. It used to be
// copied then; only a book imported lately is, while a person's organize still
// takes any.
func TestAutoOrganizeLeavesOlderBooksWhereTheyAre(t *testing.T) {
	if testing.Short() {
		t.Skip("touches the filesystem, ffmpeg and the full organize pipeline")
	}
	store := autoOrganizeTestStore(t)
	src, root := t.TempDir(), t.TempDir()
	author, err := store.CreateAuthor("Some Author")
	require.NoError(t, err)
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) {
		libroot.SetForTest(t, root)
		c.AutoOrganize = true
		c.OrganizationStrategy = "copy"
	})

	var books []scanner.Book
	mk := func(title string, status *string) *database.Book {
		p := filepath.Join(src, title+".mp3")
		tooltest.WriteSilentAudio(t, p, 3)
		b, cerr := store.CreateBook(&database.Book{FilePath: p, Title: title, AuthorID: &author.ID, Duration: new(3), MetadataReviewStatus: status})
		require.NoError(t, cerr)
		books = append(books, scanner.Book{FilePath: p})
		return b
	}
	placed := func(b *database.Book) bool {
		got, gerr := store.GetBookByID(b.ID)
		require.NoError(t, gerr)
		return !organizer.AwaitsFirstPlacement(got)
	}
	srv := &Server{store: store, organizeService: newOrganizeServiceForTest(t, store)}
	scanAfter := func(days int) {
		autoOrganizeNow = func() time.Time { return time.Now().AddDate(0, 0, days) }
		srv.autoOrganizeScannedBooks(context.Background(), books, logger.New("test"))
	}
	t.Cleanup(func() { autoOrganizeNow = time.Now })
	one, two := mk("Hush", nil), mk("Year One", new("matched"))
	waits := mk("Knightfall", nil)

	scanAfter(9)
	for _, b := range []*database.Book{one, two, waits} {
		require.False(t, placed(b), "an older book was copied because its folder was read")
		files, ferr := store.GetBookFiles(b.ID)
		require.NoError(t, ferr)
		require.Empty(t, files, "nothing is written to it either")
	}

	_, err = srv.ensureSingleFileBookFile(one)
	require.NoError(t, err)
	require.NoError(t, srv.organizeService.PerformOrganize(context.Background(), &organizer.Request{BookIDs: []string{one.ID}}, logger.New("test")))
	require.True(t, placed(one), "a person can still organize it")

	scanAfter(5)
	require.True(t, placed(two), "a book held back since its import is still placed")
	require.False(t, placed(waits), "a book nobody matched was placed")

	_, err = store.ModifyBook(waits.ID, func(b *database.Book) error { b.MetadataReviewStatus = new("matched"); return nil })
	require.NoError(t, err)
	scanAfter(30)
	require.True(t, placed(waits), "a book matched after its first week is never placed")
}
