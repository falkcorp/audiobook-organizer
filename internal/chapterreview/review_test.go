// file: internal/chapterreview/review_test.go
// version: 1.0.3
// guid: 5e0a7c34-d812-4b69-83f1-9c4e2a6b10d7
// last-edited: 2026-12-06

package chapterreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

// fakeLibrary is the book and file rows. Tests change it between requests (a
// soft-delete drops a book, a retire flips a file), so reads copy under a lock and
// the mutators are methods; the test then moves the generation, as a store write
// would.
type fakeLibrary struct {
	mu    sync.Mutex
	books []database.BookSearchRow
	files []database.BookFileCore
}

func (f *fakeLibrary) ListBookSearchRows() ([]database.BookSearchRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.books), nil
}

func (f *fakeLibrary) GetAllBookFilesCore() ([]database.BookFileCore, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.files), nil
}

// dropBook removes a book row, as a soft-delete does for ListBookSearchRows.
func (f *fakeLibrary) dropBook(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.books = slices.DeleteFunc(f.books, func(b database.BookSearchRow) bool { return b.ID == id })
}

// retireFile marks one file row retired.
func (f *fakeLibrary) retireFile(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.files {
		if f.files[i].ID == id {
			f.files[i].Retired = true
		}
	}
}

// setDuration re-probes one file.
func (f *fakeLibrary) setDuration(id string, secs int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.files {
		if f.files[i].ID == id {
			f.files[i].Duration = &secs
		}
	}
}

// fakeSets is the chapter-table scanner. gen is the chapter generation, genCalls
// counts ChapterGeneration reads (every request reads it once on arrival, every
// build once before its scan, so a test can tell when callers have arrived), scans
// counts ScanChapterSets calls, and gate (when non-nil) blocks a scan until it is
// closed, so a test can hold a derivation open.
//
// A scan copies the data on entry, BEFORE it waits at the gate, as the real store
// does (the iterator's view is fixed when it opens): a write that lands while the
// scan is held is not in that scan's result, which is what lets a test tell a build
// that began before a write from one that began after it.
type fakeSets struct {
	mu       sync.Mutex
	order    []string
	sets     map[string][]database.Chapter
	err      error
	gen      atomic.Uint64
	genCalls atomic.Int64
	scans    atomic.Int64
	gate     chan struct{}
	// listing is the listing generation (book, file, author and version writes);
	// active maps a book to its active version.
	listing atomic.Uint64
	active  map[string]string
}

func (f *fakeSets) ChapterGeneration() uint64 {
	f.genCalls.Add(1)
	return f.gen.Load()
}

func (f *fakeSets) ListingGeneration() uint64 { return f.listing.Load() }

func (f *fakeSets) ActiveVersionIDs() (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.active), nil
}

// put replaces one book's stored set, as a chapter write would (the caller moves
// the generation).
func (f *fakeSets) put(id string, chapters []database.Chapter) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sets[id]; !ok {
		f.order = append(f.order, id)
		slices.Sort(f.order)
	}
	f.sets[id] = chapters
}

func (f *fakeSets) setGate(g chan struct{}) {
	f.mu.Lock()
	f.gate = g
	f.mu.Unlock()
}

