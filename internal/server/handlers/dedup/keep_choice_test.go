// file: internal/server/handlers/dedup/keep_choice_test.go
// guid: 24323fbd-7fa1-4827-bcc9-4dc636410d2f

package deduphandler_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
)

type fakeChapters map[string]int

func (f fakeChapters) GetChaptersForBook(id string) ([]database.Chapter, error) {
	return make([]database.Chapter, f[id]), nil
}

// keepFixture: two organized books under a temp library root, each one m4b on
// disk. B's chapter table has 24 rows, A's has none. A has the richer metadata.
func keepFixture(t *testing.T) (map[string]*database.Book, map[string][]database.BookFile) {
	t.Helper()
	root := t.TempDir()
	t.Cleanup(libroot.Install(func() string { return root }))
	books := map[string]*database.Book{}
	files := map[string][]database.BookFile{}
	for _, id := range []string{"kc-a", "kc-b"} {
		p := filepath.Join(root, id, "book.m4b")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		state := "organized"
		books[id] = &database.Book{ID: id, Title: "Same Book", LibraryState: &state, FilePath: p}
		files[id] = []database.BookFile{{FilePath: p}}
	}
	books["kc-a"].ASIN = new("B0RICHMETA")
	return books, files
}

// Merge selected / Merge everything matching send no keep id: the server keeps
// the book with chapters, not the one merge.ElectPrimary would have picked.
func TestBulkLink_NoKeepSideKeepsTheCopyWithChapters(t *testing.T) {
	h, d := newHandler(t)
	books, files := keepFixture(t)
	h.SetChapterReader(fakeChapters{"kc-b": 24})
	wireGuardBooksWithFiles(d, books, files)
	id, a, b := insertCandidate(t, d.es, "kc-a", "kc-b")
	d.engine.EXPECT().MergeJournaled(id, a, b, "kc-b", mock.Anything).
		Return(&merge.Result{PrimaryID: "kc-b"}, "k", nil).Once()

	w := doReq(t, h.BulkLinkDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/bulk-link",
		map[string]any{"expected_total": 1}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d; body=%s", w.Code, w.Body.String())
	}
	if r := decodeBulk(t, w.Body.Bytes()); r.Data.Merged != 1 {
		t.Fatalf("merged=%d want 1; body=%s", r.Data.Merged, w.Body.String())
	}
}

// A pair whose better copy is outside the library is refused by a bulk merge,
// with the card's reason, and stays pending.
func TestBulkLink_HeldPairIsRefusedNotGuessed(t *testing.T) {
	h, d := newHandler(t)
	books, files := keepFixture(t)
	imported := "imported"
	books["kc-b"].LibraryState = &imported
	h.SetChapterReader(fakeChapters{"kc-b": 24})
	wireGuardBooksWithFiles(d, books, files)
	insertCandidate(t, d.es, "kc-a", "kc-b")
	// No MergeJournaled expectation: any merge fails the mock.

	w := doReq(t, h.BulkLinkDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/bulk-link",
		map[string]any{}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d; body=%s", w.Code, w.Body.String())
	}
	r := decodeBulk(t, w.Body.Bytes())
	if r.Data.Merged != 0 || r.Data.Failed != 1 {
		t.Fatalf("want 0 merged, 1 refused; body=%s", w.Body.String())
	}
}

// exclude_ids (the lane's Skip) narrows count and merge alike.
func TestBulkEndpoints_ExcludeIDsLeaveSkippedPairsOut(t *testing.T) {
	h, d := newHandler(t)
	allowBooksExist(d)
	d.store.EXPECT().GetBookFiles(mock.Anything).Return(nil, nil).Maybe()
	d.engine.EXPECT().ScorePairsForBook(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil).Maybe()
	skipped, _, _ := insertCandidate(t, d.es, "ex-a", "ex-b")
	kept, _, _ := insertCandidate(t, d.es, "ex-c", "ex-d")

	w := doReq(t, h.BulkCountDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/bulk-count",
		map[string]any{"exclude_ids": []int64{skipped}}, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"matched":1`) {
		t.Fatalf("count: want matched 1; got %d %s", w.Code, w.Body.String())
	}
	d.engine.EXPECT().MergeJournaled(kept, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(&merge.Result{PrimaryID: "ex-c"}, "k", nil).Once()
	w = doReq(t, h.BulkLinkDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/bulk-link",
		map[string]any{"exclude_ids": []int64{skipped}, "expected_total": 1}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("link: status=%d body=%s", w.Code, w.Body.String())
	}
	c, err := d.es.GetCandidateByID(skipped)
	if err != nil || c.Status != "pending" {
		t.Fatalf("skipped pair = %+v, %v; want still pending", c, err)
	}
}

// The list row carries the pick and each side's chapter facts.
func TestListDedupCandidates_RowCarriesKeepChoice(t *testing.T) {
	h, d := newHandler(t)
	allowITunesFlagReads(d)
	books, files := keepFixture(t)
	h.SetChapterReader(fakeChapters{"kc-b": 24})
	wireGuardBooksWithFiles(d, books, files)
	insertCandidate(t, d.es, "kc-a", "kc-b")

	w := doReq(t, h.ListDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates?include_books=true", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	for _, want := range []string{`"keep_id":"kc-b"`, `"side":"b"`, `"chapters":24`, `one m4b with 24 chapters`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("body lacks %s: %s", want, w.Body.String())
		}
	}
}

func wireGuardBooksWithFiles(d testDeps, m map[string]*database.Book, files map[string][]database.BookFile) {
	d.store.EXPECT().GetBookFiles(mock.Anything).RunAndReturn(func(id string) ([]database.BookFile, error) {
		return files[id], nil
	}).Maybe()
	wireGuardBooks(d, m)
}
