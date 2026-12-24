// file: internal/metabatch/series_rung.go
// guid: 9437ddb5-c3e9-4d49-9677-cddef0cbc631

package metabatch

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authority"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// minSeriesRungSec is the shortest book the series rung asks for: below an
// hour a row is a piece of a book far more often than a volume.
const minSeriesRungSec = 3600

// peopleSeriesRe is a credit filed as a series ("read by X").
var peopleSeriesRe = regexp.MustCompile(`(?i)^\s*(?:read|narrated|performed|written)\s+by\b`)

// SeriesRungReader is what WithSeriesRung reads.
type SeriesRungReader interface {
	BookFilesGetter
	GetSeriesByID(id int) (*database.Series, error)
}

// WithSeriesRung returns ladder with the series question as its last rung,
// for a book it can tell one volume of: a series, a volume number, a complete
// runtime of an hour or more, and author, the hint the rungs ask with.
//
// Some series are sold with one title on every volume ("The Wraith" for each
// Superhero by Night book), so no stand-in for the volume's own name finds it.
// The search keeps only the volume with the book's number, author and length
// (metafetch.SearchOptions.InSeriesVolume), and the apply gate keeps what it
// finds review-only (metafetch.SearchQuerySourceSeriesVolume): applied whole
// it renames the book to the shared title.
//
// It is asked even when an earlier rung asked the same words (a file loose in
// the series folder): that one was scored on a title no volume has.
//
// It is not asked when the title names another number than the book's.
//
// It is never the primary, so the row's identity does not move. A read fault
// leaves the ladder as it was.
func WithSeriesRung(r SeriesRungReader, book *database.Book, author string, ladder SearchLadder) SearchLadder {
	if r == nil || book == nil || book.SeriesID == nil || len(ladder.Rungs) == 0 || strings.TrimSpace(author) == "" {
		return ladder
	}
	volume := metafetch.SeriesVolume(book)
	if volume == "" {
		return ladder
	}
	// "Volume 13" stored as number 4: one of the two is wrong.
	if n := metadata.DetectVolumeNumber(book.Title); n > 0 && strconv.Itoa(n) != volume {
		return ladder
	}
	s, err := r.GetSeriesByID(*book.SeriesID)
	if err != nil || s == nil || peopleSeriesRe.MatchString(s.Name) {
		return ladder
	}
	name := metafetch.SeriesQuestionName(s.Name)
	key := authority.Fold(name)
	if key == "" || key == authority.Fold(author) {
		return ladder
	}
	rt, err := database.LoadBookRuntime(r, book)
	if err != nil {
		return ladder
	}
	if sec, known := rt.KnownSeconds(); !known || sec < minSeriesRungSec {
		return ladder
	}
	rungs := append([]SearchRung(nil), ladder.Rungs...)
	ladder.Rungs = append(rungs, SearchRung{Title: name, Source: metafetch.SearchQuerySourceSeriesVolume, Volume: volume})
	return ladder
}