func (f *fakeSets) setErr(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

func (f *fakeSets) ScanChapterSets(fn func(string, []database.Chapter) error) error {
	f.scans.Add(1)
	f.mu.Lock()
	order, data, gate, err := slices.Clone(f.order), maps.Clone(f.sets), f.gate, f.err
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if err != nil {
		return err
	}
	for _, id := range order {
		if err := fn(id, data[id]); err != nil {
			return err
		}
	}
	return nil
}

type fakeReviews struct{ items []database.ReviewItem }

func (f fakeReviews) ListReviewItems(flt database.ReviewFilter) ([]database.ReviewItem, int, error) {
	var all []database.ReviewItem
	for _, it := range f.items {
		if it.Kind == flt.Kind && it.Status == flt.Status {
			all = append(all, it)
		}
	}
	start := min(flt.Offset, len(all))
	end := min(start+flt.Limit, len(all))
	return all[start:end], len(all), nil
}

func fileOf(bookID string, secs int) database.BookFileCore {
	d := secs
	return database.BookFileCore{ID: bookID + "-f", BookID: bookID, Duration: &d}
}

// namedFile is one live file of a multi-file book: a title, a path and a duration.
func namedFile(bookID, name string, secs int) database.BookFileCore {
	d := secs
	return database.BookFileCore{ID: bookID + "-" + name, BookID: bookID, Title: name, FilePath: "/library/" + bookID + "/" + name + ".mp3", Duration: &d}
}

// unmeasuredFile is a live file whose duration was never measured.
func unmeasuredFile(bookID, name string) database.BookFileCore {
	return database.BookFileCore{ID: bookID + "-" + name, BookID: bookID, Title: name, FilePath: "/library/" + bookID + "/" + name + ".mp3"}
}

// setEnd is where irregularSet(...titles) ends, so a file's duration can be made
// to match a set exactly.
func setEnd(source string, titles ...string) int {
	set := irregularSet(source, titles...)
	return int(set[len(set)-1].EndSec)
}

func set(source string, titles ...string) []database.Chapter {
	out := make([]database.Chapter, len(titles))
	for i, t := range titles {
		out[i] = database.Chapter{ID: i, StartSec: float64(i) * 600, EndSec: float64(i+1) * 600, Title: t, Source: source}
	}
	return out
}

// irregularSet is a set whose boundaries are not a grid, so only its titles can
// be wrong.
func irregularSet(source string, titles ...string) []database.Chapter {
	out := make([]database.Chapter, len(titles))
	start := 0.0
	for i, t := range titles {
		length := 400 + float64(i*i)*310 + float64(i%2)*95
		out[i] = database.Chapter{ID: i, StartSec: start, EndSec: start + length, Title: t, Source: source}
		start += length
	}
	return out
}

func refusal(t *testing.T, bookID, attempted string) database.ReviewItem {
	t.Helper()
	body, err := json.Marshal(database.ChapterRefusalPayload{BookID: bookID, AttemptedSource: attempted, Reason: "boundary_match_below_threshold"})
	if err != nil {
		t.Fatal(err)
	}
	return database.ReviewItem{
		ID: "rv-" + bookID, Kind: database.ReviewKindChaptersRefused, Status: database.ReviewStatusPending,
		FolderRef: bookID, Payload: string(body),
	}
}

// fixture is a small Gotham library; every shape the queue distinguishes appears once.
func fixture(t *testing.T) Deps {
	t.Helper()
	gainedEnd := setEnd("", "Opening", "The Joke", "Epilogue")
	books := []database.BookSearchRow{
		{ID: "b-nostore", Title: "Year One", AuthorName: "Bruce Wayne"},
		{ID: "b-synth", Title: "The Long Halloween", AuthorName: "Selina Kyle"},
		{ID: "b-legacy-multi", Title: "Dark Victory", AuthorName: "Selina Kyle"},
		{ID: "b-legacy-single-whole", Title: "Hush", AuthorName: "Selina Kyle"},
		{ID: "b-legacy-real", Title: "The Killing Joke", AuthorName: "Alfred Pennyworth"},
		{ID: "b-track-rip", Title: "Knightfall", AuthorName: "Barbara Gordon"},
		{ID: "b-detected", Title: "Batman: Earth One", AuthorName: "Dick Grayson"},
		{ID: "b-provider", Title: "Court of Owls", AuthorName: "Lucius Fox"},
		{ID: "b-refused", Title: "Zero Year", AuthorName: "Lucius Fox"},
		{ID: "b-refused-superseded", Title: "Endgame", AuthorName: "Lucius Fox"},
		{ID: "b-nofiles", Title: "Batman: Hush Returns", AuthorName: "Selina Kyle"},
		{ID: "b-retired", Title: "Batman: Contagion", AuthorName: "Harvey Dent"},
		{ID: "b-needs-titles", Title: "Arkham Asylum", AuthorName: "Leslie Thompkins"},
		{ID: "b-legacy-gained-file", Title: "Battle for the Cowl", AuthorName: "Tim Drake"},
		{ID: "b-embedded-gained-file", Title: "Night of the Owls", AuthorName: "Jason Todd"},
		{ID: "b-detected-multi", Title: "Death of the Family", AuthorName: "Jim Gordon"},
		{ID: "b-unmeasured-multi", Title: "Under the Red Hood", AuthorName: "Oswald Cobblepot"},
		{ID: "b-legacy-moved-files", Title: "Gotham Central", AuthorName: "Alfred Pennyworth"},
	}
	files := []database.BookFileCore{
		fileOf("b-nostore", 36000),
		// Multi-file books carry durations that agree with their stored sets (the
		// set() helper writes 600 s chapters), so only the books that mean to
		// disagree do.
		fileOf("b-synth", 600), fileOf("b-synth", 600),
		// Listed out of order on purpose: the library read does not return a book's
		// files in track order, and the shape test must not depend on it.
		namedFile("b-legacy-multi", "Disc 3", 600), namedFile("b-legacy-multi", "Disc 1", 600), namedFile("b-legacy-multi", "Disc 2", 600),
		fileOf("b-legacy-single-whole", 7200),
		fileOf("b-legacy-real", 5400),
		fileOf("b-track-rip", 9000),
		fileOf("b-detected", 6000),
		fileOf("b-provider", 6000),
		fileOf("b-refused", 6000),
		fileOf("b-refused-superseded", 6000),
		fileOf("b-needs-titles", 9000),
		// A legacy set of real chapters whose book later gained a second file: the
		// set ends where the first file did.
		namedFile("b-legacy-gained-file", "Part A", gainedEnd), namedFile("b-legacy-gained-file", "Part B", 3000),
		// An embedded single m4b's chapters, then a second file was added.
		namedFile("b-embedded-gained-file", "Part A", gainedEnd), namedFile("b-embedded-gained-file", "Part B", 4000),
		// A detected set that covers both files exactly: nothing to review.
		namedFile("b-detected-multi", "Part A", 1800), namedFile("b-detected-multi", "Part B", gainedEnd-1800),
		// One file was never measured: the total is unknown and no claim is made.
		namedFile("b-unmeasured-multi", "Part A", 600), unmeasuredFile("b-unmeasured-multi", "Part B"),
	}
	// A legacy per-file set whose files were organized after it was written: the
	// paths changed and the file rows carry no title, so only the name each file was
	// imported under (OriginalFilename) still matches the chapter titles. The file
	// durations differ from the chapter lengths (same total), so the length test
	// cannot rescue it either.
	for i, secs := range []int{500, 600, 700, 800} {
		d := secs
		files = append(files, database.BookFileCore{
			ID: fmt.Sprintf("b-legacy-moved-files-%d", i+1), BookID: "b-legacy-moved-files",
			FilePath:         fmt.Sprintf("/library/organized/gotham-central-%02d.mp3", i+1),
			OriginalFilename: fmt.Sprintf("Disc %d.mp3", i+1),
			Duration:         &d,
		})
	}
	retired := fileOf("b-retired", 100)
	retired.Retired = true
	files = append(files, retired)

	sets := map[string][]database.Chapter{
		"b-synth":               set(chaptersource.Synthesized, "Part 1", "Part 2"),
		"b-legacy-multi":        set("", "Disc 1", "Disc 2", "Disc 3"),
		"b-legacy-single-whole": set("", "Hush"),
		"b-legacy-real":         set("", "Opening", "The Joke", "Epilogue"),
		"b-track-rip":           set(chaptersource.Embedded, "Track 01", "Track 02", "Track 03"),
		"b-detected":            set(chaptersource.Detected, "Chapter One", "Chapter Two"),
		"b-provider":            set(chaptersource.Provider("audnexus"), "Prologue", "Chapter 1"),
		"b-refused-superseded":  set(chaptersource.Detected, "Chapter One", "Chapter Two"),
		// Real boundaries, placeholder titles: only the titles need replacing.
		"b-needs-titles": irregularSet(chaptersource.Embedded, "Track 01", "Track 02", "Track 03", "Track 04"),
		// Real chapters from before provenance existed, on a book that has since
		// gained a second file. The set is not one chapter per file, so it is not the
		// scanner's synthesis; it just stops where the first file did.
		"b-legacy-gained-file": irregularSet("", "Opening", "The Joke", "Epilogue"),
		// The same for an embedded single m4b's markers.
		"b-embedded-gained-file": irregularSet(chaptersource.Embedded, "Opening", "The Joke", "Epilogue"),
		// Detected chapters that cover both files.
		"b-detected-multi": irregularSet(chaptersource.Detected, "Opening", "The Joke", "Epilogue"),
		// Markers that end far short of the one file whose duration is known, with
		// the other file never measured.
		"b-unmeasured-multi": irregularSet(chaptersource.Embedded, "Opening", "The Joke", "Epilogue"),
		// Four chapters titled by the old file names, lengths 600+600+600+800.
		"b-legacy-moved-files": {
			{ID: 0, StartSec: 0, EndSec: 600, Title: "Disc 1"}, {ID: 1, StartSec: 600, EndSec: 1200, Title: "Disc 2"},
			{ID: 2, StartSec: 1200, EndSec: 1800, Title: "Disc 3"}, {ID: 3, StartSec: 1800, EndSec: 2600, Title: "Disc 4"},
		},
	}
	order := make([]string, 0, len(sets))
	for id := range sets {
		order = append(order, id)
	}
	slices.Sort(order)
	return Deps{
		Library: &fakeLibrary{books: books, files: files},
		Sets:    &fakeSets{order: order, sets: sets},
		Reviews: fakeReviews{items: []database.ReviewItem{
			refusal(t, "b-refused", chaptersource.Detected),
			refusal(t, "b-refused-superseded", chaptersource.Provider("audnexus")),
		}},
	}
}

// build is one uncached derivation and selection, the reference Index is held to.
func build(ctx context.Context, d Deps, q Query) (Result, error) {
	rows, err := Derive(ctx, d)
	if err != nil {
		return Result{}, err
	}
	return newTable(rows).Select(q), nil
}

func reasonsOf(res Result) map[string][]string {
	out := map[string][]string{}
	for _, r := range res.Rows {
		out[r.BookID] = r.Reasons
	}
	return out
}

func TestSelect_ClassifiesEveryShape(t *testing.T) {
	res, err := build(context.Background(), fixture(t), Query{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"b-nostore":             {ReasonSynthesized},
		"b-synth":               {ReasonSynthesized},
		"b-legacy-multi":        {ReasonSynthesized},
		"b-legacy-moved-files":  {ReasonSynthesized},
		"b-legacy-single-whole": {ReasonSingleChapter},
		"b-track-rip":           {ReasonFakeMarkers},
		"b-needs-titles":        {ReasonNeedsTitles},
		"b-refused":             {ReasonSynthesized, ReasonRefused},
		// Both books gained a file after their real chapters were written.
		// (the legacy one is also unverified: no recorded source, not one chapter
		// per file)
		"b-legacy-gained-file":   {ReasonCoverage, ReasonLegacyUnverified},
		"b-embedded-gained-file": {ReasonCoverage},
	}
	got := reasonsOf(res)
	if len(got) != len(want) {
		t.Fatalf("listed %v, want exactly %v", got, want)
	}
	for id, reasons := range want {
		if !slices.Equal(got[id], reasons) {
			t.Errorf("%s: reasons %v, want %v", id, got[id], reasons)
		}
	}
	for _, id := range []string{"b-legacy-real", "b-detected", "b-provider", "b-refused-superseded", "b-nofiles", "b-retired",
		"b-detected-multi",   // two files, set ends where they do
		"b-unmeasured-multi", // a file with no duration: no claim
	} {
		if _, listed := got[id]; listed {
			t.Errorf("%s must not be listed", id)
		}
	}
	if res.Total != fixtureTotal {
		t.Errorf("Total = %d, want %d", res.Total, fixtureTotal)
	}
}

func TestSelect_RowDetail(t *testing.T) {
	res, err := build(context.Background(), fixture(t), Query{})
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]Row{}
	for _, r := range res.Rows {
		rows[r.BookID] = r
	}
	if r := rows["b-nostore"]; r.StoredSource != StoredNone || r.EffectiveSource != chaptersource.Synthesized ||
		r.FileCount != 1 || r.DurationSec != 36000 || r.StoredChapterCount != 0 {
		t.Errorf("no stored set: %+v", r)
	}
	// Files organized after the set was written still read as the per-file set, by
	// the name each was imported under.
	if r := rows["b-legacy-moved-files"]; r.StoredSource != chaptersource.Unknown || r.EffectiveSource != chaptersource.Synthesized || r.FileCount != 4 {
		t.Errorf("legacy per-file set on files that were moved: %+v", r)
	}
	if r := rows["b-legacy-multi"]; r.StoredSource != chaptersource.Unknown || r.EffectiveSource != chaptersource.Synthesized || r.FileCount != 3 {
		t.Errorf("legacy per-file set is inferred synthesized: %+v", r)
	}
	// A regular grid of "Track N" is fake markers; real boundaries under the same
	// titles are a retitle job and keep their boundaries; one chapter is its own
	// reason. Three different fixes, three different reasons.
	if r := rows["b-track-rip"]; r.StoredSource != chaptersource.Embedded || r.MarkersReason != chaptersource.ReasonFakeGrid {
		t.Errorf("track rip: %+v", r)
	}
	if r := rows["b-needs-titles"]; r.StoredSource != chaptersource.Embedded || r.MarkersReason != chaptersource.ReasonPlaceholderTitles ||
		r.EffectiveSource != chaptersource.Embedded || r.StoredChapterCount != 4 {
		t.Errorf("real boundaries with placeholder titles keep their source and count: %+v", r)
	}
	if r := rows["b-legacy-single-whole"]; r.MarkersReason != chaptersource.ReasonSingleChapter {
		t.Errorf("single whole-book chapter: %+v", r)
	}
	// A legacy set of real chapters on a book that gained a file is NOT the
	// per-file synthesis: it keeps its legacy source, and what it misses is the
	// second file.
	if r := rows["b-legacy-gained-file"]; r.StoredChapterCount != 3 || r.FileCount != 2 || r.StoredSource != chaptersource.Unknown ||
		r.EffectiveSource != chaptersource.Unknown || r.MarkersReason != "" ||
		r.StoredEndSec != float64(setEnd("", "Opening", "The Joke", "Epilogue")) || r.DurationSec != setEnd("", "Opening", "The Joke", "Epilogue")+3000 {
		t.Errorf("legacy set on a book that gained a file: %+v", r)
	}
	if r := rows["b-embedded-gained-file"]; r.StoredSource != chaptersource.Embedded || r.EffectiveSource != chaptersource.Embedded ||
		r.FileCount != 2 || r.DurationSec != setEnd("", "Opening", "The Joke", "Epilogue")+4000 {
		t.Errorf("embedded set on a book that gained a file: %+v", r)
	}
	r := rows["b-refused"]
	if r.Refusal == nil || r.Refusal.ReviewItemID != "rv-b-refused" || r.Refusal.AttemptedSource != chaptersource.Detected {
		t.Errorf("refusal detail: %+v", r.Refusal)
	}
	if rows["b-synth"].Refusal != nil {
		t.Errorf("a book without a refusal must not carry one")
	}
}

func TestSelect_FiltersAndCounts(t *testing.T) {
	d := fixture(t)

	res, _ := build(context.Background(), d, Query{Reason: ReasonRefused})
	if res.Total != 1 || res.Rows[0].BookID != "b-refused" {
		t.Fatalf("reason=refused: %+v", res.Rows)
	}
	// The reason filter does not change the chip counts.
	if res.Counts[ReasonSynthesized] != 5 || res.Counts[ReasonFakeMarkers] != 1 || res.Counts[ReasonSingleChapter] != 1 ||
		res.Counts[ReasonNeedsTitles] != 1 || res.Counts[ReasonCoverage] != 2 || res.Counts[ReasonRefused] != 1 {
		t.Errorf("counts under reason filter: %v", res.Counts)
	}

	res, _ = build(context.Background(), d, Query{Files: FilesSingle})
	for _, r := range res.Rows {
		if r.FileCount != 1 {
			t.Errorf("files=single returned %s with %d files", r.BookID, r.FileCount)
		}
	}
	if res.Total != 5 {
		t.Errorf("files=single total = %d", res.Total)
	}
	res, _ = build(context.Background(), d, Query{Files: FilesMulti})
	if res.Total != 5 {
		t.Errorf("files=multi total = %d, want 5 (b-synth, b-legacy-multi, b-legacy-moved-files, b-legacy-gained-file, b-embedded-gained-file)", res.Total)
	}

	res, _ = build(context.Background(), d, Query{Search: "  kyle "})
	if res.Total != 3 {
		t.Errorf("author search total = %d, want 3", res.Total)
	}
	// Counts follow the Files and Search filters.
	if res.Counts[ReasonSynthesized] != 2 {
		t.Errorf("counts under search: %v", res.Counts)
	}
	res, _ = build(context.Background(), d, Query{Search: "KNIGHTFALL"})
	if res.Total != 1 || res.Rows[0].BookID != "b-track-rip" {
		t.Errorf("title search: %+v", res.Rows)
	}
}

func TestSelect_TotalIsBeforePagingAndPagesAreStable(t *testing.T) {
	d := fixture(t)
	all, _ := build(context.Background(), d, Query{})
	var paged []string
	for off := 0; off < all.Total; off += 4 {
		res, err := build(context.Background(), d, Query{Offset: off, Limit: 4})
		if err != nil {
			t.Fatal(err)
		}
		if res.Total != all.Total {
			t.Fatalf("offset %d: Total %d, want %d (the total is taken before paging)", off, res.Total, all.Total)
		}
		for _, r := range res.Rows {
			paged = append(paged, r.BookID)
		}
	}
	var whole []string
	for _, r := range all.Rows {
		whole = append(whole, r.BookID)
	}
	if !slices.Equal(paged, whole) {
		t.Fatalf("paged %v != whole %v", paged, whole)
	}
	past, _ := build(context.Background(), d, Query{Offset: 500, Limit: 4})
	if len(past.Rows) != 0 || past.Total != all.Total {
		t.Fatalf("offset past the end: %d rows, total %d", len(past.Rows), past.Total)
	}
}

func TestSelect_Sort(t *testing.T) {
	d := fixture(t)
	res, _ := build(context.Background(), d, Query{Sort: SortDuration, Desc: true})
	if res.Rows[0].BookID != "b-nostore" {
		t.Errorf("longest first: got %s", res.Rows[0].BookID)
	}
	res, _ = build(context.Background(), d, Query{Sort: SortFiles, Desc: true})
	if res.Rows[0].BookID != "b-legacy-moved-files" {
		t.Errorf("most files first: got %s", res.Rows[0].BookID)
	}
	res, _ = build(context.Background(), d, Query{})
	if res.Rows[0].Title != "Arkham Asylum" {
		t.Errorf("default title order: got %q", res.Rows[0].Title)
	}
}

func TestSelect_ReadsEveryRefusalPage(t *testing.T) {
	d := fixture(t)
	reviews := fakeReviews{}
	const n = 2300 // more than two review-store pages
	books := make([]database.BookSearchRow, 0, n)
	files := make([]database.BookFileCore, 0, n)
	for i := range n {
		id := fmt.Sprintf("bulk-%04d", i)
		books = append(books, database.BookSearchRow{ID: id, Title: id})
		files = append(files, fileOf(id, 100))
		reviews.items = append(reviews.items, refusal(t, id, chaptersource.Detected))
	}
	d.Library = &fakeLibrary{books: books, files: files}
	d.Reviews = reviews
	d.Sets = &fakeSets{}
	res, err := build(context.Background(), d, Query{Reason: ReasonRefused})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != n {
		t.Fatalf("refused total = %d, want %d: a refusal page was dropped", res.Total, n)
	}
}

func TestSelect_ErrorsAreNotEmptyQueues(t *testing.T) {
	d := fixture(t)
	d.Sets = &fakeSets{err: errors.New("disk read failed")}
	if _, err := build(context.Background(), d, Query{}); err == nil {
		t.Error("a failed chapter-table scan must be an error, not an empty queue")
	}
	d.Sets = nil
	if _, err := build(context.Background(), d, Query{}); err == nil {
		t.Error("a store that cannot scan chapter sets must be an error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := build(ctx, fixture(t), Query{}); err == nil {
		t.Error("a cancelled context must stop the build")
	}
}

// Fixtures use Batman characters and Batman comic titles only (the repo is public).
// batmanCast and batmanTitles are the allow-lists; a fixture that needs a new name
// adds it here on purpose, which is the point.
var batmanCast = map[string]bool{
	"Bruce Wayne": true, "Selina Kyle": true, "Alfred Pennyworth": true, "Barbara Gordon": true,
	"Dick Grayson": true, "Lucius Fox": true, "Harvey Dent": true, "Leslie Thompkins": true,
	"Tim Drake": true, "Jason Todd": true, "Jim Gordon": true, "Oswald Cobblepot": true,
}

var batmanTitles = map[string]bool{
	"Year One": true, "The Long Halloween": true, "Dark Victory": true, "Hush": true,
	"The Killing Joke": true, "Knightfall": true, "Batman: Earth One": true, "Court of Owls": true,
	"Zero Year": true, "Endgame": true, "Batman: Hush Returns": true, "Batman: Contagion": true,
	"Arkham Asylum": true, "Battle for the Cowl": true, "Night of the Owls": true,
	"Death of the Family": true, "Under the Red Hood": true, "Gotham Central": true,
}

// syntheticTitle is the generated rows of the bulk tests ("bulk-0007").
func syntheticTitle(s string) bool {
	rest, ok := strings.CutPrefix(s, "bulk-")
	if !ok {
		return false
	}
	_, err := strconv.Atoi(rest)
	return err == nil
}

func TestFixtureAuthorsAreBatmanCharacters(t *testing.T) {
	lib, ok := fixture(t).Library.(*fakeLibrary)
	if !ok {
		t.Fatal("fixture library is not a fakeLibrary")
	}
	for _, b := range lib.books {
		if !batmanCast[b.AuthorName] {
			t.Errorf("book %s has author %q, which is not on the Batman cast list", b.ID, b.AuthorName)
		}
		if !batmanTitles[b.Title] {
			t.Errorf("book %s has title %q, which is not on the Batman title list", b.ID, b.Title)
		}
	}
}

// The other chapter test files build their own books. This reads their source and
// checks every book title and author they write as a literal: a Title, AuthorName
// or Author field of a Book or BookSearchRow literal, and the title argument of the
// handler tests' addBook helper. Generated titles are not literals and are not
// seen; the synthetic "bulk-NNNN" form is the only one the repo's tests use.
func TestChapterTestFixturesUseBatmanBooksOnly(t *testing.T) {
	root := repoRoot(t)
	files := []string{
		"internal/chapterreview/review_test.go",
		"internal/chaptersource/source_test.go",
		"internal/books/store/chapter_provenance_test.go",
		"internal/books/store/chapter_generation_gaps_test.go",
		"internal/server/handlers/chapters/handler_test.go",
		"internal/server/handlers/abs/chapter_source_wire_internal_test.go",
	}
	checked := 0
	for _, rel := range files {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		lit := func(e ast.Expr) (string, bool) {
			b, ok := e.(*ast.BasicLit)
			if !ok || b.Kind != token.STRING {
				return "", false
			}
			v, err := strconv.Unquote(b.Value)
			return v, err == nil
		}
		check := func(pos token.Pos, what, v string, allowed map[string]bool) {
			checked++
			if !allowed[v] && !syntheticTitle(v) {
				t.Errorf("%s: %s %q is not on the Batman %s list", fset.Position(pos), what, v, what)
			}
		}
		typeName := func(e ast.Expr) string {
			switch ty := e.(type) {
			case *ast.Ident:
				return ty.Name
			case *ast.SelectorExpr:
				return ty.Sel.Name
			}
			return ""
		}
		isBook := func(name string) bool { return name == "Book" || name == "BookSearchRow" }
		checkFields := func(cl *ast.CompositeLit) {
			for _, el := range cl.Elts {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, _ := kv.Key.(*ast.Ident)
				v, isLit := lit(kv.Value)
				if key == nil || !isLit {
					continue
				}
				switch key.Name {
				case "Title":
					check(kv.Pos(), "title", v, batmanTitles)
				case "AuthorName", "Author":
					check(kv.Pos(), "cast", v, batmanCast)
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CompositeLit:
				switch ty := n.Type.(type) {
				case *ast.ArrayType: // []database.BookSearchRow{{...}, {...}}: the elements name no type
					if isBook(typeName(ty.Elt)) {
						for _, el := range n.Elts {
							if elt, ok := el.(*ast.CompositeLit); ok && elt.Type == nil {
								checkFields(elt)
							}
						}
					}
				default:
					if isBook(typeName(n.Type)) {
						checkFields(n)
					}
				}
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "addBook" && len(n.Args) >= 3 {
					if v, isLit := lit(n.Args[2]); isLit {
						check(n.Pos(), "title", v, batmanTitles)
					}
				}
			}
			return true
		})
	}
	// The scan must have found fixtures to look at, or it passes by reading nothing.
	if checked < 20 {
		t.Fatalf("the fixture scan checked only %d literals; the patterns it looks for have drifted", checked)
	}
}

// repoRoot finds the module root from the test's working directory (not
// runtime.Caller: CI builds with -trimpath).
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test's working directory")
		}
		dir = parent
	}
}

