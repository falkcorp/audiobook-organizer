// file: internal/scanner/chapter_grouping_corpus_test.go
// guid: 7da3971e-318d-4e1a-a933-57763dd09b9e

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// The regression corpus for groupFilesIntoBooks (2026-12-02). Each row is one
// folder SHAPE measured splitting a single book into one book per file, or a
// shape that must stay several books. Every fix row is built so that exactly
// the rule it targets rescues it: TestChapterGroupingCorpus_Mutants switches
// each rule off and requires its row (and only the rows listed) to fail.
// Fixture titles are Batman storylines only.

// corpusFileSize is the sparse size every fixture file is truncated to. Small,
// because the tag and duration readers walk every byte of an MP3 with no audio
// frames in it. A row whose stored duration is judged against its size (the
// plausibility rule) names its own size in corpusStored.
const corpusFileSize = 4096

type corpusFile struct {
	name  string
	album string // "" = no readable tag (an untagged or partly downloaded file)
	sec   int    // the duration a probe reports
}

// corpusStored is a book_file row the store already holds for a file, the
// source of the measured bad durations.
type corpusStored struct {
	sec, bitrateKbps int
	size             int64
}

type corpusRow struct {
	name   string
	files  []corpusFile
	stored map[string]corpusStored // by file name
	check  func(dir string, books []Book) error
}

func chapterSeq(format string, n, sec int, album func(i int) string) []corpusFile {
	out := make([]corpusFile, n)
	for i := range out {
		a := ""
		if album != nil {
			a = album(i)
		}
		out[i] = corpusFile{name: fmt.Sprintf(format, i+1), album: a, sec: sec}
	}
	return out
}

func untagged(int) string { return "" }

// writeCorpusDir writes the files (ID3 album frame when tagged), each
// truncated sparse to corpusFileSize, and returns the paths in os.ReadDir
// (alphabetical) order, as the scan walk hands them over.
func writeCorpusDir(t *testing.T, dir string, files []corpusFile, sizes map[string]int64) []string {
	t.Helper()
	for _, f := range files {
		content := []byte("untagged " + f.name)
		if f.album != "" {
			content = append(id3AlbumFile(f.album), []byte("payload "+f.name)...)
		}
		p := filepath.Join(dir, f.name)
		require.NoError(t, os.WriteFile(p, content, 0o644))
		size := int64(corpusFileSize)
		if s, ok := sizes[f.name]; ok {
			size = s
		}
		require.NoError(t, os.Truncate(p, size))
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		paths = append(paths, filepath.Join(dir, e.Name()))
	}
	return paths
}

// corpusRowsStore serves the row's stored book_file rows by path, the way
// the scan's duration read sees them.
type corpusRowsStore struct {
	*database.PebbleStore
	rows map[string]database.BookFile
}

func (s corpusRowsStore) BookFilesAtPath(path string) ([]database.BookFile, error) {
	if r, ok := s.rows[path]; ok {
		return []database.BookFile{r}, nil
	}
	return nil, nil
}

// runCorpusRow groups one row's folder and returns the books.
func runCorpusRow(t *testing.T, row corpusRow) (string, []Book) {
	t.Helper()
	dir := t.TempDir()
	sizes := map[string]int64{}
	for name, s := range row.stored {
		sizes[name] = s.size
	}
	paths := writeCorpusDir(t, dir, row.files, sizes)
	perPath := map[string]int{}
	for _, f := range row.files {
		perPath[filepath.Join(dir, f.name)] = f.sec
	}
	stubChapterDurations(t, 0, perPath)
	if len(row.stored) > 0 {
		store, cleanup := setupPebbleStore(t)
		t.Cleanup(cleanup)
		rows := map[string]database.BookFile{}
		for name, s := range row.stored {
			p := filepath.Join(dir, name)
			rows[p] = database.BookFile{ID: "row-" + name, BookID: "book-" + name, FilePath: p,
				FileSize: s.size, BitrateKbps: s.bitrateKbps, Duration: database.Secs(s.sec)}
		}
		useScannerStore(t, corpusRowsStore{PebbleStore: store, rows: rows})
	}
	return dir, groupFilesIntoBooks(context.Background(), paths)
}

