// file: internal/organizer/late_files_repair_test.go
// guid: 6d15fd9a-7308-4cde-aca1-d107a0cb6174

package organizer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
)

// partialCopy is a hidden original with two discs of two files whose library
// copy has only disc has. Everything is 200 hours old (lateStore for the copy),
// far outside the window of the pass after a scan. It returns the original's
// and the copy's id.
func partialCopy(t *testing.T, store *database.PebbleStore, root string, has int) (string, string) {
	t.Helper()
	config.SetForTest(func(c *config.Config) {
		c.FileNamingPattern, c.OrganizationStrategy, c.SupportedExtensions = "{title} - {track:02d}", "copy", []string{".mp3"}
	})
	group, hidden, listed, yes, no := "vg", "organized_source", "organized", true, false
	author, err := store.CreateAuthor("Some Author")
	require.NoError(t, err)
	downloads := filepath.Join(t.TempDir(), "Long Way")
	old := time.Now().Add(-200 * time.Hour)
	_, err = store.CreateBook(&database.Book{ID: "original", Title: "Long Way", AuthorID: &author.ID, FilePath: downloads,
		LibraryState: &hidden, VersionGroupID: &group, IsPrimaryVersion: &no})
	require.NoError(t, err)
	dir := filepath.Join(root, "Some Author", "Long Way")
	_, err = store.CreateBook(&database.Book{ID: "copy", Title: "Long Way", AuthorID: &author.ID, FilePath: dir,
		LibraryState: &listed, VersionGroupID: &group, IsPrimaryVersion: &yes})
	require.NoError(t, err)
	require.NoError(t, store.RecordPathChange(&database.BookPathChange{BookID: "copy", OldPath: downloads, NewPath: dir, ChangeType: "organize"}))
	add := func(id, book, path string, disc, track int, content []byte, at time.Time) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, content, 0o644))
		hash := fmt.Sprintf("hash-%d-%d", disc, track)
		f := &database.BookFile{ID: id, BookID: book, FilePath: path, OriginalFilename: filepath.Base(path), FileSize: int64(len(content)),
			DiscNumber: disc, TrackNumber: track, FileHash: hash, OriginalFileHash: hash, CreatedAt: at}
		require.NoError(t, f.SetMeasuredDuration(600))
		require.NoError(t, store.CreateBookFile(f))
	}
	n := 0
	for disc := 1; disc <= 2; disc++ {
		for track := 1; track <= 2; track++ {
			content := filled(4096, byte(16*disc+track))
			at := old.Add(time.Hour)
			if disc == has {
				at = old.Add(-time.Hour)
				n++
				add(fmt.Sprintf("c%d", n), "copy", filepath.Join(dir, fmt.Sprintf("Long Way - %02d.mp3", n)), disc, track, content, old)
			}
			add(fmt.Sprintf("o%d%d", disc, track), "original", filepath.Join(downloads, fmt.Sprintf("CD %d", disc), fmt.Sprintf("%02d.mp3", track)), disc, track, content, at)
		}
	}
	return "original", "copy"
}

// playedContent is the first byte of each of the book's files in play order.
func playedContent(t *testing.T, store *database.PebbleStore, id string) []byte {
	t.Helper()
	rows, err := store.GetBookFiles(id)
	require.NoError(t, err)
	database.SortBookFilesForPlay(rows)
	var out []byte
	for _, r := range rows {
		data, err := os.ReadFile(r.FilePath)
		require.NoError(t, err)
		out = append(out, data[0])
	}
	return out
}

// TestAddLateFiles_OldPartialCopy: the reviewed repair completes a copy the
// pass after a scan leaves alone because its missing files are old.
func TestAddLateFiles_OldPartialCopy(t *testing.T) {
	for has := 1; has <= 2; has++ {
		t.Run(fmt.Sprintf("has disc %d", has), func(t *testing.T) {
			_, store, root := setupInPlace(t)
			svc := NewService(&lateStore{PebbleStore: store})
			original, libraryCopy := partialCopy(t, store, root, has)
			n, err := svc.addLateFilesToCopy(original, root, false, &noopLogger{})
			require.NoError(t, err)
			require.Zero(t, n, "the pass after a scan must leave old files to the review")

			p, err := svc.PlanLateFiles(original)
			require.NoError(t, err)
			require.Equal(t, libraryCopy, p.CopyID)
			require.Len(t, p.Added, 2)
			require.Equal(t, 1200, p.Seconds)
			require.Equal(t, has == 2, p.InFront)
			require.Len(t, p.Renamed, map[bool]int{true: 2}[has == 2])

			n, err = svc.AddLateFiles(original, &noopLogger{})
			require.NoError(t, err)
			require.Equal(t, 2, n)
			require.Equal(t, []byte{0x11, 0x12, 0x21, 0x22}, playedContent(t, store, libraryCopy))
			entries, err := os.ReadDir(filepath.Join(root, "Some Author", "Long Way"))
			require.NoError(t, err)
			require.Len(t, entries, 4)
			p, err = svc.PlanLateFiles(original)
			require.NoError(t, err)
			require.Nil(t, p, "nothing is left to add")
		})
	}
}

// lateStore makes the books of a version group 200 hours old, because the store
// itself stamps a new book with now, and fails the write a test names.
type lateStore struct {
	*database.PebbleStore
	failCreate bool
	failUpdate int // the nth UpdateBookFile
	updates    int
}

func (s *lateStore) GetBooksByVersionGroup(id string) ([]database.Book, error) {
	books, err := s.PebbleStore.GetBooksByVersionGroup(id)
	old := time.Now().Add(-200 * time.Hour)
	for i := range books {
		books[i].CreatedAt = &old
	}
	return books, err
}

