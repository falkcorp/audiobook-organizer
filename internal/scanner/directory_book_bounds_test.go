// file: internal/scanner/directory_book_bounds_test.go
// guid: 6b1d0f83-2c47-4a91-95ea-0d4b7e6c1a52

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// The directory-book verdict in groupFilesIntoBooks used to be decided by the
// first THREE files of a directory, however many files the directory held. A
// flat iTunes author shelf whose first three entries are consecutive chapters
// of one work therefore collapsed into one book: measured in prod on
// 2026-09-19, a 1,494-file "Gene Wolfe" shelf recorded as a single 404.9-hour
// book (eight times over), and 205 books library-wide holding 20.1% of every
// book_file row. See .claude/notes/oversized-and-split-books-2026-09-19.md.
//
// The tests below pin both bounds that replaced the fixed sample, and the two
// shapes that must keep working unchanged.

// unnumberedNames returns n file names that carry no sequence number anywhere,
// so DetectMultiFileGroup cannot claim the folder and the sample/fallthrough
// rule is what decides. The first three sort first.
func unnumberedNames(n int) []string {
	out := make([]string, 0, n)
	out = append(out, "aaa alpha.mp3", "aab bravo.mp3", "aac charlie.mp3")
	for i := len(out); i < n; i++ {
		j := i - 3
		out = append(out, fmt.Sprintf("m%c%c misc.mp3", 'a'+rune(j/26), 'a'+rune(j%26)))
	}
	return out[:n]
}

// writeDirFixture writes the named files into dir; every name in tagged gets a
// real ID3 album frame, the rest are untagged bytes. It returns the paths in
// os.ReadDir (alphabetical) order, which is how the scan walk hands them over.
func writeDirFixture(t *testing.T, dir string, names []string, album string, tagged func(i int) bool) []string {
	t.Helper()
	for i, n := range names {
		content := []byte("untagged " + n)
		if tagged(i) {
			// Distinct bytes per file, after the ID3 frame. Byte-identical
			// fixtures make every file a content duplicate of the first, which
			// sends the hash-dedup branches somewhere no real folder goes and
			// quietly disarms any test that depends on them.
			content = append(id3AlbumFile(album), []byte("payload "+n)...)
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, n), content, 0o644))
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		paths = append(paths, filepath.Join(dir, e.Name()))
	}
	return paths
}

func hasDirectoryBook(books []Book, dir string) bool {
	for _, b := range books {
		if b.FilePath == dir {
			return true
		}
	}
	return false
}

// TestGroupFilesIntoBooks_ThreeAgreeingFilesDoNotClaimALargeDirectory is the
// red test for bound 1. Only the first three files of a 34-file directory
// carry the album tag; every other file is untagged. Under the old
// `sampleSize := min(3, len(files))` those three were the entire evidence and
// the whole directory became ONE book at the directory path.
func TestGroupFilesIntoBooks_ThreeAgreeingFilesDoNotClaimALargeDirectory(t *testing.T) {
	dir := t.TempDir()
	n := directoryBookFastSampleMaxDirFiles + 10
	files := writeDirFixture(t, dir, unnumberedNames(n), "One Work", func(i int) bool { return i < 3 })

	books := groupFilesIntoBooks(context.Background(), files)

	require.False(t, hasDirectoryBook(books, dir),
		"a %d-file directory became ONE book on the evidence of its first 3 files; "+
			"the other %d were never looked at", n, n-3)
	// The three tagged files still group together (they share an album); the
	// untagged rest become their own records rather than being swallowed.
	require.Greater(t, len(books), 1, "expected the directory to split, got %d book(s)", len(books))
}

// TestGroupFilesIntoBooks_UnanimousLargeDirectoryStillOneBook is the other side
// of bound 1: raising the evidence bar must not split a folder whose files all
// agree. 34 files, all carrying one album tag, no sequence numbers in their
// names (so the multi-file detector declines and this rule really is what
// decides) — still exactly one book at the directory path.
func TestGroupFilesIntoBooks_UnanimousLargeDirectoryStillOneBook(t *testing.T) {
	dir := t.TempDir()
	n := directoryBookFastSampleMaxDirFiles + 10
	files := writeDirFixture(t, dir, unnumberedNames(n), "One Work", func(int) bool { return true })

	books := groupFilesIntoBooks(context.Background(), files)

	require.Len(t, books, 1, "a unanimous %d-file folder must stay one book", n)
	require.Equal(t, dir, books[0].FilePath)
}

