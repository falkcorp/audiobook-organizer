// file: internal/chaptershape/chaptershape.go
// guid: 5d1f7c2a-8e43-4b69-a0d5-2c9e61b4f873

// Package chaptershape recognises the "one chapter per folder" layout:
//
//	<Book>/<Book> - 1/file
//	<Book>/<Book> - 2/file
//	...
//
// The scanner groups files per leaf directory, so this layout yields one
// single-file book row per chapter. Two callers need to agree on what the
// shape is: the scanner's coalesceShatteredSiblings (which merges the rows)
// and organize (which must not move such a chapter out of its folder: the
// folder name is the only place its chapter number lives, because a
// single-file row has no track and the default file pattern drops " - NN").
//
// The precision guard is the one maintenance.fs-regroup-xml validated in
// production: the chapter prefix must appear in the parent folder's name.
// That excludes flat dumps (`abooks/Throne of Jade 01/...`) and series volumes
// (`Author/Series - 3/file`).
package chaptershape

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// dirRe matches a chapter folder basename "<prefix> - <number>". Mirrors
// itunesservice.chapterDirRe.
var dirRe = regexp.MustCompile(`^(.*) - (\d+)$`)

// Parts returns the book folder (the chapter folder's parent), the book-title
// prefix and the chapter number for a file inside a "<prefix> - N" folder.
// ok is false when fp's folder does not have that shape. It does not apply
// the prefix-in-parent guard; see IsChapterFolderFile.
func Parts(fp string) (parent, prefix string, num int, ok bool) {
	chapterDir := filepath.Dir(fp)
	m := dirRe.FindStringSubmatch(filepath.Base(chapterDir))
	if m == nil || strings.TrimSpace(m[1]) == "" {
		return "", "", 0, false
	}
	n, err := strconv.Atoi(m[2])
	if err != nil {
		return "", "", 0, false
	}
	return filepath.Dir(chapterDir), strings.TrimSpace(m[1]), n, true
}

// NormPrefix lowercases and keeps only letters and digits, in any script.
//
// It deliberately differs from itunesservice.normTitle, which keeps only ASCII
// a-z0-9. With the ASCII rule every non-Latin title normalises to "", so
// PrefixInParent rejected `Сияние/Сияние - 1/58.MP3`: organize then moved each
// chapter of that book to one shared target and renamed the rest to `_copyN`,
// and the scanner stopped coalescing its chapters. Unicode letters and digits
// keep the guard's meaning (the book folder is named after the book) for every
// script. A prefix with no letters or digits at all still normalises to "".
//
// The string is put in NFC first. A decomposed accent (U+0301) is not a letter,
// so without it "Café" in one folder and "Café" in the other normalise to
// "café" and "cafe", and the guard fails. macOS file systems and some copy tools
// hand back decomposed names, so the two folder names can differ in form.
func NormPrefix(s string) string {
	var b strings.Builder
	for _, r := range norm.NFC.String(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// PrefixInParent is the precision guard: the book folder must be named after
// the book. A prefix that normalises to nothing never passes.
func PrefixInParent(parent, prefix string) bool {
	p := NormPrefix(prefix)
	return p != "" && strings.Contains(NormPrefix(filepath.Base(parent)), p)
}

// IsChapterFolderFile reports whether fp is a file inside a chapter folder of
// a book laid out one chapter per folder: Parts matches AND the guard holds.
// It decides from the path alone, so the answer does not depend on which
// other books are being looked at in the same batch.
func IsChapterFolderFile(fp string) (parent, prefix string, ok bool) {
	parent, prefix, _, ok = Parts(fp)
	if !ok || !PrefixInParent(parent, prefix) {
		return "", "", false
	}
	return parent, prefix, true
}

// discFolderRe matches a disc folder name: "CD1", "Disc 2", "Disk_03",
// "My Book - CD 2", "Disc 1 of 3". The rest before the marker is kept by
// DiscFolder.
var discFolderRe = regexp.MustCompile(`(?i)^(.*?)[\s\-–_.(\[]*\b(?:cd|disc|disk)[\s_\-.]*(\d{1,3})(?:\s*of\s*\d{1,3})?[)\]]?\s*$`)

// DiscFolder reports whether a folder name is a disc folder of a multi-disc
// set ("CD1", "Disc 2", "My Book - Disc 3"): the disc number and the name
// with the marker removed ("" for a bare "CD1").
func DiscFolder(name string) (rest string, disc int, ok bool) {
	m := discFolderRe.FindStringSubmatch(strings.TrimSpace(name))
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n <= 0 {
		return "", 0, false
	}
	return strings.Trim(m[1], " -–_.([)]"), n, true
}

// partFolderRe matches a folder named "Part N" and nothing else. "The Tower
// Part 2" is a volume title, so a part marker after a name is not one.
var partFolderRe = regexp.MustCompile(`(?i)^\s*(?:part|pt)[\s_\-.]*(\d{1,3})(?:\s*of\s*\d{1,3})?\s*$`)

// PieceFolder reports whether a folder name is one piece of a book cut into
// sibling folders: a disc folder (DiscFolder) or a bare "Part N". It returns
// the piece's number and the name around the marker ("" for a bare one).
func PieceFolder(name string) (rest string, n int, ok bool) {
	if rest, n, ok = DiscFolder(name); ok {
		return rest, n, true
	}
	m := partFolderRe.FindStringSubmatch(name)
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.Atoi(m[1])
	return "", n, err == nil && n > 0
}

// PieceWorkFolder returns the folder naming the work that the piece folder dir
// belongs to: its parent ("Dune/CD 1", "Dune/Dune - CD 1"), or the path its own
// name gives without the marker when the parent is named otherwise ("Frank
// Herbert/Dune CD1" is ".../Frank Herbert/Dune", which need not exist). ok is
// false when dir is not a piece folder.
func PieceWorkFolder(dir string) (work string, ok bool) {
	rest, _, ok := PieceFolder(filepath.Base(dir))
	if !ok {
		return "", false
	}
	parent := filepath.Dir(dir)
	if rest == "" || PrefixInParent(parent, rest) {
		return parent, true
	}
	return filepath.Join(parent, rest), true
}

// DiscFolderSiblings reports whether a and b are files in two different disc
// folders ("CD 02", "CD 03") of one multi-disc set: same parent directory,
// same name around the disc marker, different disc numbers.
func DiscFolderSiblings(a, b string) bool {
	da, db := filepath.Dir(a), filepath.Dir(b)
	if filepath.Dir(da) != filepath.Dir(db) {
		return false
	}
	ra, na, ok := DiscFolder(filepath.Base(da))
	if !ok {
		return false
	}
	rb, nb, ok := DiscFolder(filepath.Base(db))
	return ok && na != nb && NormPrefix(ra) == NormPrefix(rb)
}
