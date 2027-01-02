// file: internal/metafetch/writeback_edited_book_test.go
// guid: 325aada5-2c81-4d47-bc3b-365031452b67

package metafetch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
)

// tagWrites records the tag map each file was written with, by file name.
type tagWrites struct {
	mu     sync.Mutex
	byFile map[string]map[string]any
	fail   map[string]error
}

func (w *tagWrites) write(path string, tags map[string]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.fail[filepath.Base(path)]; err != nil {
		return err
	}
	w.byFile[filepath.Base(path)] = tags
	return nil
}

func (w *tagWrites) files() []string {
	var out []string
	for f := range w.byFile {
		out = append(out, f)
	}
	slices.Sort(out)
	return out
}

type editedBookFixture struct {
	store *database.PebbleStore
	svc   *Service
	dir   string
	w     *tagWrites
}

// newEditedBookFixture is a real store, a folder in the library holding names,
// and a service whose per-file tag write is recorded.
func newEditedBookFixture(t *testing.T, names ...string) *editedBookFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dir := filepath.Join(root, "Author", "Book")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for _, n := range names {
		require.NoError(t, os.WriteFile(filepath.Join(dir, n), []byte(n), 0o600))
	}
	saved := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(saved) })
	libroot.SetForTest(t, root)
	metadata.SetMetadataExtractor(unreadableTags{})
	t.Cleanup(func() { metadata.SetMetadataExtractor(nil) })

	store, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	// Until the in-memory index is loaded the store refuses to say who owns a
	// file, and a folder write is refused with it (tested below).
	store.WaitForWarmup()
	f := &editedBookFixture{store: store, svc: NewService(store), dir: dir,
		w: &tagWrites{byFile: map[string]map[string]any{}, fail: map[string]error{}}}
	f.svc.fileTagWrite = f.w.write
	return f
}

// book creates a book whose path is the folder, with a record per name.
func (f *editedBookFixture) book(t *testing.T, title string, names ...string) *database.Book {
	t.Helper()
	b, err := f.store.CreateBook(&database.Book{Title: title, FilePath: f.dir, Publisher: new("Some Publisher"), Language: new("en")})
	require.NoError(t, err)
	for i, n := range names {
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: filepath.Join(f.dir, n), TrackNumber: i + 1}))
	}
	return b
}

// Issue 5592: an edit of a multi-file book, whose path is a folder, reaches
// each of the book's own files, and no file another book owns.
func TestWriteBackEditedBook_WritesEachOwnFileOfAMultiFileBook(t *testing.T) {
	f := newEditedBookFixture(t, "01.mp3", "02.mp3", "other.mp3")
	b := f.book(t, "Edited Title", "01.mp3", "02.mp3")
	f.book(t, "Another Book", "other.mp3")

	n, err := f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, []string{"01.mp3", "02.mp3"}, f.w.files())
	for name, tags := range f.w.byFile {
		require.Equal(t, "Edited Title", tags["album"], name)
		require.Contains(t, tags["title"], "Edited Title", name)
		require.Equal(t, "Some Publisher", tags["publisher"], name)
		require.Equal(t, "English", tags["language"], name)
	}
	row, err := f.store.GetBookByID(b.ID)
	require.NoError(t, err)
	require.NotNil(t, row.LastWrittenAt, "a complete write is acknowledged")
}

// Two books of one file each in one folder: each write-back leaves the other's
// file alone. Before, each rewrote both, for ever.
func TestWriteBack_OneRecordFolderBookWritesOnlyItsFile(t *testing.T) {
	f := newEditedBookFixture(t, "a.mp3", "b.mp3", "unrecorded.mp3")
	a := f.book(t, "Book A", "a.mp3")
	f.book(t, "Book B", "b.mp3")

	n, err := f.svc.WriteBackMetadataForBook(a.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, []string{"a.mp3"}, f.w.files())
}

