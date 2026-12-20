// file: internal/wholebooks/wholebooks.go
// guid: 5af9116c-9c1b-4ca5-a10b-363cccbf2f6e

// Package wholebooks answers one question about a set of audio files that
// is about to be, or already is, one book: are they really several whole
// books?
//
// Why it exists. On 2026-12-20 the owner found "Death Cultivator 1" holding
// three files, "Death Cultivator - 01/02/03.m4b", about nine hours each and
// titled "Death Cultivator 1", "2" and "3": the first three books of the
// series, stored as one 27.7-hour book and matched to book 1 in the review
// queue. The scanner's multi-file detector had grouped them because the
// names are numbered and the files share an album artist. A read-only census
// of prod that day found 523 rows (252 primary) whose long files look like
// separate books, 176 of them waiting in the metadata review queue matched to
// one of the books.
//
// The package is a leaf with no dependencies so the book store
// (ComputeBookRuntime), the scanner's grouping and the apply gate can all ask
// the same question of the same facts and never disagree.
//
// What counts as evidence. Long files alone are not: an Audible download
// split into "Part 1" and "Part 2" is two eleven-hour files of ONE book, and
// a folder may hold two copies of the same book. The files must be long
// (MinBookSec), more than one of them must be left after copies are folded
// together, they must not all be numbered as parts or discs, and they must
// name different books: different book numbers ("Book 2", "Vol. 3"), or
// different title or album tags once part and disc markers are stripped.
package wholebooks

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// MinBookSec is the shortest file that may count as a whole book. Three
// hours keeps out the long chapters and discs of ordinary multi-file books
// (a 13-hour book on 5 discs is 2.6 hours a disc) while keeping every novel
// and most novellas.
const MinBookSec = 3 * 3600

// sectionSec is the length from which a file that is not a book is still a
// real section of one (see Detect).
const sectionSec = 3600

// File is what the detector reads of one audio file. Every field but
// DurationSec is best-effort: an empty tag just gives no evidence.
type File struct {
	// Name is the file's base name (with or without the extension).
	Name string
	// Title is the file's own title tag (book_file.Title).
	Title string
	// Album is the album tag, when the caller has it (the scanner does, the
	// store does not keep it per file).
	Album string
	// DurationSec is the measured duration; 0 or less is unknown.
	DurationSec int
	// Size is the byte size; 0 or less is unknown.
	Size int64
}

// Reason says which evidence a positive verdict rests on.
type Reason string

const (
	// ReasonBookNumbers: the long files carry different book or volume
	// numbers ("Book 2", "Vol 3", "#4").
	ReasonBookNumbers Reason = "book_numbers"
	// ReasonDistinctTitles: the long files' title tags name different books.
	ReasonDistinctTitles Reason = "distinct_titles"
	// ReasonDistinctAlbums: the long files' album tags name different books.
	ReasonDistinctAlbums Reason = "distinct_albums"
)

// Verdict is the detector's answer. Books is how many distinct whole books
// the files hold (at least 2) when Several is true, else 0. Groups lists, per
// book, the indexes into the input of its files (a copy of a book's file
// lands in that book's group); files too short to count are not in any group.
type Verdict struct {
	Several bool
	Books   int
	Reason  Reason
	Groups  [][]int
}

