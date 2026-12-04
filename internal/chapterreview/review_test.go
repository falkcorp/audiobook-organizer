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
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

type fakeLibrary struct {
	books []database.BookSearchRow
	files []database.BookFileCore
}

func (f fakeLibrary) ListBookSearchRows() ([]database.BookSearchRow, error) { return f.books, nil }
func (f fakeLibrary) GetAllBookFilesCore() ([]database.BookFileCore, error) { return f.files, nil }

type fakeSets struct {
	order []string
	sets  map[string][]database.Chapter
	err   error
}

func (f fakeSets) ScanChapterSets(fn func(string, []database.Chapter) error) error {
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
		{ID: "b-nostore", Title: "Year One", AuthorName: "Frank Miller"},
		{ID: "b-synth", Title: "The Long Halloween", AuthorName: "Jeph Loeb"},
		{ID: "b-legacy-multi", Title: "Dark Victory", AuthorName: "Jeph Loeb"},
		{ID: "b-legacy-single-whole", Title: "Hush", AuthorName: "Jeph Loeb"},
		{ID: "b-legacy-real", Title: "The Killing Joke", AuthorName: "Alan Moore"},
		{ID: "b-track-rip", Title: "Knightfall", AuthorName: "Doug Moench"},
		{ID: "b-detected", Title: "Batman: Earth One", AuthorName: "Geoff Johns"},
		{ID: "b-provider", Title: "Court of Owls", AuthorName: "Scott Snyder"},
		{ID: "b-refused", Title: "Zero Year", AuthorName: "Scott Snyder"},
		{ID: "b-refused-superseded", Title: "Endgame", AuthorName: "Scott Snyder"},
		{ID: "b-nofiles", Title: "Batman: Hush Returns", AuthorName: "Jeph Loeb"},
		{ID: "b-retired", Title: "Batman: Contagion", AuthorName: "Chuck Dixon"},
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
	}
	order := make([]string, 0, len(sets))
	for id := range sets {
		order = append(order, id)
	}
	slices.Sort(order)
	return Deps{
		Library: fakeLibrary{books: books, files: files},
		Sets:    fakeSets{order: order, sets: sets},
		Reviews: fakeReviews{items: []database.ReviewItem{
			refusal(t, "b-refused", chaptersource.Detected),
			refusal(t, "b-refused-superseded", chaptersource.Provider("audnexus")),
		}},
	}
}

func reasonsOf(res Result) map[string][]string {
	out := map[string][]string{}
	for _, r := range res.Rows {
		out[r.BookID] = r.Reasons
	}
	return out
}