// A folder book with no records at all writes the folder's files, less those
// recorded on another book.
func TestWriteBack_RecordlessFolderBookSkipsOtherBooksFiles(t *testing.T) {
	f := newEditedBookFixture(t, "a.mp3", "b.mp3", "c.mp3")
	b := f.book(t, "No Records")
	f.book(t, "Book C", "c.mp3")

	n, err := f.svc.WriteBackMetadataForBook(b.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, []string{"a.mp3", "b.mp3"}, f.w.files())
}

// ownersUnknownStore is a store that cannot say yet which books own a path, as
// in the first moments after a restart.
type ownersUnknownStore struct{ Store }

func (ownersUnknownStore) BookFilesAtPath(string) ([]database.BookFile, error) {
	return nil, database.ErrBookFilesAtPathUnavailable
}

// Not knowing who owns the folder's files is not "nobody does": the write is
// refused, no file is touched, and the book stays pending for a later run.
func TestWriteBack_RecordlessFolderBookIsRefusedWhileOwnersAreUnknown(t *testing.T) {
	f := newEditedBookFixture(t, "a.mp3", "c.mp3")
	b := f.book(t, "No Records")
	f.book(t, "Book C", "c.mp3")
	f.svc.db = ownersUnknownStore{f.svc.db}

	_, err := f.svc.WriteBackMetadataForBook(b.ID, Interactive)
	require.ErrorIs(t, err, database.ErrBookFilesAtPathUnavailable)
	require.Empty(t, f.w.files())
	row, err := f.store.GetBookByID(b.ID)
	require.NoError(t, err)
	require.Nil(t, row.LastWrittenAt)
}

// A file only a retired version records is that version's file, not a free one.
func TestWriteBack_RecordlessFolderBookSkipsRetiredVersionsFiles(t *testing.T) {
	f := newEditedBookFixture(t, "a.mp3", "old.mp3")
	b := f.book(t, "No Records")
	holder, shell := f.book(t, "Holder"), f.book(t, "Shell", "old.mp3")
	rows, err := f.store.GetBookFiles(shell.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	now := time.Now()
	_, err = f.store.CreateBookVersion(&database.BookVersion{ID: "v1", BookID: holder.ID,
		Status: database.BookVersionStatusRetired, RetiredFromBookID: shell.ID, RetiredAt: &now})
	require.NoError(t, err)
	require.NoError(t, f.store.RetireBookFiles([]database.BookFileMove{{FileIDs: []string{rows[0].ID}, SourceBookID: shell.ID}}, holder.ID, "v1"))
	live, err := f.store.GetBookFileByPath(filepath.Join(f.dir, "old.mp3"))
	require.NoError(t, err)
	require.Nil(t, live, "fixture: the live-only lookup calls the file free")

	n, err := f.svc.WriteBackMetadataForBook(b.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, []string{"a.mp3"}, f.w.files())
}

// When every record is missing, which files in the folder are the book's is
// not known: nothing is written and the caller is told.
func TestWriteBack_FolderBookWithOnlyMissingRecordsIsAnError(t *testing.T) {
	f := newEditedBookFixture(t, "a.mp3")
	b, err := f.store.CreateBook(&database.Book{Title: "Gone", FilePath: f.dir})
	require.NoError(t, err)
	require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: filepath.Join(f.dir, "old.mp3"), Missing: true}))

	_, err = f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
	require.ErrorContains(t, err, "missing")
	require.Empty(t, f.w.files())
}