// Detect reports whether files are several whole books.
func Detect(files []File) Verdict {
	var long []int
	for i, f := range files {
		if f.DurationSec >= MinBookSec {
			long = append(long, i)
		}
	}
	if len(long) < 2 {
		return Verdict{}
	}

	// Fold copies: same byte size, or durations within copySlack of each
	// other. Each cluster is represented by its first file.
	var clusters [][]int
	for _, i := range long {
		placed := false
		for c := range clusters {
			if isCopy(files[clusters[c][0]], files[i]) {
				clusters[c] = append(clusters[c], i)
				placed = true
				break
			}
		}
		if !placed {
			clusters = append(clusters, []int{i})
		}
	}
	if len(clusters) < 2 {
		return Verdict{}
	}
	// A substantial file too short to be a book of its own beside the long
	// ones makes the set sections of one work: three novellas and a
	// 2.5-hour story are one collection, not three books.
	for _, f := range files {
		if f.DurationSec >= sectionSec && f.DurationSec < MinBookSec {
			return Verdict{}
		}
	}

	// Different book numbers are the strongest evidence and need no tags.
	if groups := byKey(files, clusters, bookNumberKey); len(groups) >= 2 {
		return Verdict{Several: true, Books: len(groups), Reason: ReasonBookNumbers, Groups: groups}
	}

	// A set that is wholly numbered as parts or discs is one book in pieces.
	allParts := true
	for _, c := range clusters {
		f := files[c[0]]
		// The title speaks for the file when it has one: a name's disc-track
		// prefix ("1-01 Santa Olivia 1_ ...") is how the rip was cut, not a
		// part of the book.
		marked := f.Title
		if strings.TrimSpace(marked) == "" {
			marked = stem(f.Name)
		}
		if !hasPartMarker(marked) {
			allParts = false
			break
		}
	}
	if allParts {
		return Verdict{}
	}

	// Titles decide when every file has one: a wrong album tag (book 14
	// tagged with book 1's album) must not outvote titles that agree.
	if groups, ok := byLabel(files, clusters, func(f File) string { return f.Title }); ok {
		if len(groups) < 2 {
			return Verdict{}
		}
		return Verdict{Several: true, Books: len(groups), Reason: ReasonDistinctTitles, Groups: groups}
	}
	if groups, ok := byLabel(files, clusters, func(f File) string { return f.Album }); ok && len(groups) >= 2 {
		return Verdict{Several: true, Books: len(groups), Reason: ReasonDistinctAlbums, Groups: groups}
	}
	return Verdict{}
}

// byLabel groups the clusters by the tag tag(representative) names, merging
// two clusters whose labels name the same book (sameBook). ok is false
// unless EVERY cluster has a non-empty label.
func byLabel(files []File, clusters [][]int, tag func(File) string) (groups [][]int, ok bool) {
	labels := make([]bookLabel, len(clusters))
	for i, c := range clusters {
		labels[i] = parseLabel(tag(files[c[0]]))
		if len(labels[i].words) == 0 && len(labels[i].nums) == 0 {
			return nil, false
		}
	}
	// Numbered labels are placed first, so a label with no number joins a
	// book after the numbered ones have formed and can never bridge two of
	// them ("Arc 1", "Arc 2" and a bare "Mother of Learning" are at least two
	// books, not one). A label joins the first group whose every member it is
	// the same book as.
	order := make([]int, 0, len(clusters))
	for i := range clusters {
		if len(labels[i].nums) > 0 {
			order = append(order, i)
		}
	}
	for i := range clusters {
		if len(labels[i].nums) == 0 {
			order = append(order, i)
		}
	}
	var members [][]int // per group, cluster indexes
	for _, i := range order {
		placed := false
		for g := range members {
			ok := true
			for _, j := range members[g] {
				if !sameBook(labels[i], labels[j]) {
					ok = false
					break
				}
			}
			if ok {
				members[g] = append(members[g], i)
				placed = true
				break
			}
		}
		if !placed {
			members = append(members, []int{i})
		}
	}
	for _, m := range members {
		var g []int
		for _, i := range m {
			g = append(g, clusters[i]...)
		}
		sort.Ints(g)
		groups = append(groups, g)
	}
	return groups, true
}

// bookLabel is a tag split into its words and its numbers, with part, disc
// and range markers already removed.
type bookLabel struct {
	words map[string]bool
	nums  map[int]bool
}

// labelNoise are words that do not tell one book from another: "Siege and
// Storm (Unabridged) Part 2" names the same book as "Shadow and Bone - 2 -
// Siege and Storm".
var labelNoise = map[string]bool{
	"the": true, "a": true, "an": true, "and": true, "of": true,
	"unabridged": true, "abridged": true, "audiobook": true,
}

func parseLabel(s string) bookLabel {
	l := bookLabel{words: map[string]bool{}, nums: map[int]bool{}}
	for i, tok := range strings.Fields(label(s)) {
		if n, err := strconv.Atoi(tok); err == nil {
			// A leading number ("1 - Mogworld", "2 - Mogworld") and a
			// zero-padded one ("Madness of the Fallen 01") number the
			// file, as a track does; a plain number after the words
			// ("Death Cultivator 2") numbers the book.
			if i == 0 || (len(tok) > 1 && tok[0] == '0') {
				continue
			}
			l.nums[n] = true
			continue
		}
		if labelNoise[tok] {
			continue
		}
		// "Souls of the Fire" and "Soul of the Fire" are one book.
		if len(tok) > 3 && strings.HasSuffix(tok, "s") && !strings.HasSuffix(tok, "ss") {
			tok = tok[:len(tok)-1]
		}
		l.words[tok] = true
	}
	return l
}

