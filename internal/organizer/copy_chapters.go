// file: internal/organizer/copy_chapters.go
// guid: cd313f41-5213-4c2a-a376-8fffa9cc48ed

package organizer

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// chapterCarrier is the store capability copyChapters needs. The methods are on
// the concrete store, not on Store.
type chapterCarrier interface {
	GetChaptersForBook(bookID string) ([]database.Chapter, error)
	SaveChaptersForBook(bookID string, chapters []database.Chapter) error
}

var _ chapterCarrier = (*database.PebbleStore)(nil)

// copyChapters gives the organized copy the source's chapter set. The scan saves
// a book's chapters on the row it creates, which organize then hides behind the
// copy, so a new single-file book was shown as one chapter as long as the book.
//
// sameFiles says the copy has a row for every file of the source. A set times
// chapters against all of the files, so a copy that lacks some gets none. A set
// built as one chapter per file is not copied either: readers build that one
// from the copy's own rows.
//
// A failure is logged, never fatal: the audio and its rows are in place, and
// chapters-backfill can still read the set from the file.
func (orgSvc *Service) copyChapters(sourceID, copyID string, sameFiles bool, log logger.Logger) {
	if !sameFiles {
		return
	}
	store, ok := database.AsCapability[chapterCarrier](orgSvc.db)
	if !ok {
		log.Warn("organize: store cannot carry chapters; the organized copy %s of %s has none", copyID, sourceID)
		return
	}
	chapters, err := store.GetChaptersForBook(sourceID)
	if err != nil {
		log.Warn("organize: cannot read the chapters of %s, the organized copy %s has none: %v", sourceID, copyID, err)
		return
	}
	if len(chapters) == 0 || database.ChapterSetSource(chapters) == chaptersource.Synthesized {
		return
	}
	if err := store.SaveChaptersForBook(copyID, database.LegacyChapterCopy(chapters)); err != nil {
		log.Warn("organize: cannot save the chapters of %s on its organized copy %s: %v", sourceID, copyID, err)
	}
}
