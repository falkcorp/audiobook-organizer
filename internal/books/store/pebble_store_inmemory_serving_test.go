// file: internal/books/store/pebble_store_inmemory_serving_test.go
// version: 1.0.0
// guid: 3e8c51a7-9d24-4b6f-a0e3-72c1f4d58b96
// last-edited: 2026-12-04

package store

import (
	"testing"
	"time"

	"github.com/falkcorp/mediacore/storage"
	"github.com/stretchr/testify/require"
)

// NewPebbleStoreInMemory hands back a store whose memdb is serving even when
// the async warmup starts late, as on a loaded CI agent. Before 2026-12-04 it
// returned as soon as the warmup goroutine was launched, and a fixture that
// forgot WaitForWarmup failed closed mid-test: merge-group run 47318600052
// failed TestJunkTitleFixer_FileHeldOnlyByRetiredVersionNeedsAPerson with
// "RetireBookFiles: ... cannot list every book_file row at a path: memdb is not
// serving". The hook models that agent. Not parallel: the hook is
// process-global.
func TestNewPebbleStoreInMemory_ServesUnderSlowWarmup(t *testing.T) {
	restore := SetWarmupStartHookForTest(func() { time.Sleep(300 * time.Millisecond) })
	defer restore()

	// The control: an open that does not wait is in the not-serving window,
	// so the hook still reproduces the flake.
	raw, err := OpenStandalone(t.TempDir(), StandaloneOptions{FS: storage.MemFS()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.BookFilesAtPath("/lib/Gotham/held.mp3")
	require.ErrorIs(t, err, ErrBookFilesAtPathUnavailable, "the hook no longer opens the not-serving window")

	s, err := NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.True(t, s.IsMemReady(), "NewPebbleStoreInMemory returned before memdb was serving")

	// The flake's own path: retire a row, which proves through the complete
	// at-path lookup that no other live row owns the file.
	holder, err := s.CreateBook(&Book{Title: "Batman: Hush", FilePath: "/lib/Gotham/Hush"})
	require.NoError(t, err)
	shell, err := s.CreateBook(&Book{Title: "Batman: The Long Halloween", FilePath: "/lib/Gotham/held.mp3"})
	require.NoError(t, err)
	now := time.Now()
	v, err := s.CreateBookVersion(&BookVersion{
		BookID: holder.ID, Status: BookVersionStatusRetired, Format: "mp3", Source: "retired_book",
		RetiredFromBookID: shell.ID, RetireOpID: "op-test", RetiredAt: &now,
	})
	require.NoError(t, err)
	row := &BookFile{BookID: shell.ID, FilePath: "/lib/Gotham/held.mp3", Format: "mp3"}
	require.NoError(t, s.CreateBookFile(row))
	require.NoError(t, s.RetireBookFiles([]BookFileMove{{FileIDs: []string{row.ID}, SourceBookID: shell.ID}}, holder.ID, v.ID))
}