// Writing one selected file of a book keeps its place among all the files.
func TestWriteBack_SelectedFileKeepsItsTrackNumber(t *testing.T) {
	f := newEditedBookFixture(t, "01.mp3", "02.mp3", "03.mp3")
	b := f.book(t, "Three Parts", "01.mp3", "02.mp3", "03.mp3")
	rows, err := f.store.GetBookFiles(b.ID)
	require.NoError(t, err)
	i := slices.IndexFunc(rows, func(r database.BookFile) bool { return strings.HasSuffix(r.FilePath, "02.mp3") })

	n, err := f.svc.WriteBackMetadataForBook(b.ID, Interactive, []string{rows[i].ID})
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, []string{"02.mp3"}, f.w.files())
	require.Equal(t, "2/3", f.w.byFile["02.mp3"]["track"])

	_, err = f.svc.WriteBackMetadataForBook(b.ID, Interactive, []string{"no-such-file"})
	require.Error(t, err, "a selection matching no file must not fall back to the folder")
}

// Some files written and one failed: the edit's caller hears of it, and the
// book stays marked for the nightly write-back.
func TestWriteBackEditedBook_PartialFailureIsReported(t *testing.T) {
	f := newEditedBookFixture(t, "01.mp3", "02.mp3")
	b := f.book(t, "Half", "01.mp3", "02.mp3")
	cause := errors.New("read-only file")
	f.w.fail["02.mp3"] = cause

	n, err := f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
	require.Equal(t, 1, n)
	require.ErrorIs(t, err, cause)
	require.ErrorContains(t, err, "1 of 2 file(s) failed")
	row, err := f.store.GetBookByID(b.ID)
	require.NoError(t, err)
	require.Nil(t, row.LastWrittenAt)
}

// A version-linked copy that is a folder cannot be opened by a tag writer. It
// is left alone and does not keep the book from being acknowledged; an edit
// writes no linked copy at all.
func TestWriteBack_LinkedCopies(t *testing.T) {
	f := newEditedBookFixture(t, "01.mp3")
	b := f.book(t, "Main", "01.mp3")
	copyDir := filepath.Join(filepath.Dir(f.dir), "Copy")
	require.NoError(t, os.MkdirAll(copyDir, 0o755))
	copyFile := filepath.Join(filepath.Dir(f.dir), "copy.mp3")
	require.NoError(t, os.WriteFile(copyFile, []byte("c"), 0o600))
	for _, p := range []string{copyDir, copyFile} {
		_, err := f.store.CreateBook(&database.Book{Title: "Main", FilePath: p, VersionGroupID: new("vg-1"), IsPrimaryVersion: new(false)})
		require.NoError(t, err)
	}
	_, err := f.store.ModifyBook(b.ID, func(r *database.Book) error { r.VersionGroupID = new("vg-1"); return nil })
	require.NoError(t, err)

	_, err = f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, []string{"01.mp3"}, f.w.files(), "an edit writes the book's own files only")

	_, err = f.svc.WriteBackMetadataForBook(b.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, []string{"01.mp3", "copy.mp3"}, f.w.files())
	row, err := f.store.GetBookByID(b.ID)
	require.NoError(t, err)
	require.NotNil(t, row.LastWrittenAt)
}

// End to end with real audio files: both files of the book hold the edit, and
// each file's record gets the hash of its new bytes, so the next scan does not
// take the files for replaced ones.
func TestWriteBackEditedBook_RealFilesHoldTheEditAndTheirNewHash(t *testing.T) {
	ffmpeg := tooltest.Require(t, "ffmpeg")
	f := newEditedBookFixture(t)
	metadata.SetMetadataExtractor(nil)
	f.svc.fileTagWrite = nil
	names := []string{"01.mp3", "02.mp3"}
	for _, n := range names {
		out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono", "-t", "1",
			"-c:a", "libmp3lame", "-b:a", "64k", filepath.Join(f.dir, n)).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	b := f.book(t, "A New Title", names...)
	metadata.SetBookFileHashStore(f.store)
	t.Cleanup(func() { metadata.SetBookFileHashStore(nil) })

	n, err := f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	for _, name := range names {
		path := filepath.Join(f.dir, name)
		md, err := metadata.ExtractMetadata(path, nil)
		require.NoError(t, err)
		require.Equal(t, "A New Title", md.Album, name)
		require.Equal(t, "Some Publisher", md.Publisher, name)
		hash, err := filehash.BookFileHash(path)
		require.NoError(t, err)
		row, err := f.store.GetBookFileByPath(path)
		require.NoError(t, err)
		require.Equal(t, hash, row.FileHash, name)
	}
}

