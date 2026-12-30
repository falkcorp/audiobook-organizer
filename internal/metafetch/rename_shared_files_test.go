// file: internal/metafetch/rename_shared_files_test.go
// guid: 8643dfee-d244-4b39-9711-99c1d3e9cbdf

package metafetch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
)

// sharedFixture is a real store under a library whose naming pattern moves
// everything out of incoming/.
type sharedFixture struct {
	t     *testing.T
	root  string
	store *database.PebbleStore
	svc   *Service
}

func newSharedFixture(t *testing.T) *sharedFixture {
	t.Helper()
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })
	root := t.TempDir()
	config.SetForTest(func(c *config.Config) {
		libroot.SetForTest(t, root)
		c.AutoRenameOnApply = true
		c.AutoWriteTagsOnApply = false
		c.FolderNamingPattern = "{title}"
		c.FileNamingPattern = "{title} - {track:02d}"
	})
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	store.WaitForWarmup()
	t.Cleanup(func() { _ = store.Close() })
	return &sharedFixture{t: t, root: root, store: store, svc: NewService(store)}
}

func (f *sharedFixture) file(rel, content string) string {
	p := filepath.Join(f.root, rel)
	writeFile(f.t, p, content)
	return p
}

func (f *sharedFixture) book(title, path string, files ...string) *database.Book {
	f.t.Helper()
	b, err := f.store.CreateBook(&database.Book{Title: title, FilePath: path, Format: "mp3"})
	require.NoError(f.t, err)
	for i, p := range files {
		f.row(b.ID, p, i+1)
	}
	return b
}

func (f *sharedFixture) row(bookID, path string, track int) {
	f.t.Helper()
	fi, err := os.Stat(path)
	require.NoError(f.t, err)
	require.NoError(f.t, f.store.CreateBookFile(&database.BookFile{
		BookID: bookID, FilePath: path, Format: "mp3", TrackNumber: track, FileSize: fi.Size()}))
}

func (f *sharedFixture) paths(bookID string) (book string, rows []string) {
	f.t.Helper()
	b, err := f.store.GetBookByID(bookID)
	require.NoError(f.t, err)
	files, err := f.store.GetBookFiles(bookID)
	require.NoError(f.t, err)
	database.SortBookFilesForPlay(files)
	for _, r := range files {
		rows = append(rows, r.FilePath)
	}
	return b.FilePath, rows
}

func (f *sharedFixture) requireAt(bookID, book string, rows ...string) {
	f.t.Helper()
	gotBook, gotRows := f.paths(bookID)
	require.Equal(f.t, book, gotBook, "book path")
	require.Equal(f.t, rows, gotRows, "file records")
}

// bothRenames runs a case through each rename pipeline.
func bothRenames(t *testing.T, run func(t *testing.T, f *sharedFixture, rename func(id string) error)) {
	t.Run("rename only", func(t *testing.T) {
		f := newSharedFixture(t)
		run(t, f, func(id string) error {
			return f.svc.RunApplyPipelineRenameOnly(context.Background(), id, nil, Interactive)
		})
	})
	t.Run("apply", func(t *testing.T) {
		f := newSharedFixture(t)
		run(t, f, func(id string) error {
			b, err := f.store.GetBookByID(id)
			require.NoError(t, err)
			_, err = f.svc.runApplyPipeline(context.Background(), id, b, id, Interactive, false, true, nil)
			return err
		})
	})
}

// #6119 as found on a library copy: the renamed book's path names another file,
// its record names the linked entry's file, and the target is taken by
// different audio.
func TestRename_LinkedEntryFollowsTheFile(t *testing.T) {
	bothRenames(t, func(t *testing.T, f *sharedFixture, rename func(string) error) {
		shared := f.file("incoming/story.mp3", "recorded")
		second := f.file("Story/Story.mp3", "different audio")
		renamed := f.book("Story", second, shared)
		linked := f.book("Story (import)", shared, shared)
		require.NoError(t, rename(renamed.ID))

		path, rows := f.paths(renamed.ID)
		require.Len(t, rows, 1)
		landed := rows[0]
		require.NotContains(t, []string{shared, second}, landed)
		require.Equal(t, landed, path)
		f.requireAt(linked.ID, landed, landed)
		got, err := os.ReadFile(landed)
		require.NoError(t, err)
		require.Equal(t, "recorded", string(got))
		kept, err := os.ReadFile(second)
		require.NoError(t, err)
		require.Equal(t, "different audio", string(kept))

		at, err := f.store.BookFilesAtPath(landed)
		require.NoError(t, err)
		require.Len(t, at, 2, "both records are found at the new path")
		left, err := f.store.BookFilesAtPath(shared)
		require.NoError(t, err)
		require.Empty(t, left)
		history, err := f.store.GetBookPathHistory(linked.ID)
		require.NoError(t, err)
		require.Equal(t, "rename", history[0].ChangeType)
		require.Equal(t, shared, history[0].OldPath)
		require.Equal(t, landed, history[0].NewPath)
	})
}

