// file: internal/scanner/work_names.go
// guid: c0d5db20-2cd7-4ae4-952d-ed9c48278845

package scanner

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

var (
	nameBreak  = regexp.MustCompile(`\s+[-–—]\s+|[:_꞉]\s+|\s*[|/]\s*`)
	leadNumber = regexp.MustCompile(`^[\d.\s#-]+`)
	// seriesPart is a part of a name that says it is a series: "Example Series",
	// "Example Series, Book 3".
	seriesPart = regexp.MustCompile(`(?i)\pL.*\bseries\b[\s,.]*(?:(?:book|volume|vol|bk)\b\.?\s*[\pL\d.]+)?\s*$`)
	// bookNumber is a book's place in a series. "Volume 1-3" is several books.
	bookNumber = regexp.MustCompile(`(?i)(?:\b(book|volume|vol|bk)\.?\s*#?|\b(pack|part)\.?\s*|(#)\s*)(\d{1,3}(?:\.\d+)?)\b(\s*[-–—&]\s*\d)?`)
)

const (
	// minWorkName is how many letters and digits a name needs to say anything.
	minWorkName = 4
	// minNameStart is the same for the start of a longer name.
	minNameStart = 10
	// maxNameLengths is how many books of different lengths may share a name
	// before it is read as an author, a series or a publisher.
	maxNameLengths = 3
	// workSlackPart is how far apart two copies of one recording are, as a
	// share of their length: 0.7% was the most measured between two files of
	// the same recording, 0.5% between a rip in parts and a single file
	// (2026-12-26). It counts only beside a name and an author.
	workSlackPart = 0.01
)

// workNames returns the names a book may go by: its title, its file name and
// its folder, each cut at the separators, without notes in brackets and leading
// numbers. "Piers Anthony - Apprentice Adept 01 - Split Infinity.m4b" and
// "Split Infinity - Apprentice Adept Series Book 1 (Unabridged).m4b" share
// "splitinfinity". A number inside a name stays: "Dungeon Life 5" is not 4.
func workNames(title, path, author string) []string {
	authorWords := strings.Fields(titleKey(author))
	var out []string
	dir := path
	names := []string{title}
	if ext := filepath.Ext(path); isAudioExt(ext) {
		names = append(names, strings.TrimSuffix(filepath.Base(path), ext))
		dir = filepath.Dir(path)
	}
	names = append(names, filepath.Base(dir))
	for i, name := range names {
		name = bracketed.ReplaceAllString(copySuffix.ReplaceAllString(name, ""), " ")
		parts := nameBreak.Split(name, -1)
		for _, part := range parts {
			if seriesPart.MatchString(part) && (i > 0 || len(parts) > 1) {
				continue // a title that is nothing else may be a book's own
			}
			words := strings.Fields(titleKey(leadNumber.ReplaceAllString(part, "")))
			if within(words, authorWords) && (i > 0 || within(authorWords, words)) {
				continue // the author; a title is also named among several ("Warbreaker's Riot, Troy Osgood")
			}
			if key := strings.Join(words, ""); len([]rune(key)) >= minWorkName && !slices.Contains(out, key) {
				out = append(out, key)
			}
		}
	}
	return out
}

// within reports that every one of words is among all.
func within(words, all []string) bool {
	return !slices.ContainsFunc(words, func(w string) bool { return !slices.Contains(all, w) })
}

// longNames adds to names what the longer of them start with, from three words
// on: "Spear of Destiny A LitRPG Dragonrider Adventure" is the listed "Spear of
// Destiny". It is for asking the library, where a name of many books says
// nothing, and not for the new books of a run, which cannot tell a series yet.
func longNames(names []string, title, path string) []string {
	out := slices.Clone(names)
	for _, name := range []string{title, filepath.Base(path), filepath.Base(filepath.Dir(path))} {
		name = bracketed.ReplaceAllString(copySuffix.ReplaceAllString(name, ""), " ")
		for _, part := range nameBreak.Split(name, -1) {
			words := strings.Fields(titleKey(leadNumber.ReplaceAllString(part, "")))
			for n := 3; n < len(words); n++ {
				if key := strings.Join(words[:n], ""); len([]rune(key)) >= minNameStart && !slices.Contains(out, key) {
					out = append(out, key)
				}
			}
		}
	}
	return out
}

// workFacts is what tells two books of one series apart when they share a name.
type workFacts struct {
	title, series string // as keys of workNames
	// numbers holds the numbers its names give it, by what they count: books,
	// packs or parts.
	numbers map[string][]float64
}

func workKey(name string) string { return strings.Join(strings.Fields(titleKey(name)), "") }

// factsOf reads the facts of a book from its title, its series and the names
// workNames uses. The parts a file is cut into are no parts of a work, so only
// the title counts those. stored is the number its entry or tags have, for when
// no name shows one; 0 is none.
func factsOf(title, series, path string, stored float64) workFacts {
	w := workFacts{title: workKey(title), series: workKey(series), numbers: map[string][]float64{}}
	if w.series == w.title {
		w.series = "" // a guess from the title, or a first book: no series of others
	}
	dir := path
	names := []string{title}
	if ext := filepath.Ext(path); isAudioExt(ext) {
		names = append(names, strings.TrimSuffix(filepath.Base(path), ext))
		dir = filepath.Dir(path)
	}
	for i, name := range append(names, filepath.Base(dir)) {
		found := false
		for _, m := range bookNumber.FindAllStringSubmatch(name, -1) {
			found = true
			kind := strings.ToLower(m[2])
			n, err := strconv.ParseFloat(m[4], 64)
			if err != nil || n == 0 || m[5] != "" || kind == "part" && i > 0 {
				continue
			}
			w.numbers[kind] = append(w.numbers[kind], n)
		}
		if i == 0 && !found {
			if n := metadata.DetectVolumeNumber(title); n > 0 { // "Book Seven"
				w.numbers[""] = append(w.numbers[""], float64(n))
			}
		}
	}
	if len(w.numbers[""]) == 0 && stored > 0 {
		w.numbers[""] = []float64{stored}
	}
	return w
}