// The files of a multi-file book hold no series tag, and the reader guesses the
// right one from their old album. Both files get the real tags, and a second
// write finds nothing to do.
func TestWriteBack_MultiFileBookGetsItsGuessedSeries(t *testing.T) {
	ffmpeg := tooltest.Require(t, "ffmpeg")
	f := newEditedBookFixture(t)
	metadata.SetMetadataExtractor(nil)
	f.svc.fileTagWrite = nil
	names := []string{"01.mp3", "02.mp3"}
	for _, n := range names {
		out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono", "-t", "1",
			"-metadata", "album=Dawn of Fire, Book 3", "-metadata", "title=The Landing", "-c:a", "libmp3lame", "-b:a", "64k",
			filepath.Join(f.dir, n)).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	b := f.book(t, "The Wolftime", names...)
	series, err := f.store.CreateSeries("Dawn of Fire", nil)
	require.NoError(t, err)
	_, err = f.store.ModifyBook(b.ID, func(r *database.Book) error {
		r.SeriesID, r.SeriesSequence = &series.ID, new(3)
		return nil
	})
	require.NoError(t, err)

	n, err := f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	for _, name := range names {
		raw, err := metadata.ReadRawTags(filepath.Join(f.dir, name))
		require.NoError(t, err)
		require.Equal(t, []string{"The Wolftime"}, raw["ALBUM"], name)
		require.Equal(t, []string{"Dawn of Fire"}, raw["SERIES"], name)
		require.Equal(t, []string{"3"}, raw["SERIES_INDEX"], name)
	}
	n, err = f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
	require.NoError(t, err)
	require.Zero(t, n, "the second write rewrote files that already match")
}

// Files without a title tag still read as having one, taken from the file name.
// Each gets a real title: the one its record holds, or a numbered one when the
// records say nothing about the single file. A title in a file stays.
func TestWriteBack_MultiFileBookWithoutTitleTagsGetsTitles(t *testing.T) {
	ffmpeg := tooltest.Require(t, "ffmpeg")
	for _, tc := range []struct {
		name    string
		records [2]string
		inFile  string
		want    [2]string
	}{
		{"records say nothing", [2]string{"read by narrator", "read by narrator"}, "", [2]string{"1 - The Force", "2 - The Force"}},
		{"records are empty", [2]string{"", ""}, "", [2]string{"1 - The Force", "2 - The Force"}},
		{"records hold chapter names", [2]string{"Prologue", "The Escape"}, "", [2]string{"Prologue", "The Escape"}},
		{"title in the file stays", [2]string{"", ""}, "The Landing", [2]string{"The Landing", "The Landing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEditedBookFixture(t)
			metadata.SetMetadataExtractor(nil)
			f.svc.fileTagWrite = nil
			names := []string{"01 - read by narrator.mp3", "02 - read by narrator.mp3"}
			for i, n := range names { // different sounds: two parts, not copies
				args := []string{"-hide_banner", "-loglevel", "error", "-y",
					"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d", 300*(i+1)), "-t", "1"}
				if tc.inFile != "" {
					args = append(args, "-metadata", "title="+tc.inFile)
				}
				args = append(args, "-c:a", "libmp3lame", "-b:a", "64k", filepath.Join(f.dir, n))
				out, err := exec.Command(ffmpeg, args...).CombinedOutput()
				require.NoError(t, err, string(out))
			}
			b := f.book(t, "The Force", names...)
			rows, err := f.store.GetBookFiles(b.ID)
			require.NoError(t, err)
			for i := range rows {
				rows[i].Title = tc.records[slices.Index(names, filepath.Base(rows[i].FilePath))]
				require.NoError(t, f.store.UpdateBookFile(rows[i].ID, &rows[i]))
			}

			_, err = f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
			require.NoError(t, err)
			for i, name := range names {
				raw, err := metadata.ReadRawTags(filepath.Join(f.dir, name))
				require.NoError(t, err)
				require.Equal(t, []string{tc.want[i]}, raw["TITLE"], name)
			}
			n, err := f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
			require.NoError(t, err)
			require.Zero(t, n, "the second write rewrote files that already match")
		})
	}
}

