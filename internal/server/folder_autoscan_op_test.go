// file: internal/server/folder_autoscan_op_test.go
// guid: 3d8a6f41-7c52-4b0e-9a17-5e2c84b6d0f3

package server

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
)

// autoScanFake is a folderAutoScanWriter whose discovery returns a canned
// result, and which records what the core asked of it. A method it does not
// define (a book write, say) is not on folderAutoScanWriter at all.
type autoScanFake struct {
	mu        sync.Mutex
	result    scanner.FastScanResult
	err       error
	reqs      []*scanner.ScanRequest
	recorded  []autoScanRecord
	recordErr error
	flushed   []string
	emitted   []string
}

type autoScanRecord struct{ id, count int }

func (f *autoScanFake) PerformFastScan(_ context.Context, req *scanner.ScanRequest, _ logger.Logger) (scanner.FastScanResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	return f.result, f.err
}

func (f *autoScanFake) RecordImportScan(_ context.Context, n, bookCount int, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recorded = append(f.recorded, autoScanRecord{n, bookCount})
	return f.recordErr
}

func (f *autoScanFake) FlushActivityOp(opID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushed = append(f.flushed, opID)
}

func (f *autoScanFake) EmitActivityInfo(_, _, _, summary string, _ ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.emitted = append(f.emitted, summary)
}

func (f *autoScanFake) LogActivityBatch(string, string, string, activity.BatchItem) {}

func autoScanEnv(w folderAutoScanWriter) folderAutoScanEnv {
	return folderAutoScanEnv{
		t7Env:  t7Env{Live: true, OpID: "op-autoscan", Log: func(slog.Level, string, ...slog.Attr) {}},
		Writer: w,
	}
}

// The folder is handed to discovery as the one root to scan, with no force and
// no library root, and the import path's rootscan row gets the files found.
func TestFolderAutoScanCore_DiscoversTheFolder(t *testing.T) {
	folder := t.TempDir()
	f := &autoScanFake{result: scanner.FastScanResult{TotalOnDisk: 7, Leftover: 5, PendingFolders: 2}}

	out, err := folderAutoScanCore(t.Context(), folderAutoScanOpParams{FolderPath: folder}, autoScanEnv(f))
	require.NoError(t, err)

	require.Len(t, f.reqs, 1)
	require.Equal(t, folder, *f.reqs[0].FolderPath)
	require.Nil(t, f.reqs[0].ForceUpdate, "a new folder is discovered incrementally")
	require.Nil(t, f.reqs[0].IncludeRootDir)
	require.Equal(t, 2, out["pending_folders"])

	require.Empty(t, f.recorded, "no import path id: no rootscan row to update")
	require.Equal(t, []string{"op-autoscan"}, f.flushed)
	require.Equal(t, []string{"Auto-scan found 7 audio files; 5 new or changed queued for processing"}, f.emitted)
}

func TestFolderAutoScanCore_RecordsTheFilesFoundForTheImportPath(t *testing.T) {
	folder := t.TempDir()
	root := roots.AddImportRootForTest(t, folder, "incoming")
	f := &autoScanFake{result: scanner.FastScanResult{TotalOnDisk: 7, Leftover: 5, PendingFolders: 2}}

	_, err := folderAutoScanCore(t.Context(), folderAutoScanOpParams{FolderPath: folder, FolderID: root.ID}, autoScanEnv(f))
	require.NoError(t, err)
	require.Equal(t, []autoScanRecord{{root.ID, 7}}, f.recorded,
		"the rootscan row records what the walk found, since no book exists yet to count")
}

func TestFolderAutoScanCore_FolderIDZeroRecordsNothing(t *testing.T) {
	f := &autoScanFake{result: scanner.FastScanResult{TotalOnDisk: 1}}
	_, err := folderAutoScanCore(t.Context(), folderAutoScanOpParams{FolderPath: t.TempDir()}, autoScanEnv(f))
	require.NoError(t, err)
	require.Empty(t, f.recorded)
}

func TestFolderAutoScanCore_MissingFolderFailsBeforeDiscovery(t *testing.T) {
	f := &autoScanFake{}
	gone := filepath.Join(t.TempDir(), "gone")
	out, err := folderAutoScanCore(t.Context(), folderAutoScanOpParams{FolderPath: gone, FolderID: 1}, autoScanEnv(f))
	require.EqualError(t, err, "folder does not exist: "+gone)
	require.NotNil(t, out)
	require.Empty(t, f.reqs, "no discovery for a folder that is not there")
	require.Empty(t, f.recorded)
}