func TestSelect_DoesNotReorderOrModifyItsInput(t *testing.T) {
	rows, err := Derive(context.Background(), fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	before := make([]string, len(rows))
	for i, r := range rows {
		before[i] = r.BookID
	}
	for _, q := range []Query{{Sort: SortDuration, Desc: true}, {Sort: SortFiles}, {Reason: ReasonRefused}, {Offset: 2, Limit: 3}} {
		newTable(rows).Select(q)
	}
	for i, r := range rows {
		if r.BookID != before[i] {
			t.Fatalf("Select reordered the shared rows: %v", rows)
		}
	}
}

// build is Derive then Select, and Index answers with the same rows.
func TestIndex_QueryEqualsbuild(t *testing.T) {
	d := fixture(t)
	ix := NewIndex(d, time.Minute)
	for _, q := range []Query{{}, {Reason: ReasonNeedsTitles}, {Files: FilesMulti, Sort: SortFiles, Desc: true}, {Search: "kyle", Offset: 1, Limit: 1}} {
		want, err := build(context.Background(), d, q)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ix.Query(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if got.Total != want.Total || len(got.Rows) != len(want.Rows) || fmt.Sprint(got.Counts) != fmt.Sprint(want.Counts) {
			t.Fatalf("query %+v: index %+v, build %+v", q, got, want)
		}
		for i := range got.Rows {
			if got.Rows[i].BookID != want.Rows[i].BookID {
				t.Fatalf("query %+v: row %d is %s, want %s", q, i, got.Rows[i].BookID, want.Rows[i].BookID)
			}
		}
	}
}

// fixtureTotal is the number of books the fixture lists.
const fixtureTotal = 10

func scansOf(d Deps) int64 { return d.Sets.(*fakeSets).scans.Load() }

// waitFor polls cond until it holds or the deadline passes. The tests below wait on
// counters the code under test moves (scans started, generation reads), never on a
// sleep.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// fakeClock is the Index's clock; the builder goroutine reads it while the test
// advances it, so it is locked.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// The point of the cache: a page or filter request is answered from one derivation.
func TestIndex_ServesPagesAndFiltersFromOneDerivation(t *testing.T) {
	d := fixture(t)
	ix := NewIndex(d, time.Hour)
	for _, q := range []Query{{}, {Limit: 2}, {Offset: 2, Limit: 2}, {Reason: ReasonRefused}, {Files: FilesSingle}, {Search: "kyle"}, {Sort: SortDuration}} {
		if _, err := ix.Query(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	if n := scansOf(d); n != 1 {
		t.Fatalf("7 requests scanned the chapter table %d times, want 1", n)
	}
}

// Every chapter or refusal write moves the generation, and the next request must
// see it rather than the cached rows.
func TestIndex_RebuildsWhenTheChapterGenerationMoves(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	ix := NewIndex(d, time.Hour)
	first, err := ix.Query(context.Background(), Query{Reason: ReasonSingleChapter})
	if err != nil || first.Total != 1 {
		t.Fatalf("first: %v %+v", err, first)
	}

	// The whole-book chapter is replaced with a real set, as a save would.
	sets.put("b-legacy-single-whole", irregularSet(chaptersource.Detected, "Hush: Part One", "Hush: Part Two", "Hush: Part Three"))
	stale, _ := ix.Query(context.Background(), Query{Reason: ReasonSingleChapter})
	if stale.Total != 1 || scansOf(d) != 1 {
		t.Fatalf("with the generation unchanged the cached rows are served: total %d, scans %d", stale.Total, scansOf(d))
	}
	sets.gen.Add(1)
	fresh, err := ix.Query(context.Background(), Query{Reason: ReasonSingleChapter})
	if err != nil || fresh.Total != 0 || scansOf(d) != 2 {
		t.Fatalf("after a chapter write: %v total %d scans %d (want total 0, scans 2)", err, fresh.Total, scansOf(d))
	}
	if _, err := ix.Query(context.Background(), Query{}); err != nil || scansOf(d) != 2 {
		t.Fatalf("the rebuilt snapshot must be cached: %v scans %d", err, scansOf(d))
	}
}

// Changes the generation cannot see (a book or file row) show up once the TTL runs
// out. The request that finds the queue past its TTL is answered from the last
// snapshot at once and a refresh runs behind it.
func TestIndex_RefreshesBehindARequestAfterTheTTL(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	ix := NewIndex(d, time.Minute)
	clock := newFakeClock()
	ix.now = clock.Now
	if _, err := ix.Query(context.Background(), Query{}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(59 * time.Second)
	if _, err := ix.Query(context.Background(), Query{}); err != nil || scansOf(d) != 1 {
		t.Fatalf("inside the TTL: %v scans %d", err, scansOf(d))
	}

	// A change the generation does not see: the whole-book chapter is replaced
	// without a write the counter noticed.
	sets.put("b-legacy-single-whole", irregularSet(chaptersource.Detected, "Hush: Part One", "Hush: Part Two", "Hush: Part Three"))
	clock.Advance(2 * time.Second)
	gate := make(chan struct{})
	sets.setGate(gate) // hold the refresh open: the request must not wait for it
	old, err := ix.Query(context.Background(), Query{Reason: ReasonSingleChapter})
	if err != nil || old.Total != 1 {
		t.Fatalf("past the TTL the last snapshot is served at once: %v total %d", err, old.Total)
	}
	waitFor(t, "the background refresh to start", func() bool { return scansOf(d) == 2 })
	close(gate)
	waitFor(t, "the refresh to publish", func() bool {
		res, err := ix.Query(context.Background(), Query{Reason: ReasonSingleChapter})
		return err == nil && res.Total == 0
	})
	if n := scansOf(d); n != 2 {
		t.Fatalf("one refresh, then the new snapshot is fresh: scans %d, want 2", n)
	}
}

// Past the TTL a burst of requests triggers one refresh, not one each, and none of
// them waits for it.
func TestIndex_ABurstPastTheTTLStartsOneRefresh(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	ix := NewIndex(d, time.Minute)
	clock := newFakeClock()
	ix.now = clock.Now
	if _, err := ix.Query(context.Background(), Query{}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Minute)
	sets.setGate(make(chan struct{})) // never released until the end: any waiting request hangs

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := ix.Query(context.Background(), Query{})
			if err == nil && res.Total != fixtureTotal {
				err = fmt.Errorf("total %d, want %d", res.Total, fixtureTotal)
			}
			errs <- err
		}()
	}
	wg.Wait() // returns only if no request waited on the held refresh
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	waitFor(t, "the one refresh to start", func() bool { return scansOf(d) >= 2 })
	if n := scansOf(d); n != 2 {
		t.Fatalf("16 requests past the TTL ran %d derivations in total, want 2 (the first and one refresh)", n)
	}
	sets.mu.Lock()
	gate := sets.gate
	sets.mu.Unlock()
	close(gate)
}

// A write the request arrived after still forces a wait, TTL or not: serving the
// last snapshot is only for a queue that is old, never for one that is wrong.
func TestIndex_AWriteBeatsTheStaleServe(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	ix := NewIndex(d, time.Minute)
	clock := newFakeClock()
	ix.now = clock.Now
	if _, err := ix.Query(context.Background(), Query{}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Minute)
	sets.put("b-legacy-single-whole", irregularSet(chaptersource.Detected, "Hush: Part One", "Hush: Part Two", "Hush: Part Three"))
	sets.gen.Add(1)
	res, err := ix.Query(context.Background(), Query{Reason: ReasonSingleChapter})
	if err != nil || res.Total != 0 {
		t.Fatalf("a request after a write must not be served the older snapshot: %v total %d", err, res.Total)
	}
}

// A refresh that keeps failing does not freeze the queue forever: inside the stale
// window the last snapshot is served, past MaxStaleFactor*ttl the failure reaches
// the request.
func TestIndex_AFailingRefreshIsBoundedByTheStaleCap(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	ix := NewIndex(d, time.Minute)
	clock := newFakeClock()
	ix.now = clock.Now
	if _, err := ix.Query(context.Background(), Query{}); err != nil {
		t.Fatal(err)
	}
	sets.setErr(errors.New("disk read failed"))

	clock.Advance(2 * time.Minute)
	res, err := ix.Query(context.Background(), Query{})
	if err != nil || res.Total != fixtureTotal {
		t.Fatalf("inside the stale window the last snapshot is served: %v total %d", err, res.Total)
	}
	waitFor(t, "the failing refresh to run", func() bool { return scansOf(d) >= 2 })

	clock.Advance(time.Duration(MaxStaleFactor) * time.Minute)
	if _, err := ix.Query(context.Background(), Query{}); err == nil {
		t.Fatal("past the stale cap a failing rebuild must reach the request")
	}
	sets.setErr(nil)
	if res, err := ix.Query(context.Background(), Query{}); err != nil || res.Total != fixtureTotal {
		t.Fatalf("once the store recovers the next request rebuilds: %v total %d", err, res.Total)
	}
}

// Concurrent requests share one derivation. Whenever each of them arrives, the
// scan count stays at one: an early arrival joins the in-flight build and a late
// one reads the finished snapshot.
func TestIndex_ConcurrentRequestsShareOneBuild(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	sets.setGate(make(chan struct{}))
	ix := NewIndex(d, time.Hour)

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := ix.Query(context.Background(), Query{})
			if err == nil && res.Total != fixtureTotal {
				err = fmt.Errorf("total %d, want %d", res.Total, fixtureTotal)
			}
			errs <- err
		}()
	}
	// 16 arrivals plus the one build's own read: every request has read the
	// generation, so every request is waiting on (or about to join) the one build.
	waitFor(t, "all 16 requests to arrive", func() bool { return sets.genCalls.Load() >= 17 })
	close(sets.gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if n := sets.scans.Load(); n != 1 {
		t.Fatalf("16 concurrent requests ran %d derivations, want 1", n)
	}
}

// The pile-up this guards against: every write moves the generation, a scan or a
// backfill writes continuously, and a build per generation started a full-library
// derivation for every request that arrived in that window. With one build in
// flight, however many requests arrive while writes keep landing, they share the
// build under way and at most one more.
func TestIndex_ManyRequestsDuringContinuousWritesRunAtMostTwoBuilds(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	sets.setGate(make(chan struct{}))
	ix := NewIndex(d, time.Hour)

	var wg sync.WaitGroup
	errs := make(chan error, 17)
	query := func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := ix.Query(context.Background(), Query{})
			if err == nil && res.Total != fixtureTotal {
				err = fmt.Errorf("total %d, want %d", res.Total, fixtureTotal)
			}
			errs <- err
		}()
	}
	query() // starts the first build and holds it at the gate
	waitFor(t, "the first build to be scanning", func() bool { return sets.scans.Load() == 1 })

	stop := make(chan struct{})
	bumperDone := make(chan struct{})
	go func() { // a scan or backfill: the generation never stops moving
		defer close(bumperDone)
		for {
			select {
			case <-stop:
				return
			default:
				sets.gen.Add(1)
				time.Sleep(50 * time.Microsecond)
			}
		}
	}()
	const callers = 16
	for range callers {
		sets.gen.Add(1) // each request arrives after a write the running build did not see
		query()
	}
	// The first request read the generation twice (its own and the build's); every
	// later one once. When the count is there, all 16 have arrived.
	waitFor(t, "all later requests to arrive", func() bool { return sets.genCalls.Load() >= 2+callers })
	close(sets.gate)
	wg.Wait()
	close(stop)
	<-bumperDone
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if n := sets.scans.Load(); n > 2 {
		t.Fatalf("%d requests during continuous writes ran %d derivations, want at most 2", callers+1, n)
	}
}

