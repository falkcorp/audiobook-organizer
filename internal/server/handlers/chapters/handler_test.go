// file: internal/server/handlers/chapters/handler_test.go
// version: 1.0.0
// guid: e5c18a42-0b7d-4f93-a216-7d9f3b4c8e05
// last-edited: 2026-12-03

package chaptershandler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	chaptershandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/chapters"
	"github.com/gin-gonic/gin"
)

func init() { gin.SetMode(gin.TestMode) }

func newStore(t *testing.T) *database.PebbleStore {
	t.Helper()
	s, err := database.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	s.WaitForWarmup()
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func addBook(t *testing.T, s *database.PebbleStore, title string, files int, seconds int) string {
	t.Helper()
	b, err := s.CreateBook(&database.Book{Title: title, FilePath: "/library/" + title + "/part1.m4b"})
	if err != nil {
		t.Fatalf("CreateBook %s: %v", title, err)
	}
	for i := 0; i < files; i++ {
		d := seconds
		f := &database.BookFile{
			BookID:   b.ID,
			FilePath: "/library/" + title + "/part" + strconv.Itoa(i+1) + ".m4b",
			Duration: &d,
		}
		if err := s.CreateBookFile(f); err != nil {
			t.Fatalf("CreateBookFile %s: %v", title, err)
		}
	}
	return b.ID
}

func chapterSet(source string, titles ...string) []database.Chapter {
	out := make([]database.Chapter, len(titles))
	for i, title := range titles {
		out[i] = database.Chapter{ID: i, StartSec: float64(i) * 600, EndSec: float64(i+1) * 600, Title: title, Source: source}
	}
	return out
}

type page struct {
	Items []struct {
		BookID          string   `json:"book_id"`
		Title           string   `json:"title"`
		Reasons         []string `json:"reasons"`
		StoredSource    string   `json:"stored_source"`
		EffectiveSource string   `json:"effective_source"`
		FileCount       int      `json:"file_count"`
		DurationSec     int      `json:"duration_sec"`
		Refusal         *struct {
			AttemptedSource string `json:"attempted_source"`
		} `json:"refusal"`
	} `json:"items"`
	Count  int            `json:"count"`
	Total  int            `json:"total"`
	Limit  int            `json:"limit"`
	Offset int            `json:"offset"`
	Counts map[string]int `json:"counts"`
}

func get(t *testing.T, h *chaptershandler.Handler, query string) (int, page, string) {
	t.Helper()
	r := gin.New()
	r.GET("/api/v1/chapters/review", h.ListReview)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/chapters/review"+query, nil))
	var p page
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
			t.Fatalf("decode %s: %v", w.Body.String(), err)
		}
	}
	return w.Code, p, w.Body.String()
}