// --- checks ---

func segBases(b Book) []string {
	if len(b.SegmentFiles) == 0 {
		return []string{filepath.Base(b.FilePath)}
	}
	out := make([]string, len(b.SegmentFiles))
	for i, s := range b.SegmentFiles {
		out[i] = filepath.Base(s)
	}
	return out
}

// wantOneBook: exactly one book, holding names in this order, with FilePath
// named firstPath ("" = not checked).
func wantOneBook(names []string, firstPath string) func(string, []Book) error {
	return func(dir string, books []Book) error {
		if len(books) != 1 {
			return fmt.Errorf("want 1 book, got %d: %v", len(books), bookShapes(books))
		}
		if got := segBases(books[0]); !slices.Equal(got, names) {
			return fmt.Errorf("segment order\n got %v\nwant %v", got, names)
		}
		if firstPath != "" && books[0].FilePath != filepath.Join(dir, firstPath) {
			return fmt.Errorf("FilePath %s, want %s", filepath.Base(books[0].FilePath), firstPath)
		}
		return nil
	}
}

// wantShapes: the books' file counts, as a multiset.
func wantShapes(counts ...int) func(string, []Book) error {
	return func(_ string, books []Book) error {
		got := bookShapes(books)
		want := slices.Clone(counts)
		sort.Ints(want)
		if !slices.Equal(got, want) {
			return fmt.Errorf("book file counts %v, want %v", got, want)
		}
		return nil
	}
}

func bookShapes(books []Book) []int {
	out := make([]int, len(books))
	for i, b := range books {
		out[i] = len(segBases(b))
	}
	sort.Ints(out)
	return out
}

func names(files []corpusFile) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.name
	}
	return out
}

// --- the corpus ---

const (
	rowNestedParts     = "nested Part/Chapter markers, Part 2 tags unreadable"
	rowNestedUntagged  = "nested Part/Chapter markers, every tag unreadable"
	rowOneHourParts    = "seven one-hour parts"
	rowDiscTrackTitles = "chapter-titled files with disc-track pairs"
	rowLeadingTitles   = "chapter-titled files with a leading index, few tags"
	rowMixedTags       = "one book, half its tags unreadable"
	rowBogusDuration   = "stored durations the files cannot hold"
	rowOneLongChapter  = "one long chapter among short ones"
	rowSixTaggedBooks  = "six separate m4b books, each its own album"
	rowSixPlainBooks   = "six separate m4b books, untagged and unnumbered"
	rowAuthorShelf     = "an author folder of whole books"
	rowTwoBooksOneDir  = "two chapter sets in one folder, one tagged"

	// Must-stay-separate rows added for the #5171 review: each is held apart
	// by one guard, and its guard's mutant requires it to fail.
	rowShelfOneTagged    = "an author shelf of whole books, one tagged"
	rowBookLengthExtras  = "one book-length file beside short extras of its name"
	rowEmptyKeys         = "a tagged numbered run beside an untagged Chapter run"
	rowOtherFormatRest   = "a tagged mp3 run beside the rest of its numbers in another format"
	rowRepeatedPositions = "a tagged run beside an untagged run numbered the same"
	rowDiscTrackNovels   = "disc-track numbered whole books"
	rowYearNumbered      = "year-numbered works, half tagged"
	rowSixWorksOneTagged = "six 45-minute works with a leading index, one tagged"
	rowTwoParts          = "two one-hour parts, untagged"
	rowChapterAlbums     = "chapters each tagged with an album of its own"
	rowNovelAlbums       = "numbered whole books, each its own album"
	// Held apart by two guards at once (median and album coverage), so no
	// single mutant fails it.
	rowNovelsOneTagged = "leading-indexed whole books, one tagged"
)

