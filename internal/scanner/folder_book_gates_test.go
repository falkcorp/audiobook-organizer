// file: internal/scanner/folder_book_gates_test.go
// version: 1.0.0
// guid: 2f6b1c93-5d07-4a8e-b4e2-90c7a13d58f1
// last-edited: 2026-12-03

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/stretchr/testify/require"
)

// writeFolder makes dir with one small file per name and returns the paths in
// the order given. The files are not audio: nothing here reads their content.
func writeFolder(t *testing.T, dir string, names ...string) []string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = filepath.Join(dir, n)
		require.NoError(t, os.WriteFile(out[i], []byte("audio "+n), 0o644))
	}
	return out
}

func ageFiles(t *testing.T, paths []string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	for _, p := range paths {
		require.NoError(t, os.Chtimes(p, old, old))
	}
}

// PartialFolderHold: the folder import asks the scan's own gate. A folder or a
// file under an unfinished torrent's content path is held, nothing is held with
// no torrent or another torrent, and with the client down only files written in
// the quiet window are.
func TestPartialFolderHold_FollowsTheScansGate(t *testing.T) {
	base := evalBase(t)
	dir := filepath.Join(base, "Year One")
	files := writeFolder(t, dir, "01.mp3", "02.mp3", "03.mp3")
	other := filepath.Join(base, "Year Two")
	log := logger.New("test")

	t.Run("no source installed", func(t *testing.T) {
		require.Nil(t, HoldFolderBook(context.Background(), dir, files, log))
	})
	t.Run("folder is the torrent's content", func(t *testing.T) {
		installUnfinished(t, func(context.Context) ([]string, error) { return []string{dir}, nil })
		hold := HoldFolderBook(context.Background(), dir, files, log)
		require.NotNil(t, hold)
		require.Equal(t, FolderHoldPartialDownload, hold.Reason)
		require.Equal(t, 1, hold.Count)
	})
	t.Run("one file is the torrent's content", func(t *testing.T) {
		installUnfinished(t, func(context.Context) ([]string, error) { return []string{files[2]}, nil })
		hold := HoldFolderBook(context.Background(), dir, files, log)
		require.NotNil(t, hold)
		require.Equal(t, FolderHoldPartialDownload, hold.Reason)
		require.Equal(t, 1, hold.Count)
		require.Equal(t, []string{files[2]}, hold.Paths)
	})
	t.Run("a sibling folder's torrent", func(t *testing.T) {
		installUnfinished(t, func(context.Context) ([]string, error) { return []string{other}, nil })
		require.Nil(t, HoldFolderBook(context.Background(), dir, files, log))
	})
	t.Run("a torrent sharing a name prefix is not the folder", func(t *testing.T) {
		installUnfinished(t, func(context.Context) ([]string, error) { return []string{dir + " Deluxe"}, nil })
		require.Nil(t, HoldFolderBook(context.Background(), dir, files, log))
	})
	t.Run("client down, files just written", func(t *testing.T) {
		installUnfinished(t, func(context.Context) ([]string, error) { return nil, errors.New("deluge unreachable") })
		hold := HoldFolderBook(context.Background(), dir, files, log)
		require.NotNil(t, hold)
		require.Equal(t, FolderHoldRecentlyWritten, hold.Reason)
		require.Equal(t, 3, hold.Count)
	})
	t.Run("client down, files old", func(t *testing.T) {
		ageFiles(t, files)
		installUnfinished(t, func(context.Context) ([]string, error) { return nil, errors.New("deluge unreachable") })
		require.Nil(t, HoldFolderBook(context.Background(), dir, files, log))
	})
}

