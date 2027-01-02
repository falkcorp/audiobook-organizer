// file: internal/metadata/tag_credits.go
// guid: 4ac4515b-d344-41c1-98e9-2f2746fc657d

package metadata

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/dhowden/tag"
	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/titleutil"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// creditedNarrator is the narrator of a file without a narrator tag: the artist
// where the album artist is the author, else the composer. Rippers also put the
// series or the title in the artist tag, and the author in the composer tag:
// those name no narrator. It reads m's author, title, album and series.
func (m *Metadata) creditedNarrator(artist, composer string) (name string, fromComposer bool) {
	if artist != "" && artist != m.Artist && !m.namesTheWork(artist) {
		return artist, false
	}
	if composer == "" || m.Artist == "" || m.namesTheWork(composer) {
		return "", false
	}
	authors := util.SplitCreditNames(m.Artist)
	for _, p := range util.SplitCreditNames(composer) {
		// "Writer, Ann" is how rippers file an author, never a narrator.
		if strings.Contains(p, ",") || !personname.LooksLikePersonName(p) || namesCompany(p) || anyPerson(authors, p) {
			return "", false
		}
	}
	return composer, true
}

// companyWords mark a studio or label in a credit beside the ones authorjunk
// knows: "Graphic Audio LLC.", "Harbour Books on Tape".
var companyWords = map[string]bool{
	"audio": true, "audiobook": true, "audiobooks": true, "books": true, "drama": true,
	"entertainment": true, "graphicaudio": true, "inc": true, "library": true, "llc": true,
	"ltd": true, "media": true, "press": true, "production": true, "productions": true, "publishers": true,
	"publishing": true, "radio": true, "records": true, "studio": true, "studios": true, "theater": true, "theatre": true,
}

func namesCompany(name string) bool {
	if personname.IsProductionCompany(name) || authorjunk.ClassifyName(name).Junk() {
		return true
	}
	for w := range strings.FieldsSeq(authorjunk.Normalize(name)) {
		if companyWords[w] {
			return true
		}
	}
	return false
}

// NeedsLibrary reports whether CheckWithLibrary has anything to check.
func (m *Metadata) NeedsLibrary(file string) bool {
	return m.NarratorFromComposer || m.hasNoBookTags() && (m.Artist != "" || fullerFolderName(m.Title, filepath.Dir(file)) != "")
}

// CheckWithLibrary corrects what the tags and name of file alone got wrong and
// the library knows: an author taken for the narrator, and the name of a series
// taken for the title or, as the folder above the book, for its author.
func (m *Metadata) CheckWithLibrary(ev NameEvidence, file string) {
	m.checkComposerNarrator(ev)
	if m.hasNoBookTags() {
		if ev.IsSeriesName(m.Artist) {
			m.Artist = ""
		}
		if t := ev.titleOfSeriesFile(m.Title, filepath.Dir(file)); t != "" {
			m.Title = t
		}
	}
}

// fileNumberRe is a file's number before or behind its name: "01 - Lantern
// Files", "Lantern Files 01".
var fileNumberRe = regexp.MustCompile(`^\d{1,3}\s*[-–._ ]\s*|[\s_(-]+\d{1,3}\)?$`)

func withoutFileNumber(title string) string {
	return strings.TrimSpace(fileNumberRe.ReplaceAllString(titleutil.StripChapterSuffix(title), ""))
}

// fullerFolderName is dir's own name when it holds title and more: "Lantern Files
// - Low Tide" for "Lantern Files 01". Else it is "".
func fullerFolderName(title, dir string) string {
	folder, title := filepath.Base(dir), strings.ToLower(withoutFileNumber(title))
	if title == "" || !strings.Contains(strings.ToLower(folder), title) || strings.EqualFold(withoutFileNumber(folder), title) {
		return ""
	}
	return folder
}