// The ordering guarantee survives the single build: a request that arrives after a
// write never returns data older than that write, even when a build that began
// before the write is still running when it arrives.
func TestIndex_ARequestAfterAWriteNeverSeesOlderData(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	sets.setGate(make(chan struct{}))
	ix := NewIndex(d, time.Hour)

	type answer struct {
		total int
		err   error
	}
	before := make(chan answer, 1)
	go func() {
		res, err := ix.Query(context.Background(), Query{Reason: ReasonSingleChapter})
		before <- answer{res.Total, err}
	}()
	waitFor(t, "the first build to be scanning", func() bool { return sets.scans.Load() == 1 })

	// The write lands while that build is held: its scan already took its copy of the
	// data, so it will publish the old set.
	sets.put("b-legacy-single-whole", irregularSet(chaptersource.Detected, "Hush: Part One", "Hush: Part Two", "Hush: Part Three"))
	sets.gen.Add(1)
	after := make(chan answer, 1)
	go func() {
		res, err := ix.Query(context.Background(), Query{Reason: ReasonSingleChapter})
		after <- answer{res.Total, err}
	}()
	waitFor(t, "the later request to arrive", func() bool { return sets.genCalls.Load() >= 3 })
	close(sets.gate)

	if a := <-after; a.err != nil || a.total != 0 {
		t.Fatalf("the request after the write: %+v, want total 0 (the replaced set is no longer a single chapter)", a)
	}
	if a := <-before; a.err != nil {
		t.Fatalf("the request before the write: %v", a.err)
	}
	if n := sets.scans.Load(); n != 2 {
		t.Fatalf("scans = %d, want 2: the build that began before the write, and one that began after it", n)
	}
	// The newer snapshot is the cached one.
	if res, err := ix.Query(context.Background(), Query{Reason: ReasonSingleChapter}); err != nil || res.Total != 0 || sets.scans.Load() != 2 {
		t.Fatalf("the newer generation's snapshot must be the cached one: %v total %d scans %d", err, res.Total, sets.scans.Load())
	}
}