// TestGroupFilesIntoBooks_TwelveNumberedChaptersStillOneBook is a regression
// guard, not red evidence: a 12-file numbered-chapter folder sharing an album
// tag is claimed by DetectMultiFileGroup before the sample is reached, so it
// was one book before this change and must stay one book after it. It is here
// because "must not regress a genuine multi-file book" is the stated risk of
// the change, and the cheapest way to hold that claim is to assert it.
func TestGroupFilesIntoBooks_TwelveNumberedChaptersStillOneBook(t *testing.T) {
	dir := t.TempDir()
	files := writeDirFixture(t, dir, chapterFiles(12), "Numbered Book", func(int) bool { return true })

	books := groupFilesIntoBooks(context.Background(), files)

	require.Len(t, books, 1, "12 numbered chapters sharing an album must be one book")
	// The one book owns all 12 files either as an explicit segment list or,
	// on the directory-verdict branch, by being the directory itself.
	if books[0].FilePath != dir {
		require.Len(t, books[0].SegmentFiles, 12,
			"the one book must own all 12 chapter files")
	}
}

// TestGroupFilesIntoBooks_HardBoundRefusesAnAuthorShelf is bound 2: no amount
// of agreement lets one book claim more than maxDirectoryBookFiles files out of
// one flat directory. Every file here carries the SAME album tag — unanimous
// evidence — and the directory verdict is still refused, because a folder this
// size sharing one ALBUM tag is an author shelf whose publisher wrote the
// author's name into every tag, not a 400-hour book.
func TestGroupFilesIntoBooks_HardBoundRefusesAnAuthorShelf(t *testing.T) {
	dir := t.TempDir()
	n := maxDirectoryBookFiles + 1
	files := writeDirFixture(t, dir, unnumberedNames(n), "Gene Wolfe", func(int) bool { return true })

	books := groupFilesIntoBooks(context.Background(), files)

	require.False(t, hasDirectoryBook(books, dir),
		"%d files in one flat directory were claimed as a single book despite the hard bound of %d",
		n, maxDirectoryBookFiles)

	// The assertion above is NOT sufficient on its own and was not, in the
	// first cut of this fix: refusing the directory verdict merely sent the
	// unanimous folder into the album-group branch, which emitted ONE book
	// carrying all 251 files as an explicit SegmentFiles list. That book has a
	// FILE as its FilePath, so `hasDirectoryBook` reports false while the
	// 251-row record the bound exists to prevent gets created anyway. Assert
	// the SHAPE: no emitted book may own more than the ceiling, however it
	// carries its files.
	for _, b := range books {
		require.LessOrEqual(t, len(b.SegmentFiles), maxDirectoryBookFiles,
			"book at %s owns %d segment files, above the ceiling of %d",
			b.FilePath, len(b.SegmentFiles), maxDirectoryBookFiles)
	}
}

// TestGroupFilesIntoBooks_HardBoundAppliesToASequentialGroupToo covers the
// other route to an unbounded SegmentFiles list. DetectMultiFileGroup is the
// STRONGER rule and claims a folder before the sample is reached — but
// "stronger" is not "unbounded", and the 2,162-row organized folder measured on
// 2026-09-19 is exactly this shape.
func TestGroupFilesIntoBooks_HardBoundAppliesToASequentialGroupToo(t *testing.T) {
	dir := t.TempDir()
	n := maxDirectoryBookFiles + 1
	files := writeDirFixture(t, dir, chapterFiles(n), "One Long Work", func(int) bool { return true })

	books := groupFilesIntoBooks(context.Background(), files)

	require.False(t, hasDirectoryBook(books, dir))
	for _, b := range books {
		require.LessOrEqual(t, len(b.SegmentFiles), maxDirectoryBookFiles,
			"a sequential group of %d files was emitted as one book of %d segments",
			n, len(b.SegmentFiles))
	}
}