// titleOfSeriesFolder is the name of dir when that is three fields or more, one
// of them a series and title another: "Lantern Files - Harbour Wing - Low Tide"
// does not say which field is the title, so the whole is kept. Else it is "". A
// year in front tells the fields apart.
func (ev NameEvidence) titleOfSeriesFolder(title, dir string) string {
	folder := filepath.Base(dir)
	f := splitDashFields(folder)
	if f.n() < 3 || leadingYearSegRe.MatchString(f.segs[0]) || !slices.ContainsFunc(f.segs, ev.IsSeriesName) ||
		!slices.ContainsFunc(f.segs, func(s string) bool { return strings.EqualFold(s, title) }) {
		return ""
	}
	return folder
}

// titleOfSeriesFile is the title of an untagged book in dir whose files are
// named only for its series: the folder's name, if that says more. Else "".
func (ev NameEvidence) titleOfSeriesFile(title, dir string) string {
	if !ev.IsSeriesName(withoutFileNumber(title)) {
		return ""
	}
	return fullerFolderName(title, dir)
}

func (m *Metadata) hasNoBookTags() bool {
	return m.untagged || m.UsedFilenameFallback && len(m.AllTags) == 0
}

// checkComposerNarrator drops a narrator read from the composer tag when the
// library knows every name in it better as an author: the file's author tags
// then hold the series or the publisher, and the composer the author.
func (m *Metadata) checkComposerNarrator(ev NameEvidence) {
	if !m.NarratorFromComposer || ev.IsRatherAuthor == nil {
		return
	}
	for _, p := range util.SplitCreditNames(m.Narrator) {
		if !ev.IsRatherAuthor(p) {
			return
		}
	}
	m.Narrator, m.NarratorFromComposer = "", false
}

// namesTheWork reports whether v is the book's title, album, series or grouping,
// a leading article aside.
func (m *Metadata) namesTheWork(v string) bool {
	for _, w := range []string{m.Title, m.Album, m.Series, m.Grouping} {
		if w != "" && strings.EqualFold(withoutArticle(withoutEdition(v)), withoutArticle(withoutEdition(w))) {
			return true
		}
	}
	return false
}

// partNumber reads a series number tag: "29", "029" or "29.0".
func partNumber(v string) (int, bool) {
	v, frac, _ := strings.Cut(strings.TrimSpace(v), ".")
	n, err := strconv.Atoi(v)
	return n, err == nil && n > 0 && strings.Trim(frac, "0") == ""
}

// setOfBooksRe matches a name for several books in one: "... Omnibus",
// "... Box Set", "... Books 1-3".
var setOfBooksRe = regexp.MustCompile(`(?i)\b(?:omnibus|box(?:ed)?[\s-]*set|complete\s+(?:series|trilogy|duology|saga|collection))\b`)

// bookRangeRe matches "Books 1-3", "Vols. 1 & 2", "Book 1-3", "Series 1-4" or "Omnibus
// (1-3)". After a single "Book" a spaced dash begins a title: "Book 1 - 13
// Ghosts". "Parts 1-3" is left out: those are often one book's.
var bookRangeRe = regexp.MustCompile(`(?i)\b(?:(?:books|vols|volumes)\.?\s*(\d+)\s*(?:-|–|to|thru|through|&|and)\s*(\d+)|` +
	`(?:book|vol|volume|series|trilogy|saga|omnibus)\.?[\s(]*(\d+)[-–](\d+))\b`)

// NamesSetOfBooks reports whether name is for several books in one. No single
// number is such a book's place in its series.
func NamesSetOfBooks(name string) bool {
	return setOfBooksRe.MatchString(strings.ReplaceAll(name, "_", " ")) || namesBookRange(name)
}

// namesBookRange reports whether name says which books a set holds. The second
// number must be the larger: "Book 2-01" is file 1 of book 2.
func namesBookRange(name string) bool {
	for _, m := range bookRangeRe.FindAllStringSubmatch(strings.ReplaceAll(name, "_", " "), -1) {
		first, _ := strconv.Atoi(m[1] + m[3])
		last, _ := strconv.Atoi(m[2] + m[4])
		if last > first {
			return true
		}
	}
	return false
}