// One client hanging up must not fail the shared derivation for the others.
func TestIndex_ACancelledCallerDoesNotFailTheSharedBuild(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	sets.setGate(make(chan struct{}))
	ix := NewIndex(d, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() { _, err := ix.Query(ctx, Query{}); gone <- err }()
	other := make(chan error, 1)
	go func() { _, err := ix.Query(context.Background(), Query{}); other <- err }()
	waitFor(t, "the build to be scanning", func() bool { return sets.scans.Load() >= 1 })
	cancel()
	if err := <-gone; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled caller got %v, want context.Canceled", err)
	}
	close(sets.gate)
	if err := <-other; err != nil {
		t.Fatalf("the other caller was failed by someone else's cancel: %v", err)
	}
}

func TestIndex_ErrorsAreNotCached(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	sets.setErr(errors.New("disk read failed"))
	ix := NewIndex(d, time.Hour)
	if _, err := ix.Query(context.Background(), Query{}); err == nil {
		t.Fatal("a failed derivation must be an error")
	}
	sets.setErr(nil)
	res, err := ix.Query(context.Background(), Query{})
	if err != nil || res.Total != fixtureTotal {
		t.Fatalf("after the store recovers: %v total %d", err, res.Total)
	}
	if _, err := NewIndex(Deps{Library: d.Library, Reviews: d.Reviews}, 0).Query(context.Background(), Query{}); err == nil {
		t.Fatal("an index over a store that cannot scan chapter sets must be an error")
	}
}

