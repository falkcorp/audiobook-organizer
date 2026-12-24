// file: internal/nameident/nameident.go
// guid: 5b0e7c3a-91d4-4f2e-a6b8-2d7f1c9e4a60

// Package nameident reads book identifiers (an ASIN, an ISBN) out of the
// names of a book's files and folder. What it finds is EVIDENCE, not the
// book's identity: a release group names a folder after the edition it
// ripped, and a misfiled file carries some other book's number. Callers store
// it apart from the book's canonical ASIN/ISBN fields (store.NameIdentifiers)
// and a search that uses it scores its answer like any title answer.
//
// The package is pure: it reads strings and says what they hold.
package nameident

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/masterlist"
)

// Where an identifier was read from. These are the values stored in
// store.NameIdentifiers.ASINSource / ISBNSource.
const (
	SourceFileName   = "file_name"
	SourceFolderName = "folder_name"
	// SourceFileTag: an ASIN tag inside the file (metadata.FileTagASIN). Extract
	// never returns it; the scanner adds it to what the names say.
	SourceFileTag = "file_tag"
)

// Found is what Extract read out of a book's names. An empty field means
// nothing of that kind was found, or two different values were (a conflict
// names no identifier).
type Found struct {
	ASIN       string
	ASINSource string
	// ISBN13 is the ISBN in its 13-digit form; an ISBN-10 is converted.
	ISBN13     string
	ISBNSource string
}

// Empty reports whether nothing was found.
func (f Found) Empty() bool { return f.ASIN == "" && f.ISBN13 == "" }

// asinRe: Amazon's current ASIN shape, upper case as written -- `B`, a digit,
// eight upper-case letters or digits. It is the grammar metadata.ASINInText
// uses for free text: it admits no English word in any case, and a bare
// ten-digit run is left alone (in a name it is far more likely a date, a
// catalog number or an ISBN-10 than an ASIN).
var asinRe = regexp.MustCompile(`^B[0-9][0-9A-Z]{8}$`)

// isbn13Re: 978/979 and ten more digits, hyphens or single spaces allowed
// between digits. Bounded by the caller (bounded), not by \b: \b treats `_`
// as a word character, and file names use `_` as a separator.
var isbn13Re = regexp.MustCompile(`97[89](?:[- ]?[0-9]){10}`)

// isbn10Re: an ISBN-10 the name says is one -- either labelled ("ISBN
// 0-930289-23-3", "isbn_0930289233") or written hyphenated in the four-group
// form ("0-930289-23-3"). A bare ten-digit run passes the mod-11 check about
// one time in eleven, so the label or the hyphenation is what makes it an
// ISBN rather than a lucky catalog number.
var (
	isbn10LabelRe = regexp.MustCompile(`(?i)isbn(?:[- _]?10)?[:# _-]*([0-9](?:[- ]?[0-9]){8}[- ]?[0-9Xx])`)
	isbn10HyphRe  = regexp.MustCompile(`[0-9]{1,5}-[0-9]{1,7}-[0-9]{1,7}-[0-9Xx]`)
)

// isAlnum reports whether b is an ASCII letter or digit.
func isAlnum(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// bounded reports whether s[i:j] touches no letter or digit on either side:
// a digit run inside a longer run, a hash or a word is not an identifier.
func bounded(s string, i, j int) bool {
	return (i == 0 || !isAlnum(s[i-1])) && (j == len(s) || !isAlnum(s[j]))
}

// boundedISBN is bounded for an ISBN match, and also refuses a match that
// continues a hyphenated digit run ("978-1-4012-0752-4" holds the ISBN-10
// shape "1-4012-0752-4"; it is one ISBN-13, not an ISBN-10 inside it).
func boundedISBN(s string, i, j int) bool {
	if !bounded(s, i, j) {
		return false
	}
	if i >= 2 && s[i-1] == '-' && s[i-2] >= '0' && s[i-2] <= '9' {
		return false
	}
	if j+1 < len(s) && s[j] == '-' && s[j+1] >= '0' && s[j+1] <= '9' {
		return false
	}
	return true
}

// tokens splits a name on every character that is not an ASCII letter or
// digit: `_ . - [ ] ( )` and spaces all separate.
func tokens(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r >= 0x80 || !isAlnum(byte(r))
	})
}