// namesASetOfBooks reports whether the title or album names several books. The
// number tag of such a file is its first book's, or its own among the sets.
func (m *Metadata) namesASetOfBooks() bool {
	return NamesSetOfBooks(m.Title) || NamesSetOfBooks(m.Album)
}

// dropSetNumber removes the number of a file whose title or album says which
// books it holds, and one that a set's file gave only in its names.
func (m *Metadata) dropSetNumber() {
	if namesBookRange(m.Title) || namesBookRange(m.Album) || !m.SeriesIndexTagged && m.namesASetOfBooks() {
		m.SeriesIndex, m.SeriesIndexTagged = 0, false
	}
}

// technicalTags say how a file was made or where it stands in its book, and
// nothing about the book itself.
var technicalTags = map[string]bool{
	"tsse": true, "tss": true, "tenc": true, "ten": true, "tlen": true, "tle": true, "tden": true, "tdtg": true, "tflt": true,
	"encoder": true, "encoded_by": true, "encoded-by": true, "encodedby": true, "encoding": true, "encoder_settings": true,
	"encodersettings": true, "encodingtime": true, "major_brand": true, "minor_version": true, "compatible_brands": true,
	"creation_time": true, "handler_name": true, "vendor_id": true, "itunsmpb": true, "itunnorm": true, "length": true,
	"trck": true, "trk": true, "tpos": true, "tpa": true, "track": true, "tracknumber": true, "disc": true, "discnumber": true,
	"tempo": true, "compilation": true, "tcmp": true, "tcp": true, "vendor": true,
}

// onlyTechnicalTags reports whether raw has no tag about the book.
func onlyTechnicalTags(raw map[string]any) bool {
	for k, v := range raw {
		name := k
		if c, ok := v.(*tag.Comm); ok && c != nil && c.Description != "" {
			name = c.Description
		}
		if !technicalTags[strings.ToLower(name)] && normalizeRawTagValue(v) != "" {
			return false
		}
	}
	return true
}

// readUntagged names a file without tags about its book, whose own name is only
// a place in it ("02.mp3"), as one without any tags: by its folder. What the
// technical tags say is kept.
func (m *Metadata) readUntagged(file string) {
	if !m.untagged || !isGenericTitle(m.Title) {
		return
	}
	f := extractFromFilename(file)
	m.Title, m.Artist, m.Series, m.SeriesIndex, m.SeriesGuessed = f.Title, f.Artist, f.Series, f.SeriesIndex, f.Series != ""
}

// fileVolumeRe is a whole number after a marker only a series uses. "Part 1" and
// "Disc 1" may be a piece of the book, and "Book 8.5" is no whole number.
var fileVolumeRe = regexp.MustCompile(`(?i)(?:\b(?:book|bk|vol(?:ume)?)\.?\s*|#)(\d{1,3})(\.\d|\d)?`)

// fileVolume is the series number in the name of a file whose tags give all but
// that number, or 0 when the name has none or gives several.
func fileVolume(file string) int {
	name := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	m := fileVolumeRe.FindAllStringSubmatch(name, 2)
	if len(m) != 1 || m[0][2] != "" || NamesSetOfBooks(name) {
		return 0
	}
	n, _ := strconv.Atoi(m[0][1])
	return n
}

// onlyFolderName reports whether m holds nothing from file itself: a file with
// no tags and no name of its own ("02.mp3") is titled with its folder's name as
// it stands, year, author and rip details included. The folder parser reads that
// name better, save for three fields without a year: "Star Wars - X-Wing - Solo
// Command" may be series or author in any place, and then the whole is kept.
func (m *Metadata) onlyFolderName(file string) bool {
	if !m.UsedFilenameFallback || !m.hasNoBookTags() || m.Title != filepath.Base(filepath.Dir(file)) {
		return false
	}
	f := splitDashFields(m.Title)
	return f.n() < 3 || leadingYearSegRe.MatchString(f.segs[0])
}