func corpusRows() []corpusRow {
	album := func(a string) func(int) string { return func(int) string { return a } }

	// Chapters numbered per part, no leading index (so the
	// whole-folder rule cannot claim it). Part 1's tags read, Part 2's do not.
	var nested []corpusFile
	for part := 1; part <= 2; part++ {
		for ch := 1; ch <= 13; ch++ { // 26 files: above the small-folder sample, so the album pass decides
			a := ""
			if part == 1 {
				a = "Gotham Knights"
			}
			nested = append(nested, corpusFile{name: fmt.Sprintf("Gotham Knights (Unabridged) Part %d, Chapter %02d.mp3", part, ch), album: a, sec: 400})
		}
	}
	var nestedUntagged []corpusFile
	for part := 1; part <= 2; part++ {
		for ch := 1; ch <= 5; ch++ {
			nestedUntagged = append(nestedUntagged, corpusFile{name: fmt.Sprintf("No Mans Land Part %d, Chapter %d.mp3", part, ch), sec: 400})
		}
	}

	discTrack := []corpusFile{
		{name: "01-01 The Court of Owls (Part 1).mp3", sec: 1500},
		{name: "01-02 The Court of Owls (Part 2).mp3", sec: 1500},
		{name: "01-03 Night of the Owls.mp3", sec: 1500},
		{name: "01-04 City of Owls.mp3", sec: 1500},
		{name: "02-01 Zero Year.mp3", sec: 1500},
		{name: "02-02 Endgame.mp3", sec: 1500},
		{name: "02-03 Death of the Family.mp3", sec: 1500},
		{name: "02-04 Knightfall.mp3", sec: 1500},
	}

	titles := []string{"Year One", "The Long Halloween", "Dark Victory", "Hush", "War Games",
		"Under the Hood", "The Black Mirror", "Cataclysm", "Contagion", "Legacy", "Prodigal", "Fugitive"}
	var leading []corpusFile
	for i, title := range titles {
		a := ""
		// Half the files tagged (the folder rule wants the album to cover at
		// least half), and never the first: the small-folder sample would
		// claim the folder on its first three files.
		if i%2 == 1 {
			a = "Batman"
		}
		leading = append(leading, corpusFile{name: fmt.Sprintf("%02d %s.mp3", i+1, title), album: a, sec: 1500})
	}

	mixed := chapterSeq("Hush %03d.mp3", 40, 400, func(i int) string {
		if i%2 == 1 {
			return "Hush"
		}
		return ""
	})

	bogus := append(chapterSeq("Endgame - Chapter %d.mp3", 4, 533, nil),
		corpusFile{name: "Endgame Interview.mp3", sec: 900}, corpusFile{name: "Endgame Trailer.mp3", sec: 120})
	bogusStored := map[string]corpusStored{}
	for i := 1; i <= 3; i++ {
		bogusStored[fmt.Sprintf("Endgame - Chapter %d.mp3", i)] = corpusStored{sec: 11_435, bitrateKbps: 77, size: 5_100_000}
	}

	oneLong := append(chapterSeq("Zero Year - Chapter %d.mp3", 5, 300, nil),
		corpusFile{name: "Zero Year Interview.mp3", sec: 900}, corpusFile{name: "Zero Year Trailer.mp3", sec: 120})
	oneLong[2].sec = 900 // a real 15-minute chapter, over the 10-minute threshold

	sixTitles := []string{"Year One", "The Killing Joke", "Arkham Asylum", "The Long Halloween", "Dark Victory", "Hush"}
	var sixTagged, sixPlain []corpusFile
	for i, title := range sixTitles {
		sixTagged = append(sixTagged, corpusFile{name: fmt.Sprintf("%02d - %s.m4b", i+1, title), album: title, sec: 10 * 3600})
		sixPlain = append(sixPlain, corpusFile{name: title + ".m4b", sec: 10 * 3600})
	}

	shelf := append(chapterSeq("Batman %02d.mp3", 3, 9*3600, nil),
		corpusFile{name: "The Killing Joke.mp3", sec: 2 * 3600}, corpusFile{name: "Arkham Asylum.mp3", sec: 3 * 3600})

	twoBooks := append(chapterSeq("Hush %02d.mp3", 10, 300, album("Hush")),
		chapterSeq("Arkham Asylum %02d.mp3", 10, 300, nil)...)

	shelfOneTagged := chapterSeq("Batman %02d.mp3", 5, 10*3600, func(i int) string {
		if i == 2 {
			return "Batman"
		}
		return ""
	})

	bookLengthExtras := []corpusFile{
		{name: "Hush 1.mp3", sec: 10 * 3600}, {name: "Hush 2.mp3", sec: 480}, {name: "Hush 3.mp3", sec: 480},
		{name: "Hush Interview.mp3", sec: 900}, {name: "Hush Trailer.mp3", sec: 120},
	}

	// The second run continues the first's numbering (14..26): only the empty
	// key keeps it apart. Numbered 1..13 as well, the distinct-position guard
	// would hold it too and no single mutant would isolate either guard.
	emptyKeys := chapterSeq("%02d.mp3", 13, 400, album("Batman"))
	for ch := 14; ch <= 26; ch++ {
		emptyKeys = append(emptyKeys, corpusFile{name: fmt.Sprintf("Chapter %d.mp3", ch), sec: 400})
	}

	// Chapters 5-12 tagged mp3, 1-4 the same book's opening as untagged m4a:
	// distinct positions, so only the same-format rule keeps the m4a files
	// apart. (The m4a files sort first, so the directory's three-file album
	// sample is not unanimous and the album pass decides.)
	var otherFormat []corpusFile
	for ch := 1; ch <= 4; ch++ {
		otherFormat = append(otherFormat, corpusFile{name: fmt.Sprintf("Batman Hush %02d.m4a", ch), sec: 400})
	}
	for ch := 5; ch <= 12; ch++ {
		otherFormat = append(otherFormat, corpusFile{name: fmt.Sprintf("Batman Hush %02d.mp3", ch), album: "Batman Hush", sec: 400})
	}

	// The same key and format, numbered the same way: only the distinct-
	// position rule keeps the second run from folding into the first.
	repeated := chapterSeq("Batman Hush %02d.mp3", 8, 400, album("Batman Hush"))
	repeated = append(repeated, chapterSeq("Batman Hush - %02d.mp3", 8, 400, nil)...)

	novelTitles := []string{"Year One", "Hush", "Zero Year", "Endgame", "Knightfall", "Cataclysm", "Contagion", "Legacy", "Fugitive"}
	var discNovels []corpusFile
	for i, title := range novelTitles {
		discNovels = append(discNovels, corpusFile{name: fmt.Sprintf("%02d-%02d %s.mp3", i/3+1, i%3+1, title), sec: 10 * 3600})
	}

	var years, sixWorks, novelsOneTagged []corpusFile
	for i, title := range novelTitles[:4] {
		a := ""
		if i%2 == 1 {
			a = "Batman"
		}
		years = append(years, corpusFile{name: fmt.Sprintf("%d - %s.mp3", 1989+i, title), album: a, sec: 45 * 60})
	}
	for i, title := range novelTitles[:6] {
		a := ""
		if i == 3 {
			a = "Batman"
		}
		sixWorks = append(sixWorks, corpusFile{name: fmt.Sprintf("%02d %s.mp3", i+1, title), album: a, sec: 45 * 60})
		novelsOneTagged = append(novelsOneTagged, corpusFile{name: fmt.Sprintf("%02d %s.mp3", i+1, title), album: a, sec: 10 * 3600})
	}

	numbered := func(i int) string { return fmt.Sprintf("Knightfall %d", i+1) }

	return []corpusRow{
		{name: rowNestedParts, files: nested, check: wantOneBook(names(nested), "Gotham Knights (Unabridged) Part 1, Chapter 01.mp3")},
		{name: rowNestedUntagged, files: nestedUntagged, check: wantOneBook(names(nestedUntagged), "")},
		{name: rowOneHourParts, files: chapterSeq("Knightfall Part%02d.mp3", 7, 3600, untagged), check: wantOneBook(names(chapterSeq("Knightfall Part%02d.mp3", 7, 0, nil)), "Knightfall Part01.mp3")},
		{name: rowDiscTrackTitles, files: discTrack, check: wantOneBook(names(discTrack), "01-01 The Court of Owls (Part 1).mp3")},
		{name: rowLeadingTitles, files: leading, check: wantOneBook(names(leading), "01 Year One.mp3")},
		// FilePath is the first TAGGED file: the album group's lookup key.
		{name: rowMixedTags, files: mixed, check: wantOneBook(names(mixed), "Hush 002.mp3")},
		{name: rowBogusDuration, files: bogus, stored: bogusStored, check: wantShapes(4, 1, 1)},
		{name: rowOneLongChapter, files: oneLong, check: wantShapes(5, 1, 1)},
		{name: rowSixTaggedBooks, files: sixTagged, check: wantShapes(1, 1, 1, 1, 1, 1)},
		{name: rowSixPlainBooks, files: sixPlain, check: wantShapes(1, 1, 1, 1, 1, 1)},
		{name: rowAuthorShelf, files: shelf, check: wantShapes(1, 1, 1, 1, 1)},
		{name: rowTwoBooksOneDir, files: twoBooks, check: wantShapes(10, 10)},
		{name: rowShelfOneTagged, files: shelfOneTagged, check: wantShapes(1, 1, 1, 1, 1)},
		{name: rowBookLengthExtras, files: bookLengthExtras, check: wantShapes(1, 1, 1, 1, 1)},
		// Two runs, each its own book: the empty key proves nothing shared.
		{name: rowEmptyKeys, files: emptyKeys, check: wantShapes(13, 13)},
		{name: rowOtherFormatRest, files: otherFormat, check: wantShapes(8, 4)},
		{name: rowRepeatedPositions, files: repeated, check: wantShapes(8, 8)},
		{name: rowDiscTrackNovels, files: discNovels, check: wantShapes(1, 1, 1, 1, 1, 1, 1, 1, 1)},
		// The two tagged files share an album and are one album book.
		{name: rowYearNumbered, files: years, check: wantShapes(2, 1, 1)},
		{name: rowSixWorksOneTagged, files: sixWorks, check: wantShapes(1, 1, 1, 1, 1, 1)},
		{name: rowTwoParts, files: chapterSeq("Knightfall Part%02d.mp3", 2, 3600, nil), check: wantShapes(2)},
		{name: rowChapterAlbums, files: chapterSeq("Knightfall %d.mp3", 5, 300, numbered), check: wantShapes(5)},
		{name: rowNovelAlbums, files: chapterSeq("Knightfall %d.mp3", 5, 10*3600, numbered), check: wantShapes(1, 1, 1, 1, 1)},
		{name: rowNovelsOneTagged, files: novelsOneTagged, check: wantShapes(1, 1, 1, 1, 1, 1)},
	}
}

