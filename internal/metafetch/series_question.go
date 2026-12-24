// file: internal/metafetch/series_question.go
// guid: 0626b7ff-729d-4234-a5e5-df4a9ee1ba76
//
// The series question of the per-book search dialog. Audible files some
// series under one title for every volume ("The Wraith" for each Superhero by
// Night book), so a volume's own name finds nothing there however right it is.
// A person searching is then answered with the series instead, and the
// book's number and runtime pick the volume out of it.

package metafetch

import (
	"context"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

const (
	// seriesQuestionBase is the least base score of an answer in the series
	// asked for: its title need not share a word with the question.
	seriesQuestionBase = 0.5
	// seriesRuntimeBoost ranks the volume that runs as long as the book
	// (positionOverrideTolerance) above its siblings.
	seriesRuntimeBoost = 1.5
)

// seriesWordRe is the word "Series" a library's series row ends in and a
// provider's series name does not ("Superhero by Night Series").
var seriesWordRe = regexp.MustCompile(`(?i)[\s,:-]+series\s*$`)

// seriesQuestionName is the series name to ask providers for.
func seriesQuestionName(name string) string {
	name = strings.TrimSpace(name)
	if s := strings.TrimSpace(seriesWordRe.ReplaceAllString(name, "")); s != "" {
		return s
	}
	return name
}

// searchWithSeries is a search with SearchOptions.SeriesQuestion set. A
// series typed with no title is what is asked: the title box was emptied, so
// the book's own title must not stand in for it. Any other search that every
// provider answered with nothing is asked again by the series typed, else the
// book's own.
func (mfs *Service) searchWithSeries(ctx context.Context, id, query, author, narrator, series string, opts SearchOptions) (*SearchMetadataResponse, error) {
	name := seriesQuestionName(series)
	bySeries := func() (*SearchMetadataResponse, error) {
		seriesOpts := opts
		seriesOpts.inSeries = name
		resp, err := mfs.searchMetadataForBook(ctx, nil, id, name, author, narrator, name, seriesOpts)
		if resp != nil {
			resp.SearchedSeries = name
		}
		return resp, err
	}
	if strings.TrimSpace(query) == "" && name != "" {
		return bySeries()
	}
	resp, err := mfs.searchMetadataForBook(ctx, nil, id, query, author, narrator, series, opts)
	if err != nil || len(resp.Results) > 0 || len(resp.SourcesAnswered) == 0 || isIdentifierQuery(query) {
		return resp, err
	}
	if name == "" {
		name = mfs.bookSeriesName(id)
	}
	if name == "" {
		return resp, nil
	}
	// A failed second question leaves the first one's answer standing.
	if again, aerr := bySeries(); aerr == nil && len(again.Results) > 0 {
		return again, nil
	}
	return resp, nil
}

// isbnQueryRe is an ISBN as canonicalISBN writes it.
var isbnQueryRe = regexp.MustCompile(`^97[89]\d{10}$`)

// isIdentifierQuery reports whether query is an ASIN or an ISBN: it names one
// product, so its series is no answer to it.
func isIdentifierQuery(query string) bool {
	return metadata.ASINQuery(query) != "" || isbnQueryRe.MatchString(canonicalISBN(query))
}

// bookSeriesName is the name of the book's series row, as asked, or "".
func (mfs *Service) bookSeriesName(id string) string {
	book, err := mfs.db.GetBookByID(id)
	if err != nil || book == nil || book.SeriesID == nil {
		return ""
	}
	s, err := mfs.db.GetSeriesByID(*book.SeriesID)
	if err != nil || s == nil {
		return ""
	}
	return seriesQuestionName(s.Name)
}

// answersSeries reports whether r belongs to the series name.
func answersSeries(r metadata.BookMetadata, name string) bool {
	want := authorjunk.FoldKey(name)
	if want == "" {
		return false
	}
	for _, s := range []string{r.Series, r.SeriesSecondary} {
		s, _ = splitCandidateSeries(s, "", r.Title)
		if authorjunk.FoldKey(seriesQuestionName(s)) == want {
			return true
		}
	}
	return false
}

// seriesVolume is the book's number in its series: the stored one, else the
// number written in front of the title in its file or folder name
// ("05 Apex Predator.m4b"). "" when neither names one.
func seriesVolume(book *database.Book) string {
	if book.SeriesSequence != nil && *book.SeriesSequence > 0 {
		return strconv.Itoa(*book.SeriesSequence)
	}
	title := strings.ToLower(strings.TrimSpace(book.Title))
	if title == "" {
		return ""
	}
	base := strings.ToLower(filepath.Base(filepath.ToSlash(book.FilePath)))
	i := strings.Index(base, title)
	if i <= 0 {
		return ""
	}
	m := volumeBeforeTitleRe.FindStringSubmatch(base[:i])
	if m == nil {
		return ""
	}
	return normPosition(m[1])
}

// volumeBeforeTitleRe: a one- to three-digit number right before the title,
// with only separators between ("05 ", "Book 5 - ", "[05] ").
var volumeBeforeTitleRe = regexp.MustCompile(`(?:^|[^\d.])(\d{1,3}(?:\.\d+)?)[\s\])._:–—-]*$`)

// scoreSeriesAnswer ranks an answer to the series question by what tells the
// volumes of one series apart: the number and the runtime.
func scoreSeriesAnswer(rec *scoreRecorder, r metadata.BookMetadata, volume string, runtime localRuntime) {
	_, pos := splitCandidateSeries(r.Series, r.SeriesPosition, r.Title)
	if volume != "" && normPosition(pos) == volume {
		rec.mul("series_volume", "Same number in the series", scoringKnobs().SeriesNumberExactBoost,
			"The result's number in the series is the book's.")
	}
	if runtime.Sec > 0 && r.DurationSec > 0 && durationDeltaRatio(runtime.Sec, r.DurationSec) <= positionOverrideTolerance {
		rec.mul("series_runtime", "Same length", seriesRuntimeBoost,
			"The result runs within 2% of the book's length.")
	}
}
