// file: internal/plugins/maintenance/dedupe_book_file_rows_syncfile_test.go
// version: 1.0.0
// guid: 4589e413-3241-447b-96b7-fda668b7dbbe
// last-edited: 2026-12-05

package maintenance

import (
	"context"
	"encoding/json"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// An ABS phone app addresses a track by its sync file's ino, and the sync file
// names ONE book_file row (CurrentFileID). The stream route answers 404
// "no_bookfile_row" for a sync file whose row is gone, so collapsing duplicate
// rows without moving their sync files would break every downloaded or cached
// track that happened to be minted on a donor row. Every row here has its own
// sync file; after the collapse every ino must still resolve to a live row.
func TestDedupeBookFileRows_RepointsDonorSyncFilesToTheKeeper(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	const books, copies = 3, 3

	s, err := database.NewPebbleStoreInMemory(t.TempDir())
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	defer s.Close()
	s.WaitForWarmup()

	bookIDs := seedDupBooks(t, s, books, copies)
	inos := map[string][]string{} // bookID -> every sync file id minted before the collapse
	for _, bookID := range bookIDs {
		files, ferr := s.GetBookFiles(bookID)
		if ferr != nil || len(files) != copies {
			t.Fatalf("seed: GetBookFiles(%s) = %d rows, err %v", bookID, len(files), ferr)
		}
		for i := range files {
			ino, merr := s.MintOrGetSyncFileID(bookID, files[i].ID)
			if merr != nil {
				t.Fatalf("MintOrGetSyncFileID: %v", merr)
			}
			inos[bookID] = append(inos[bookID], ino)
		}
	}

	p := &Plugin{deps: rootDirDeps{fakeDeps: fakeDeps{store: s}, root: t.TempDir()}}
	raw, _ := json.Marshal(DedupeBookFileRowsParams{Apply: true})
	if err := p.runDedupeBookFileRows(context.Background(), raw, &concurrentReporter{}); err != nil {
		t.Fatalf("runDedupeBookFileRows: %v", err)
	}

	for _, bookID := range bookIDs {
		files, ferr := s.GetBookFiles(bookID)
		if ferr != nil || len(files) != 1 {
			t.Fatalf("book %s: %d rows survived (err %v), want 1", bookID, len(files), ferr)
		}
		keeper := files[0].ID
		syncFiles, lerr := s.ListSyncFilesForBook(bookID)
		if lerr != nil {
			t.Fatalf("ListSyncFilesForBook: %v", lerr)
		}
		byIno := map[string]string{}
		for _, sf := range syncFiles {
			byIno[sf.SyncFileID] = sf.CurrentFileID
		}
		for _, ino := range inos[bookID] {
			got, ok := byIno[ino]
			if !ok {
				t.Errorf("book %s: sync file %s is gone after the collapse", bookID, ino)
				continue
			}
			if got != keeper {
				t.Errorf("book %s: sync file %s points at %s, want the keeper %s", bookID, ino, got, keeper)
			}
		}
	}
}