// ASINs returns every distinct ASIN token in name, in order.
func ASINs(name string) []string {
	var out []string
	for _, t := range tokens(name) {
		if asinRe.MatchString(t) && !contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

// ISBNs returns every distinct valid ISBN in name as its ISBN-13, in order.
// An ISBN-13 needs its 978/979 prefix and a right check digit; an ISBN-10
// needs a right check character AND a label or the hyphenated form
// (isbn10LabelRe, isbn10HyphRe).
func ISBNs(name string) []string {
	var out []string
	add := func(isbn13 string) {
		if isbn13 != "" && !contains(out, isbn13) {
			out = append(out, isbn13)
		}
	}
	for _, m := range isbn13Re.FindAllStringIndex(name, -1) {
		if !boundedISBN(name, m[0], m[1]) {
			continue
		}
		if c, ok := masterlist.ValidISBN13(name[m[0]:m[1]]); ok {
			add(c)
		}
	}
	for _, m := range isbn10LabelRe.FindAllStringSubmatchIndex(name, -1) {
		// The label itself must start a token ("myisbn..." is not a label).
		if m[0] > 0 && isAlnum(name[m[0]-1]) || !boundedISBN(name, m[2], m[3]) {
			continue
		}
		if c, ok := masterlist.ISBN10To13(name[m[2]:m[3]]); ok {
			add(c)
		}
	}
	for _, m := range isbn10HyphRe.FindAllStringIndex(name, -1) {
		if !boundedISBN(name, m[0], m[1]) {
			continue
		}
		raw := name[m[0]:m[1]]
		if digitCount(raw) != 10 {
			continue
		}
		if c, ok := masterlist.ISBN10To13(raw); ok {
			add(c)
		}
	}
	return out
}

func digitCount(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' || s[i] == 'X' || s[i] == 'x' {
			n++
		}
	}
	return n
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// Extract reads the identifiers of one book from its file paths: each file's
// name less its extension (SourceFileName) and the name of the folder holding
// it (SourceFolderName). A path that is itself the book's folder (a
// multi-file book's FilePath) is read as a folder name. Only the book's own
// folder is read, never an ancestor: an author or series folder names no
// edition.
//
// Every value of one kind must agree: two different ASINs (or ISBNs) across
// the names name no identifier, and that kind is left empty. A value found in
// both a file name and the folder name is the file's.
func Extract(paths ...string) Found {
	type hit struct{ value, source string }
	var asins, isbns []hit
	seenFolder := map[string]bool{}
	read := func(name, source string) {
		for _, a := range ASINs(name) {
			asins = append(asins, hit{a, source})
		}
		for _, i := range ISBNs(name) {
			isbns = append(isbns, hit{i, source})
		}
	}
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		base := filepath.Base(p)
		folder := ""
		if isFileName(base) {
			read(strings.TrimSuffix(base, filepath.Ext(base)), SourceFileName)
			folder = filepath.Base(filepath.Dir(p))
		} else {
			folder = base
		}
		if folder != "" && folder != "." && folder != string(filepath.Separator) && !seenFolder[folder] {
			seenFolder[folder] = true
			read(folder, SourceFolderName)
		}
	}
	pick := func(hs []hit) (string, string) {
		if len(hs) == 0 {
			return "", ""
		}
		v, src := hs[0].value, hs[0].source
		for _, h := range hs[1:] {
			if h.value != v {
				return "", "" // conflicting values name nothing
			}
			if h.source == SourceFileName {
				src = SourceFileName
			}
		}
		return v, src
	}
	var f Found
	f.ASIN, f.ASINSource = pick(asins)
	f.ISBN13, f.ISBNSource = pick(isbns)
	return f
}

// audioExts are the extensions a book's file paths carry. A path without one
// is a folder: "Batman Vol. 1" has the "extension" ". 1" by filepath.Ext.
var audioExts = map[string]bool{
	".mp3": true, ".m4a": true, ".m4b": true, ".aac": true, ".flac": true, ".ogg": true,
	".opus": true, ".wma": true, ".wav": true, ".aax": true, ".aaxc": true, ".mp4": true,
	".aiff": true, ".aif": true, ".alac": true, ".ape": true, ".wv": true, ".mka": true,
}

func isFileName(base string) bool {
	return audioExts[strings.ToLower(filepath.Ext(base))]
}