// TestCreateBookFilesForBook_HardBoundAppliesToAnExplicitSegmentList is the
// backstop test. The ceiling used to live inside `if len(segmentFiles) == 0`,
// so a caller handing over an explicit oversized list walked straight past it.
// Every route into this function must hit the same bound.
func TestCreateBookFilesForBook_HardBoundAppliesToAnExplicitSegmentList(t *testing.T) {
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	SetStore(store)
	defer SetStore(nil)

	oldExts := config.Get().SupportedExtensions
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = oldExts }) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

	dir := t.TempDir()
	names := unnumberedNames(maxDirectoryBookFiles + 1)
	segs := make([]string, 0, len(names))
	for _, n := range names {
		p := filepath.Join(dir, n)
		require.NoError(t, os.WriteFile(p, []byte("audio"), 0o644))
		segs = append(segs, p)
	}
	// The album-group shape: FilePath is the FIRST FILE, with every file
	// carried as an explicit segment list.
	row, err := store.CreateBook(&database.Book{FilePath: segs[0], Title: "Author Shelf"})
	require.NoError(t, err)

	rec := &recordingLogger{Logger: logger.New("test")}
	createBookFilesForBook(segs[0], segs, rec, false)

	files, err := store.GetBookFiles(row.ID)
	require.NoError(t, err)
	require.Empty(t, files,
		"an explicit %d-entry segment list was expanded anyway: %d book_file rows created",
		len(segs), len(files))
	require.True(t, rec.sawWarn(), "the refusal was silent")
}

// TestCreateBookFilesForBook_HardBoundRefusesUnboundedExpansion covers the
// second site of the hard bound. A directory-shaped book row that already
// exists — the 205 measured in prod — reaches the nil-segment expansion on
// every rescan without going back through the grouping rule, so the bound has
// to be enforced here too. It refuses rather than truncates: zero rows, and a
// loud warning, instead of a book silently owning an arbitrary prefix of the
// folder.
func TestCreateBookFilesForBook_HardBoundRefusesUnboundedExpansion(t *testing.T) {
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	SetStore(store)
	defer SetStore(nil)

	oldExts := config.Get().SupportedExtensions
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = oldExts }) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

	dir := t.TempDir()
	names := unnumberedNames(maxDirectoryBookFiles + 1)
	for _, n := range names {
		require.NoError(t, os.WriteFile(filepath.Join(dir, n), []byte("audio"), 0o644))
	}
	row, err := store.CreateBook(&database.Book{FilePath: dir, Title: "Author Shelf"})
	require.NoError(t, err)

	rec := &recordingLogger{Logger: logger.New("test")}
	createBookFilesForBook(dir, nil, rec, false)

	files, err := store.GetBookFiles(row.ID)
	require.NoError(t, err)
	require.Empty(t, files,
		"expansion of a %d-file directory book was not refused: %d book_file rows created",
		len(names), len(files))
	require.True(t, rec.sawWarn(), "the refusal was silent; it must be visible in the scan log")
}

// recordingLogger records whether a Warn was emitted, so the refusal can be
// asserted to be VISIBLE rather than merely to have happened.
type recordingLogger struct {
	logger.Logger
	mu    sync.Mutex
	warns int
}

func (l *recordingLogger) Warn(format string, args ...any) {
	l.mu.Lock()
	l.warns++
	l.mu.Unlock()
	l.Logger.Warn(format, args...)
}

func (l *recordingLogger) sawWarn() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.warns > 0
}

// slowLookupStore widens the window that already exists in saveBookToDatabase
// between its `GetBookByFilePath` existence check and the `CreateBook` that
// acts on the answer. It does not invent a race: in prod that gap spans the
// tag reads, hashing and author/series/work resolution of one book, which is
// seconds. The delay makes it deterministic in a test.
type slowLookupStore struct {
	scannerStore
	delay  time.Duration
	probes atomic.Int32
}