// sameBook reports whether two labels name one book. The words of one must
// be contained in the other's ("Unstable Prototypes" inside "Big Sigma 2
// Unstable Prototypes"), and when both carry numbers the numbers must agree:
// "Death Cultivator 1" and "Death Cultivator 2" are two books, "Branding
// Her" and "Branding Her 1" are one.
func sameBook(a, b bookLabel) bool {
	if !subset(a.words, b.words) && !subset(b.words, a.words) {
		return false
	}
	if len(a.nums) == 0 || len(b.nums) == 0 {
		return true
	}
	for n := range a.nums {
		if b.nums[n] {
			return true
		}
	}
	return false
}

func subset(a, b map[string]bool) bool {
	for w := range a {
		if !b[w] {
			return false
		}
	}
	return true
}

// byKey groups the clusters by key(representative). It returns nil unless
// EVERY cluster has a non-empty key: one untagged file among tagged ones is
// no evidence that it is another book. Clusters sharing a key merge (two
// editions of book 1 are one book).
func byKey(files []File, clusters [][]int, key func(File) string) [][]int {
	order := []string{}
	byK := map[string][]int{}
	for _, c := range clusters {
		k := key(files[c[0]])
		if k == "" {
			return nil
		}
		if _, ok := byK[k]; !ok {
			order = append(order, k)
		}
		byK[k] = append(byK[k], c...)
	}
	if len(order) < 2 {
		return nil
	}
	groups := make([][]int, len(order))
	for i, k := range order {
		groups[i] = byK[k]
	}
	return groups
}

// copySlack is how close two durations must be, as a fraction, for the files
// to be copies of one recording. Two books of a series are rarely within
// 0.2% (about a minute in nine hours); two encodings of one book nearly
// always are.
const copySlack = 0.002

func isCopy(a, b File) bool {
	if a.Size > 0 && a.Size == b.Size {
		return true
	}
	d := a.DurationSec - b.DurationSec
	if d < 0 {
		d = -d
	}
	longer := max(a.DurationSec, b.DurationSec)
	return float64(d) <= copySlack*float64(longer)
}

var (
	// bookNumRe finds an explicit book or volume number.
	bookNumRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:book|bk|vol|volume|tome|band|livre|libro|buch)\.?\s*#?\s*(\d{1,3}|one|two|three|four|five|six|seven|eight|nine|ten)(?:[^\p{L}\d]|$)`)
	// hashNumRe finds "#3" style series numbers.
	hashNumRe = regexp.MustCompile(`#\s*(\d{1,3})(?:[^\d]|$)`)
	// partRe finds part, disc and "N of M" markers.
	// "Part 2", "pt1", "CD 3", "ProdigyUnabridgedPart1", "2 of 5", "1/3",
	// "1_2" (part k of n).
	partRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:part|pt|disc|disk|cd|side|teil|partie|parte|section)\.?\s*\d+|part\d+|\d+\s*(?:of|/|_)\s*\d+`)
	// rangeRe finds chapter ranges ("1-6", "7-13"). They are stripped from
	// labels but are not part markers: a rip's "1-01" disc-track prefix
	// matches too.
	rangeRe = regexp.MustCompile(`\b\d+\s*-\s*\d+\b`)
)

var wordNums = map[string]int{"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10}

// bookNumberKey is the explicit book number a file names in its title, album
// or name, or "" when none does.
func bookNumberKey(f File) string {
	for _, s := range []string{f.Title, f.Album, stem(f.Name)} {
		if n := bookNumber(s); n > 0 {
			return strconv.Itoa(n)
		}
	}
	return ""
}

func bookNumber(s string) int {
	for _, re := range []*regexp.Regexp{bookNumRe, hashNumRe} {
		m := re.FindStringSubmatch(s)
		if m == nil {
			continue
		}
		if n, ok := wordNums[strings.ToLower(m[1])]; ok {
			return n
		}
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func hasPartMarker(s string) bool { return partRe.MatchString(s) }

// label is a tag reduced for comparison: part and disc markers removed,
// lower case, letters and digits only, runs of anything else one space.
func label(s string) string {
	s = partRe.ReplaceAllString(s, " ")
	s = rangeRe.ReplaceAllString(s, " ")
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			space = false
			continue
		}
		space = true
	}
	return b.String()
}

func stem(name string) string {
	if i := strings.LastIndexByte(name, '.'); i > 0 && len(name)-i <= 5 {
		return name[:i]
	}
	return name
}
