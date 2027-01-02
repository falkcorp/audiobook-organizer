// file: internal/books/store/book_file_owners.go
// guid: 0f379efd-6c7f-48b0-8737-96f1cfeab991

package store

import (
	"errors"
	"fmt"
	"slices"
)

// BookFilePathLookup is the read surface BookFileRowsAtPath needs: the
// complete multi-row lookup plus the single-row index it falls back to.
type BookFilePathLookup interface {
	GetBookFileByPath(filePath string) (*BookFile, error)
	BookFilesAtPath(path string) ([]BookFile, error)
}

// BookFileRowsAtPath answers "which book_file rows claim exactly this path?"
// for callers deciding whether a file already BELONGS to a book -- the
// scanner before it imports a file as a new book, and the organizer before it
// moves one.
//
// It prefers BookFilesAtPath, which returns every row at the path. When that
// cannot be complete (memdb not serving: startup warmup, tests, a
// Pebble-direct deployment) it falls back to the single-row path getter
// (BookFileByPathIncludingRetired: retired rows count as owners), whose index
// holds one row per path CRC. The fallback can under-report -- two rows at one
// path leave only the last-written findable, and a CRC collision can hide a
// path entirely -- so it is a best-effort answer, which is why it is a
// fallback and not the primary lookup. Its hit is kept only when the stored
// FilePath equals path exactly, so a CRC collision can hide a row but never
// invent one.
//
// Any other store error is returned: an ownership question that could not be
// answered must not be read as "nobody owns it".
//
// Rows flagged Missing are returned and COUNT as ownership. A Missing row is
// a book's claim on a file it could not see at the last check -- a file on an
// unmounted share, one mid-move, one a partial download has not written yet.
// When the file reappears at that path it is still that book's file; letting a
// scan import it as a new book (or the organizer move it as some other book's)
// because the owner's row happened to say Missing is exactly the fragment
// bleed this lookup exists to stop. Callers that want only present rows filter
// on BookFile.Missing themselves.
//
// This is the scanner's variant. A caller about to MOVE or otherwise mutate a
// file on the answer must use BookFileRowsAtPathStrict instead.
func BookFileRowsAtPath(s BookFilePathLookup, path string) ([]BookFile, error) {
	if path == "" {
		return nil, nil
	}
	rows, err := s.BookFilesAtPath(path)
	if err == nil {
		return rows, nil
	}
	if !errors.Is(err, ErrBookFilesAtPathUnavailable) {
		return nil, err
	}
	// The unfiltered single-row hit: GetBookFileByPath answers nil for a path
	// only a retired row holds, which would read a retired version's file as
	// unowned during the warmup window and let the scanner import it again.
	hit, err := BookFileByPathIncludingRetired(s, path)
	if err != nil {
		return nil, err
	}
	if hit == nil || hit.FilePath != path {
		return nil, nil
	}
	return []BookFile{*hit}, nil
}

// ErrOwnershipLookupIncomplete is returned by BookFileRowsAtPathStrict when the
// complete multi-row lookup is not available. It wraps
// ErrBookFilesAtPathUnavailable, so errors.Is matches either.
var ErrOwnershipLookupIncomplete = errors.New("book_file ownership lookup incomplete (memdb not serving); retry later")

type ownershipIncompleteError struct{ path string }

func (e ownershipIncompleteError) Error() string {
	return ErrOwnershipLookupIncomplete.Error() + ": " + e.path
}

func (e ownershipIncompleteError) Is(target error) bool {
	return target == ErrOwnershipLookupIncomplete || target == ErrBookFilesAtPathUnavailable
}

// BookFileRowsAtPathStrict is BookFileRowsAtPath without the single-row
// fallback, for callers that ACT on the answer -- the organizer before it moves
// a file. During the ~130s memdb warmup after a restart the fallback index
// holds one row per path CRC: a second owner at the same path is invisible and
// a CRC collision can hide the path entirely, so "no other owner" from it is a
// guess. A guess is fine for deciding whether to skip an import (the next scan
// asks again) and not fine for moving a file out from under its owner. Here an
// incomplete lookup is an error wrapping ErrOwnershipLookupIncomplete; the
// caller skips the book and retries on a later pass.
func BookFileRowsAtPathStrict(s BookFilePathLookup, path string) ([]BookFile, error) {
	if path == "" {
		return nil, nil
	}
	rows, err := s.BookFilesAtPath(path)
	if err == nil {
		return rows, nil
	}
	if errors.Is(err, ErrBookFilesAtPathUnavailable) {
		return nil, ownershipIncompleteError{path: path}
	}
	return nil, err
}

// FileClaimLookup is what FileClaimsOfOtherBooks reads.
type FileClaimLookup interface {
	BookFilePathLookup
	GetBookByID(id string) (*Book, error)
}

// FileClaimsOfOtherBooks returns, sorted, the books other than bookID whose
// book_file rows name one of files. It is for callers about to MOVE the files:
// moving one leaves the other book's row at a path that no longer exists. An
// incomplete lookup is an error (see BookFileRowsAtPathStrict).
//
// A soft-deleted book still owns its rows (restore puts the book back with
// them), so its claim counts, UNLESS a live book claims the same file too, in
// which case the live claim is the one that matters. bookID itself is taken to
// be live. A row whose book is gone owns nothing.
func FileClaimsOfOtherBooks(s FileClaimLookup, bookID string, files []string) ([]string, error) {
	type ownerState struct{ exists, softDeleted bool }
	owners := map[string]ownerState{}
	claimed := map[string]bool{}
	for _, f := range files {
		rows, err := BookFileRowsAtPathStrict(s, f)
		if err != nil {
			return nil, fmt.Errorf("cannot check who owns %s before moving it: %w", f, err)
		}
		liveClaim := false
		var live, trashed []string
		for _, r := range rows {
			if r.BookID == bookID {
				liveClaim = true
				continue
			}
			st, known := owners[r.BookID]
			if !known {
				b, err := s.GetBookByID(r.BookID)
				if err != nil {
					return nil, fmt.Errorf("cannot read book %s, which claims %s: %w", r.BookID, f, err)
				}
				st = ownerState{exists: b != nil, softDeleted: b != nil && b.IsSoftDeleted()}
				owners[r.BookID] = st
			}
			switch {
			case !st.exists:
			case st.softDeleted:
				trashed = append(trashed, r.BookID)
			default:
				liveClaim = true
				live = append(live, r.BookID)
			}
		}
		if !liveClaim {
			live = trashed
		}
		for _, id := range live {
			claimed[id] = true
		}
	}
	return sortedKeySet(claimed), nil
}

// FileUseLookup is what OtherBooksUsingFiles reads.
type FileUseLookup interface {
	FileClaimLookup
	LiveBookIDsAtPath(path string) ([]string, error)
}

// OtherBooksUsingFiles is FileClaimsOfOtherBooks plus the live books whose own
// path is one of paths, with or without a book_file row for it.
func OtherBooksUsingFiles(s FileUseLookup, bookID string, paths []string) ([]string, error) {
	ids, err := FileClaimsOfOtherBooks(s, bookID, paths)
	if err != nil {
		return nil, err
	}
	using := map[string]bool{}
	for _, id := range ids {
		using[id] = true
	}
	for _, p := range paths {
		at, err := s.LiveBookIDsAtPath(p)
		if err != nil {
			return nil, fmt.Errorf("cannot check which books sit at %s before moving it: %w", p, err)
		}
		for _, id := range at {
			if id != bookID {
				using[id] = true
			}
		}
	}
	return sortedKeySet(using), nil
}

func sortedKeySet(set map[string]bool) []string {
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