// Unwrap opts the wrapper into database.AsCapability (see
// racedRowStore.Unwrap): it only adds latency to one lookup, so capability
// reads must reach the Pebble store behind it however early the save lands.
func (s *slowLookupStore) Unwrap() database.Store { return innerStore(s.scannerStore) }

func (s *slowLookupStore) GetBookByFilePath(path string) (*database.Book, error) {
	s.probes.Add(1)
	time.Sleep(s.delay)
	return s.scannerStore.GetBookByFilePath(path)
}

// TestSaveBookToDatabase_ConcurrentWritersMintOneRowPerPath pins the
// create-if-absent stripe. Two writers save a book at the SAME directory path
// at the same time. Before the fix both read nil, both reached CreateBook, and
// two rows existed at one path — the shape behind the eight "Gene Wolfe" twins,
// each owning its own private full set of 1,494 book_file rows.
//
// A directory path is the probe deliberately: ComputeFileHash of a directory
// fails, so every hash-duplicate branch is skipped and GetBookByFilePath is the
// ONLY thing between two writers and two rows.
func TestSaveBookToDatabase_ConcurrentWritersMintOneRowPerPath(t *testing.T) {
	base, cleanup := setupPebbleStore(t)
	defer cleanup()

	slow := &slowLookupStore{scannerStore: base, delay: 100 * time.Millisecond}
	SetStore(slow)
	defer SetStore(nil)

	dir := t.TempDir()

	const writers = 4
	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i := range writers {
		wg.Go(func() {
			book := &Book{FilePath: dir, Title: "Author Shelf"}
			_, errs[i] = saveBookToDatabase(context.Background(), book)
		})
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "writer %d", i)
	}

	// Count every row at the path, not just the one GetBookByFilePath answers
	// with -- the defect is precisely that the index holds more than one.
	siblings, err := base.GetBooksByTitleInDir("author shelf", filepath.Dir(dir))
	require.NoError(t, err)
	atPath := 0
	for i := range siblings {
		if siblings[i].FilePath == dir {
			atPath++
		}
	}
	require.Equal(t, 1, atPath,
		"%d writers saving one directory path produced %d book rows at it; "+
			"each such row goes on to own its own full set of book_file rows", writers, atPath)
}

// TestProcessBooksParallel_RescanOfAnOversizedFolderDoesNotGrowTheRowCount is
// the end-to-end guard for the amplification this PR exists to stop.
//
// The album-group shape stores FilePath = files[0] and createBookFilesForBook
// then normalizes the row to the DIRECTORY. The next scan re-emits files[0],
// GetBookByFilePath misses, and the hash branch's "fall through to create the
// new (non-primary) record" mints a SECOND row with its own full expansion —
// one more twin per scan, which is the eight-times-over shape measured in prod.
// Scanning the same folder twice must not grow the row count.
func TestProcessBooksParallel_RescanOfAnOversizedFolderDoesNotGrowTheRowCount(t *testing.T) {

	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	SetStore(store)
	defer SetStore(nil)

	oldExts := config.Get().SupportedExtensions
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = oldExts }) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

	dir := t.TempDir()
	files := writeDirFixture(t, dir, unnumberedNames(maxDirectoryBookFiles+1), "Author Shelf", func(int) bool { return true })

	// Count every row, not one row per path. A per-path lookup answers with a
	// single row however many sit at that path, which is exactly the blindness
	// that let the 8x amplification go unseen: it is the duplicates at ONE path
	// that matter here.
	countRows := func() int {
		all, err := store.GetAllBooksCore(0, 0)
		require.NoError(t, err)
		return len(all)
	}

	first := groupFilesIntoBooks(context.Background(), files)
	require.NoError(t, ProcessBooksParallel(context.Background(), first, 2, nil, logger.New("test")))
	after1 := countRows()
	require.Positive(t, after1, "the first pass imported nothing, so the second proves nothing")

	second := groupFilesIntoBooks(context.Background(), files)
	require.NoError(t, ProcessBooksParallel(context.Background(), second, 2, nil, logger.New("test")))
	after2 := countRows()

	t.Logf("book rows after pass 1 = %d, after pass 2 = %d", after1, after2)
	require.Equal(t, after1, after2,
		"a rescan of the same folder grew the book rows from %d to %d; every extra row "+
			"goes on to own its own full set of book_file rows", after1, after2)
}

