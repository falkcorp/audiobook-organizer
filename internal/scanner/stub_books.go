// file: internal/scanner/stub_books.go
// guid: 6e134548-51d7-43e7-85e0-4e3a5f52546e

package scanner

import (
	"context"
	"fmt"
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// wholeElsewhere is the skip for a listed entry with one file or none whose
// folder is, with all its files, a book the library lists whole elsewhere.
// Filling it up would list that book twice: "01 001 - Hyperion" had one of its
// 149 files, and the complete Hyperion was listed beside it (2026-12-26). nil
// means the files belong to the entry.
func wholeElsewhere(ctx context.Context, store scannerStore, stub *database.Book, files []string, known map[string]string) (*ownershipSkip, error) {
	if personalImport(ctx) || len(files) == 0 || database.IsInTrash(stub) || !database.InLibraryDefaultView(stub) {
		return nil, nil
	}
	q := alikeQuery{files: files, title: stub.Title, except: stub}
	if stub.Narrator != nil {
		q.narrator = *stub.Narrator
	}
	if stub.AuthorID != nil {
		a, err := store.GetAuthorByID(*stub.AuthorID)
		if err != nil {
			return nil, fmt.Errorf("author of book %s: %w", stub.ID, err)
		}
		if a != nil {
			q.author = a.Name
		}
	}
	held := func(k *knownCopy) *ownershipSkip {
		return &ownershipSkip{Path: files[0], Owners: append([]string{stub.ID}, k.owners...), hold: holdStub, heldFiles: files,
			Reason: fmt.Sprintf("entry %s has one file or none, and its folder is a book the library lists whole: %s", stub.ID, k.reason)}
	}
	// First by names and lengths: a trashed book with the same bytes would end
	// the comparison of contents before a listed one is found.
	if m, err := alikeBook(ctx, store, q); err != nil {
		return nil, fmt.Errorf("whether book %s is whole elsewhere: %w", stub.ID, err)
	} else if m != nil {
		return held(&knownCopy{owners: []string{m.id}, reason: m.same + " book " + m.id}), nil
	}
	hashes, probe := make([]string, len(files)), diskArrivalProbe(known)
	for i, f := range files {
		h, err := probe.hash(f)
		if err != nil {
			h = "" // unknown: no evidence of a copy
		}
		hashes[i] = h
	}
	owners := storeContentOwners(store, listedTitlesFrom(ctx), nil)
	others := func(path, hash string) (contentOwners, error) {
		o, err := owners(path, hash)
		o.listed = slices.DeleteFunc(o.listed, func(id string) bool { return id == stub.ID })
		return o, err
	}
	k, _, err := judgeNewBook(files, hashes, others, func() (*titleMatch, error) { return nil, nil })
	if err != nil {
		return nil, fmt.Errorf("whether book %s is whole elsewhere: %w", stub.ID, err)
	}
	if k == nil || k.hold != holdCopy && k.hold != holdAlike {
		return nil, nil
	}
	return held(k), nil
}

// stubAtItsPath asks wholeElsewhere for a scanned book whose entry has no file
// row yet.
func stubAtItsPath(ctx context.Context, store scannerStore, book *Book, at *database.Book) (*ownershipSkip, error) {
	if at == nil {
		return nil, nil
	}
	rows, err := store.GetBookFiles(at.ID)
	if err != nil {
		return nil, fmt.Errorf("book_files of %s: %w", at.ID, err)
	}
	if len(rows) > 0 {
		return nil, nil
	}
	files, err := scannedFilesOf(book)
	if err != nil {
		return nil, err
	}
	return wholeElsewhere(ctx, store, at, files, book.SegmentHashes)
}

// stubGrowing asks it for an entry with one file that others arrived beside.
func stubGrowing(ctx context.Context, store scannerStore, ownerID string, rows []database.BookFile, arrived []string, known map[string]string) (*ownershipSkip, error) {
	var own []string
	for _, r := range rows {
		if !r.Retired && r.FilePath != "" && !flaggedGone(r.Missing, r.FilePath) {
			own = append(own, r.FilePath)
		}
	}
	if len(own) > 1 || len(arrived) == 0 {
		return nil, nil
	}
	stub, err := store.GetBookByID(ownerID)
	if err != nil {
		return nil, fmt.Errorf("book %s: %w", ownerID, err)
	}
	if stub == nil {
		return nil, nil
	}
	return wholeElsewhere(ctx, store, stub, append(own, arrived...), known)
}
