// file: internal/plugins/maintenance/fragment_whole_book_guard.go
// guid: 71983127-b777-42ad-9f35-624871acff9f

package maintenance

import "fmt"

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

// fragUnknownBytesPerSec sizes up a file whose length was never recorded:
// 32 kbps, about the lowest rate speech is sold at. A file that would reach the
// chapter limit at this rate may be a whole book, so it is held. A long
// chapter at a high rate is held too; that costs a look, not a book.
const fragUnknownBytesPerSec = 4000

// fragNotAFragment says why c must not be folded into the parent of m, whatever
// the evidence that their audio is the same. skip is "" when it may be.
func fragNotAFragment(lib *fragLibrary, c *fragCandidate, m fragMatch) (skip, why string) {
	limit := repairChapterMaxSec()
	size := max(c.File.Size, c.DiskSize, m.Row.Size)
	switch sec := max(c.File.Duration, m.Row.Duration); {
	case sec >= limit:
		return fragSkipWholeBook, fmt.Sprintf("%q runs %s, too long for a chapter (limit %s): it may be a whole book", c.Book.Title, fragHours(sec), fragHours(limit))
	case sec <= 0 && size >= int64(limit)*fragUnknownBytesPerSec:
		return fragSkipWholeBook, fmt.Sprintf("%q has no recorded length and is %d MB, so it may be a whole book", c.Book.Title, size/(1024*1024))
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
