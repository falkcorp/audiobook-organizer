// file: internal/metadata/guessed_series.go
// guid: 193afb8e-a6ab-4c9d-8219-cfe2121b1901
//
// Series for a book whose tags name none: what may be kept of the guess taken
// from its album or title, and what a numbered folder says (issue #6018).

package metadata

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/falkcorp/audiobook-organizer/internal/authorname"
)

var (
	// editionEndRe is an edition note behind a name: "(Unabridged)",
	// ", Abridged Edition", "[Audiobook]".
	editionEndRe = regexp.MustCompile(`(?i)\s*[,:\-–—]?\s*[(\[]?\s*\b(?:(?:un)?abridged(?:\s+(?:edition|version|audio\s?book))?|audio\s?book|audio\s+edition)\s*[)\]]?\s*$`)
	// endDigitsRe is the number a name ends in.
	endDigitsRe = regexp.MustCompile(`\d+$`)
	// numberedNameRe is a book's place in its series in front of its name:
	// "24 - Night Falls", "3. Night Falls", "07.5 Night Falls". A number with
	// only a space behind it counts when it is zero-padded or has a fraction:
	// "12 Rules" is a title.
	numberedNameRe = regexp.MustCompile(`^#?(?:(\d{1,3}(?:\.\d+)?)(?:\s+[-–—]\s+|\s*[.)\]]\s+)|(0\d{1,2}(?:\.\d+)?|\d{1,3}\.\d+)\s+)(.*\pL.*)$`)
)

// maxBareGuess is the largest number that is read as a volume when only the
// end of a title shows it: "Fahrenheit 451" is no volume 451.
const maxBareGuess = 99

// withoutEdition is name without an edition note at its end, or name when
// nothing else is left.
func withoutEdition(name string) string {
	n := NormalizeNameText(name)
	if s := strings.TrimSpace(editionEndRe.ReplaceAllString(n, "")); s != "" {
		return s
	}
	return n
}

// NamesNoSeries reports a guessed series that is only a number, a place in the
// book ("01", "Track 3", "Chapter 12": the name of a file without a title tag)
// or a place in a series ("Book 16.2"). A series tag that says "86" is not
// guessed and is kept.
func NamesNoSeries(guess string) bool {
	_, place := volumeOnly(guess)
	return place || !hasLetter(guess) || IsChapterOnlyTitle(guess)
}

// SameBookName reports whether a and b are one book's name, apart from upper
// and lower case and an edition note such as "(Unabridged)".
func SameBookName(a, b string) bool {
	return strings.EqualFold(withoutEdition(a), withoutEdition(b))
}

// SeriesApartFrom is m's series and the book's number in it. A series that was
// only guessed and is title, the book's own, is no series: what is left of it
// is the name in front of a volume number ("Example 24"), or nothing. A series
// tag that repeats the title is kept: a first book often gives its series its
// name.
func (m *Metadata) SeriesApartFrom(title string) (string, int) {
	if !m.SeriesGuessed || !SameBookName(m.Series, title) {
		return m.Series, m.SeriesIndex
	}
	name := withoutEdition(m.Series)
	sp, ok := SplitSeriesPosition(name)
	if !ok || sp.PartOfBook || IsJunkSeriesBase(sp.Base) {
		return "", m.SeriesIndex
	}
	if !sp.Explicit && (sp.Shape != ShapeTrailingBare || sp.Position > maxBareGuess ||
		bareNumberIsNotAPosition(sp.Base, endDigitsRe.FindString(name))) {
		return "", m.SeriesIndex
	}
	return sp.Base, sp.Position
}

// NumberedFolder is what the folder of a book in a series says: the folder is
// named "<number> - <title>" and lies in the series' own folder.
type NumberedFolder struct {
	Series, Title string
	Position      int
}

// ReadNumberedFolder reads bookDir as a numbered folder of a series by one of
// authors. The folder above is taken for the series only when the author is
// named beside it: "<author>/<series>/24 - <title>" or
// "<author> - <series>/24 - <title>". Folders that name nothing ("Audiobooks")
// may lie between.
func ReadNumberedFolder(bookDir string, authors []string) (NumberedFolder, bool) {
	var none NumberedFolder
	segs := splitPathSegments(bookDir)
	if len(segs) < 2 || segs[len(segs)-1] != filepath.Base(bookDir) {
		return none, false
	}
	m := numberedNameRe.FindStringSubmatch(NormalizeNameText(segs[len(segs)-1]))
	if m == nil {
		return none, false
	}
	pos, err := strconv.Atoi(strings.Split(m[1]+m[2], ".")[0])
	if err != nil || pos <= 0 {
		return none, false
	}
	above := segs[:len(segs)-1]
	for len(above) > 0 && IsGenericDirName(above[len(above)-1]) {
		above = above[:len(above)-1]
	}
	if len(above) == 0 {
		return none, false
	}
	series := strings.TrimSpace(above[len(above)-1])
	if lead, rest, ok := strings.Cut(series, " - "); ok && folderNamesAuthor(authors, lead) {
		series = strings.TrimSpace(rest)
	} else if len(above) < 2 || !folderNamesAuthor(authors, above[len(above)-2]) {
		return none, false
	}
	title := strings.TrimSpace(m[3])
	if !hasLetter(series) || anyPerson(authors, series) || authorname.IsPlaceholderAuthor(series) ||
		IsJunkSeriesBase(series) || SameBookName(series, title) {
		return none, false
	}
	return NumberedFolder{Series: series, Title: title, Position: pos}, true
}

// folderNamesAuthor reports whether folder is the folder of one of authors: the
// author's name, or a longer form of it that holds every word of a name of two
// or more ("Eve Rowan Pell" for Rowan Pell, "Ann Writer & Bo Pell" for Ann
// Writer).
func folderNamesAuthor(authors []string, folder string) bool {
	if anyPerson(authors, folder) {
		return true
	}
	words := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(NormalizeNameText(s)), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsMark(r) })
	}
	in := words(folder)
	for _, a := range authors {
		name := words(a)
		if len(name) < 2 || authorname.IsPlaceholderAuthor(a) {
			continue
		}
		if !slices.ContainsFunc(name, func(w string) bool { return !slices.Contains(in, w) }) {
			return true
		}
	}
	return false
}

// NumbersAlbumTitle reports whether title is only the album tag's
// "<series> <number>" for the book f names, so that f.Title is its real name.
func (f NumberedFolder) NumbersAlbumTitle(tag *Metadata, title string) bool {
	if tag == nil || !tag.SeriesGuessed || !SameBookName(title, tag.Album) || IsUnsearchableTitle(f.Title) {
		return false
	}
	sp, ok := SplitSeriesPosition(withoutEdition(title))
	return ok && !sp.PartOfBook && sp.Position == f.Position &&
		(sp.Shape == ShapeTrailingBare || sp.Shape == ShapeTrailingKeyword)
}