// ---- the table is held to the sort-and-filter reference it replaced ----------

// referenceSelect is the algorithm the table replaced, kept as the reference: copy
// the matching rows, lower-case per comparison, sort the copy.
func referenceSelect(rows []Row, q Query) Result {
	needle := strings.ToLower(strings.TrimSpace(q.Search))
	counts := map[string]int{}
	var picked []Row
	for i := range rows {
		row := &rows[i]
		if q.Files == FilesSingle && row.FileCount != 1 || q.Files == FilesMulti && row.FileCount < 2 {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(row.Title), needle) &&
			!strings.Contains(strings.ToLower(row.Author), needle) {
			continue
		}
		for _, r := range row.Reasons {
			counts[r]++
		}
		if q.Reason != "" && !slices.Contains(row.Reasons, q.Reason) {
			continue
		}
		picked = append(picked, *row)
	}
	less := func(a, b Row) int {
		switch q.Sort {
		case SortDuration:
			if c := cmpInt(a.DurationSec, b.DurationSec); c != 0 {
				return c
			}
		case SortFiles:
			if c := cmpInt(a.FileCount, b.FileCount); c != 0 {
				return c
			}
		}
		if c := strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)); c != 0 {
			return c
		}
		return strings.Compare(a.BookID, b.BookID)
	}
	slices.SortStableFunc(picked, func(a, b Row) int {
		if q.Desc {
			return less(b, a)
		}
		return less(a, b)
	})
	total := len(picked)
	start := min(max(q.Offset, 0), total)
	end := total
	if q.Limit > 0 {
		end = min(start+q.Limit, total)
	}
	return Result{Rows: picked[start:end], Total: total, Counts: counts}
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// tieRows is a list built to make every tie-break matter: titles that differ only
// in case, many rows with the same duration and file count, and every reason
// combination.
func tieRows() []Row {
	titles := []string{"Hush", "hush", "HUSH", "Year One", "year one", "Knightfall", "Zero Year", "Endgame"}
	authors := []string{"Selina Kyle", "Bruce Wayne", "", "Lucius Fox"}
	combos := [][]string{
		{ReasonSynthesized}, {ReasonFakeMarkers}, {ReasonSynthesized, ReasonRefused}, {ReasonNeedsTitles},
		{ReasonCoverage}, {ReasonSingleChapter}, {ReasonSynthesized, ReasonCoverage}, {ReasonRefused},
	}
	rows := make([]Row, 0, 90)
	for i := range 90 {
		rows = append(rows, Row{
			BookID:      fmt.Sprintf("bk-%03d", (i*37)%90), // not in ID order
			Title:       titles[i%len(titles)],
			Author:      authors[i%len(authors)],
			Reasons:     combos[(i/3)%len(combos)],
			FileCount:   1 + i%3,
			DurationSec: 100 * (1 + (i/5)%4),
		})
	}
	return rows
}

func resultsEqual(a, b Result) string {
	if a.Total != b.Total {
		return fmt.Sprintf("total %d vs %d", a.Total, b.Total)
	}
	if len(a.Rows) != len(b.Rows) {
		return fmt.Sprintf("%d rows vs %d", len(a.Rows), len(b.Rows))
	}
	for i := range a.Rows {
		if a.Rows[i].BookID != b.Rows[i].BookID {
			return fmt.Sprintf("row %d: %s vs %s", i, a.Rows[i].BookID, b.Rows[i].BookID)
		}
	}
	if !maps.Equal(a.Counts, b.Counts) {
		return fmt.Sprintf("counts %v vs %v", a.Counts, b.Counts)
	}
	return ""
}