func seed(t *testing.T) *database.PebbleStore {
	t.Helper()
	s := newStore(t)
	save := func(id string, chs []database.Chapter) {
		if err := s.SaveChaptersForBook(id, chs); err != nil {
			t.Fatalf("SaveChaptersForBook: %v", err)
		}
	}
	addBook(t, s, "Year One", 1, 36000)                                                                          // no stored set
	save(addBook(t, s, "The Long Halloween", 2, 600), chapterSet(chaptersource.Synthesized, "Part 1", "Part 2")) // 2 x 600 s: the set ends where the files do
	save(addBook(t, s, "Knightfall", 1, 9000), chapterSet(chaptersource.Embedded, "Track 01", "Track 02", "Track 03"))
	save(addBook(t, s, "Hush", 1, 6000), chapterSet(chaptersource.Detected, "Chapter One", "Chapter Two"))
	refused := addBook(t, s, "Zero Year", 1, 6000)
	if _, err := s.RaiseChapterRefusal(database.ChapterRefusalPayload{
		BookID: refused, AttemptedSource: chaptersource.Detected, Reason: "boundary_match_below_threshold",
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestListReview_DerivesTheQueueFromARealStore(t *testing.T) {
	h := chaptershandler.New(seed(t))
	code, p, body := get(t, h, "")
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	if p.Total != 4 || p.Count != 4 || p.Limit != 50 || p.Offset != 0 {
		t.Fatalf("envelope: %+v", p)
	}
	by := map[string][]string{}
	for _, it := range p.Items {
		by[it.Title] = it.Reasons
	}
	want := map[string][]string{
		"Year One":           {"synthesized"},
		"The Long Halloween": {"synthesized"},
		"Knightfall":         {"fake_markers"},
		"Zero Year":          {"synthesized", "refused"},
	}
	if len(by) != len(want) {
		t.Fatalf("listed %v", by)
	}
	for title, reasons := range want {
		if len(by[title]) != len(reasons) || (len(reasons) > 0 && by[title][0] != reasons[0]) {
			t.Errorf("%s: %v, want %v", title, by[title], reasons)
		}
	}
	if _, listed := by["Hush"]; listed {
		t.Error("a book with a detected set must not be listed")
	}
	if p.Counts["synthesized"] != 3 || p.Counts["fake_markers"] != 1 || p.Counts["refused"] != 1 {
		t.Errorf("counts: %v", p.Counts)
	}
	for _, it := range p.Items {
		if it.Title == "Year One" && (it.FileCount != 1 || it.DurationSec != 36000 || it.StoredSource != "none" || it.EffectiveSource != "synthesized") {
			t.Errorf("Year One row: %+v", it)
		}
		if it.Title == "Zero Year" && (it.Refusal == nil || it.Refusal.AttemptedSource != chaptersource.Detected) {
			t.Errorf("Zero Year refusal: %+v", it.Refusal)
		}
	}
}

func TestListReview_FiltersPagingAndSort(t *testing.T) {
	h := chaptershandler.New(seed(t))

	_, p, _ := get(t, h, "?reason=refused")
	if p.Total != 1 || p.Items[0].Title != "Zero Year" {
		t.Fatalf("reason=refused: %+v", p)
	}
	if p.Counts["synthesized"] != 3 {
		t.Errorf("counts must ignore the reason filter: %v", p.Counts)
	}
	_, p, _ = get(t, h, "?files=multi")
	if p.Total != 1 || p.Items[0].Title != "The Long Halloween" {
		t.Fatalf("files=multi: %+v", p)
	}
	_, p, _ = get(t, h, "?q=knight")
	if p.Total != 1 || p.Items[0].Title != "Knightfall" {
		t.Fatalf("q=knight: %+v", p)
	}
	_, p, _ = get(t, h, "?sort=duration&order=desc&limit=2")
	if p.Total != 4 || p.Count != 2 || p.Limit != 2 || p.Items[0].Title != "Year One" {
		t.Fatalf("sort+limit: total=%d count=%d first=%v", p.Total, p.Count, p.Items)
	}
	_, p, _ = get(t, h, "?sort=duration&order=desc&limit=2&offset=2")
	if p.Total != 4 || p.Count != 2 || p.Offset != 2 {
		t.Fatalf("second page: %+v", p)
	}
}

func TestListReview_RefusesBadParametersByName(t *testing.T) {
	h := chaptershandler.New(seed(t))
	for query, code := range map[string]string{
		"?reason=everything": "CHAPTER_REVIEW_REASON_INVALID",
		"?files=some":        "CHAPTER_REVIEW_FILES_INVALID",
		"?sort=author":       "CHAPTER_REVIEW_SORT_INVALID",
		"?order=up":          "CHAPTER_REVIEW_ORDER_INVALID",
		"?limit=0":           "CHAPTER_REVIEW_LIMIT_INVALID",
		"?limit=1001":        "CHAPTER_REVIEW_LIMIT_INVALID",
		"?limit=ten":         "CHAPTER_REVIEW_LIMIT_INVALID",
		"?offset=-1":         "CHAPTER_REVIEW_OFFSET_INVALID",
		"?offset=x":          "CHAPTER_REVIEW_OFFSET_INVALID",
	} {
		status, _, body := get(t, h, query)
		if status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", query, status)
			continue
		}
		var e struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal([]byte(body), &e)
		if e.Code != code {
			t.Errorf("%s: code %q, want %q", query, e.Code, code)
		}
	}
}

func TestListReview_UnscannableStoreIs503NotAnEmptyQueue(t *testing.T) {
	status, _, _ := get(t, chaptershandler.New(nil), "")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("nil store: status %d, want 503", status)
	}
}

// The queue is cached, so a write through the real store must still show on the
// very next request: every path that changes what the queue derives moves the
// store's chapter generation.
func TestListReview_SeesChapterAndRefusalWritesImmediately(t *testing.T) {
	s := seed(t)
	h := chaptershandler.New(s)
	reasonsOf := func() map[string][]string {
		t.Helper()
		code, p, body := get(t, h, "?limit=1000")
		if code != http.StatusOK {
			t.Fatalf("status %d: %s", code, body)
		}
		by := map[string][]string{}
		for _, it := range p.Items {
			by[it.Title] = it.Reasons
		}
		return by
	}
	idOf := func(title string) string {
		t.Helper()
		rows, err := s.ListBookSearchRows()
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range rows {
			if b.Title == title {
				return b.ID
			}
		}
		t.Fatalf("no book %q", title)
		return ""
	}

	if got := reasonsOf(); len(got["Year One"]) != 1 {
		t.Fatalf("before: %v", got)
	}
	// A save replaces the missing set with an accepted one.
	if err := s.SaveChaptersForBook(idOf("Year One"), chapterSet(chaptersource.Detected, "Chapter One", "Chapter Two")); err != nil {
		t.Fatal(err)
	}
	if got := reasonsOf(); len(got["Year One"]) != 0 {
		t.Fatalf("after SaveChaptersForBook the book must leave the queue: %v", got)
	}
	// A delete puts it back (no stored set is the synthesized fallback again).
	if err := s.DeleteChaptersForBook(idOf("Year One")); err != nil {
		t.Fatal(err)
	}
	if got := reasonsOf(); len(got["Year One"]) != 1 {
		t.Fatalf("after DeleteChaptersForBook the book must be back: %v", got)
	}
	// A refusal raised and then cleared.
	id := idOf("Hush")
	if _, err := s.RaiseChapterRefusal(database.ChapterRefusalPayload{BookID: id, AttemptedSource: chaptersource.Detected, Reason: "r"}); err != nil {
		t.Fatal(err)
	}
	if got := reasonsOf(); len(got["Hush"]) != 0 {
		// Hush has an accepted detected set, so the refusal is superseded and does not list it.
		t.Fatalf("a refusal on a book with an accepted set must not list it: %v", got)
	}
	zero := idOf("Zero Year")
	if ok, err := s.ClearChapterRefusal(zero); err != nil || !ok {
		t.Fatalf("ClearChapterRefusal: %v %v", ok, err)
	}
	got := reasonsOf()
	if len(got["Zero Year"]) != 1 || got["Zero Year"][0] != "synthesized" {
		t.Fatalf("after ClearChapterRefusal the refused reason must be gone: %v", got)
	}
}

func TestListReview_FiltersTheNewReasons(t *testing.T) {
	s := newStore(t)
	irregular := []database.Chapter{
		{ID: 0, StartSec: 0, EndSec: 410, Title: "Track 01", Source: chaptersource.Embedded},
		{ID: 1, StartSec: 410, EndSec: 1230, Title: "Track 02", Source: chaptersource.Embedded},
		{ID: 2, StartSec: 1230, EndSec: 1900, Title: "Track 03", Source: chaptersource.Embedded},
		{ID: 3, StartSec: 1900, EndSec: 3300, Title: "Track 04", Source: chaptersource.Embedded},
	}
	if err := s.SaveChaptersForBook(addBook(t, s, "Arkham Asylum", 1, 3300), irregular); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveChaptersForBook(addBook(t, s, "Hush", 1, 6000), []database.Chapter{{ID: 0, StartSec: 0, EndSec: 6000, Title: "Hush", Source: chaptersource.Embedded}}); err != nil {
		t.Fatal(err)
	}
	h := chaptershandler.New(s)
	for reason, title := range map[string]string{"needs_titles": "Arkham Asylum", "single_chapter": "Hush"} {
		code, p, body := get(t, h, "?reason="+reason)
		if code != http.StatusOK || p.Total != 1 || p.Items[0].Title != title {
			t.Fatalf("reason=%s: %d %s", reason, code, body)
		}
		if p.Counts["needs_titles"] != 1 || p.Counts["single_chapter"] != 1 || p.Counts["fake_markers"] != 0 {
			t.Errorf("reason=%s counts: %v", reason, p.Counts)
		}
	}
}

// A book whose real chapters stop where its first file did, because a second file
// was added later, is listed with coverage_mismatch; one whose set reaches the end of
// its files is not.
func TestListReview_FlagsChaptersThatStopShortOfTheFiles(t *testing.T) {
	s := newStore(t)
	spanning := func(end float64) []database.Chapter {
		return []database.Chapter{
			{ID: 0, StartSec: 0, EndSec: end * 0.2, Title: "Opening", Source: chaptersource.Embedded},
			{ID: 1, StartSec: end * 0.2, EndSec: end * 0.7, Title: "The Joke", Source: chaptersource.Embedded},
			{ID: 2, StartSec: end * 0.7, EndSec: end, Title: "Epilogue", Source: chaptersource.Embedded},
		}
	}
	// Two 3000 s files, chapters through 3000 s: the second file has none.
	if err := s.SaveChaptersForBook(addBook(t, s, "Night of the Owls", 2, 3000), spanning(3000)); err != nil {
		t.Fatal(err)
	}
	// Two 3000 s files, chapters through the end of both.
	if err := s.SaveChaptersForBook(addBook(t, s, "Death of the Family", 2, 3000), spanning(6000)); err != nil {
		t.Fatal(err)
	}
	h := chaptershandler.New(s)
	code, p, body := get(t, h, "?reason=coverage_mismatch")
	if code != http.StatusOK || p.Total != 1 || p.Items[0].Title != "Night of the Owls" {
		t.Fatalf("reason=coverage_mismatch: %d %s", code, body)
	}
	if p.Counts["coverage_mismatch"] != 1 || p.Items[0].FileCount != 2 || p.Items[0].DurationSec != 6000 {
		t.Errorf("counts %v item %+v", p.Counts, p.Items[0])
	}
	if _, all, _ := get(t, h, ""); all.Total != 1 {
		t.Errorf("only the book that stops short is listed: %+v", all)
	}
}
