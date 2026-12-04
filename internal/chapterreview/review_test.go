// file: internal/chapterreview/review_test.go
// version: 1.0.0
// guid: 5e0a7c34-d812-4b69-83f1-9c4e2a6b10d7
// last-edited: 2026-12-03

package chapterreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

type fakeLibrary struct {
	books []database.BookSearchRow
	files []database.BookFileCore
}

func (f fakeLibrary) ListBookSearchRows() ([]database.BookSearchRow, error) { return f.books, nil }
func (f fakeLibrary) GetAllBookFilesCore() ([]database.BookFileCore, error) { return f.files, nil }

// fakeSets is the chapter-table scanner. gen is the chapter generation, scans
// counts ScanChapterSets calls, and gate (when non-nil) blocks a scan until it is
// closed, so a test can hold a derivation open.
type fakeSets struct {
	order []string
	sets  map[string][]database.Chapter
	err   error
	gen   atomic.Uint64
	scans atomic.Int64
	gate  chan struct{}
}

func (f *fakeSets) ChapterGeneration() uint64 { return f.gen.Load() }

func (f *fakeSets) ScanChapterSets(fn func(string, []database.Chapter) error) error {
	f.scans.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	if f.err != nil {
		return f.err
	}
	for _, id := range f.order {
		if err := fn(id, f.sets[id]); err != nil {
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
		{ID: "b-legacy-drift", Title: "Battle for the Cowl", AuthorName: "Tim Drake"},
	}
	files := []database.BookFileCore{
		fileOf("b-nostore", 36000),
		fileOf("b-synth", 3000), fileOf("b-synth", 3000),
		fileOf("b-legacy-multi", 1000), fileOf("b-legacy-multi", 1000), fileOf("b-legacy-multi", 1000),
		fileOf("b-legacy-single-whole", 7200),
		fileOf("b-legacy-real", 5400),
		fileOf("b-track-rip", 9000),
		fileOf("b-detected", 6000),
		fileOf("b-provider", 6000),
		fileOf("b-refused", 6000),
		fileOf("b-refused-superseded", 6000),
		fileOf("b-needs-titles", 9000),
		fileOf("b-legacy-drift", 1000), fileOf("b-legacy-drift", 1000), fileOf("b-legacy-drift", 1000), fileOf("b-legacy-drift", 1000),
	}
	retired := fileOf("b-retired", 100)
	retired.Retired = true
	files = append(files, retired)

	sets := map[string][]database.Chapter{
		"b-synth":               set(chaptersource.Synthesized, "Part 1", "Part 2"),
		"b-legacy-multi":        set("", "Disc 1", "Disc 2", "Disc 3-ish"),
		"b-legacy-single-whole": set("", "Hush"),
		"b-legacy-real":         set("", "Opening", "The Joke", "Epilogue"),
		"b-track-rip":           set(chaptersource.Embedded, "Track 01", "Track 02", "Track 03"),
		"b-detected":            set(chaptersource.Detected, "Chapter One", "Chapter Two"),
		"b-provider":            set(chaptersource.Provider("audnexus"), "Prologue", "Chapter 1"),
		"b-refused-superseded":  set(chaptersource.Detected, "Chapter One", "Chapter Two"),
		// Real boundaries, placeholder titles: only the titles need replacing.
		"b-needs-titles": irregularSet(chaptersource.Embedded, "Track 01", "Track 02", "Track 03", "Track 04"),
		// Four files but a two-chapter legacy set: the set's count has drifted from
		// the file count (a file was added after it was written), and its titles read
		// as real. It is still the per-file synthesis, because no writer ever stored
		// anything else on a multi-file book.
		"b-legacy-drift": set("", "Opening", "Closing"),
	}
	order := make([]string, 0, len(sets))
	for id := range sets {
		order = append(order, id)
	}
	slices.Sort(order)
	return Deps{
		Library: fakeLibrary{books: books, files: files},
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
	return Select(rows, q), nil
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
		"b-legacy-drift":        {ReasonSynthesized},
		"b-legacy-single-whole": {ReasonSingleChapter},
		"b-track-rip":           {ReasonFakeMarkers},
		"b-needs-titles":        {ReasonNeedsTitles},
		"b-refused":             {ReasonSynthesized, ReasonRefused},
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
	for _, id := range []string{"b-legacy-real", "b-detected", "b-provider", "b-refused-superseded", "b-nofiles", "b-retired"} {
		if _, listed := got[id]; listed {
			t.Errorf("%s must not be listed", id)
		}
	}
	if res.Total != 8 {
		t.Errorf("Total = %d, want 8", res.Total)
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
	// The set's chapter count (2) differs from the file count (4) and the titles
	// read as real; it is the per-file synthesis all the same.
	if r := rows["b-legacy-drift"]; r.StoredChapterCount != 2 || r.FileCount != 4 ||
		r.EffectiveSource != chaptersource.Synthesized || r.MarkersReason != "" {
		t.Errorf("legacy set on a multi-file book whose count drifted: %+v", r)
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
		res.Counts[ReasonNeedsTitles] != 1 || res.Counts[ReasonRefused] != 1 {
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
	if res.Total != 3 {
		t.Errorf("files=multi total = %d, want 3 (b-synth, b-legacy-multi, b-legacy-drift)", res.Total)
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
	if res.Rows[0].BookID != "b-legacy-drift" {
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
	d.Library = fakeLibrary{books: books, files: files}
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

// Fixtures use Batman characters only (the repo is public). This pins the cast so
// a real person's name cannot slip into a fixture row unnoticed.
func TestFixtureAuthorsAreBatmanCharacters(t *testing.T) {
	cast := map[string]bool{
		"Bruce Wayne": true, "Selina Kyle": true, "Alfred Pennyworth": true, "Barbara Gordon": true,
		"Dick Grayson": true, "Lucius Fox": true, "Harvey Dent": true, "Leslie Thompkins": true,
		"Tim Drake": true, "Jason Todd": true, "Jim Gordon": true, "Oswald Cobblepot": true,
	}
	lib, ok := fixture(t).Library.(fakeLibrary)
	if !ok {
		t.Fatal("fixture library is not a fakeLibrary")
	}
	for _, b := range lib.books {
		if !cast[b.AuthorName] {
			t.Errorf("book %s has author %q, which is not on the Batman cast list", b.ID, b.AuthorName)
		}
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
		Select(rows, q)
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

func scansOf(d Deps) int64 { return d.Sets.(*fakeSets).scans.Load() }

// The point of the cache: a page or filter request is a slice of one derivation.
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
	sets.sets["b-legacy-single-whole"] = irregularSet(chaptersource.Detected, "Hush: Part One", "Hush: Part Two", "Hush: Part Three")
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

// Changes the generation cannot see (a book or file row) show up when the TTL runs out.
func TestIndex_RebuildsAfterTheTTL(t *testing.T) {
	d := fixture(t)
	ix := NewIndex(d, time.Minute)
	clock := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	ix.now = func() time.Time { return clock }
	if _, err := ix.Query(context.Background(), Query{}); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(59 * time.Second)
	if _, err := ix.Query(context.Background(), Query{}); err != nil || scansOf(d) != 1 {
		t.Fatalf("inside the TTL: %v scans %d", err, scansOf(d))
	}
	clock = clock.Add(2 * time.Second)
	if _, err := ix.Query(context.Background(), Query{}); err != nil || scansOf(d) != 2 {
		t.Fatalf("past the TTL: %v scans %d, want 2", err, scansOf(d))
	}
}

// Concurrent requests share one derivation. Whenever each of them arrives, the
// scan count stays at one: an early arrival joins the in-flight build and a late
// one reads the finished snapshot.
func TestIndex_ConcurrentRequestsShareOnebuild(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	sets.gate = make(chan struct{})
	ix := NewIndex(d, time.Hour)

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := ix.Query(context.Background(), Query{})
			if err == nil && res.Total != 8 {
				err = fmt.Errorf("total %d, want 8", res.Total)
			}
			errs <- err
		}()
	}
	for sets.scans.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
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

// A request that arrives after a write must not join a build that began before it.
func TestIndex_ARequestAfterAWriteDoesNotJoinAnOlderbuild(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	sets.gate = make(chan struct{})
	ix := NewIndex(d, time.Hour)

	done := make(chan error, 2)
	go func() { _, err := ix.Query(context.Background(), Query{}); done <- err }()
	for sets.scans.Load() < 1 {
		time.Sleep(time.Millisecond)
	}
	sets.gen.Add(1) // a chapter write lands while the first derivation is running
	go func() { _, err := ix.Query(context.Background(), Query{}); done <- err }()
	for sets.scans.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	close(sets.gate)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ix.Query(context.Background(), Query{}); err != nil || sets.scans.Load() != 2 {
		t.Fatalf("the newer generation's snapshot must be the cached one: %v scans %d", err, sets.scans.Load())
	}
}

// One client hanging up must not fail the shared derivation for the others.
func TestIndex_ACancelledCallerDoesNotFailTheSharedbuild(t *testing.T) {
	d := fixture(t)
	sets := d.Sets.(*fakeSets)
	sets.gate = make(chan struct{})
	ix := NewIndex(d, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() { _, err := ix.Query(ctx, Query{}); gone <- err }()
	other := make(chan error, 1)
	go func() { _, err := ix.Query(context.Background(), Query{}); other <- err }()
	for sets.scans.Load() < 1 {
		time.Sleep(time.Millisecond)
	}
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
	sets.err = errors.New("disk read failed")
	ix := NewIndex(d, time.Hour)
	if _, err := ix.Query(context.Background(), Query{}); err == nil {
		t.Fatal("a failed derivation must be an error")
	}
	sets.err = nil
	res, err := ix.Query(context.Background(), Query{})
	if err != nil || res.Total != 8 {
		t.Fatalf("after the store recovers: %v total %d", err, res.Total)
	}
	if _, err := NewIndex(Deps{Library: d.Library, Reviews: d.Reviews}, 0).Query(context.Background(), Query{}); err == nil {
		t.Fatal("an index over a store that cannot scan chapter sets must be an error")
	}
}
