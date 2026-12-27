// file: internal/scanner/work_names.go
// guid: c0d5db20-2cd7-4ae4-952d-ed9c48278845

package scanner

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

var (
	nameBreak  = regexp.MustCompile(`\s+[-–—]\s+|[:_꞉]\s+|\s*[|/]\s*`)
	leadNumber = regexp.MustCompile(`^[\d.\s#-]+`)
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
		for _, part := range nameBreak.Split(name, -1) {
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
				if o.path != c.path && o.seconds > 0 && max(o.seconds-c.seconds, c.seconds-o.seconds) <= workSlack(c.seconds) &&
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
	title := strings.Join(strings.Fields(titleKey(b.Title)), "")
	for _, n := range workNames(b.Title, b.FilePath, author) {
		m.titled = n == title
		t.works[n] = append(t.works[n], m)
	}
}

// withWorkName returns the books that share one of names. Of a name so many
// different books share that it names no work, only those with that very title
// are left: "Wind and Truth" is stored in five cuts of different lengths.
func (t *listedTitles) withWorkName(names []string) []titleMatch {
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
		if len(lengths) <= maxNameLengths {
			out = append(out, t.works[n]...)
			continue
		}
		for _, m := range t.works[n] {
			if m.titled {
				out = append(out, m)
			}
		}
	}
	return out
}
