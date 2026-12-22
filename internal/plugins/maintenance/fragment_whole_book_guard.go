// file: internal/plugins/maintenance/fragment_whole_book_guard.go
// guid: 71983127-b777-42ad-9f35-624871acff9f

package maintenance

import (
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
)

// fragSkipWholeBook: the "fragment" is long enough to be a book of its own.
// Being the same audio as a file of a multi-file row does not make it a
// chapter: a row can be an author's whole folder. On prod the row "Logan
// Jacobs" listed 1,253 files, so each of that author's novels proved to be a
// copy of one of its files, and "Blood Mage 2" passed as a chapter because its
// name ends in a number. The runs of 2026-10-08, 2026-10-23 and 2026-12-16
// folded hundreds of whole books away like that. The no-parent groups always
// had this limit; the rows that fold into a parent did not.
const fragSkipWholeBook = "held_whole_book"

// fragSkipAuthorFolder: the parent is named for the author, not for a work, so
// it is the author's folder imported as one book and nothing is a chapter of it.
const fragSkipAuthorFolder = "held_author_folder"

// fragNotAFragment says why c must not be folded into the parent of m, whatever
// the evidence that their audio is the same. skip is "" when it may be.
func fragNotAFragment(lib *fragLibrary, c *fragCandidate, m fragMatch) (skip, why string) {
	size := max(c.File.Size, c.DiskSize, m.Row.Size)
	if w := audioguard.MaybeWholeBook(max(c.File.Duration, m.Row.Duration), size, repairChapterMaxSec()); w != "" {
		return fragSkipWholeBook, fmt.Sprintf("%q %s", c.Book.Title, w)
	}
	p, ok := lib.books[m.Row.BookID]
	if !ok {
		return "", ""
	}
	for _, author := range []string{lib.authorName(p), lib.authorName(c.Book)} {
		if author != "" && folderNamesAuthor(p.Title, author) {
			return fragSkipAuthorFolder, fmt.Sprintf("parent %s is titled %q, the author's name: it is an author's folder, not a book with chapters", m.Row.BookID, p.Title)
		}
	}
	return "", ""
}
