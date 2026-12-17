// file: internal/server/scan_process_test.go
// guid: ab55a9c7-c1af-4ab7-83ad-29a3e43cd268

package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

type pendingSubjectStore struct {
	database.Store
	database.ScanPendingStore
	folder string
}

func (s pendingSubjectStore) GetScanPending(ctx context.Context, id string) (*database.ScanPending, error) {
	return &database.ScanPending{ID: id, Folder: s.folder}, nil
}
func (s pendingSubjectStore) BookFilesAtPath(path string) ([]database.BookFile, error) {
	if filepath.Base(path) == "old.m4b" {
		return []database.BookFile{{BookID: "owner"}}, nil
	}
	return nil, nil
}
func TestScanProcessSubjects(t *testing.T) {
	folder := t.TempDir()
	for _, name := range []string{"old.m4b", "new.m4b"} {
		require.NoError(t, os.WriteFile(filepath.Join(folder, name), nil, 0600))
	}
	s := &Server{store: pendingSubjectStore{folder: folder}}
	raw := json.RawMessage(`{"ids":["folder"]}`)
	refs, err := s.processSubjects(raw)
	require.NoError(t, err)
	require.Contains(t, refs, tasks.ResID("books", "books", "owner"))
	require.Contains(t, refs, tasks.ResID("books", "scan_pending", "folder"))
	for _, ref := range refs {
		require.False(t, tasks.Overlaps(ref, tasks.ResID("books", "books", "unrelated")))
		require.False(t, tasks.Overlaps(ref, tasks.Res("books", "library_scan")))
	}
	key, err := processKey(raw)
	require.NoError(t, err)
	require.Empty(t, key)
	key, err = processKey(json.RawMessage(`{}`))
	require.NoError(t, err)
	require.NotEmpty(t, key)
}