// racedCreateStore simulates the other writer deterministically: the upsert's
// lookup of the target path (the second one, upsertLookupOfTarget -- the first
// is checkFileOwnership's) reports "no row", which is what sends
// saveBookToDatabase down the create path, and creates the row as it returns,
// so the re-read under the stripe finds it. No sleeps, no goroutines.
type racedCreateStore struct {
	scannerStore
	target  string
	mu      sync.Mutex
	lookups int
	rowID   string
}

// Unwrap opts the wrapper into database.AsCapability (see
// racedRowStore.Unwrap). Without it, a save that lands before the memdb
// warmup publishes fails its ownership lookup with
// ErrRetiredReaderUnavailable instead of reaching the raced create.
func (s *racedCreateStore) Unwrap() database.Store { return innerStore(s.scannerStore) }

func (s *racedCreateStore) GetBookByFilePath(path string) (*database.Book, error) {
	if path == s.target {
		s.mu.Lock()
		s.lookups++
		fire := s.lookups == upsertLookupOfTarget
		s.mu.Unlock()
		if fire {
			row, err := s.scannerStore.CreateBook(&database.Book{FilePath: path, Title: "Raced Copy"})
			if err == nil {
				s.rowID = row.ID
			}
			return nil, nil
		}
	}
	return s.scannerStore.GetBookByFilePath(path)
}

// TestSaveBookToDatabase_RacedMergeCarriesTheVersionLink covers the interaction
// the directory-path race test cannot reach. The hash-duplicate branch writes a
// version group onto the PARTNER row and then clears `existing` so the row
// created here joins it. When that create loses the race, the merge path takes
// over -- and applyScannerFields owns neither version field, so without an
// explicit carry the partner is stranded in a group of one, which reads
// downstream as "this book has other versions" and lists none.
func TestSaveBookToDatabase_RacedMergeCarriesTheVersionLink(t *testing.T) {
	base, cleanup := setupPebbleStore(t)
	defer cleanup()

	dir := t.TempDir()
	partnerPath := filepath.Join(dir, "partner.mp3")
	newPath := filepath.Join(dir, "copy.mp3")
	require.NoError(t, os.WriteFile(partnerPath, []byte("identical bytes"), 0o644))
	require.NoError(t, os.WriteFile(newPath, []byte("identical bytes"), 0o644))

	hash, err := ComputeFileHash(partnerPath)
	require.NoError(t, err)
	partner, err := base.CreateBook(&database.Book{
		FilePath: partnerPath,
		Title:    "Partner",
		FileHash: &hash,
	})
	require.NoError(t, err)

	// The partner's file is gone: with it in place the copy is not imported.
	require.NoError(t, os.Remove(partnerPath))

	raced := &racedCreateStore{scannerStore: base, target: newPath}
	SetStore(raced)
	defer SetStore(nil)

	requireSaved(t)(saveBookToDatabase(context.Background(), &Book{
		FilePath: newPath,
		Title:    "Raced Copy",
		FileHash: hash,
	}))
	require.NotEmpty(t, raced.rowID, "the fixture never created the racing row")

	// The hash-duplicate branch grouped the partner. The row that won the race
	// must be in that same group, or the partner is a group of one.
	partnerAfter, err := base.GetBookByID(partner.ID)
	require.NoError(t, err)
	require.NotNil(t, partnerAfter.VersionGroupID)
	require.NotEmpty(t, *partnerAfter.VersionGroupID,
		"the hash-duplicate branch did not group the partner; the fixture no longer exercises the branch")

	racedRow, err := base.GetBookByID(raced.rowID)
	require.NoError(t, err)
	require.NotNil(t, racedRow.VersionGroupID,
		"the row that won the race carries no version group, so partner %s is stranded in a group of one",
		partner.ID)
	require.Equal(t, *partnerAfter.VersionGroupID, *racedRow.VersionGroupID)
}
