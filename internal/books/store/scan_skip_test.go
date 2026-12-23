// file: internal/books/store/scan_skip_test.go
// guid: 2e0225a5-64a5-4927-8902-0e13a9d388f8

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScanSkip(t *testing.T) {
	s, err := NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	s.WaitForWarmup()
	const off, owned = "/lib/A/off.m4b", "/lib/A/owned.m4b"
	book, err := s.CreateBook(&Book{Title: "A", FilePath: "/lib/A"})
	require.NoError(t, err)
	require.NoError(t, s.CreateBookFile(&BookFile{BookID: book.ID, FilePath: owned}))

	require.Error(t, s.AddScanSkips([]ScanSkip{{Path: "relative.m4b"}}))
	require.NoError(t, s.AddScanSkips([]ScanSkip{{Path: off, Size: 7}, {Path: owned, Size: 7}}))
	got, err := s.GetScanSkip(off)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, int64(7), got.Size)
	require.False(t, got.At.IsZero())
	raw, err := s.GetRaw(scanSkipPrefix + owned)
	require.NoError(t, err)
	require.Nil(t, raw, "a file a row names was put on the list")

	// A row that takes the file, such as a restore or an import, lifts the skip.
	require.NoError(t, s.CreateBookFile(&BookFile{BookID: book.ID, FilePath: off}))
	got, err = s.GetScanSkip(off)
	require.NoError(t, err)
	require.Nil(t, got)

	require.NoError(t, s.AddScanSkips([]ScanSkip{{Path: "/lib/B.m4b", Size: 1}}))
	require.NoError(t, s.RemoveScanSkips([]string{"/lib/B.m4b", "/lib/never.m4b"}))
	got, err = s.GetScanSkip("/lib/B.m4b")
	require.NoError(t, err)
	require.Nil(t, got)
}
