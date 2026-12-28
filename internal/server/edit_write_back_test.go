// file: internal/server/edit_write_back_test.go
// guid: 68c90bad-e164-4b7d-a793-792cb6fce393

package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbmocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	audiobookshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
	"github.com/falkcorp/mediacore/tasks"
)

type editServer struct {
	*Server
	store *database.PebbleStore
	ops   *dbmocks.MockStore // the registry's
	dir   string             // the folder of the book, inside the library
}

func newEditServer(t *testing.T) editServer {
	t.Helper()
	saved := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(saved) })
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	libroot.SetForTest(t, dir)
	store, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	pool := NewFileIOPool(1)
	t.Cleanup(pool.Stop)
	ops := newOpsFake(t)
	reg := opsregistry.New(ops, slog.New(slog.DiscardHandler), 1, nil)
	s := &Server{store: store, metadataFetchService: metafetch.NewService(store), fileIOPool: pool, opRegistry: reg}
	require.NoError(t, reg.RegisterOp(s.batchSaveDef()))
	require.NoError(t, s.RegisterApplyWhenScannedOp(reg))
	return editServer{Server: s, store: store, ops: ops, dir: dir}
}

func (e editServer) book(t *testing.T, path string, files ...string) *database.Book {
	t.Helper()
	b, err := e.store.CreateBook(&database.Book{Title: "Edited", FilePath: path})
	require.NoError(t, err)
	for i, f := range files {
		require.NoError(t, e.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: f, TrackNumber: i + 1}))
	}
	return b
}

// queued returns the one op waiting in the registry, with its params.
func (e editServer) queued(t *testing.T, id string, params any) string {
	t.Helper()
	row, err := e.ops.GetOperationV2(id)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.NoError(t, json.Unmarshal([]byte(row.Params), params))
	return row.DefID
}

// Issue 5592 through the server's own write: every file of a multi-file book
// holds the edit by the time the request is answered.
func TestWriteEditToFiles_WritesEveryFileOfAMultiFileBook(t *testing.T) {
	ffmpeg := tooltest.Require(t, "ffmpeg")
	e := newEditServer(t)
	files := []string{filepath.Join(e.dir, "01.mp3"), filepath.Join(e.dir, "02.mp3")}
	for _, f := range files {
		out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono", "-t", "1",
			"-c:a", "libmp3lame", "-b:a", "64k", f).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	b := e.book(t, e.dir, files...)

	require.NoError(t, e.writeEditToFiles(t.Context(), b.ID))
	for _, f := range files {
		md, err := metadata.ExtractMetadata(f, nil)
		require.NoError(t, err)
		require.Equal(t, "Edited", md.Album, f)
	}
}

// A write that failed is reported to the request, not only logged.
func TestWriteEditToFiles_ReportsAFailure(t *testing.T) {
	e := newEditServer(t)
	b := e.book(t, e.dir, filepath.Join(e.dir, "gone-1.mp3"), filepath.Join(e.dir, "gone-2.mp3"))
	err := e.writeEditToFiles(t.Context(), b.ID)
	require.Error(t, err)
	require.NotErrorIs(t, err, audiobookshandler.ErrWriteBackPending)
}

// A write longer than the request waits goes on, and the request says so.
func TestWriteEditToFiles_LongWriteIsPending(t *testing.T) {
	prev := editWriteBackWait
	editWriteBackWait = 20 * time.Millisecond
	t.Cleanup(func() { editWriteBackWait = prev })
	e := newEditServer(t)
	b := e.book(t, e.dir, filepath.Join(e.dir, "gone.mp3"))
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	require.True(t, e.fileIOPool.Submit("another-book", metafetch.Unattended, func() { <-release }))

	require.ErrorIs(t, e.writeEditToFiles(t.Context(), b.ID), audiobookshandler.ErrWriteBackPending)
}

// A book the library scan is reading gets its write queued behind the scan,
// without a rename: an edit never moves files.
func TestWriteEditToFiles_QueuesBehindTheScan(t *testing.T) {
	prev := editBookLockWait
	editBookLockWait = 20 * time.Millisecond
	t.Cleanup(func() { editBookLockWait = prev })
	e := newEditServer(t)
	b := e.book(t, e.dir, filepath.Join(e.dir, "gone.mp3"))
	hold, err := scanlock.Books.LockSet(context.Background(), []string{b.ID})
	require.NoError(t, err)
	defer hold.Release()

	require.ErrorIs(t, e.writeEditToFiles(t.Context(), b.ID), audiobookshandler.ErrWriteBackPending)
	rows, err := e.ops.ListQueuedOperationsV2()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	var p applyWhenScannedParams
	require.Equal(t, applyWhenScannedOpID, e.queued(t, rows[0].ID, &p))
	require.Equal(t, metadatahandler.QueuedWriteBack, p.Kind)
	require.Equal(t, b.ID, p.BookID)
	require.NotNil(t, p.Rename)
	require.False(t, *p.Rename)
}

// A bulk edit's books go to one save-to-files job, each once and without an
// organize. A book under an import folder, one with no path and one that is
// gone are left out; with none left there is no job.
func TestQueueBatchEditWriteBack(t *testing.T) {
	e := newEditServer(t)
	imports, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	roots.AddImportRootForTest(t, imports, "Import")
	forgetImportPaths := func() { // the list isProtectedPath keeps for a few seconds
		importPathCacheMu.Lock()
		defer importPathCacheMu.Unlock()
		importPathCache, importPathCacheAt = nil, time.Time{}
	}
	forgetImportPaths()
	t.Cleanup(forgetImportPaths)
	inLibrary := e.book(t, filepath.Join(e.dir, "a.mp3"))
	protected := e.book(t, filepath.Join(imports, "b.mp3"))

	client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "run-1"}}
	e.taskClient = client.Provider()
	id, err := e.queueBatchEditWriteBack(t.Context(), []string{inLibrary.ID, protected.ID, "gone", inLibrary.ID})
	require.NoError(t, err)
	require.Equal(t, "run-1", id)
	want := []string{`books.metadata.batch-save live {"book_ids":["` + inLibrary.ID + `"],"organize":false,"force":false}`}
	require.Equal(t, want, client.Lines())

	id, err = e.queueBatchEditWriteBack(t.Context(), []string{protected.ID})
	require.NoError(t, err)
	require.Empty(t, id)
	require.Equal(t, want, client.Lines(), "nothing more was started")
}
