// file: internal/audiobooks/duration_unit_test.go
// guid: 4d9e2a71-6b58-4c03-9f14-8e7a05b3d62c

package audiobooks

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// 🔴 TestAggregateFileMetadata_DoesNotDivideCorrectSeconds is the library-list
// duration regression.
//
// aggregateFileMetadataWithFiles did `agg.totalDuration += f.Duration / 1000`,
// assuming BookFile.Duration is milliseconds. It is SECONDS by convention
// (database/duration_sanity.go); only ~2% of rows are milliseconds, from the
// iTunes importer.
//
// Two compounding effects, both reproduced here:
//   - correct values were divided by 1000;
//   - the division is INTEGER and applied PER ROW BEFORE summing, so every file
//     shorter than 1000 s contributed exactly 0.
//
// On production that showed Hyperion as 20 s against a stored 174,658 s, and
// left 25,938 of 44,886 books with an implausibly small listed duration.
func TestAggregateFileMetadata_DoesNotDivideCorrectSeconds(t *testing.T) {
	svc := &AudiobookService{}

	// A realistic multi-file book: 5 tracks, ~10 min each, all well under the
	// 1000 s that used to truncate to zero. ~64 kbps implied, plainly plausible.
	const track = 600      // 10 minutes
	const size = 4_800_000 // 4.8 MB -> 64 kbps at 600 s
	files := make([]database.BookFileCore, 0, 5)
	for range 5 {
		files = append(files, database.BookFileCore{Duration: database.Secs(track), FileSize: size})
	}

	books := []database.Book{{ID: "b1"}}
	svc.aggregateFileMetadataWithFiles(books, map[string][]database.BookFileCore{"b1": files})

	if books[0].Duration == nil {
		t.Fatal("duration was not aggregated at all")
	}
	want := track * 5 // 3000 s
	if got := *books[0].Duration; got != want {
		t.Fatalf("aggregated duration = %d, want %d — correct seconds must not be divided (old code gave %d)",
			got, want, 0)
	}
}

// A genuine millisecond row must STILL be repaired, so the fix narrows the
// division rather than removing it.
func TestAggregateFileMetadata_StillNormalizesMillisecondRows(t *testing.T) {
	svc := &AudiobookService{}

	// 4.8 MB with a 600,000 "second" duration implies 64 bits/sec — far below
	// the 4 kbps floor — while /1000 lands back at a plausible 64 kbps. That is
	// exactly the millisecond signature DurationLooksLikeMillis detects.
	files := []database.BookFileCore{{Duration: database.Secs(600_000), FileSize: 4_800_000}}

	books := []database.Book{{ID: "b1"}}
	svc.aggregateFileMetadataWithFiles(books, map[string][]database.BookFileCore{"b1": files})

	if books[0].Duration == nil {
		t.Fatal("duration was not aggregated at all")
	}
	if got := *books[0].Duration; got != 600 {
		t.Fatalf("aggregated duration = %d, want 600 — a real millisecond row must still be normalized", got)
	}
}

// Mixed units inside one book: each row is judged on its own evidence.
func TestAggregateFileMetadata_MixedUnitsInOneBook(t *testing.T) {
	svc := &AudiobookService{}

	files := []database.BookFileCore{
		{Duration: database.Secs(600), FileSize: 4_800_000},     // seconds — keep
		{Duration: database.Secs(600_000), FileSize: 4_800_000}, // milliseconds — normalize to 600
	}

	books := []database.Book{{ID: "b1"}}
	svc.aggregateFileMetadataWithFiles(books, map[string][]database.BookFileCore{"b1": files})

	if books[0].Duration == nil {
		t.Fatal("duration was not aggregated at all")
	}
	if got := *books[0].Duration; got != 1200 {
		t.Fatalf("aggregated duration = %d, want 1200 — each row must be judged on its own implied bitrate", got)
	}
}

// A book that holds its recording twice is listed at its real length, as on the
// book page. The stored Audible runtime shows that each file is the whole book;
// a book in two equal halves must keep both.
func TestAggregateFileMetadata_CountsADoubledBookOnce(t *testing.T) {
	const hour, size = 3600, 28_800_000
	pair := func(id string, sec int) []database.BookFileCore {
		return []database.BookFileCore{
			{ID: id + "1", BookID: id, FilePath: "/lib/" + id + "/Book - 01.m4b", Duration: database.Secs(sec), FileSize: int64(sec/hour) * size, TrackNumber: 1},
			{ID: id + "2", BookID: id, FilePath: "/lib/" + id + "/Book - 02.m4b", Duration: database.Secs(sec), FileSize: int64(sec/hour)*size + 10, TrackNumber: 2},
		}
	}
	books := []database.Book{
		{ID: "twice", FilePath: "/lib/twice", AudibleRuntimeMin: new(600)},
		{ID: "halves", FilePath: "/lib/halves", AudibleRuntimeMin: new(600)},
	}
	files := map[string][]database.BookFileCore{"twice": pair("twice", 10*hour), "halves": pair("halves", 5*hour)}

	(&AudiobookService{}).aggregateFileMetadataWithFiles(books, files)

	for _, b := range books {
		if b.Duration == nil || *b.Duration != 10*hour {
			t.Errorf("%s: listed duration = %v, want %d", b.ID, b.Duration, 10*hour)
		}
	}
	if got := *books[0].FileSize; got != 10*size {
		t.Errorf("twice: listed size = %d, want one copy (%d)", got, 10*size)
	}

	in := runtimeInput{books: map[string]runtimeBook{}}
	for _, b := range books {
		in.books[b.ID] = runtimeBook{path: b.FilePath, audibleMin: b.AudibleRuntimeMin}
		in.rows = append(in.rows, toRows(files[b.ID])...)
	}
	for id, e := range buildRuntimeEntries(in) {
		if e.seconds != 10*hour {
			t.Errorf("%s: duration filter uses %d s, want %d", id, e.seconds, 10*hour)
		}
	}
}