func TestFolderAutoScanCore_UnreadableFolderFailsAndRecordsNothing(t *testing.T) {
	folder := t.TempDir()
	f := &autoScanFake{result: scanner.FastScanResult{RootUnreadable: []string{folder}}}
	_, err := folderAutoScanCore(t.Context(), folderAutoScanOpParams{FolderPath: folder, FolderID: 1}, autoScanEnv(f))
	require.ErrorContains(t, err, "could not be read")
	require.Empty(t, f.recorded)
	require.Empty(t, f.emitted)
}

func TestFolderAutoScanCore_DiscoveryErrorIsWrapped(t *testing.T) {
	boom := errors.New("queue down")
	f := &autoScanFake{err: boom}
	_, err := folderAutoScanCore(t.Context(), folderAutoScanOpParams{FolderPath: t.TempDir(), FolderID: 1}, autoScanEnv(f))
	require.ErrorIs(t, err, boom)
	require.ErrorContains(t, err, "failed to scan folder")
	require.Empty(t, f.recorded)
}

// The native kind is a discovery kind: it declares the scan and discovery
// claims, queues scan-process, writes no book table and holds no whole-library
// book lock.
func TestFolderAutoScanNative_IsADiscoveryKind(t *testing.T) {
	c := tasks.CommonOf((&Server{}).folderAutoScanNative(t7Deps{}, nil))

	require.Equal(t, []tasks.Kind{scanProcessKind}, c.Enqueues)
	require.Empty(t, c.ConcurrencyKey, "scans of different folders may discover at once")
	for _, r := range []bookres.Resource{bookres.LibraryScan, bookres.ScanPending, bookres.Activity} {
		require.True(t, tasks.Covers(c.Effects.WriteSet(), tasks.Res("books", string(r))), "%s", r)
	}
	for _, r := range []bookres.Resource{bookres.Books, bookres.BookFiles, bookres.Authors, bookres.Series, bookres.Files, bookres.Embeddings} {
		require.False(t, tasks.Covers(c.Effects.WriteSet(), tasks.Res("books", string(r))), "%s: discovery writes no catalog table", r)
	}
	subjects, err := c.Subjects(nil)
	require.NoError(t, err)
	want, _ := fastScanSubjects(nil)
	require.True(t, slices.Equal(want, subjects))
}

// autoScanThroughServer discovers through the real scan service and the real
// pending queue, queueing into a slice instead of a task client.
type autoScanThroughServer struct {
	headFolderAutoScan
	queued *[]processParams
}

func (w autoScanThroughServer) PerformFastScan(ctx context.Context, req *scanner.ScanRequest, log logger.Logger) (scanner.FastScanResult, error) {
	return w.s.discoverAndQueue(ctx, req, log, func(p processParams) error {
		*w.queued = append(*w.queued, p)
		return nil
	})
}

// The run itself writes no book. It puts the folder in the pending queue,
// queues a scan-process batch for it, and updates the import path's rootscan
// row; scan-process (not run here) is what reads tags, organizes and checks
// for duplicates.
func TestFolderAutoScan_QueuesTheFolderAndWritesNoBooks(t *testing.T) {
	if testing.Short() {
		t.Skip("scans a directory")
	}
	store := rowWritersStore(t)
	scanner.SetStore(store)
	t.Cleanup(func() { scanner.SetStore(nil) })

	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".m4b"} })

	folder := t.TempDir()
	book := filepath.Join(folder, "Some Author - Some Title")
	require.NoError(t, os.MkdirAll(book, 0o755))
	tooltest.WriteSilentAudio(t, filepath.Join(book, "Some Author - Some Title.m4b"), 3)
	root := roots.AddImportRootForTest(t, folder, "incoming")

	srv := &Server{store: store, scanService: scanner.NewScanService(store)}
	var queued []processParams
	w := autoScanThroughServer{headFolderAutoScan: headFolderAutoScan{s: srv}, queued: &queued}

	out, err := folderAutoScanCore(t.Context(), folderAutoScanOpParams{FolderPath: folder, FolderID: root.ID}, autoScanEnv(w))
	require.NoError(t, err)
	require.Equal(t, 1, out["pending_folders"])

	// The folder is waiting in the queue, and a batch was queued for it.
	id := database.ScanPendingID(book)
	row, err := store.GetScanPending(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, row, "the folder is in the pending queue")
	require.Equal(t, []processParams{{IDs: []string{id}, MaxFolders: 1}}, queued)

	// No book row was written by the run.
	core, err := store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Empty(t, core, "folder auto-scan only discovers; scan-process writes books")

	// The import path's scan was recorded: one file found, scanned just now.
	got, err := roots.Installed().ByID(t.Context(), root.ID)
	require.NoError(t, err)
	require.Equal(t, 1, got.BookCount)
	require.NotNil(t, got.LastScan)
	require.WithinDuration(t, time.Now(), *got.LastScan, time.Minute)
}
