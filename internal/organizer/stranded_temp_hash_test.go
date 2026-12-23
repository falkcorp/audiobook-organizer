// file: internal/organizer/stranded_temp_hash_test.go
// guid: f815e6e1-5709-47e4-ad7b-c1c5a868ff80

package organizer

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/stretchr/testify/require"
)

// hashOfBytes is the file_hash a row would record for a file holding content.
func hashOfBytes(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "recorded")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	h, err := filehash.BookFileHash(p)
	require.NoError(t, err)
	return h
}

// A tag write refreshes the row's hashes and leaves file_size behind, so a
// matching digest resumes the temp whatever size the row still records.
func TestRenameFiles_StrandedTemp_ResumedByHashDespiteStaleSize(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "old", "book.m4b") // gone
	dst := filepath.Join(dir, "new", "book.m4b")
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o755))
	parked := renameTempPath(dst)
	require.NoError(t, os.WriteFile(parked, []byte("retagged bytes"), 0o644))

	result, err := RenameFiles([]FileRenameEntry{{SegmentID: "s1", SourcePath: src, TargetPath: dst,
		ExpectedSize: 3, SourceHash: hashOfBytes(t, "retagged bytes")}}, nil)
	require.NoError(t, err)
	require.Len(t, result.Succeeded, 1)
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "retagged bytes", string(got))
}

// A nonce-named temp beside a present source used to be renamed past and
// orphaned; only the legacy fixed name was looked for.
func TestRenameFiles_NonceTempBesidePresentSource_Refuses(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "old", "book.m4b")
	dst := filepath.Join(dir, "new", "book.m4b")
	require.NoError(t, os.MkdirAll(filepath.Dir(src), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o755))
	require.NoError(t, os.WriteFile(src, []byte("live"), 0o644))
	parked := renameTempPath(dst)
	require.NoError(t, os.WriteFile(parked, []byte("orphan"), 0o644))

	result, err := RenameFiles([]FileRenameEntry{{SegmentID: "s1", SourcePath: src, TargetPath: dst,
		SourceHash: hashOfBytes(t, "live")}}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), parked)
	var cerr *CollisionError
	require.False(t, errors.As(err, &cerr), "a parked temp must not be recorded as a durable collision")
	require.Empty(t, result.Succeeded)
	got, err := os.ReadFile(src)
	require.NoError(t, err, "the source must not have moved")
	require.Equal(t, "live", string(got))
	got, err = os.ReadFile(parked)
	require.NoError(t, err, "the temp is left for the operator")
	require.Equal(t, "orphan", string(got))
	_, statErr := os.Stat(dst)
	require.True(t, errors.Is(statErr, fs.ErrNotExist))
}

// A temp another running call owns is not stranded. The second writer must not
// refuse because of it: the exclusive publish decides, as it did before.
func TestRenameFiles_LiveTempBesidePresentSource_IsNotStranded(t *testing.T) {
	dir := t.TempDir()
	srcA := filepath.Join(dir, "a", "book.m4b")
	srcB := filepath.Join(dir, "b", "book.m4b")
	dst := filepath.Join(dir, "lib", "book.m4b")
	for _, p := range []string{srcA, srcB} {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	}
	require.NoError(t, os.WriteFile(srcA, []byte("first"), 0o644))
	require.NoError(t, os.WriteFile(srcB, []byte("second"), 0o644))

	// Run B while A's file is parked between phase 1 and phase 2.
	prev := publishRenameTemp
	t.Cleanup(func() { publishRenameTemp = prev })
	var errB error
	publishRenameTemp = func(tmp, target string) error {
		publishRenameTemp = prev
		_, errB = RenameFiles([]FileRenameEntry{{SegmentID: "b", SourcePath: srcB, TargetPath: dst}}, nil)
		return prev(tmp, target)
	}
	_, errA := RenameFiles([]FileRenameEntry{{SegmentID: "a", SourcePath: srcA, TargetPath: dst}}, nil)

	require.NoError(t, errB, "B must not be refused for A's in-flight temp")
	require.ErrorIs(t, errA, fs.ErrExist, "A lost the target to B")
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "second", string(got))
	got, err = os.ReadFile(srcA)
	require.NoError(t, err, "A is rolled back to its source")
	require.Equal(t, "first", string(got))
}

// A row-less book's virtual entry carries books.file_hash, which can be stale.
// A stale value equal to the occupant's must not call two different files
// identical: the live bytes are hashed.
func TestRenameFiles_VirtualEntryStaleHashIsNotTrustedForCollisions(t *testing.T) {
	store := newLandingTestStore(t)
	root := t.TempDir()
	dst := filepath.Join(root, "Author", "book.m4b")
	src := filepath.Join(t.TempDir(), "book.m4b")
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o755))
	require.NoError(t, os.WriteFile(dst, []byte("occupant"), 0o644))
	require.NoError(t, os.WriteFile(src, []byte("my-audio"), 0o644))
	occupant, err := store.CreateBook(&database.Book{Title: "Occupant", FilePath: dst})
	require.NoError(t, err)
	require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: occupant.ID, FilePath: dst, FileHash: hashOfBytes(t, "occupant")}))
	mine, err := store.CreateBook(&database.Book{Title: "Mine", FilePath: src})
	require.NoError(t, err)

	result, err := RenameFiles([]FileRenameEntry{{
		SegmentID: virtualSegmentPrefix + mine.ID, SourcePath: src, TargetPath: dst,
		SourceHash: hashOfBytes(t, "occupant"), // stale
	}}, &CollisionPolicy{RootDir: root, BookID: mine.ID, Store: store})

	require.NoError(t, err, "different audio must not be declared a duplicate of the occupant")
	require.Len(t, result.Succeeded, 1)
	require.NotEqual(t, dst, result.Succeeded[0].TargetPath)
	for path, want := range map[string]string{dst: "occupant", result.Succeeded[0].TargetPath: "my-audio"} {
		got, rerr := os.ReadFile(path)
		require.NoError(t, rerr)
		require.Equal(t, want, string(got))
	}
}
