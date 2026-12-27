// file: internal/scanner/hidden_owner.go
// guid: 2bcf08a1-de26-4f56-8918-9b0eecf15c0d

package scanner

import (
	"fmt"
	"path/filepath"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// listedBookInFrontOf returns the listed book that stands at one of files, or at
// a folder holding them, when ownerID is a hidden version; "" otherwise. Files
// that arrive there are not given to the hidden version: the listed book has no
// rows for them, so nobody would see that they went to the copy behind it.
//
// A hidden version alone at its files still grows. It is the original a library
// copy was made from (organizer addLateFiles), or a partial import nobody lists.
func listedBookInFrontOf(store scannerStore, ownerID string, files []string) (string, error) {
	listed := func(b *database.Book) bool { return b.IsPrimaryVersion == nil || *b.IsPrimaryVersion }
	owner, err := store.GetBookByID(ownerID)
	if err != nil {
		return "", fmt.Errorf("owner lookup %s: %w", ownerID, err)
	}
	if owner == nil || listed(owner) {
		return "", nil
	}
	asked := make(map[string]bool, len(files)+1)
	for _, f := range files {
		for _, path := range []string{f, filepath.Dir(f)} {
			if asked[path] {
				continue
			}
			asked[path] = true
			at, err := store.GetBookByFilePath(path)
			if err != nil {
				return "", fmt.Errorf("book lookup for %s: %w", path, err)
			}
			if at != nil && at.ID != ownerID && !isPutAway(at) && listed(at) {
				return at.ID, nil
			}
		}
	}
	return "", nil
}
