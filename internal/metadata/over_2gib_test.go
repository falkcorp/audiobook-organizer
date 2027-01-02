// file: internal/metadata/over_2gib_test.go
// guid: c2b9a6de-41d4-4f0c-9a53-0d1f6a8b7e35

//go:build !native_taglib

package metadata

import (
	"encoding/binary"
	"os"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/stretchr/testify/require"
)

// The WebAssembly TagLib cannot open a file over 2 GiB. AtomicParsley could, but
// nothing then checks what it wrote: one such book was changed and reported as
// failed (#6130).
func TestFileOver2GiBIsRefusedBeforeAnythingChanges(t *testing.T) {
	path := copyFixture(t, "test_sample.m4b")
	require.NoError(t, os.Chmod(path, 0o600))
	fh, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	defer fh.Close()
	st, err := fh.Stat()
	require.NoError(t, err)
	const more = 2300 << 20 // a sparse box at the end
	_, err = fh.WriteAt(append(binary.BigEndian.AppendUint32(nil, more), "free"...), st.Size())
	require.NoError(t, err)
	require.NoError(t, fh.Truncate(st.Size()+more))

	prev := cliTagWriter
	t.Cleanup(func() { cliTagWriter = prev })
	cliTagWriter = func(string, map[string]any, fileops.OperationConfig) error {
		t.Error("the fallback writer ran on a file nothing can check")
		return nil
	}
	_, err = writeMetadataToFileInPlace(path, map[string]any{"title": "T"}, fileops.OperationConfig{})
	require.ErrorIs(t, err, ErrTagsUnreadable)
	require.ErrorContains(t, err, "over 2 GiB")
}
