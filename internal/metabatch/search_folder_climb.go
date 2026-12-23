// file: internal/metabatch/search_folder_climb.go
// guid: 69faf64e-d48a-463f-85b2-64aaf0d053c2

package metabatch

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// climbMinSec is the shortest book whose folder is climbed past. A shorter
// row titled "Disc 5" is one disc of the book the folder above names, and
// no answer for that book fits it.
const climbMinSec = 2 * 60 * 60

// volumeTitleRe is a title that is only a volume's position: "Book 3",
// "Vol. 02". "Part" and "Disc" are left out: they number pieces of one book.
var volumeTitleRe = regexp.MustCompile(`(?i)^(?:book|volume|vol)\.?[\s_\-]*0*(\d{1,3})$`)

// endsInNumberRe: a folder name that already carries a position.
var endsInNumberRe = regexp.MustCompile(`\d\s*$`)

// downloadFolders hold unsorted downloads, never one book.
var downloadFolders = map[string]bool{
	"incomplete": true, "complete": true, "completed": true, "torrents": true, "newbooks": true, "new books": true,
}

// climbEmptyFolder returns the folder above path's work folder when the work
// folder t repeats a title that names no book: a position ("The Paper
// Garden/Book 3") or the book's author ("Mara Quill/The Paper Garden/Mara
// Quill"). One level only.
//
// The folder above is refused when it is, or sits straight under, a library
// or import root (there it is the author's folder), when it is a person, a
// genre or a download folder, and when it names nothing either. A book whose
// length is unknown or under climbMinSec is left alone.
func (j *titleJudge) climbEmptyFolder(path, t string) (string, bool) {
	if !j.folderNamesNoBook(t) || j.totalDurationSec() < climbMinSec {
		return "", false
	}
	dir := filepath.ToSlash(strings.TrimSpace(path))
	if metadata.IsFileExt(filepath.Ext(dir)) {
		dir = filepath.Dir(dir)
	}
	dir = filepath.Clean(dir)
	if strings.TrimSpace(filepath.Base(dir)) != t {
		return "", false // WorkFolderTitle has already skipped a disc folder
	}
	parent := filepath.Dir(dir)
	if j.isRootDir(parent) || j.isRootDir(filepath.Dir(parent)) {
		return "", false
	}
	up, ok := metadata.WorkFolderTitle(parent)
	if !ok || up != strings.TrimSpace(filepath.Base(parent)) {
		return "", false
	}
	if authorname.IsPlaceholderAuthor(up) || authorname.IsGenreFolder(up) || downloadFolders[strings.ToLower(up)] ||
		lastFirstRe.MatchString(up) || j.knownPerson(up) {
		return "", false
	}
	authors, err := j.bookAuthors()
	if err != nil || namesOneOf(authors, up) {
		return "", false
	}
	return up, true
}

// folderNamesNoBook reports whether a work folder's name says nothing about
// which book it holds: a position, a person's name, or the book's own title
// when that is the author's name.
func (j *titleJudge) folderNamesNoBook(t string) bool {
	if metadata.IsUnsearchableTitle(t) || j.namesAPerson(t) {
		return true
	}
	if j.book == nil || authorjunk.FoldKey(t) != authorjunk.FoldKey(j.book.Title) {
		return false
	}
	authors, err := j.bookAuthors()
	return err == nil && namesOneOf(authors, t)
}

func namesOneOf(people []string, name string) bool {
	for _, p := range people {
		if authorjunk.SamePersonName(p, name) {
			return true
		}
	}
	return false
}

// totalDurationSec is the book's whole length in seconds: the sum of its
// present files, or for one file (or none) rowDurationSec. 0 when unknown.
func (j *titleJudge) totalDurationSec() int {
	present := j.presentFiles()
	if len(present) < 2 {
		return j.rowDurationSec()
	}
	total := 0
	for _, f := range present {
		sec, ok := f.DurationSec()
		if !ok {
			continue
		}
		total += trustedDurationSec(sec, f.FileSize)
	}
	return total
}

// withVolume adds the volume the book's own title gives ("Book 3") to the
// folder name that stands in for it: "The Paper Garden Book 3". Without it any
// book of a series fits a folder that names the series. "" when the title
// gives none or the folder has its own number.
func (j *titleJudge) withVolume(folder string) string {
	if j.book == nil || folder == "" || endsInNumberRe.MatchString(folder) {
		return ""
	}
	m := volumeTitleRe.FindStringSubmatch(strings.TrimSpace(j.book.Title))
	if m == nil {
		return ""
	}
	return folder + " Book " + m[1]
}
