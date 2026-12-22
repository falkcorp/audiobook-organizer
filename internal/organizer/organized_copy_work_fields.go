// file: internal/organizer/organized_copy_work_fields.go
// guid: c2bfdc26-122a-46d8-a8da-96d7653b2868

package organizer

import (
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// workFieldSource returns the row an organized copy inherits its work fields
// from: the STORED source row, because the book organize works on is a page
// projection that never carries Description, and may predate an edit (the
// owner hiding the book while its files were being copied). When the stored
// row cannot be read, the projection is used: it carries every other field,
// the audience controls included.
func (orgSvc *Service) workFieldSource(book *database.Book, log logger.Logger) *database.Book {
	stored, err := orgSvc.db.GetBookByID(book.ID)
	if err != nil {
		log.Warn("organize: cannot re-read %s (%s) for its organized copy, using the row as listed (no description): %v", book.Title, book.ID, err)
		return book
	}
	if stored == nil {
		return book
	}
	return stored
}

// inheritWorkFields copies onto an organized copy what its source row says
// about the WORK and about who may see it. The copy becomes the version every
// user sees, so anything left out here is lost from view: until 2026-12-22 a
// hidden or explicit book became visible to everyone once it was organized,
// and a book at 5.5 in its series moved to 5.
//
// Left out on purpose:
//   - what describes the source's own FILE or row: iTunes ids and state, the
//     book signature, scan cache, quarantine, organize and write-back stamps,
//     SourceImportPath, the intro transcription and its parsed names;
//   - MetadataSourceHash, the exact-dedup key: a second live row carrying it
//     would pair the copy with its own source.
func inheritWorkFields(dst, src *database.Book) {
	// SeriesSequence travels with its raw form: the raw one wins only when the
	// two agree, so taking them from different reads could move the book.
	dst.SeriesSequence = src.SeriesSequence
	dst.SeriesPositionRaw = src.SeriesPositionRaw
	dst.SeriesSecondary = src.SeriesSecondary
	dst.SeriesSecondaryPosition = src.SeriesSecondaryPosition

	dst.WorkID = src.WorkID
	dst.Description = src.Description
	dst.Genre = src.Genre
	dst.Subtitle = src.Subtitle
	dst.Abridged = src.Abridged
	dst.PageCount = src.PageCount
	dst.NarratorsJSON = src.NarratorsJSON

	dst.Explicit = src.Explicit
	dst.ExplicitSetBy = src.ExplicitSetBy
	dst.HiddenFromOthers = src.HiddenFromOthers
	dst.SharedWith = slices.Clone(src.SharedWith)

	dst.MetadataReviewStatus = src.MetadataReviewStatus
	dst.MetadataSource = src.MetadataSource

	dst.AudibleRuntimeMin = src.AudibleRuntimeMin
	dst.AudibleRatingOverall = src.AudibleRatingOverall
	dst.AudibleRatingPerformance = src.AudibleRatingPerformance
	dst.AudibleRatingStory = src.AudibleRatingStory
	dst.AudibleRatingCount = src.AudibleRatingCount
	dst.AudibleNumReviews = src.AudibleNumReviews
	dst.GoogleRatingAverage = src.GoogleRatingAverage
	dst.GoogleRatingCount = src.GoogleRatingCount
	dst.UserRatingOverall = src.UserRatingOverall
	dst.UserRatingStory = src.UserRatingStory
	dst.UserRatingPerformance = src.UserRatingPerformance
	dst.UserRatingNotes = src.UserRatingNotes
}