func TestChapterGroupingCorpus(t *testing.T) {
	for _, row := range corpusRows() {
		t.Run(row.name, func(t *testing.T) {
			dir, books := runCorpusRow(t, row)
			require.NoError(t, row.check(dir, books))
		})
	}
}

// TestChapterGroupingCorpus_Mutants switches each rule off in turn and
// requires exactly the listed rows to fail. A rule whose rows still pass
// without it is not what rescues them; a row failing that is not listed
// means two rules overlap there and the corpus no longer isolates them.
func TestChapterGroupingCorpus_Mutants(t *testing.T) {
	mutants := []struct {
		name    string
		disable func(t *testing.T)
		fails   []string
	}{
		{"nested markers", func(t *testing.T) { t.Cleanup(metadata.SetNestedChapterMarkersForTest(false)) },
			[]string{rowNestedParts, rowNestedUntagged}},
		{"duration plausibility", func(t *testing.T) { disableGroupingRule(t, ruleDurationPlausibility) },
			[]string{rowBogusDuration}},
		{"majority short", func(t *testing.T) { disableGroupingRule(t, ruleMajorityShort) },
			[]string{rowOneLongChapter}},
		{"part/disc set", func(t *testing.T) { disableGroupingRule(t, rulePartDiscSet) },
			[]string{rowOneHourParts, rowTwoParts}},
		{"two parts", func(t *testing.T) { disableGroupingRule(t, rulePartPair) },
			[]string{rowTwoParts}},
		{"numbered albums", func(t *testing.T) { disableGroupingRule(t, ruleNumberedAlbums) },
			[]string{rowChapterAlbums}},
		{"fold untagged", func(t *testing.T) { disableGroupingRule(t, ruleFoldUntagged) },
			[]string{rowNestedParts, rowMixedTags}},
		{"chapter position order", func(t *testing.T) { disableGroupingRule(t, ruleChapterPositionOrder) },
			[]string{rowNestedUntagged}},
		{"book-length guard", func(t *testing.T) { disableGroupingRule(t, ruleBookLengthGuard) },
			[]string{rowBookLengthExtras}},
		{"fold evidence guard", func(t *testing.T) { disableGroupingRule(t, ruleFoldEvidence) },
			[]string{rowShelfOneTagged}},
		{"fold non-empty key guard", func(t *testing.T) { disableGroupingRule(t, ruleFoldNonEmptyKey) },
			[]string{rowEmptyKeys}},
		{"fold same format", func(t *testing.T) { disableGroupingRule(t, ruleFoldSameFormat) },
			[]string{rowOtherFormatRest}},
		{"fold distinct positions", func(t *testing.T) { disableGroupingRule(t, ruleFoldDistinctPositions) },
			[]string{rowRepeatedPositions}},
		{"folder median guard", func(t *testing.T) { disableGroupingRule(t, ruleFolderMedianGuard) },
			[]string{rowDiscTrackNovels}},
		{"folder contiguity guard", func(t *testing.T) { disableGroupingRule(t, ruleFolderContiguityGuard) },
			[]string{rowYearNumbered}},
		{"folder album coverage guard", func(t *testing.T) { disableGroupingRule(t, ruleFolderAlbumCoverage) },
			[]string{rowSixWorksOneTagged}},
		{"folder chapters", func(t *testing.T) { disableGroupingRule(t, ruleFolderChapters) },
			[]string{rowDiscTrackTitles, rowLeadingTitles}},
	}
	rows := corpusRows()
	for _, m := range mutants {
		t.Run(m.name, func(t *testing.T) {
			m.disable(t)
			var failed []string
			for _, row := range rows {
				var err error
				t.Run(row.name, func(t *testing.T) {
					dir, books := runCorpusRow(t, row)
					err = row.check(dir, books)
				})
				if err != nil {
					failed = append(failed, row.name)
				}
			}
			require.ElementsMatch(t, m.fails, failed, "rows failing with %s off", m.name)
		})
	}
}

