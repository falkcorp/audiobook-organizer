// file: internal/books/store/chapter_provenance_test.go
// version: 1.0.0
// guid: 8d52f1a6-9c03-4e7b-a4d8-1f6b3e07c92a
// last-edited: 2026-12-03

package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

func newProvenanceStore(t *testing.T) *PebbleStore {
	t.Helper()
	s, err := NewPebbleStoreInMemory("db")
	if err != nil {
		t.Fatalf("NewPebbleStoreInMemory: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func taggedBatman(source string) []Chapter {
	return []Chapter{
		{ID: 0, StartSec: 0, EndSec: 600, Title: "Year One", Source: source},
		{ID: 1, StartSec: 600, EndSec: 1500, Title: "The Long Halloween", Source: source},
	}
}

func TestSaveChaptersForBook_SourceRoundTrip(t *testing.T) {
	s := newProvenanceStore(t)
	for _, src := range []string{
		chaptersource.Embedded, chaptersource.Detected, chaptersource.Synthesized,
		chaptersource.Provider("audnexus"), "",
	} {
		if err := s.SaveChaptersForBook("bk-1", taggedBatman(src)); err != nil {
			t.Fatalf("save source %q: %v", src, err)
		}
		got, err := s.GetChaptersForBook("bk-1")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 2 || got[0].Source != src || got[1].Source != src {
			t.Fatalf("source %q did not round-trip: %+v", src, got)
		}
	}
}

func TestSaveChaptersForBook_RefusesMixedAndInvalidSources(t *testing.T) {
	s := newProvenanceStore(t)
	mixed := taggedBatman(chaptersource.Embedded)
	mixed[1].Source = chaptersource.Detected
	untaggedPlusTagged := taggedBatman(chaptersource.Embedded)
	untaggedPlusTagged[1].Source = ""
	for name, set := range map[string][]Chapter{
		"mixed tagged":        mixed,
		"tagged plus empty":   untaggedPlusTagged,
		"unknown on write":    taggedBatman(chaptersource.Unknown),
		"free text":           taggedBatman("scanner"),
		"provider no name":    taggedBatman("provider:"),
		"provider not folded": taggedBatman("provider:Audnexus"),
	} {
		if err := s.SaveChaptersForBook("bk-2", set); err == nil {
			t.Errorf("%s: SaveChaptersForBook accepted it", name)
		}
	}
	if got, _ := s.GetChaptersForBook("bk-2"); got != nil {
		t.Fatalf("a refused save wrote rows: %+v", got)
	}
}

// A row stored before the field existed has no "source" key. It must decode,
// read as Unknown, and a source-less write must stay byte-identical to the old
// encoding so an older binary reads what a newer one wrote.
func TestLegacyRowReadsAsUnknownAndEmptySourceKeepsOldEncoding(t *testing.T) {
	s := newProvenanceStore(t)
	legacy := `[{"id":0,"start_sec":0,"end_sec":600,"title":"Year One"},{"id":1,"start_sec":600,"end_sec":1500,"title":"Dark Victory"}]`
	if err := s.db.Set(chaptersKey("bk-3"), []byte(legacy), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetChaptersForBook("bk-3")
	if err != nil || len(got) != 2 {
		t.Fatalf("legacy read: %v %+v", err, got)
	}
	if src := ChapterSetSource(got); src != chaptersource.Unknown {
		t.Fatalf("legacy set reads as %q, want %q", src, chaptersource.Unknown)
	}

	if err := s.SaveChaptersForBook("bk-4", taggedBatman("")); err != nil {
		t.Fatal(err)
	}
	val, closer, err := s.db.Get(chaptersKey("bk-4"))
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	if strings.Contains(string(val), "source") {
		t.Fatalf("a source-less set must not write a source key: %s", val)
	}
}

func TestChapterSetSource(t *testing.T) {
	if got := ChapterSetSource(nil); got != chaptersource.Unknown {
		t.Errorf("nil set = %q", got)
	}
	if got := ChapterSetSource(taggedBatman(chaptersource.Detected)); got != chaptersource.Detected {
		t.Errorf("detected set = %q", got)
	}
	mixed := taggedBatman(chaptersource.Detected)
	mixed[1].Source = chaptersource.Embedded
	if got := ChapterSetSource(mixed); got != chaptersource.Unknown {
		t.Errorf("a set whose chapters disagree must read as unknown, got %q", got)
	}
}

func TestScanChapterSets_VisitsEverySetInOrder(t *testing.T) {
	s := newProvenanceStore(t)
	for _, id := range []string{"bk-c", "bk-a", "bk-b"} {
		if err := s.SaveChaptersForBook(id, taggedBatman(chaptersource.Embedded)); err != nil {
			t.Fatal(err)
		}
	}
	var seen []string
	if err := s.ScanChapterSets(func(id string, chs []Chapter) error {
		if len(chs) != 2 {
			t.Errorf("%s: %d chapters", id, len(chs))
		}
		seen = append(seen, id)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(seen, ",") != "bk-a,bk-b,bk-c" {
		t.Fatalf("visited %v", seen)
	}
}

func TestScanChapterSets_UndecodableRowIsAnError(t *testing.T) {
	s := newProvenanceStore(t)
	if err := s.db.Set(chaptersKey("bk-bad"), []byte(`{not json`), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	err := s.ScanChapterSets(func(string, []Chapter) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "bk-bad") {
		t.Fatalf("want an error naming the key, got %v", err)
	}
}

func TestChapterRefusal_RaiseIsIdempotentAndClearIsPendingOnly(t *testing.T) {
	s := newProvenanceStore(t)
	payload := ChapterRefusalPayload{
		BookID:          "bk-5",
		AttemptedSource: chaptersource.Detected,
		Reason:          "boundary_match_below_threshold",
		Boundaries:      json.RawMessage(`[{"start_sec":600,"matched":false}]`),
	}
	first, err := s.RaiseChapterRefusal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if first.Kind != ReviewKindChaptersRefused || first.Status != ReviewStatusPending || first.FolderRef != "bk-5" {
		t.Fatalf("unexpected item %+v", first)
	}
	payload.Reason = "no_announcements"
	second, err := s.RaiseChapterRefusal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID {
		t.Fatalf("re-raise created a second row: %s vs %s", first.ID, second.ID)
	}
	if !strings.Contains(second.Payload, "no_announcements") {
		t.Fatalf("a pending refusal must take the newer payload: %s", second.Payload)
	}
	items, total, err := s.ListReviewItems(ReviewFilter{Kind: ReviewKindChaptersRefused})
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("list: %v total=%d", err, total)
	}

	cleared, err := s.ClearChapterRefusal("bk-5")
	if err != nil || !cleared {
		t.Fatalf("clear pending: %v %v", cleared, err)
	}
	if cleared, err = s.ClearChapterRefusal("bk-5"); err != nil || cleared {
		t.Fatalf("clear again: %v %v", cleared, err)
	}

	// A refusal a reviewer decided stays decided: not resurfaced, not deleted.
	if _, err := s.RaiseChapterRefusal(payload); err != nil {
		t.Fatal(err)
	}
	item, _ := s.GetReviewItem(refusalItemID(t, s, "bk-5"))
	if _, err := s.DecideReviewItem(item.ID, ReviewStatusRejected, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RaiseChapterRefusal(payload); err != nil {
		t.Fatal(err)
	}
	if cleared, _ := s.ClearChapterRefusal("bk-5"); cleared {
		t.Fatal("a decided refusal must not be cleared")
	}
	after, _ := s.GetReviewItem(item.ID)
	if after == nil || after.Status != ReviewStatusRejected {
		t.Fatalf("decided refusal changed: %+v", after)
	}
}

func refusalItemID(t *testing.T, s *PebbleStore, bookID string) string {
	t.Helper()
	val, closer, err := s.db.Get(reviewItemDedupIdxKey(ChapterRefusalDedupKey(bookID)))
	if err != nil {
		t.Fatalf("dedup index for %s: %v", bookID, err)
	}
	defer closer.Close()
	return string(val)
}

func TestRaiseChapterRefusal_RefusesUnrefusableInput(t *testing.T) {
	s := newProvenanceStore(t)
	for name, p := range map[string]ChapterRefusalPayload{
		"no book":          {AttemptedSource: chaptersource.Detected, Reason: "x"},
		"synthesized":      {BookID: "b", AttemptedSource: chaptersource.Synthesized, Reason: "x"},
		"unknown":          {BookID: "b", AttemptedSource: chaptersource.Unknown, Reason: "x"},
		"empty source":     {BookID: "b", Reason: "x"},
		"malformed source": {BookID: "b", AttemptedSource: "provider:", Reason: "x"},
	} {
		if _, err := s.RaiseChapterRefusal(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
