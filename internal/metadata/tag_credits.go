// file: internal/metadata/tag_credits.go
// guid: 4ac4515b-d344-41c1-98e9-2f2746fc657d

package metadata

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/personname"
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
		if !personname.LooksLikePersonName(p) || anyPerson(authors, p) {
			return "", false
		}
	}
	return composer, true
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

// onlyFolderName reports whether m holds nothing from file itself: a file with
// no tags and no name of its own ("02.mp3") is titled with its folder's name as
// it stands, year, author and rip details included. The folder parser reads that
// name better.
func (m *Metadata) onlyFolderName(file string) bool {
	return m.UsedFilenameFallback && len(m.AllTags) == 0 && m.Title == filepath.Base(filepath.Dir(file))
}