func TestRename_EveryKindOfSharerFollows(t *testing.T) {
	bothRenames(t, func(t *testing.T, f *sharedFixture, rename func(string) error) {
		shared := f.file("incoming/story.mp3", "audio")
		renamed := f.book("Story", shared, shared)
		f.row(renamed.ID, shared, 1) // a second record of the same file
		rowless := f.book("No records", shared)
		trashed := f.book("In the trash", shared, shared)
		trashedRowless := f.book("In the trash, no records", shared)
		yes, now := true, time.Now()
		for _, id := range []string{trashed.ID, trashedRowless.ID} {
			_, err := f.store.ModifyBook(id, func(b *database.Book) error {
				b.MarkedForDeletion, b.MarkedForDeletionAt = &yes, &now
				return nil
			})
			require.NoError(t, err)
		}
		require.NoError(t, rename(renamed.ID))

		landed := filepath.Join(f.root, "Story", "Story.mp3")
		require.FileExists(t, landed)
		f.requireAt(renamed.ID, landed, landed, landed)
		f.requireAt(rowless.ID, landed)
		f.requireAt(trashed.ID, landed, landed)
		f.requireAt(trashedRowless.ID, landed)
	})
}

func TestRename_EntriesSharingAFolderKeepSharingIt(t *testing.T) {
	bothRenames(t, func(t *testing.T, f *sharedFixture, rename func(string) error) {
		one, two := f.file("incoming/s/01.mp3", "one"), f.file("incoming/s/02.mp3", "two, longer")
		dir := filepath.Dir(one)
		renamed := f.book("Story", dir, one, two)
		linked := f.book("Story (import)", dir, one, two)
		rowless := f.book("No records", dir)
		require.NoError(t, rename(renamed.ID))

		want := filepath.Join(f.root, "Story")
		n1, n2 := filepath.Join(want, "Story - 01.mp3"), filepath.Join(want, "Story - 02.mp3")
		f.requireAt(linked.ID, want, n1, n2)
		f.requireAt(rowless.ID, want)
		f.requireAt(renamed.ID, want, n1, n2)
	})
}

// A book whose folder still holds a file of its own keeps that folder; only the
// record of the moved file follows.
func TestRename_SharerWithFilesLeftKeepsItsFolder(t *testing.T) {
	bothRenames(t, func(t *testing.T, f *sharedFixture, rename func(string) error) {
		shared, own := f.file("incoming/s/01.mp3", "one"), f.file("incoming/s/02.mp3", "two, longer")
		renamed := f.book("Story", shared, shared)
		other := f.book("Collection", filepath.Dir(own), shared, own)
		require.NoError(t, rename(renamed.ID))
		landed, _ := f.paths(renamed.ID)
		require.NotEqual(t, shared, landed)
		f.requireAt(other.ID, filepath.Dir(own), landed, own)
	})
}

// The target already holds the same audio, recorded by nobody: the source goes
// to quarantine and everyone who named it is pointed at the kept file.
func TestRename_SharersFollowTheKeptFileOfACollision(t *testing.T) {
	bothRenames(t, func(t *testing.T, f *sharedFixture, rename func(string) error) {
		kept := f.file("Story/Story.mp3", "same audio")
		shared := f.file("incoming/story.mp3", "same audio")
		renamed := f.book("Story", shared, shared)
		linked := f.book("Story (import)", shared, shared)
		require.NoError(t, rename(renamed.ID))
		require.NoFileExists(t, shared)
		f.requireAt(renamed.ID, kept, kept)
		f.requireAt(linked.ID, kept, kept)
	})
}

// sharerStore fails chosen calls of the real store.
type sharerStore struct {
	*database.PebbleStore
	atPathErr error
	failRowOf string
}

var errSharerWrite = errors.New("injected record write failure")

func (s *sharerStore) BookFilesAtPath(p string) ([]database.BookFile, error) {
	if s.atPathErr != nil {
		return nil, s.atPathErr
	}
	return s.PebbleStore.BookFilesAtPath(p)
}

func (s *sharerStore) UpdateBookFile(id string, r *database.BookFile) error {
	if r.BookID == s.failRowOf {
		return errSharerWrite
	}
	return s.PebbleStore.UpdateBookFile(id, r)
}

func TestRename_RefusedWhileTheOwnersAreUnknown(t *testing.T) {
	bothRenames(t, func(t *testing.T, f *sharedFixture, rename func(string) error) {
		shared := f.file("incoming/story.mp3", "audio")
		renamed := f.book("Story", shared, shared)
		f.svc.db = &sharerStore{PebbleStore: f.store, atPathErr: database.ErrBookFilesAtPathUnavailable}
		require.ErrorIs(t, rename(renamed.ID), database.ErrOwnershipLookupIncomplete)
		require.FileExists(t, shared)
		f.requireAt(renamed.ID, shared, shared)
	})
}

func TestRename_SharerWriteFailureIsReportedAndRecorded(t *testing.T) {
	shortRetry(t, 2, time.Millisecond)
	bothRenames(t, func(t *testing.T, f *sharedFixture, rename func(string) error) {
		shared := f.file("incoming/story.mp3", "audio")
		renamed := f.book("Story", shared, shared)
		linked := f.book("Story (import)", shared, shared)
		rows, err := f.store.GetBookFiles(linked.ID)
		require.NoError(t, err)
		f.svc.db = &sharerStore{PebbleStore: f.store, failRowOf: linked.ID}
		require.ErrorIs(t, rename(renamed.ID), errSharerWrite)

		landed, own := f.paths(renamed.ID)
		require.Equal(t, []string{landed}, own)
		pref, err := f.store.GetUserPreferenceForUser("_system", organizer.RenamePathWriteFailureKey(linked.ID, rows[0].ID))
		require.NoError(t, err)
		require.NotNil(t, pref)
		var rec organizer.RenamePathWriteFailure
		require.NoError(t, json.Unmarshal([]byte(pref.Value), &rec))
		require.Equal(t, shared, rec.OldPath)
		require.Equal(t, landed, rec.NewPath)
		require.True(t, rec.SharesPath)
	})
}
