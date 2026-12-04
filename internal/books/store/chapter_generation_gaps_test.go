// file: internal/books/store/chapter_generation_gaps_test.go
// version: 1.0.0
// guid: 3b7f0d19-6a4e-4c82-9d51-e08a2c64f7b3
// last-edited: 2026-12-04

package store

import (
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

// generationWatch reports whether the chapter generation moved since its last
// check, so a test can assert both directions.
type generationWatch struct {
	t    *testing.T
	s    *PebbleStore
	last uint64
}

func watchGeneration(t *testing.T, s *PebbleStore) *generationWatch {
	return &generationWatch{t: t, s: s, last: s.ChapterGeneration()}
}

func (w *generationWatch) moved(what string) {
	w.t.Helper()
	now := w.s.ChapterGeneration()
	if now <= w.last {
		w.t.Fatalf("%s did not move the chapter generation (%d -> %d)", what, w.last, now)
	}
	w.last = now
}

func (w *generationWatch) unmoved(what string) {
	w.t.Helper()
	if now := w.s.ChapterGeneration(); now != w.last {
		w.t.Fatalf("%s moved the chapter generation (%d -> %d)", what, w.last, now)
	}
}

func refusedItem(key, summary, payload string) ReviewItem {
	return ReviewItem{Kind: ReviewKindChaptersRefused, DedupKey: key, FolderRef: key, Summary: summary, Payload: payload}
}

// A hard delete changes what the queue derives whether or not the book had a
// stored set: the book leaves the listing (a book with no stored set is listed as
// synthesized), so a cache built from a scan that still held it must rebuild. The
// bump follows the commit.
func TestChapterGeneration_DeleteBookAlwaysMovesIt(t *testing.T) {
	s := newProvenanceStore(t)
	mkCascadeBook(t, s, "bk-with", "Year One")
	mkCascadeBook(t, s, "bk-without", "Hush")
	if err := s.SaveChaptersForBook("bk-with", taggedBatman(chaptersource.Detected)); err != nil {
		t.Fatal(err)
	}
	w := watchGeneration(t, s)

	if err := s.DeleteBook("bk-without"); err != nil {
		t.Fatal(err)
	}
	w.moved("deleting a book that had no chapter set")

	if err := s.DeleteBook("bk-with"); err != nil {
		t.Fatal(err)
	}
	w.moved("deleting a book that had a chapter set")
	if got, err := s.GetChaptersForBook("bk-with"); err != nil || got != nil {
		t.Fatalf("the deleted book's chapters must be gone by the time the generation moved: %v %v", got, err)
	}
	// The scan a cache would run after seeing the new generation does not see the set.
	if err := s.ScanChapterSets(func(id string, _ []Chapter) error {
		t.Errorf("a scan after the delete still visits %s", id)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The repair rewrites the status-index rows the queue lists pending refusals by,
// and does not say which items it touched, so a repair that wrote moves the
// generation; a dry run and a repair of a clean index do not.
func TestChapterGeneration_RebuildReviewStatusIndexMovesItOnlyWhenItWrote(t *testing.T) {
	s := newReviewTestStore(t)
	corruptStatusIndex(t, s)
	w := watchGeneration(t, s)

	if _, err := s.RebuildReviewStatusIndex(false); err != nil {
		t.Fatal(err)
	}
	w.unmoved("a dry-run index rebuild")
	if res, err := s.RebuildReviewStatusIndex(true); err != nil || !res.Applied {
		t.Fatalf("apply: %+v %v", res, err)
	}
	w.moved("an index rebuild that repaired rows")
	if res, err := s.RebuildReviewStatusIndex(true); err != nil || res.Applied {
		t.Fatalf("a second apply must find nothing to write: %+v %v", res, err)
	}
	w.unmoved("an index rebuild of a clean index")
}

// UpsertReviewItem itself bumps for the refusal kind, on every path that writes:
// a new row, a pending refresh with a changed payload, a re-insert over a dangling
// dedup index. A refresh that changes nothing and an upsert over a decided item
// write nothing, so they leave it alone. None of this relies on RaiseChapterRefusal.
func TestChapterGeneration_UpsertReviewItemBumpsForTheRefusalKindItself(t *testing.T) {
	s := newProvenanceStore(t)
	w := watchGeneration(t, s)

	item, err := s.UpsertReviewItem(refusedItem("k-refused", "detected chapters refused: low", `{"book_id":"bk-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	w.moved("a new chapters.refused item")

	if _, err := s.UpsertReviewItem(refusedItem("k-refused", "detected chapters refused: low", `{"book_id":"bk-1"}`)); err != nil {
		t.Fatal(err)
	}
	w.unmoved("an identical refresh of a pending refusal")

	if _, err := s.UpsertReviewItem(refusedItem("k-refused", "provider:audnexus chapters refused: gap", `{"book_id":"bk-1","reason":"gap"}`)); err != nil {
		t.Fatal(err)
	}
	w.moved("a pending refusal refreshed with a new summary and payload")
	got, err := s.GetReviewItem(item.ID)
	if err != nil || got == nil || got.Summary != "provider:audnexus chapters refused: gap" {
		t.Fatalf("the refresh must have been written: %+v %v", got, err)
	}

	// Another kind refreshed the same way does not move it.
	if _, err := s.UpsertReviewItem(ReviewItem{Kind: "some.other.kind", DedupKey: "k-other", Summary: "a", Payload: "{}"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertReviewItem(ReviewItem{Kind: "some.other.kind", DedupKey: "k-other", Summary: "b", Payload: "{}"}); err != nil {
		t.Fatal(err)
	}
	w.unmoved("a new and a refreshed item of another kind")

	// A decided item is never touched by an upsert.
	if _, err := s.DecideReviewItem(item.ID, ReviewStatusRejected, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	w.moved("deciding the refusal")
	if _, err := s.UpsertReviewItem(refusedItem("k-refused", "changed again", `{"book_id":"bk-1","reason":"again"}`)); err != nil {
		t.Fatal(err)
	}
	w.unmoved("an upsert over a decided refusal")

	// A dedup index whose record is gone is re-inserted under the same id.
	dangling, err := s.UpsertReviewItem(refusedItem("k-dangling", "x", `{"book_id":"bk-2"}`))
	if err != nil {
		t.Fatal(err)
	}
	w.moved("a second new refusal")
	if err := s.db.Delete(reviewItemRecKey(dangling.ID), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	re, err := s.UpsertReviewItem(refusedItem("k-dangling", "x", `{"book_id":"bk-2"}`))
	if err != nil || re.ID != dangling.ID {
		t.Fatalf("re-insert over a dangling dedup index: %+v %v", re, err)
	}
	w.moved("a refusal re-inserted over a dangling dedup index")
}
