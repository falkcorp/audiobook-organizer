// file: internal/maintenance/jobs/purge_ua_whole_twin_test.go
// guid: 179fe812-2d80-4731-ae29-2bbd80040819

package jobs

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

type uaRow struct {
	file    string // relative to the root
	fill    byte
	missing bool
	sec     int
}

// uaRealStore seeds books (id -> rows) in a real store under a temp library
// root. A book's path is its first row's unless pathOf names another.
func uaRealStore(t *testing.T, books map[string][]uaRow, pathOf map[string]string) (*database.PebbleStore, string) {
	t.Helper()
	s := ddRealStore(t)
	root := t.TempDir()
	old := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(old) }) })
	const size = 1 << 20
	for id, rows := range books {
		p := filepath.Join(root, rows[0].file)
		if own, ok := pathOf[id]; ok {
			p = filepath.Join(root, own)
		}
		if _, err := s.CreateBook(&database.Book{ID: id, Title: id, FilePath: p}); err != nil {
			t.Fatal(err)
		}
		for i, r := range rows {
			fp := filepath.Join(root, r.file)
			if !r.missing {
				if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(fp, bytes.Repeat([]byte{r.fill}, size), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.CreateBookFile(&database.BookFile{BookID: id, FilePath: fp, FileSize: size, Missing: r.missing,
				Duration: database.Secs(r.sec), TrackNumber: i + 1}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s, root
}

func uaPurged(t *testing.T, s *database.PebbleStore, id string) bool {
	t.Helper()
	if err := (&purgeUADuplicatesJob{}).Run(context.Background(), s, &nopReporter{}, false); err != nil {
		t.Fatal(err)
	}
	return ddMustGet(t, s, id).IsSoftDeleted()
}

func TestPurgeUADuplicates_ControlOneTwinBook(t *testing.T) {
	s, _ := uaRealStore(t, map[string][]uaRow{
		"UA":   {{file: "Unknown Author/B/1.mp3", fill: 1}, {file: "Unknown Author/B/2.mp3", fill: 2}},
		"TWIN": {{file: "Real/B/1.mp3", fill: 1}, {file: "Real/B/2.mp3", fill: 2}},
	}, nil)
	if !uaPurged(t, s, "UA") {
		t.Fatal("a book whose every file is in one live book must still be purged")
	}
}

// Files matched in two different books do not make either of them the copy.
func TestPurgeUADuplicates_TwinsInDifferentBooksAreKept(t *testing.T) {
	s, _ := uaRealStore(t, map[string][]uaRow{
		"UA": {{file: "Unknown Author/B/1.mp3", fill: 1}, {file: "Unknown Author/B/2.mp3", fill: 2}},
		"T1": {{file: "Real/B1/1.mp3", fill: 1}},
		"T2": {{file: "Real/B2/2.mp3", fill: 2}},
	}, nil)
	if uaPurged(t, s, "UA") {
		t.Fatal("purged although no one book holds all its audio")
	}
}

// A row marked missing is audio nobody compared.
func TestPurgeUADuplicates_MissingRowKeepsTheBook(t *testing.T) {
	s, _ := uaRealStore(t, map[string][]uaRow{
		"UA":   {{file: "Unknown Author/B/1.mp3", fill: 1}, {file: "Unknown Author/B/2.mp3", fill: 2, missing: true}},
		"TWIN": {{file: "Real/B/1.mp3", fill: 1}},
	}, nil)
	if uaPurged(t, s, "UA") {
		t.Fatal("purged with one of its files never compared")
	}
}

// The compared row is not the book's audio when its own path is another file.
func TestPurgeUADuplicates_UnrecordedAudioKeepsTheBook(t *testing.T) {
	s, root := uaRealStore(t, map[string][]uaRow{
		"UA":   {{file: "Unknown Author/B/1.mp3", fill: 1}},
		"TWIN": {{file: "Real/B/1.mp3", fill: 1}},
	}, map[string]string{"UA": "Unknown Author/B/real.m4b"})
	if err := os.WriteFile(filepath.Join(root, "Unknown Author/B/real.m4b"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if uaPurged(t, s, "UA") {
		t.Fatal("purged a book whose real file no record names")
	}
}

// A novel that is one file of a many-file row may be the only good record of
// itself: the row can be an author's whole folder.
func TestPurgeUADuplicates_WholeBookInsideABiggerRowIsKept(t *testing.T) {
	s, _ := uaRealStore(t, map[string][]uaRow{
		"UA":   {{file: "Unknown Author/B/1.mp3", fill: 1}},
		"TWIN": {{file: "Real/Shelf/1.mp3", fill: 1}, {file: "Real/Shelf/2.mp3", fill: 2}},
	}, nil)
	// 1 MiB at 9 h would be read as milliseconds by the store, so the limit is
	// lowered to the file's own length instead.
	prev := config.Snapshot().RepairChapterMaxMin
	config.SetForTest(func(c *config.Config) { c.RepairChapterMaxMin = 1 })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.RepairChapterMaxMin = prev }) })
	if uaPurged(t, s, "UA") {
		t.Fatal("purged a whole book because a bigger row lists a copy of its file")
	}
}
