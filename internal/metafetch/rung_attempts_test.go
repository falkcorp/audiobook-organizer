// file: internal/metafetch/rung_attempts_test.go
// guid: 8e3c5a17-2f94-4b60-b1d8-7a0c9e46d235

package metafetch

import (
	"errors"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	cphttp "github.com/falkcorp/mediacore/integrations/providerhttp"
)

func TestRungAttemptsAfter(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Hour)
	stale := now.Add(-database.MetadataKnownEmptyTTL - time.Hour)
	row := &MetadataCandidateCache{
		SearchFingerprint: "fp1",
		RungAttempts:      map[string]time.Time{"title": fresh, "folder_title": stale},
	}

	got := rungAttemptsAfter(row, "fp1", "file_stem", "Hush Opening", now)
	if len(got) != 2 || !got["title"].Equal(fresh) || !got[RungKey("file_stem", "Hush Opening")].Equal(now) {
		t.Fatalf("same question: want the fresh stamp kept, the expired one dropped and the new one added, got %v", got)
	}
	if got := rungAttemptsAfter(row, "fp2", "file_stem", "Hush Opening", now); len(got) != 1 || !got[RungKey("file_stem", "Hush Opening")].Equal(now) {
		t.Fatalf("another question: want only the new stamp, got %v", got)
	}
	if got := rungAttemptsAfter(row, "fp1", "", "", now); len(got) != 1 || !got["title"].Equal(fresh) {
		t.Fatalf("a search that is no rung keeps the others, got %v", got)
	}
	if got := rungAttemptsAfter(nil, "fp1", "", "", now); got != nil {
		t.Fatalf("no row and no rung: want nil, got %v", got)
	}
}

func TestRungAnswered(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	row := &MetadataCandidateCache{RungAttempts: map[string]time.Time{
		"title":        now.Add(-time.Hour),
		"folder_title": now.Add(-database.MetadataKnownEmptyTTL - time.Hour),
	}}
	if !RungAnswered(row, "title", "Any", now) {
		t.Fatal("a fresh stamp is an answer")
	}
	if RungAnswered(row, "folder_title", "Any", now) || RungAnswered(row, "file_stem", "Any", now) || RungAnswered(nil, "title", "Any", now) {
		t.Fatal("an expired, missing or absent-row stamp is no answer")
	}
}

// A stamp names the title it was asked with: a renamed folder is asked under
// its new name at once, and its stamp replaces the old one.
func TestRungStampIsPerTitle(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	row := &MetadataCandidateCache{SearchFingerprint: "fp"}
	row.RungAttempts = rungAttemptsAfter(row, "fp", "folder_title", "Batman: Year One", now)
	if !RungAnswered(row, "folder_title", "batman year one", now) {
		t.Fatal("the same title in another form is the same question")
	}
	if RungAnswered(row, "folder_title", "Dark Victory", now) {
		t.Fatal("a renamed folder is another question")
	}
	row.RungAttempts = rungAttemptsAfter(row, "fp", "folder_title", "Dark Victory", now)
	if len(row.RungAttempts) != 1 || !RungAnswered(row, "folder_title", "Dark Victory", now) {
		t.Fatalf("want the new title's stamp alone, got %v", row.RungAttempts)
	}
}

func TestRecordRungFailure_BacksOffAndNeverGivesUp(t *testing.T) {
	f := newOwedFixture(t, false)
	svc, kv, id := f.mfs, f.mfs.db, f.bk.ID
	withNow(t, f.t0)
	if err := kv.PutMetadataCache(&MetadataCandidateCache{BookID: id, SearchFingerprint: "fp"}); err != nil {
		t.Fatal(err)
	}
	row := func() *MetadataCandidateCache {
		e, err := kv.GetMetadataCache(id)
		if err != nil || e == nil {
			t.Fatalf("read row: %v %v", e, err)
		}
		return e
	}
	fail := func(cause string, reset bool) time.Duration {
		t.Helper()
		if err := svc.RecordRungFailure(id, "fp", "title", "Year One", cause, reset); err != nil {
			t.Fatal(err)
		}
		until, waiting := RungWaiting(row(), "title", "Year One", nowUTC())
		if !waiting {
			t.Fatal("a rung that just failed waits")
		}
		return until.Sub(nowUTC())
	}
	last := database.OwedBackoff[len(database.OwedBackoff)-1]
	if got := fail(metadata.CauseHeld, false); got != database.OwedBackoff[0] {
		t.Fatalf("a hold waits the first step, got %v", got)
	}
	for i, want := range append(append([]time.Duration{}, database.OwedBackoff[:]...), last, last) {
		if got := fail(metadata.CauseOther, false); got != want {
			t.Fatalf("failure %d waits %v, want %v", i+1, got, want)
		}
	}
	if got := fail(metadata.CauseOther, true); got != database.OwedBackoff[0] {
		t.Fatalf("an owner retry starts over, got %v", got)
	}
	if _, waiting := RungWaiting(row(), "title", "Another", nowUTC()); waiting {
		t.Fatal("another title does not wait")
	}
	if err := svc.RecordRungFailure(id, "other", "file_stem", "X", metadata.CauseOther, false); err != nil {
		t.Fatal(err)
	}
	if len(row().RungOwed) != 1 {
		t.Fatal("a row for other questions is not charged")
	}
	if got := rungOwedAfter(row(), "fp", "title"); got != nil {
		t.Fatalf("an answer clears the debt, got %v", got)
	}
	if got := rungOwedAfter(row(), "fp", "file_stem"); len(got) != 1 {
		t.Fatalf("another rung's answer keeps it, got %v", got)
	}
}

func TestBackgroundChain(t *testing.T) {
	google, audible := metadata.Installed().Source(metadata.SourceIDGoogleBooks), metadata.Installed().Source(metadata.SourceIDAudible)
	chain := []metadata.MetadataSource{google, audible}
	got, err := BackgroundChain(t.Context(), chain)
	if err != nil || len(got) != 1 || metadata.ProviderIDOf(got[0]) != metadata.SourceIDAudible {
		t.Fatalf("background: want Audible alone, got %v %v", got, err)
	}
	if got, err := BackgroundChain(cphttp.WithInteractive(t.Context()), chain); err != nil || len(got) != 2 {
		t.Fatalf("interactive keeps the chain, got %v %v", got, err)
	}
	if _, err := BackgroundChain(t.Context(), chain[:1]); !errors.Is(err, ErrOnlyReviewOnlyBackground) {
		t.Fatalf("a Google-only chain is refused, got %v", err)
	}
	if got, err := BackgroundChain(t.Context(), nil); err != nil || len(got) != 0 {
		t.Fatalf("no sources stays no sources, got %v %v", got, err)
	}
}