func (s *lateStore) BatchCreateBookFiles(files []*database.BookFile) error {
	if s.failCreate {
		return errors.New("injected create failure")
	}
	return s.PebbleStore.BatchCreateBookFiles(files)
}

func (s *lateStore) UpdateBookFile(id string, f *database.BookFile) error {
	if s.updates++; s.updates == s.failUpdate {
		return errors.New("injected update failure")
	}
	return s.PebbleStore.UpdateBookFile(id, f)
}

// TestAddLateFiles_FailurePutsTheCopyBack: the copy's own files have been
// renamed when a later step fails. Names, numbers and folder are as before.
func TestAddLateFiles_FailurePutsTheCopyBack(t *testing.T) {
	for name, fail := range map[string]*lateStore{
		"a row of the copy": {failUpdate: 2},
		"the new rows":      {failCreate: true},
	} {
		t.Run(name, func(t *testing.T) {
			_, store, root := setupInPlace(t)
			original, libraryCopy := partialCopy(t, store, root, 2)
			before, err := store.GetBookFiles(libraryCopy)
			require.NoError(t, err)
			fail.PebbleStore = store
			_, err = NewService(fail).AddLateFiles(original, &noopLogger{})
			require.ErrorContains(t, err, "injected")
			require.ErrorContains(t, err, "the move was undone")
			after, err := store.GetBookFiles(libraryCopy)
			require.NoError(t, err)
			require.Len(t, after, 2)
			for i := range before {
				require.Equal(t, before[i].FilePath, after[i].FilePath)
				require.Equal(t, before[i].TrackNumber, after[i].TrackNumber)
			}
			require.Equal(t, []byte{0x21, 0x22}, playedContent(t, store, libraryCopy))
			entries, err := os.ReadDir(filepath.Join(root, "Some Author", "Long Way"))
			require.NoError(t, err)
			require.Len(t, entries, 2)
		})
	}
}

// TestAddLateFiles_MeasuresUnknownLengths: many old rows have no length. The
// repair measures them, stores them with the rows it writes and refuses a file
// that gives none.
func TestAddLateFiles_MeasuresUnknownLengths(t *testing.T) {
	for _, readable := range []bool{true, false} {
		t.Run(fmt.Sprintf("readable %v", readable), func(t *testing.T) {
			t.Cleanup(bookfileaudio.SetProbeForTesting(func(string) (*mediainfo.MediaInfo, error) {
				if !readable {
					return nil, errors.New("no audio")
				}
				return &mediainfo.MediaInfo{Duration: 700}, nil
			}))
			_, store, root := setupInPlace(t)
			svc := NewService(&lateStore{PebbleStore: store})
			original, libraryCopy := partialCopy(t, store, root, 2)
			for _, id := range []string{"o11", "c1"} {
				book := map[string]string{"o11": original, "c1": libraryCopy}[id]
				_, err := store.ModifyBookFile(book, id, func(f *database.BookFile) error { f.Duration = nil; return nil })
				require.NoError(t, err)
			}
			p, err := svc.PlanLateFiles(original)
			if !readable {
				require.ErrorContains(t, err, "could not be measured")
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1300, p.Seconds)
			_, err = svc.AddLateFiles(original, &noopLogger{})
			require.NoError(t, err)
			rows, err := store.GetBookFiles(libraryCopy)
			require.NoError(t, err)
			database.SortBookFilesForPlay(rows)
			var lengths []int
			for _, r := range rows {
				sec, _ := r.DurationSec()
				lengths = append(lengths, sec)
			}
			require.Equal(t, []int{700, 600, 700, 600}, lengths)
		})
	}
}

// TestPlanLateFiles_TwoLibraryCopies: the primary copy is completed, unless
// another copy has the whole book already.
func TestPlanLateFiles_TwoLibraryCopies(t *testing.T) {
	for _, tc := range []struct {
		name          string
		files         int
		alsoPrimary   bool
		copyID, wants string
	}{
		{name: "both partial", files: 1, copyID: "copy"},
		{name: "the other is complete", files: 4},
		{name: "two primaries", files: 1, alsoPrimary: true, wants: "2 of them are the primary one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, store, root := setupInPlace(t)
			svc := NewService(&lateStore{PebbleStore: store})
			original, _ := partialCopy(t, store, root, 1)
			source, err := store.GetBookByID(original)
			require.NoError(t, err)
			group, listed, dir := "vg", "organized", filepath.Join(root, "Some Author", "Long Way 2")
			_, err = store.CreateBook(&database.Book{ID: "other", Title: "Long Way", FilePath: dir, LibraryState: &listed,
				VersionGroupID: &group, IsPrimaryVersion: &tc.alsoPrimary})
			require.NoError(t, err)
			require.NoError(t, store.RecordPathChange(&database.BookPathChange{BookID: "other", OldPath: source.FilePath, NewPath: dir, ChangeType: "organize"}))
			for i := range tc.files {
				require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: "other", FilePath: filepath.Join(dir, fmt.Sprintf("%d.mp3", i))}))
			}
			_, err = svc.addLateFilesToCopy(original, root, false, &noopLogger{})
			require.ErrorContains(t, err, "two library copies", "the pass after a scan never chooses")
			p, err := svc.PlanLateFiles(original)
			if tc.wants != "" {
				require.ErrorContains(t, err, tc.wants)
				return
			}
			require.NoError(t, err)
			if tc.copyID == "" {
				require.Nil(t, p)
				return
			}
			require.Equal(t, tc.copyID, p.CopyID)
		})
	}
}