// Undoing one field leaves the files holding the undone value, so it marks the
// book for the write-back like any other edit.
func TestUndoFieldChange_MarksTheBookForWriteBack(t *testing.T) {
	store, svc, book := queuedApplyFixture(t)
	before := *book
	updated, err := store.ModifyBook(book.ID, func(b *database.Book) error { b.Publisher = new("Wrong House"); return nil })
	require.NoError(t, err)
	_, err = database.RecordBookEditHistory(store, &before, updated, database.ChangeTypeManual, "manual", *updated.UpdatedAt, nil, nil)
	require.NoError(t, err)
	require.Nil(t, updated.MetadataUpdatedAt, "fixture: not marked yet")

	_, err = svc.UndoFieldChange(book.ID, "publisher", nil)
	require.NoError(t, err)
	after, err := store.GetBookByID(book.ID)
	require.NoError(t, err)
	require.NotNil(t, after.MetadataUpdatedAt)
}

// A book title that already starts with a track number is not numbered twice,
// and a file that got the doubled number is put right by the next write-back.
// A real chapter title stays.
func TestGeneratedChapterTitle_BookTitleWithATrackNumber(t *testing.T) {
	for _, tc := range []struct {
		book, current string
		track, total  int
		want          string
	}{
		{"1 - Agent G: Saboteur", "1 - Agent G: Saboteur", 1, 2, "1 - Agent G: Saboteur"},
		{"1 - Agent G: Saboteur", "2 - Agent G: Saboteur", 2, 2, "2 - Agent G: Saboteur"},
		{"1 - Agent G: Saboteur", "1 - 1 - Agent G: Saboteur", 1, 2, "1 - Agent G: Saboteur"},
		{"1 - Agent G: Saboteur", "", 3, 12, "03 - Agent G: Saboteur"},
		{"1 - Agent G: Saboteur", "Chapter 1", 1, 2, ""},
		{"1984 - A Novel", "", 1, 2, "1 - 1984 - A Novel"},
		{"1 - 2", "", 1, 2, "1 - 2"},
		{"14", "14", 2, 3, "2 - 14"},
	} {
		got := chapterTitleFor(tc.current, generatedChapterTitle(tc.track, tc.total, tc.book), tc.book)
		require.Equal(t, tc.want, got, "book %q, file title %q", tc.book, tc.current)
	}
}