func TestTable_SelectEqualsTheSortAndFilterReference(t *testing.T) {
	derived, err := Derive(context.Background(), fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, rows := range map[string][]Row{"fixture": derived, "ties": tieRows(), "empty": nil} {
		tb := newTable(rows)
		n := 0
		for _, reason := range append([]string{""}, Reasons...) {
			for _, files := range []string{"", FilesSingle, FilesMulti, "bogus"} {
				for _, search := range []string{"", "  KYLE ", "hush", "zzz"} {
					for _, sortKey := range []string{"", SortTitle, SortDuration, SortFiles, "bogus"} {
						for _, desc := range []bool{false, true} {
							for _, page := range [][2]int{{0, 0}, {0, 3}, {2, 3}, {7, 1000}, {-4, 2}, {500, 3}} {
								q := Query{Reason: reason, Files: files, Search: search, Sort: sortKey, Desc: desc, Offset: page[0], Limit: page[1]}
								want := referenceSelect(rows, q)
								got := tb.Select(q)
								if diff := resultsEqual(got, want); diff != "" {
									t.Fatalf("%s: query %+v: %s", name, q, diff)
								}
								n++
							}
						}
					}
				}
			}
		}
		if n < 1000 {
			t.Fatalf("%s: compared only %d queries", name, n)
		}
	}
}

// A page is never a nil list, and the Counts a caller gets is its own map: changing
// it must not change the next request's answer (the table's per-reason counts are
// shared).
func TestTable_SelectResultsAreSafeToKeep(t *testing.T) {
	tb := newTable(tieRows())
	first := tb.Select(Query{Limit: 2})
	first.Counts[ReasonSynthesized] = -1
	first.Rows[0].Title = "changed"
	second := tb.Select(Query{Limit: 2})
	if second.Counts[ReasonSynthesized] <= 0 || second.Rows[0].Title == "changed" {
		t.Fatalf("a caller's edits reached the table: %+v", second)
	}
	empty := tb.Select(Query{Search: "no such book"})
	if empty.Rows == nil || len(empty.Rows) != 0 || empty.Total != 0 {
		t.Fatalf("an empty page is an empty list: %+v", empty)
	}
}

// ---- multi-file inference and coverage ---------------------------------------

func TestIsOnePerFile(t *testing.T) {
	file := func(title, name string) database.BookFileCore {
		return database.BookFileCore{Title: title, FilePath: "/library/" + name}
	}
	withDur := func(f database.BookFileCore, secs int) database.BookFileCore {
		f.Duration = &secs
		return f
	}
	chapters := func(titles ...string) []database.Chapter {
		out := make([]database.Chapter, len(titles))
		for i, title := range titles {
			out[i] = database.Chapter{ID: i, Title: title}
		}
		return out
	}
	timed := func(lengths ...float64) []database.Chapter {
		out := make([]database.Chapter, len(lengths))
		start := 0.0
		for i, l := range lengths {
			out[i] = database.Chapter{ID: i, StartSec: start, EndSec: start + l, Title: fmt.Sprintf("Chapter %d", i+1)}
			start += l
		}
		return out
	}
	idx := func(n int) []int32 {
		out := make([]int32, n)
		for i := range out {
			out[i] = int32(i)
		}
		return out
	}
	moved := database.BookFileCore{FilePath: "/library/organized/book-01.mp3", OriginalFilename: "Disc 1.mp3"}
	for _, tc := range []struct {
		name     string
		chapters []database.Chapter
		files    []database.BookFileCore
		want     bool
	}{
		{"titles match file titles", chapters("Disc 1", "Disc 2"), []database.BookFileCore{file("Disc 1", "a.mp3"), file("Disc 2", "b.mp3")}, true},
		{"files in another order", chapters("Disc 1", "Disc 2"), []database.BookFileCore{file("Disc 2", "b.mp3"), file("Disc 1", "a.mp3")}, true},
		{"titles match file names", chapters("a.mp3", "b.mp3"), []database.BookFileCore{file("", "a.mp3"), file("", "b.mp3")}, true},
		{"titles match names without the extension", chapters("a", "b"), []database.BookFileCore{file("", "a.mp3"), file("", "b.mp3")}, true},
		{"titles match the name a file was imported under", chapters("Disc 1", "b"), []database.BookFileCore{moved, file("", "b.mp3")}, true},
		{"fewer chapters than files", chapters("Disc 1"), []database.BookFileCore{file("Disc 1", "a.mp3"), file("Disc 2", "b.mp3")}, false},
		{"more chapters than files", chapters("Disc 1", "Disc 2", "Disc 3"), []database.BookFileCore{file("Disc 1", "a.mp3"), file("Disc 2", "b.mp3")}, false},
		{"same count, real titles, no durations", chapters("Opening", "Epilogue"), []database.BookFileCore{file("Disc 1", "a.mp3"), file("Disc 2", "b.mp3")}, false},
		{"one file cannot carry two chapters", chapters("Disc 1", "Disc 1"), []database.BookFileCore{file("Disc 1", "a.mp3"), file("Disc 2", "b.mp3")}, false},
		// Chapter "X" fits both files, chapter "Y" only the first: a first-fit pairing
		// gives the first file to "X" and strands "Y".
		{"a first-fit pairing would fail", chapters("X", "Y"), []database.BookFileCore{file("X", "Y.mp3"), file("X", "b.mp3")}, true},
		// No name matches (the files were renamed and retitled); the lengths are the
		// files' durations, in another order.
		{"lengths match durations as sets", timed(900, 300, 600), []database.BookFileCore{
			withDur(file("", "x.mp3"), 600), withDur(file("", "y.mp3"), 900), withDur(file("", "z.mp3"), 301)}, true},
		{"lengths within a percent", timed(6000, 6000), []database.BookFileCore{withDur(file("", "x.mp3"), 6050), withDur(file("", "y.mp3"), 5960)}, true},
		{"lengths that differ", timed(900, 300, 600), []database.BookFileCore{
			withDur(file("", "x.mp3"), 600), withDur(file("", "y.mp3"), 900), withDur(file("", "z.mp3"), 400)}, false},
		{"one unmeasured file: the length test makes no claim", timed(900, 300), []database.BookFileCore{withDur(file("", "x.mp3"), 900), file("", "y.mp3")}, false},
	} {
		if got := isOnePerFile(tc.chapters, tc.files, idx(len(tc.files))); got != tc.want {
			t.Errorf("%s: isOnePerFile = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCoverageMismatch(t *testing.T) {
	multi := func(totalSec int) bookFiles { return bookFiles{count: 2, durationSec: totalSec} }
	for _, tc := range []struct {
		name   string
		endSec float64
		bf     bookFiles
		want   bool
	}{
		{"exact", 6000, multi(6000), false},
		{"short by the 30 s floor", 570, multi(600), false},
		{"short by more than the floor", 569, multi(600), true},
		{"short by 2 percent of a long book", 9800, multi(10000), false},
		{"short by more than 2 percent", 9799, multi(10000), true},
		{"the floor beats 2 percent of a short book", 590, multi(600), false},
		{"runs past the audio by more than the tolerance", 10201, multi(10000), true},
		{"runs past the audio within the tolerance", 10200, multi(10000), false},
		{"a second file the set does not reach", 3000, multi(7000), true},
		{"a single file is never claimed", 100, bookFiles{count: 1, durationSec: 6000}, false},
		{"an unmeasured file makes no claim", 100, bookFiles{count: 2, durationSec: 600, unknownDur: 1}, false},
		{"no known duration makes no claim", 100, bookFiles{count: 2}, false},
	} {
		if got := coverageMismatch(tc.endSec, tc.bf); got != tc.want {
			t.Errorf("%s: coverageMismatch(%v, %+v) = %v, want %v", tc.name, tc.endSec, tc.bf, got, tc.want)
		}
	}
}

// ---- writes the chapter generation cannot see (listing generation) ----------

// Every kind of write to a book or file row after a cached build must show on the
// next request, never be served from the cache: the stale serve is only for a
// queue that is old and otherwise unchanged. Each case changes the library the way
// the writer does, moves the listing generation as the store's write-through would,
// and asks the question the change answers.
func TestIndex_ABookOrFileWriteIsNeverServedStale(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(lib *fakeLibrary, sets *fakeSets)
		query  Query
		before int
		after  int
	}{
		{"a soft-delete drops the book", func(lib *fakeLibrary, _ *fakeSets) { lib.dropBook("b-nostore") },
			Query{Search: "year one"}, 1, 0},
		{"a retire drops the only live file, so the book has nothing to put chapters on", func(lib *fakeLibrary, _ *fakeSets) { lib.retireFile("b-nostore-f") },
			Query{Search: "year one"}, 1, 0},
		{"a retire of one of two files changes the file count", func(lib *fakeLibrary, _ *fakeSets) { lib.retireFile("b-synth-f") },
			Query{Files: FilesMulti, Search: "long halloween"}, 1, 0},
		{"a duration re-probe makes a set stop short of its files", func(lib *fakeLibrary, _ *fakeSets) { lib.setDuration("b-detected-multi-Part B", 9000) },
			Query{Reason: ReasonCoverage, Search: "death of the family"}, 0, 1},
		{"a version swap changes which files count", func(_ *fakeLibrary, sets *fakeSets) {
			sets.mu.Lock()
			sets.active = map[string]string{"b-synth": "v-other"}
			sets.mu.Unlock()
		}, Query{Files: FilesMulti, Search: "long halloween"}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := fixture(t)
			lib, sets := d.Library.(*fakeLibrary), d.Sets.(*fakeSets)
			ix := NewIndex(d, time.Minute)
			clock := newFakeClock()
			ix.now = clock.Now
			if res, err := ix.Query(context.Background(), tc.query); err != nil || res.Total != tc.before {
				t.Fatalf("before the write: %v total %d, want %d", err, res.Total, tc.before)
			}
			tc.change(lib, sets)

			// Without the counter moving the cached queue is served: this is what the
			// generation is for, and it shows the case really changed something.
			if _, err := ix.Query(context.Background(), tc.query); err != nil || scansOf(d) != 1 {
				t.Fatalf("an unmoved generation is served from the cache: %v scans %d", err, scansOf(d))
			}

			sets.listing.Add(1)
			// Past the TTL on top of the write: still not the stale serve.
			clock.Advance(2 * time.Minute)
			res, err := ix.Query(context.Background(), tc.query)
			if err != nil {
				t.Fatal(err)
			}
			if res.Total != tc.after {
				t.Fatalf("after the write: total %d, want %d (the cached queue was served)", res.Total, tc.after)
			}
			if n := scansOf(d); n != 2 {
				t.Fatalf("the write must force exactly one rebuild: scans %d, want 2", n)
			}
		})
	}
}

// The file-count change a version swap makes is visible in the rebuilt row: the
// fixture's two-file book keeps only the files of the active version, and with the
// active version being a different one, none of its (unversioned) files are
// excluded, so only a book whose files carry that version ID changes.
func TestDerive_CountsOnlyTheActiveVersionsFiles(t *testing.T) {
	versioned := func(f database.BookFileCore, version string) database.BookFileCore {
		f.VersionID = version
		return f
	}
	lib := &fakeLibrary{
		books: []database.BookSearchRow{
			{ID: "b-two-versions", Title: "Year One", AuthorName: "Bruce Wayne"},
			{ID: "b-no-active", Title: "Hush", AuthorName: "Selina Kyle"},
			{ID: "b-plain", Title: "Knightfall", AuthorName: "Barbara Gordon"},
		},
		files: []database.BookFileCore{
			// The active version: one m4b. An alternate version: two mp3 files.
			versioned(namedFile("b-two-versions", "book", 6000), "v-active"),
			versioned(namedFile("b-two-versions", "alt-1", 3000), "v-alt"),
			versioned(namedFile("b-two-versions", "alt-2", 3000), "v-alt"),
			// No active version recorded: nothing can be told apart, every file counts.
			versioned(namedFile("b-no-active", "a", 100), "v-x"),
			versioned(namedFile("b-no-active", "b", 200), "v-y"),
			// Unversioned files are always the book's.
			namedFile("b-plain", "a", 300), namedFile("b-plain", "b", 400),
		},
	}
	sets := &fakeSets{
		active: map[string]string{"b-two-versions": "v-active"},
		order:  []string{"b-two-versions"},
		sets: map[string][]database.Chapter{
			// Real chapters that end where the active m4b does.
			"b-two-versions": {
				{ID: 0, StartSec: 0, EndSec: 2000, Title: "Opening", Source: chaptersource.Embedded},
				{ID: 1, StartSec: 2000, EndSec: 4500, Title: "The Joke", Source: chaptersource.Embedded},
				{ID: 2, StartSec: 4500, EndSec: 6000, Title: "Epilogue", Source: chaptersource.Embedded},
			},
		},
	}
	res, err := build(context.Background(), Deps{Library: lib, Sets: sets, Reviews: fakeReviews{}}, Query{})
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]Row{}
	for _, r := range res.Rows {
		rows[r.BookID] = r
	}
	if _, listed := rows["b-two-versions"]; listed {
		t.Errorf("an embedded set that ends where the active version's one file does has nothing to review, but the alternate version's files were counted: %+v", rows["b-two-versions"])
	}
	if r := rows["b-no-active"]; r.FileCount != 2 || r.DurationSec != 300 {
		t.Errorf("a book with no active version counts every file: %+v", r)
	}
	if r := rows["b-plain"]; r.FileCount != 2 || r.DurationSec != 700 {
		t.Errorf("unversioned files all count: %+v", r)
	}

	// The same book with no stored set is listed, with the active version's numbers.
	delete(sets.sets, "b-two-versions")
	sets.order = nil
	res, err = build(context.Background(), Deps{Library: lib, Sets: sets, Reviews: fakeReviews{}}, Query{Files: FilesSingle, Search: "year one"})
	if err != nil || res.Total != 1 {
		t.Fatalf("files=single must find the book by its active version's one file: %v total %d", err, res.Total)
	}
	if r := res.Rows[0]; r.FileCount != 1 || r.DurationSec != 6000 {
		t.Errorf("file count and duration are the active version's: %+v", r)
	}
	if multi, _ := build(context.Background(), Deps{Library: lib, Sets: sets, Reviews: fakeReviews{}}, Query{Files: FilesMulti, Search: "year one"}); multi.Total != 0 {
		t.Errorf("files=multi must not find a book whose alternate version has the second file: %+v", multi)
	}
}

// A per-file set is judged against the active version's files: an alternate
// version's files would otherwise make the count one-per-file or not at random.
func TestIsOnePerFile_SeesOnlyTheFilesItIsGiven(t *testing.T) {
	d := func(n int) *int { return &n }
	files := []database.BookFileCore{
		{ID: "a", Title: "Disc 1", Duration: d(600), VersionID: "v-active"},
		{ID: "b", Title: "Disc 2", Duration: d(600), VersionID: "v-active"},
		{ID: "c", Title: "Disc 1", Duration: d(500), VersionID: "v-alt"},
	}
	chapters := []database.Chapter{
		{ID: 0, StartSec: 0, EndSec: 600, Title: "Disc 1"}, {ID: 1, StartSec: 600, EndSec: 1200, Title: "Disc 2"},
	}
	if !isOnePerFile(chapters, files, []int32{0, 1}) {
		t.Error("two chapters, the active version's two files: one per file")
	}
	if isOnePerFile(chapters, files, []int32{0, 1, 2}) {
		t.Error("two chapters, all three files: not one per file")
	}
}

// ---- a legacy set that cannot be verified stays listed -----------------------

// A source-less set on a multi-file book that is not one chapter per live file
// must not fall out of the queue just because its markers read as real titles and
// its durations are unknown (so no coverage claim). The retired-file case: a
// per-file set of three, one file retired afterwards, the other two never measured.
func TestSelect_ALegacySetThatIsNotPerFileStaysListed(t *testing.T) {
	gone := namedFile("b-retired-file", "Gotham Central One", 0)
	gone.Duration, gone.Retired = nil, true
	lib := &fakeLibrary{
		books: []database.BookSearchRow{
			{ID: "b-retired-file", Title: "Gotham Central", AuthorName: "Alfred Pennyworth"},
			{ID: "b-per-file", Title: "Dark Victory", AuthorName: "Selina Kyle"},
		},
		files: []database.BookFileCore{
			gone, unmeasuredFile("b-retired-file", "Gotham Central Two"), unmeasuredFile("b-retired-file", "Gotham Central Three"),
			unmeasuredFile("b-per-file", "Disc One"), unmeasuredFile("b-per-file", "Disc Two"),
		},
	}
	sets := &fakeSets{
		order: []string{"b-per-file", "b-retired-file"},
		sets: map[string][]database.Chapter{
			"b-retired-file": set("", "Gotham Central One", "Gotham Central Two", "Gotham Central Three"),
			"b-per-file":     set("", "Disc One", "Disc Two"),
		},
	}
	res, err := build(context.Background(), Deps{Library: lib, Sets: sets, Reviews: fakeReviews{}}, Query{})
	if err != nil {
		t.Fatal(err)
	}
	got := reasonsOf(res)
	if want := []string{ReasonLegacyUnverified}; !slices.Equal(got["b-retired-file"], want) {
		t.Errorf("a per-file set of three on two live files: reasons %v, want %v", got["b-retired-file"], want)
	}
	if want := []string{ReasonSynthesized}; !slices.Equal(got["b-per-file"], want) {
		t.Errorf("a per-file set on its own files stays synthesized and is not unverified: %v", got["b-per-file"])
	}
	filtered, _ := build(context.Background(), Deps{Library: lib, Sets: sets, Reviews: fakeReviews{}}, Query{Reason: ReasonLegacyUnverified})
	if filtered.Total != 1 || filtered.Rows[0].BookID != "b-retired-file" {
		t.Errorf("reason=legacy_unverified: %+v", filtered.Rows)
	}
}

// ---- background refresh backoff and the build shortcut -----------------------

// A refresh that fails is not retried by every request past the TTL: background
// refreshes stop for the backoff window, and resume after it.
func TestIndex_AFailedRefreshBacksOffBeforeTheNext(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	ix := NewIndex(d, time.Minute)
	clock := newFakeClock()
	ix.now = clock.Now
	if _, err := ix.Query(context.Background(), Query{}); err != nil {
		t.Fatal(err)
	}
	sets.setErr(errors.New("disk read failed"))

	clock.Advance(2 * time.Minute)
	if _, err := ix.Query(context.Background(), Query{}); err != nil {
		t.Fatalf("inside the stale window the last queue is served: %v", err)
	}
	waitFor(t, "the failing refresh to run", func() bool { return scansOf(d) == 2 })
	waitFor(t, "the failure to be recorded", func() bool { return !ix.refreshFailedAtZero() })
	waitBuildIdle(t, ix)

	// Requests inside the window start no scan.
	clock.Advance(ix.backoff - time.Second)
	for range 20 {
		if _, err := ix.Query(context.Background(), Query{}); err != nil {
			t.Fatal(err)
		}
	}
	if n := scansOf(d); n != 2 {
		t.Fatalf("20 requests inside the backoff started %d more scans", n-2)
	}

	// After the window one refresh runs again.
	clock.Advance(2 * time.Second)
	if _, err := ix.Query(context.Background(), Query{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the refresh after the backoff", func() bool { return scansOf(d) == 3 })

	// A success clears the failure: the next stale request refreshes at once.
	sets.setErr(nil)
	waitFor(t, "the failure window to be recorded again", func() bool { return !ix.refreshFailedAtZero() })
	waitBuildIdle(t, ix)
	clock.Advance(ix.backoff + time.Second)
	if _, err := ix.Query(context.Background(), Query{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the recovering refresh", func() bool { return scansOf(d) == 4 && ix.refreshFailedAtZero() })
}

// waitBuildIdle waits until no build is in flight. A failed build records
// refreshFailedAt inside its singleflight call, before the call returns, so a
// test that sees the failure can still have a request join that same call
// instead of starting the next build. DoChan with a probe that does no scan joins
// the in-flight call while there is one (and gets its result) and runs the probe
// once the group is idle.
func waitBuildIdle(t *testing.T, ix *Index) {
	t.Helper()
	probe := errors.New("idle probe")
	waitFor(t, "the build in flight to finish", func() bool {
		res := <-ix.group.DoChan(buildKey, func() (any, error) { return nil, probe })
		return errors.Is(res.Err, probe)
	})
}

func (ix *Index) refreshFailedAtZero() bool {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.refreshFailedAt.IsZero()
}

// The shortcut inside a build ("someone else already published") compares against
// the generations read inside the build, not the ones the caller that started it
// read: a snapshot that covers only the caller's older generations must not be
// returned to a joiner that arrived after a later write. Called directly with a
// cached snapshot that is fresh but behind: the build derives again and the
// snapshot it returns covers the current generations, in one derivation.
func TestIndex_TheBuildShortcutComparesAgainstTheGenerationsReadInsideIt(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	ix := NewIndex(d, time.Hour)
	if _, err := ix.Query(context.Background(), Query{}); err != nil {
		t.Fatal(err)
	}
	// Writes the cached snapshot has not seen, of both kinds.
	sets.gen.Add(1)
	sets.listing.Add(1)

	res := <-ix.build(context.Background(), ix.generations(), ix.current(), false)
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	snap := res.Val.(*snapshot)
	if want := ix.generations(); !snap.gens.covers(want) {
		t.Fatalf("the build returned a snapshot at %+v, behind the current %+v", snap.gens, want)
	}
	if n := scansOf(d); n != 2 {
		t.Fatalf("scans = %d, want 2: the stale-need shortcut would have returned the old snapshot without deriving", n)
	}
	// And with nothing newer the shortcut does return the published snapshot.
	res = <-ix.build(context.Background(), ix.generations(), ix.current(), false)
	if res.Err != nil || scansOf(d) != 2 || res.Val.(*snapshot) != snap {
		t.Fatalf("a build with nothing newer must return the published snapshot without deriving: %v scans %d", res.Err, scansOf(d))
	}
}

// Both generations are compared component by component. A listing write must not
// be hidden by a chapter-generation count that happens to be larger.
func TestGenerations_CoverComponentByComponent(t *testing.T) {
	a := generations{chapter: 5, listing: 1}
	b := generations{chapter: 3, listing: 2}
	if a.covers(b) || b.covers(a) {
		t.Fatal("neither covers the other: a sum comparison would call them equal")
	}
	if !a.covers(a) || !(generations{chapter: 5, listing: 2}).covers(a) || !(generations{chapter: 5, listing: 2}).covers(b) {
		t.Fatal("a snapshot covers what it is at or ahead of in both components")
	}
}

// ---- the JSON contract --------------------------------------------------------

// stored_end_sec is always present: a book with no stored set reports 0, and a
// client that reads the field must not have to tell "zero" from "absent".
func TestRow_StoredEndSecIsAlwaysInTheJSON(t *testing.T) {
	body, err := json.Marshal(Row{BookID: "b-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"stored_end_sec":0`) {
		t.Fatalf("a row with no stored set must still carry stored_end_sec: %s", body)
	}
}
