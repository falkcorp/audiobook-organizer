// file: internal/organizer/library_copy.go
// guid: f3144b62-7dfb-4ee1-95d2-ea314e1fde3c

package organizer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// LibraryCopyResolver maps a book to the row that holds its place in the
// library. For a protected original (an import or iTunes path) that already has
// a library copy under RootDir it returns that copy; for every other book it
// returns the book itself. A single-book organize never moves the copy's files:
// see CheckLibraryCopyInPlace. ok=false means the book is protected and has no
// usable copy yet, and the caller organizes the original, which creates one.
//
// Production wires metafetch's Service.ExistingLibraryCopyOfFile: the metadata
// apply pipeline's lookup (same root/protected gates, same clean-sibling
// rules), narrowed by IsLibraryCopyOf to a copy of THIS book's file, so the
// organize preview and the organize apply agree on the row and never act on a
// different edition of the book. A resolver must never create anything.
//
// retired is a third answer, non-nil only with ok=false: the book's only
// library copy of its own file is retired (merged away). That is not "no copy
// yet": organizing the original would lay a second organized copy beside the
// merged one's file, so ResolveOrganizeSubject turns it into a
// LibraryCopyRetiredError and the caller refuses.
type LibraryCopyResolver func(book *database.Book) (libraryCopy *database.Book, ok bool, retired *database.Book)

// CheckLibraryCopyInPlace is what a single-book organize, and its preview, do
// with a protected original that resolved to its library copy: nil when the
// copy's files are already where an organize would put them, so there is
// nothing to do, and a *LibraryCopyExistsError otherwise. It only reads.
//
// Organizing the original must not copy it a second time, but it must not move
// the copy either. The copy is another book row, and IsLibraryCopyOf proves only
// what it was made from: the hash it matches on is inherited when the copy is
// made and says nothing about the files its rows name now. Until 2026-12-22 the
// organize renamed the copy in place; on prod, 14 copies held other books'
// audio, and organizing the restored original would have renamed those files.
//
// The in-place test is the in-place organize's own (reOrganizeInPlace and
// reOrganizeMultiFileInPlace): a folder book sits at its target folder, a
// several-file book whose path is one of its files has every present file in
// that folder, and a one-file book is at its target file. A copy whose path is
// not on disk is not in place.
func CheckLibraryCopyInPlace(org *Organizer, original, libraryCopy *database.Book, copyFiles []database.BookFile) error {
	inPlace, err := libraryCopyInPlace(org, libraryCopy, copyFiles)
	if err != nil {
		return fmt.Errorf("compute the organize target of library copy %s: %w", libraryCopy.ID, err)
	}
	if inPlace {
		return nil
	}
	return &LibraryCopyExistsError{BookID: original.ID, CopyID: libraryCopy.ID, CopyPath: libraryCopy.FilePath}
}

func libraryCopyInPlace(org *Organizer, libraryCopy *database.Book, files []database.BookFile) (bool, error) {
	info, err := os.Stat(libraryCopy.FilePath)
	if err != nil {
		return false, nil
	}
	var present []string
	for _, f := range files {
		if !f.Missing && f.FilePath != "" {
			present = append(present, f.FilePath)
		}
	}
	severalFiles := len(present) > 1 && slices.ContainsFunc(present, func(p string) bool { return p != libraryCopy.FilePath })
	if !info.IsDir() && !severalFiles {
		target, err := org.GenerateTargetPath(libraryCopy)
		return err == nil && libraryCopy.FilePath == target, err
	}
	targetDir, err := org.GenerateTargetDirPath(libraryCopy)
	if err != nil {
		return false, err
	}
	if info.IsDir() {
		return libraryCopy.FilePath == targetDir, nil
	}
	return !slices.ContainsFunc(present, func(p string) bool { return filepath.Dir(p) != targetDir }), nil
}

// ResolveOrganizeSubject applies resolve to book and returns the row to
// organize. A nil resolver, ok=false, or a nil copy all mean "the book
// itself": organizing the original is exactly what happened before resolvers
// existed, and for a protected book with no copy it is what makes one.
//
// The exception is a book whose only library copy is retired: the error is a
// *LibraryCopyRetiredError, and the returned row is still book, so a caller
// that only wants the lock set (the batch organize, which acts on the original
// either way) can use it and ignore the error. A caller that organizes must
// refuse.
func ResolveOrganizeSubject(resolve LibraryCopyResolver, book *database.Book) (*database.Book, error) {
	if resolve == nil || book == nil {
		return book, nil
	}
	target, ok, retired := resolve(book)
	if retired != nil {
		return book, &LibraryCopyRetiredError{BookID: book.ID, CopyID: retired.ID, CopyPath: retired.FilePath}
	}
	if !ok || target == nil {
		return book, nil
	}
	return target, nil
}