func TestBuild_ClassifiesEveryShape(t *testing.T) {
	res, err := Build(context.Background(), fixture(t), Query{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"b-nostore":             {ReasonSynthesized},
		"b-synth":               {ReasonSynthesized},
		"b-legacy-multi":        {ReasonSynthesized},
		"b-legacy-single-whole": {ReasonFakeMarkers},
		"b-track-rip":           {ReasonFakeMarkers},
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
	if res.Total != 6 {
		t.Errorf("Total = %d, want 6", res.Total)
	}
}

func TestBuild_RowDetail(t *testing.T) {
	res, err := Build(context.Background(), fixture(t), Query{})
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
	if r := rows["b-track-rip"]; r.StoredSource != chaptersource.Embedded || r.MarkersRejectedBecause != chaptersource.ReasonPlaceholderTitles {
		t.Errorf("track rip: %+v", r)
	}
	if r := rows["b-legacy-single-whole"]; r.MarkersRejectedBecause != chaptersource.ReasonSingleChapter {
		t.Errorf("single whole-book chapter: %+v", r)
	}
	r := rows["b-refused"]
	if r.Refusal == nil || r.Refusal.ReviewItemID != "rv-b-refused" || r.Refusal.AttemptedSource != chaptersource.Detected {
		t.Errorf("refusal detail: %+v", r.Refusal)
	}
	if rows["b-synth"].Refusal != nil {
		t.Errorf("a book without a refusal must not carry one")
	}
}

func TestBuild_FiltersAndCounts(t *testing.T) {
	d := fixture(t)

	res, _ := Build(context.Background(), d, Query{Reason: ReasonRefused})
	if res.Total != 1 || res.Rows[0].BookID != "b-refused" {
		t.Fatalf("reason=refused: %+v", res.Rows)
	}
	// The reason filter does not change the chip counts.
	if res.Counts[ReasonSynthesized] != 4 || res.Counts[ReasonFakeMarkers] != 2 || res.Counts[ReasonRefused] != 1 {
		t.Errorf("counts under reason filter: %v", res.Counts)
	}

	res, _ = Build(context.Background(), d, Query{Files: FilesSingle})
	for _, r := range res.Rows {
		if r.FileCount != 1 {
			t.Errorf("files=single returned %s with %d files", r.BookID, r.FileCount)
		}
	}
	if res.Total != 4 {
		t.Errorf("files=single total = %d", res.Total)
	}
	res, _ = Build(context.Background(), d, Query{Files: FilesMulti})
	if res.Total != 2 {
		t.Errorf("files=multi total = %d, want 2 (b-synth, b-legacy-multi)", res.Total)
	}

	res, _ = Build(context.Background(), d, Query{Search: "  loeb "})
	if res.Total != 3 {
		t.Errorf("author search total = %d, want 3", res.Total)
	}
	// Counts follow the Files and Search filters.
	if res.Counts[ReasonSynthesized] != 2 {
		t.Errorf("counts under search: %v", res.Counts)
	}
	res, _ = Build(context.Background(), d, Query{Search: "KNIGHTFALL"})
	if res.Total != 1 || res.Rows[0].BookID != "b-track-rip" {
		t.Errorf("title search: %+v", res.Rows)
	}
}

func TestBuild_TotalIsBeforePagingAndPagesAreStable(t *testing.T) {
	d := fixture(t)
	all, _ := Build(context.Background(), d, Query{})
	var paged []string
	for off := 0; off < all.Total; off += 4 {
		res, err := Build(context.Background(), d, Query{Offset: off, Limit: 4})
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
	past, _ := Build(context.Background(), d, Query{Offset: 500, Limit: 4})
	if len(past.Rows) != 0 || past.Total != all.Total {
		t.Fatalf("offset past the end: %d rows, total %d", len(past.Rows), past.Total)
	}
}

func TestBuild_Sort(t *testing.T) {
	d := fixture(t)
	res, _ := Build(context.Background(), d, Query{Sort: SortDuration, Desc: true})
	if res.Rows[0].BookID != "b-nostore" {
		t.Errorf("longest first: got %s", res.Rows[0].BookID)
	}
	res, _ = Build(context.Background(), d, Query{Sort: SortFiles, Desc: true})
	if res.Rows[0].BookID != "b-legacy-multi" {
		t.Errorf("most files first: got %s", res.Rows[0].BookID)
	}
	res, _ = Build(context.Background(), d, Query{})
	if res.Rows[0].Title != "Dark Victory" {
		t.Errorf("default title order: got %q", res.Rows[0].Title)
	}
}

func TestBuild_ReadsEveryRefusalPage(t *testing.T) {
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
	d.Sets = fakeSets{}
	res, err := Build(context.Background(), d, Query{Reason: ReasonRefused})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != n {
		t.Fatalf("refused total = %d, want %d: a refusal page was dropped", res.Total, n)
	}
}

func TestBuild_ErrorsAreNotEmptyQueues(t *testing.T) {
	d := fixture(t)
	d.Sets = fakeSets{err: errors.New("disk read failed")}
	if _, err := Build(context.Background(), d, Query{}); err == nil {
		t.Error("a failed chapter-table scan must be an error, not an empty queue")
	}
	d.Sets = nil
	if _, err := Build(context.Background(), d, Query{}); err == nil {
		t.Error("a store that cannot scan chapter sets must be an error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Build(ctx, fixture(t), Query{}); err == nil {
		t.Error("a cancelled context must stop the build")
	}
}