// ReadFolderFiles gives the rows their hashes and applies the scan's rule for a
// new file: tags unreadable AND audio unreadable. The fixtures have no tags, so
// the probe alone decides.
func TestReadFolderFiles_UnreadableAudioIsReportedInOrder(t *testing.T) {
	dir := filepath.Join(evalBase(t), "Hush")
	files := writeFolder(t, dir, "01.mp3", "02.mp3", "03.mp3", "04.mp3")
	log := logger.New("test")

	probe := func(bad ...string) func(string) (*mediainfo.MediaInfo, error) {
		return func(p string) (*mediainfo.MediaInfo, error) {
			for _, b := range bad {
				if filepath.Base(p) == b {
					return &mediainfo.MediaInfo{}, nil // reads zero seconds
				}
			}
			return &mediainfo.MediaInfo{Duration: 60}, nil
		}
	}

	t.Run("two bad files, in file order", func(t *testing.T) {
		t.Cleanup(bookfileaudio.SetProbeForTesting(probe("04.mp3", "02.mp3")))
		hashes, bad, err := ReadFolderFiles(context.Background(), files, log)
		require.NoError(t, err)
		require.Equal(t, []string{files[1], files[3]}, bad)
		require.Len(t, hashes, 4, "a file the audio gate refuses is still hashed: the caller refuses the folder")
		for _, f := range files {
			want, herr := ComputeFileHash(f)
			require.NoError(t, herr)
			require.Equal(t, want, hashes[f], "the one read must produce the canonical hash")
		}
	})
	t.Run("all readable", func(t *testing.T) {
		t.Cleanup(bookfileaudio.SetProbeForTesting(probe()))
		_, bad, err := ReadFolderFiles(context.Background(), files, log)
		require.NoError(t, err)
		require.Empty(t, bad)
	})
	t.Run("a probe that cannot run is not the file's fault", func(t *testing.T) {
		t.Cleanup(bookfileaudio.SetProbeForTesting(func(string) (*mediainfo.MediaInfo, error) { return nil, exec.ErrNotFound }))
		_, bad, err := ReadFolderFiles(context.Background(), files, log)
		require.NoError(t, err)
		require.Empty(t, bad)
	})
	t.Run("a cancelled context is an error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := ReadFolderFiles(ctx, files, log)
		require.ErrorIs(t, err, context.Canceled)
	})
}

// A folder of chapter files the scan folds is one book, and the grouping hands
// back the chapters in reading order whatever order it was given them.
func TestGroupFolderFiles_ChapterFolderIsOneBook(t *testing.T) {
	dir := filepath.Join(evalBase(t), "No Man's Land")
	ordered := []string{
		"Part 1, Chapter 01.mp3", "Part 1, Chapter 02.mp3", "Part 1, Chapter 10.mp3",
		"Part 2, Chapter 01.mp3", "Part 2, Chapter 02.mp3", "Part 2, Chapter 03.mp3",
	}
	writeFolder(t, dir, ordered...)
	stubChapterDurations(t, 300, nil)

	shuffled := pathsIn(dir, ordered[4], ordered[0], ordered[5], ordered[2], ordered[3], ordered[1])
	got, books := GroupFolderFiles(context.Background(), shuffled)
	require.Equal(t, 1, books, "the scan folds this shape into one book")
	require.Equal(t, pathsIn(dir, ordered...), got, "chapters come back in reading order")
}

// A folder the scan would split is reported as such and its files are returned
// untouched: the caller decides what to do with a split.
func TestGroupFolderFiles_SplitFolderIsReportedAndKeepsItsOrder(t *testing.T) {
	dir := filepath.Join(evalBase(t), "Collected Stories")
	files := writeFolder(t, dir, "Zero Year.mp3", "Hush.mp3", "Knightfall.mp3")
	stubChapterDurations(t, 300, nil)

	got, books := GroupFolderFiles(context.Background(), files)
	require.Equal(t, 3, books)
	require.Equal(t, files, got)
}

// ReadFolderFiles is bounded and honours ctx: with every worker slot busy on a
// read that does not finish, a cancel returns the error at once, and the files
// still waiting for a slot are never started (a read begun after the cancel
// would run ProcessFile for a request nobody is waiting on).
func TestReadFolderFiles_CancelStopsStartingReads(t *testing.T) {
	names := make([]string, 4*folderReadWorkers)
	for i := range names {
		names[i] = fmt.Sprintf("%02d.mp3", i+1)
	}
	files := writeFolder(t, filepath.Join(evalBase(t), "Zero Year"), names...)

	prevWork := processFileWork
	t.Cleanup(func() { processFileWork = prevWork })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var started, inFlight, maxInFlight atomic.Int32
	slotsFull := make(chan struct{})
	processFileWork = func(string) (*metadata.Metadata, *mediainfo.MediaInfo, string, error) {
		n := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		if started.Add(1) == folderReadWorkers {
			close(slotsFull)
		}
		<-release
		inFlight.Add(-1)
		return nil, nil, "", nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		hashes map[string]string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		h, _, err := ReadFolderFiles(ctx, files, logger.New("test"))
		done <- result{h, err}
	}()

	select {
	case <-slotsFull:
	case <-time.After(10 * time.Second):
		t.Fatal("the workers never filled")
	}
	cancel()
	select {
	case r := <-done:
		require.ErrorIs(t, r.err, context.Canceled)
		require.Nil(t, r.hashes)
	case <-time.After(10 * time.Second):
		t.Fatal("ReadFolderFiles did not return after the cancel")
	}
	require.EqualValues(t, folderReadWorkers, started.Load(),
		"only the reads already running were started; none began after the cancel")
	require.EqualValues(t, folderReadWorkers, maxInFlight.Load(), "reads are bounded to folderReadWorkers")
}