// otherNumber reports that both books have a number of one kind and none in
// common.
func (w workFacts) otherNumber(o workFacts) bool {
	for kind, mine := range w.numbers {
		if theirs := o.numbers[kind]; len(theirs) > 0 && !slices.ContainsFunc(mine, func(n float64) bool { return slices.Contains(theirs, n) }) {
			return true
		}
	}
	return false
}

// mayShare reports whether two books that both go by name may be one work.
// The name of a series says so only when both titles start with it, and then a
// book without a number is the first: "Dungeon Life" is not "Dungeon Life 4".
func (w workFacts) mayShare(name string, o workFacts) bool {
	if w.otherNumber(o) {
		return false
	}
	if name != w.series && name != o.series || w.series != "" && o.series != "" && w.series != o.series {
		return true // no series, or one side's guess
	}
	if !strings.HasPrefix(w.title, name) || !strings.HasPrefix(o.title, name) {
		return false
	}
	first := func(f workFacts) bool { n := f.numbers[""]; return len(n) == 0 || slices.Contains(n, 1) }
	return len(w.numbers[""]) > 0 && len(o.numbers[""]) > 0 || first(w) && first(o)
}

// isAudioExt tells a file from a folder whose name has a dot in it.
func isAudioExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".m4b", ".mp3", ".m4a", ".aac", ".ogg", ".opus", ".flac", ".wma", ".wav", ".mp4", ".aax", ".aa", ".oga":
		return true
	}
	return false
}

func workSlack(seconds int) int { return max(alikeSlack(seconds), int(workSlackPart*float64(seconds))) }

// newClaim is a new book this run is about to import, whose row the store does
// not have yet.
type newClaim struct {
	path             string
	author, narrator string
	seconds          int
	hashes           []string
	work             workFacts
}

// claim makes a new book known to the other workers before its row exists, or
// returns the claim of the same book under another path. Deciding and noting are
// one step under the lock, so of two copies read at the same time exactly one is
// imported, whichever comes first. The one held back is looked at again by the
// next scan, and comes in then if the first one did not.
func (t *listedTitles) claim(c newClaim, names []string) *newClaim {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.claims == nil {
		t.claims, t.claimedHash = map[string][]*newClaim{}, map[string]*newClaim{}
	}
	var same *newClaim
	for i, h := range c.hashes {
		o := t.claimedHash[h]
		if h == "" || o == nil || o.path == c.path || i > 0 && o != same {
			same = nil
			break
		}
		same = o
	}
	if same != nil {
		return same
	}
	if c.seconds >= arrivalWholeFileSec {
		for _, n := range names {
			for _, o := range t.claims[n] {
				if o.path != c.path && c.work.mayShare(n, o.work) && o.seconds > 0 && max(o.seconds-c.seconds, c.seconds-o.seconds) <= workSlack(c.seconds) &&
					namesMayAgree(o.author, c.author) && namesMayAgree(o.narrator, c.narrator) {
					return o
				}
			}
		}
	}
	for _, n := range names {
		t.claims[n] = append(t.claims[n], &c)
	}
	for _, h := range c.hashes {
		if h != "" && t.claimedHash[h] == nil {
			t.claimedHash[h] = &c
		}
	}
	return nil
}

// addWorkLocked files a book of the library under its names. m.id is a listed
// book, or a hidden version of one: after an import is organized, only the
// hidden original still has the folder name the next copy may share.
func (t *listedTitles) addWorkLocked(b *database.Book, author string) {
	if b.Duration == nil || *b.Duration < arrivalWholeFileSec {
		return
	}
	m := titleMatch{id: b.ID, path: b.FilePath, seconds: *b.Duration, authorID: b.AuthorID}
	if b.VersionGroupID != nil {
		m.group = *b.VersionGroupID
	}
	if b.Narrator != nil {
		m.narrator = *b.Narrator
	}
	series := ""
	if b.SeriesID != nil {
		series = t.series[*b.SeriesID]
	}
	number := 0.0
	if b.SeriesSequence != nil {
		number = float64(*b.SeriesSequence)
	}
	if b.SeriesPositionRaw != nil {
		if n, err := strconv.ParseFloat(strings.TrimSpace(*b.SeriesPositionRaw), 64); err == nil {
			number = n
		}
	}
	m.work = factsOf(b.Title, series, b.FilePath, number)
	for _, n := range workNames(b.Title, b.FilePath, author) {
		m.titled = n == m.work.title
		t.works[n] = append(t.works[n], m)
	}
}

// withWorkName returns the books that share one of names and may be work. Of a name so many
// different books share that it names no work, only those with that very title
// are left: "Wind and Truth" is stored in five cuts of different lengths.
func (t *listedTitles) withWorkName(names []string, work workFacts) []titleMatch {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []titleMatch
	for _, n := range names {
		var lengths []int
		for _, m := range t.works[n] {
			if !slices.ContainsFunc(lengths, func(l int) bool { return max(l-m.seconds, m.seconds-l) <= workSlack(l) }) {
				lengths = append(lengths, m.seconds)
			}
		}
		for _, m := range t.works[n] {
			if (m.titled || len(lengths) <= maxNameLengths) && work.mayShare(n, m.work) {
				out = append(out, m)
			}
		}
	}
	return out
}