// SameVersionGroup reports whether a and b are versions of one book: both
// carry the same non-empty VersionGroupID. It is the test the dedup engine's
// version_group_same suppressor applies (dedup.PairEligibility, and the file
// hash check in dedup's engine), so the organizer and the dedup queue agree
// on which same-content pairs are not duplicates.
func SameVersionGroup(a, b *database.Book) bool {
	if a == nil || b == nil || a.VersionGroupID == nil || b.VersionGroupID == nil {
		return false
	}
	return *a.VersionGroupID != "" && *a.VersionGroupID == *b.VersionGroupID
}

// IsLibraryCopyOf reports whether candidate is a library copy of original's
// OWN file -- not merely another version of the same book. A version group
// can hold several editions (an iTunes m4b and an mp3 rip, say); organizing
// the m4b must never act on the mp3 edition just because it is the group's
// clean member under RootDir.
//
// The test is content identity. original's identities are its FileHash (a
// protected original's file is never rewritten, so this is stable) and its
// OriginalFileHash. candidate's are FileHash, OriginalFileHash and
// OrganizedFileHash. They match when the two sets share a non-empty value.
// The extra candidate fields matter because a library copy's FileHash does
// NOT stay equal to the original's: CreateOrganizedVersion sets it (via
// ApplyOrganizedFileMetadata) to the hash of the freshly copied bytes, but
// the copy's tags are then written, and the next scan re-hashes the file and
// overwrites FileHash (applyScannerFields). OrganizedFileHash (the hash at
// organize time) and OriginalFileHash (inherited from the original and
// preserved by every rescan) still carry the original's content hash.
func IsLibraryCopyOf(original, candidate *database.Book) bool {
	if original == nil || candidate == nil {
		return false
	}
	var ids []string
	for _, h := range []*string{original.FileHash, original.OriginalFileHash} {
		if h != nil && *h != "" {
			ids = append(ids, *h)
		}
	}
	for _, h := range []*string{candidate.FileHash, candidate.OriginalFileHash, candidate.OrganizedFileHash} {
		if h == nil || *h == "" {
			continue
		}
		if slices.Contains(ids, *h) {
			return true
		}
	}
	return false
}

// CollisionLibraryCopyExists is the category of a LibraryCopyExistsError: the
// batch organize's skip (Stats Collisions, organize_skipped change rows) and the
// single-book organize's and preview's 409.
const CollisionLibraryCopyExists = "library_copy_exists"

// CollisionLibraryCopyRetired is the 409 category of a single-book organize or
// preview refused because the book's only library copy was merged away.
const CollisionLibraryCopyRetired = "library_copy_retired"

// ErrLibraryCopyRetired is the sentinel LibraryCopyRetiredError unwraps to.
var ErrLibraryCopyRetired = errors.New("organize: book's only library copy is retired")

// LibraryCopyRetiredError is a single-book organize or preview declining to
// copy a book whose only library copy of its own file was merged away. The
// merged row's file is still on disk, so a second copy would sit beside it.
// Nothing is written. The owner revives or un-merges CopyID first (the merge
// is undone, then the copy is a live library copy again), or deletes it.
type LibraryCopyRetiredError struct {
	BookID   string
	CopyID   string
	CopyPath string
}

func (e *LibraryCopyRetiredError) Error() string {
	return fmt.Sprintf("organize: book %s's only library copy, book %s at %s, was merged away; revive or un-merge it first (a second copy would sit beside it)", e.BookID, e.CopyID, e.CopyPath)
}

func (e *LibraryCopyRetiredError) Unwrap() error { return ErrLibraryCopyRetired }

// ErrLibraryCopyExists is the sentinel LibraryCopyExistsError unwraps to.
var ErrLibraryCopyExists = errors.New("organize: book already has a library copy")

// LibraryCopyExistsError is an organize declining a book that already has a
// library copy under RootDir as another version of the same book. Two callers
// return it: Organizer.OrganizeBook, for a same-hash twin in the same version
// group, and CheckLibraryCopyInPlace, for a resolved copy that is not at its
// organize target. It is a refusal, not a duplicate:
// no collision hook fires. The caller should organize CopyID instead. Before
// 2026-09-30 this case was reported as "duplicate file already organized",
// fired the collision hook, and filed a dedup candidate pairing the book with
// its own copy.
type LibraryCopyExistsError struct {
	BookID   string
	CopyID   string
	CopyPath string
}

func (e *LibraryCopyExistsError) Error() string {
	return fmt.Sprintf("organize: book %s already has a library copy (book %s) at %s; organize the copy instead", e.BookID, e.CopyID, e.CopyPath)
}

func (e *LibraryCopyExistsError) Unwrap() error { return ErrLibraryCopyExists }

// DuplicateFileError refuses to organize a book whose bytes another library
// book already holds: it would put a second copy of them in the library.
type DuplicateFileError struct {
	BookID         string
	DuplicateID    string
	DuplicateTitle string
	DuplicatePath  string
}

func (e *DuplicateFileError) Error() string {
	return fmt.Sprintf("duplicate file already organized at: %s (%q, book %s)", e.DuplicatePath, e.DuplicateTitle, e.DuplicateID)
}