func disableGroupingRule(t *testing.T, r groupingRule) {
	t.Helper()
	prev := disabledGroupingRules.Load()
	disabledGroupingRules.Store(prev | uint32(r))
	t.Cleanup(func() { disabledGroupingRules.Store(prev) })
}

// TestChapterGrouping_RescanOfAlreadySplitFolderDoesNoDamage: real folders
// of these shapes were imported as one book per file before the fix. The
// rules now group the folder as one book, whose files those books own; the
// scan hands the group back to them (deferGroupsToOwnership) and must
// neither create a book over them, nor give any file a second owner, nor
// repoint a row, nor leave one of them refused and flagged for rescan.
// Healing them is the separate repair step.
func TestChapterGrouping_RescanOfAlreadySplitFolderDoesNoDamage(t *testing.T) {
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	store.WaitForWarmup()
	useScannerStore(t, store)
	oldExts := config.Get().SupportedExtensions
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = oldExts }) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

	files := chapterSeq("Knightfall Part%02d.mp3", 7, 3600, nil)
	dir := t.TempDir()
	paths := writeCorpusDir(t, dir, files, nil)
	stubChapterDurations(t, 3600, nil)

	owner := map[string]string{}
	for _, p := range paths {
		b, err := store.CreateBook(&database.Book{Title: filepath.Base(p), FilePath: p})
		require.NoError(t, err)
		require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: p, TrackNumber: 1}))
		owner[p] = b.ID
	}
	require.NoError(t, store.MarkNeedsRescan(owner[paths[0]]))

	require.Len(t, groupFilesByRules(context.Background(), paths), 1, "the rules must see the folder as one book")
	books := groupFilesIntoBooks(context.Background(), paths)
	require.Len(t, books, len(paths), "the group must go back to the books that own its files")
	skips := &OwnershipSkips{}
	ctx := withOwnershipSkips(context.Background(), skips)
	require.NoError(t, ProcessBooksParallel(ctx, books, 2, nil, logger.New("test")))
	require.Zero(t, skips.Total(), "a scanned book was refused for its files' ownership")
	flagged, err := store.GetBookByID(owner[paths[0]])
	require.NoError(t, err)
	require.False(t, flagged.NeedsRescan != nil && *flagged.NeedsRescan, "the flagged book was not re-read")

	all, err := store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, all, len(paths), "the rescan created a book over files other books own")
	for _, p := range paths {
		rows, err := database.BookFileRowsAtPath(store, p)
		require.NoError(t, err)
		require.Len(t, rows, 1, "%s has %d rows", filepath.Base(p), len(rows))
		require.Equal(t, owner[p], rows[0].BookID, "%s was repointed", filepath.Base(p))
	}
}