// A book that lists two copies of each part plays each part once, and still does
// after a tag write: copies get the same tags, so they stay byte-identical.
func TestWriteBack_CopiesStayCopies(t *testing.T) {
	ffmpeg := tooltest.Require(t, "ffmpeg")
	for _, tt := range []struct {
		name   string
		ext    string
		codec  string
		parts  int
		tracks []string // per file name, in order
		title  string   // of the first file
		noHash string   // files of this set have no stored checksum
	}{
		{"two parts, each twice", ".mp3", "libmp3lame", 2, []string{"1/2", "2/2", "1/2", "2/2"}, "1 - The Long Halloween", ""},
		{"two m4b parts, each twice", ".m4b", "aac", 2, []string{"1/2", "2/2", "1/2", "2/2"}, "1 - The Long Halloween", ""},
		{"one file, twice", ".mp3", "libmp3lame", 1, []string{"1/1", "1/1"}, "The Long Halloween", ""},
		{"copies without a checksum", ".mp3", "libmp3lame", 2, []string{"1/2", "2/2", "1/2", "2/2"}, "1 - The Long Halloween", "b"},
		{"originals without a checksum", ".mp3", "libmp3lame", 2, []string{"1/2", "2/2", "1/2", "2/2"}, "1 - The Long Halloween", "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newEditedBookFixture(t)
			metadata.SetMetadataExtractor(nil)
			f.svc.fileTagWrite = nil
			var names []string
			for _, set := range []string{"a", "b"} { // "a 1", "a 2", "b 1", "b 2"
				for p := range tt.parts {
					n := fmt.Sprintf("%s %d%s", set, p+1, tt.ext)
					names = append(names, n)
					if set == "b" {
						raw, err := os.ReadFile(filepath.Join(f.dir, names[p]))
						require.NoError(t, err)
						require.NoError(t, os.WriteFile(filepath.Join(f.dir, n), raw, 0o600))
						continue
					}
					out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
						"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d", 300*(p+1)), "-t", "2",
						"-c:a", tt.codec, "-b:a", "64k", filepath.Join(f.dir, n)).CombinedOutput()
					require.NoError(t, err, string(out))
				}
			}
			b := f.book(t, "The Long Halloween", names...)
			metadata.SetBookFileHashStore(f.store)
			t.Cleanup(func() { metadata.SetBookFileHashStore(nil) })
			rows, err := f.store.GetBookFiles(b.ID)
			require.NoError(t, err)
			for _, r := range rows {
				if tt.noHash != "" && strings.HasPrefix(filepath.Base(r.FilePath), tt.noHash) {
					continue
				}
				hash, err := filehash.BookFileHash(r.FilePath)
				require.NoError(t, err)
				_, err = f.store.ModifyBookFile(b.ID, r.ID, func(x *database.BookFile) error { x.FileHash = hash; return nil })
				require.NoError(t, err)
			}
			played := func() []string {
				book, err := f.store.GetBookByID(b.ID)
				require.NoError(t, err)
				rows, err := f.store.GetBookFiles(b.ID)
				require.NoError(t, err)
				var out []string
				for _, r := range database.OwnFolderFiles(book, rows) {
					out = append(out, filepath.Base(r.FilePath))
				}
				return out
			}
			before := played()
			if tt.noHash == "" {
				require.Len(t, before, tt.parts)
			} else { // not known as copies until the write stores their checksums
				require.Len(t, before, 2*tt.parts)
				before = names[:tt.parts]
			}

			n, err := f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
			require.NoError(t, err)
			require.Equal(t, len(names), n)
			require.Equal(t, before, played())
			for i, name := range names {
				md, err := metadata.ExtractMetadata(filepath.Join(f.dir, name), nil)
				require.NoError(t, err)
				p := metadata.PlacementFromMetadata(md)
				require.Equal(t, tt.tracks[i], fmt.Sprintf("%d/%d", p.Track, p.TrackTotal), name)
				if i == 0 {
					require.Equal(t, tt.title, md.Title)
				}
			}
		})
	}
}

// Issue 6150: a write that outlasts its deadline but lands is a written book. A
// deadline that leaves a file unstarted is still an error, and the book stays
// pending.
func TestWriteBack_DeadlineDuringAWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   []string
		stopped bool
	}{{"the only file", []string{"01.mp3"}, false}, {"one of two", []string{"01.mp3", "02.mp3"}, true}} {
		t.Run(tc.name, func(t *testing.T) {
			names := tc.files
			f := newEditedBookFixture(t, names...)
			b := f.book(t, "Slow Write", names...)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.svc.fileTagWrite = func(path string, tags map[string]any) error {
				cancel()
				return f.w.write(path, tags)
			}

			_, err := f.svc.WriteBackMetadataForBookContext(ctx, b.ID, Interactive)
			row, rerr := f.store.GetBookByID(b.ID)
			require.NoError(t, rerr)
			if tc.stopped {
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, row.LastWrittenAt)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, row.LastWrittenAt)
		})
	}
}
