// file: internal/organizer/saferename_link_verify_test.go
// guid: 3deb49ea-75c8-431a-a22c-34139afdfc29

package organizer

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// failLinkReadBack makes the read-back of dst fail the way a transient EIO
// between link and lstat would.
func failLinkReadBack(t *testing.T, dst string) {
	t.Helper()
	prev := linkedDstLstat
	t.Cleanup(func() { linkedDstLstat = prev })
	linkedDstLstat = func(p string) (os.FileInfo, error) {
		if p == dst {
			return nil, &os.PathError{Op: "lstat", Path: p, Err: syscall.EIO}
		}
		return prev(p)
	}
}

// A link that cannot be verified used to stay published while the caller was
// told it failed, so no rollback list held it. It is taken back, and the source
// keeps the bytes.
func TestLinkMoveExclusive_VerifyFailureLeavesOnlyTheSource(t *testing.T) {
	for name, scratch := range map[string]bool{"finalize": true, "move": false} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "src.m4b"), filepath.Join(dir, "dst.m4b")
			require.NoError(t, os.WriteFile(src, []byte("audio"), 0o644))
			failLinkReadBack(t, dst)

			require.ErrorIs(t, linkMoveExclusive(src, dst, scratch), syscall.EIO)

			got, err := os.ReadFile(src)
			require.NoError(t, err)
			require.Equal(t, "audio", string(got))
			_, err = os.Lstat(dst)
			require.ErrorIs(t, err, fs.ErrNotExist)
		})
	}
}

// If something else is at dst by the time it is read back, it is not ours to
// remove, and the source must still not be removed.
func TestLinkMoveExclusive_ForeignFileAtDstIsKept(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.m4b"), filepath.Join(dir, "dst.m4b")
	require.NoError(t, os.WriteFile(src, []byte("audio"), 0o644))
	prev := linkedDstLstat
	t.Cleanup(func() { linkedDstLstat = prev })
	linkedDstLstat = func(p string) (os.FileInfo, error) {
		// Same size as the source, so only file identity can tell them apart.
		require.NoError(t, os.Remove(p))
		require.NoError(t, os.WriteFile(p, []byte("other"), 0o644))
		return prev(p)
	}

	err := linkMoveExclusive(src, dst, false)
	require.ErrorContains(t, err, "not the file that was linked")

	got, err := os.ReadFile(src)
	require.NoError(t, err)
	require.Equal(t, "audio", string(got))
	got, err = os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "other", string(got))
}

// RenameFiles publishes its temp, which is the real library file, through the
// same code: a failed verification returns it to the source.
func TestRenameFiles_PublishVerifyFailureReturnsTheFileToSource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "old", "book.m4b")
	dst := filepath.Join(dir, "new", "book.m4b")
	require.NoError(t, os.MkdirAll(filepath.Dir(src), 0o755))
	require.NoError(t, os.WriteFile(src, []byte("audio"), 0o644))
	failLinkReadBack(t, dst)

	result, err := RenameFiles([]FileRenameEntry{{SegmentID: "s1", SourcePath: src, TargetPath: dst}}, nil)
	require.ErrorIs(t, err, syscall.EIO)
	require.Empty(t, result.Succeeded)
	got, rerr := os.ReadFile(src)
	require.NoError(t, rerr)
	require.Equal(t, "audio", string(got))
	_, serr := os.Lstat(dst)
	require.ErrorIs(t, serr, fs.ErrNotExist)
	assertNoRenameTemps(t, dst)
}