// TestChapterGrouping_RescanOfHalfTaggedFolderDoesNoDamage is the fold
// shape's rescan: the tagged half was imported as one album book, the
// untagged half as one book per file. The rules see one book over all of
// them; the scan hands it back to those books and must create nothing,
// repoint nothing and refuse nothing.
func TestChapterGrouping_RescanOfHalfTaggedFolderDoesNoDamage(t *testing.T) {
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	store.WaitForWarmup()
	useScannerStore(t, store)
	oldExts := config.Get().SupportedExtensions
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = oldExts }) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

	files := chapterSeq("Hush %03d.mp3", 30, 400, func(i int) string {
		if i%2 == 1 {
			return "Hush"
		}
		return ""
	})
	dir := t.TempDir()
	paths := writeCorpusDir(t, dir, files, nil)
	stubChapterDurations(t, 400, nil)

	owner := map[string]string{}
	album, err := store.CreateBook(&database.Book{Title: "Hush", FilePath: filepath.Join(dir, "Hush 002.mp3")})
	require.NoError(t, err)
	for i, f := range files {
		p := filepath.Join(dir, f.name)
		id := album.ID
		if f.album == "" {
			b, err := store.CreateBook(&database.Book{Title: f.name, FilePath: p})
			require.NoError(t, err)
			id = b.ID
		}
		require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: id, FilePath: p, TrackNumber: i + 1}))
		owner[p] = id
	}
	before, err := store.GetAllBooksCore(0, 0)
	require.NoError(t, err)

	require.Len(t, groupFilesByRules(context.Background(), paths), 1, "the rules must see the folder as one book")
	books := groupFilesIntoBooks(context.Background(), paths)
	require.Len(t, books, len(before), "the group must go back to the books that own its files")
	skips := &OwnershipSkips{}
	ctx := withOwnershipSkips(context.Background(), skips)
	require.NoError(t, ProcessBooksParallel(ctx, books, 2, nil, logger.New("test")))
	require.Zero(t, skips.Total(), "a scanned book was refused for its files' ownership")

	after, err := store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, after, len(before), "the rescan created a book over files other books own")
	for _, p := range paths {
		rows, err := database.BookFileRowsAtPath(store, p)
		require.NoError(t, err)
		require.Len(t, rows, 1, "%s has %d rows", filepath.Base(p), len(rows))
		require.Equal(t, owner[p], rows[0].BookID, "%s was repointed", filepath.Base(p))
	}
}

// TestChapterGrouping_RescanWithUnownedArrivals covers files that are NEW on
// disk next to an imported tagged book. checkFileOwnership appends unowned
// files to a book that owns the rest of a scanned group (a staged arrival),
// so whatever the fold claims on a rescan becomes that book's rows.
func TestChapterGrouping_RescanWithUnownedArrivals(t *testing.T) {
	setup := func(t *testing.T) *database.PebbleStore {
		store, cleanup := setupPebbleStore(t)
		t.Cleanup(cleanup)
		store.WaitForWarmup()
		useScannerStore(t, store)
		oldExts := config.Get().SupportedExtensions
		t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = oldExts }) })
		config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
		return store
	}
	// importOwner creates the already-imported tagged book owning owned.
	importOwner := func(t *testing.T, store *database.PebbleStore, dir string, owned []string) string {
		b, err := store.CreateBook(&database.Book{Title: "Batman", FilePath: filepath.Join(dir, owned[0])})
		require.NoError(t, err)
		for i, n := range owned {
			require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: filepath.Join(dir, n), TrackNumber: i + 1}))
		}
		return b.ID
	}
	ownerRows := func(t *testing.T, store *database.PebbleStore, id string) []string {
		rows, err := store.GetBookFiles(id)
		require.NoError(t, err)
		var out []string
		for _, r := range rows {
			out = append(out, filepath.Base(r.FilePath))
		}
		sort.Strings(out)
		return out
	}

	t.Run("whole books of the same name do not attach to the tagged one", func(t *testing.T) {
		store := setup(t)
		files := chapterSeq("Batman %02d.mp3", 3, 10*3600, func(i int) string {
			if i == 0 {
				return "Batman"
			}
			return ""
		})
		dir := t.TempDir()
		paths := writeCorpusDir(t, dir, files, nil)
		stubChapterDurations(t, 10*3600, nil)
		owner := importOwner(t, store, dir, []string{"Batman 01.mp3"})

		books := groupFilesIntoBooks(context.Background(), paths)
		require.NoError(t, ProcessBooksParallel(context.Background(), books, 2, nil, logger.New("test")))

		require.Equal(t, []string{"Batman 01.mp3"}, ownerRows(t, store, owner), "an unrelated whole book attached to the tagged book")
		for _, n := range []string{"Batman 02.mp3", "Batman 03.mp3"} {
			rows, err := database.BookFileRowsAtPath(store, filepath.Join(dir, n))
			require.NoError(t, err)
			for _, r := range rows {
				require.NotEqual(t, owner, r.BookID, "%s attached to the tagged book", n)
			}
		}
	})

	t.Run("the rest of a partly downloaded book joins it", func(t *testing.T) {
		store := setup(t)
		files := chapterSeq("Hush %03d.mp3", 20, 400, func(i int) string {
			if i < 10 {
				return "Hush"
			}
			return ""
		})
		dir := t.TempDir()
		paths := writeCorpusDir(t, dir, files, nil)
		stubChapterDurations(t, 400, nil)
		owned := names(files[:10])
		owner := importOwner(t, store, dir, owned)
		before, err := store.GetAllBooksCore(0, 0)
		require.NoError(t, err)

		books := groupFilesIntoBooks(context.Background(), paths)
		require.Len(t, books, 1)
		require.NoError(t, ProcessBooksParallel(context.Background(), books, 2, nil, logger.New("test")))

		after, err := store.GetAllBooksCore(0, 0)
		require.NoError(t, err)
		require.Len(t, after, len(before), "the arrivals became a new book")
		require.Equal(t, names(files), ownerRows(t, store, owner), "the arrivals did not join their book")
	})
}
