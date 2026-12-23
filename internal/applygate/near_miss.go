// file: internal/applygate/near_miss.go
// guid: 4aba007d-ce74-4a10-8f20-d99f6c8790fb

package applygate

import (
	"maps"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/seqnum"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// The near-miss rule. A match the gate refuses can still be plainly right: the
// speech-to-text spelled the author "Radcliffe", the stored title reads "Honor
// 5: Honor Reclaimed", a track number was read as the series number. When the
// author, the title's own words and the length (within NearMissRuntimeRatio)
// all fit, those objections are about our text, not about the match.
//
// The rule was measured on the 2026-12-23 dry run: of 60 random rows a looser
// version (2%) let through, 59 were right and 1 doubtful, and the only two
// wrong ones a directed search found are refused twice over here (1%, and the
// volume number heard in the audio).
//
// It decides about ONE book and its match. It cannot see that another book
// holds the same record, and an apply merges those, so a caller must also hold
// every pair that could merge before it acts on the lift.

// NearMissRuntimeRatio is the largest length difference, over the book's own
// length, the rule accepts.
const NearMissRuntimeRatio = 0.01

// nearMissLifts are the refusals the rule may set aside. Everything else
// (another length, language, narrator or ASIN, part of a book, a review-only
// source, a low score, an owner's no, and too little evidence unless the title
// field is the author's name: titledByAuthor) still refuses.
var nearMissLifts = map[string]bool{
	ReasonIdentityStale:              true, // only when the caller explains it
	ReasonTranscriptionMismatch:      true,
	ReasonTitleDisagrees:             true,
	ReasonAuthorNotInPath:            true, // only when the audio names the author
	ReasonSequenceMismatch:           true,
	ReasonSequenceMissingOnCandidate: true,
	ReasonBookSequenceConflict:       true,
	ReasonCandidateSequenceConflict:  true,
}

// NearMiss records that the rule let a refused match through, and what it set
// aside.
type NearMiss struct {
	Lifted []string `json:"lifted"`
	Detail string   `json:"detail"`
}

// editionMarkRe is a part, volume or special-edition mark in a title.
var editionMarkRe = regexp.MustCompile(`(?i)\b(?:(?:part|pt|volume|vol)\b\.?\s*(?:\d+|one|two|three|four|five|six|[ivx]+)\b|\d+\s+of\s+\d+\b|booktrack\b|dramati[sz]ed\b|abridged\b)`)

// dramatizedRe is the edition label Audible puts behind a full-cast
// dramatization's title. It is no word of the title.
var dramatizedRe = regexp.MustCompile(`(?i)\bdramati[sz]ed(?:\s+adaptation)?\b`)

// graphicAudioRe marks a dramatization on our side: GraphicAudio makes nothing
// else, and our names carry the studio where Audible's carry the label.
var graphicAudioRe = regexp.MustCompile(`(?i)\bgraphic\s?audio\b`)

// nearMissTitle is the part of the match's title whose words the book must
// have: what stands before the colon, or all of it when that is only the series
// ("Eden's Gate: The Sands").
func nearMissTitle(book *database.Book, c *metafetch.MetadataCandidate) string {
	title := dramatizedRe.ReplaceAllString(c.Title, " ")
	main, _, _ := strings.Cut(title, ":")
	if titleSeriesNames(book, c)[strings.Join(formTokens(main), " ")] {
		return title
	}
	return main
}

// LiftNearMiss returns v as an allowed verdict, with v.NearMiss set, when every
// reason it was refused for is one the near-miss rule sets aside and the match
// meets the rule. staleExplained: the caller proved the cached row was fetched
// for the question the book is searched by today, so identity_stale says only
// that the question was not the stored title.
func LiftNearMiss(v Verdict, book *database.Book, rt database.BookRuntime, c *metafetch.MetadataCandidate, staleExplained bool) (Verdict, bool) {
	if v.Allowed || book == nil || c == nil {
		return v, false
	}
	refusals := v.AllRefusals(c)
	if len(refusals) == 0 {
		return v, false
	}
	// The title field holds the author's name, so the gate counts neither: the
	// author is then our own title, and the title has to come from a folder.
	byAuthor := titledByAuthor(book, c)
	for _, r := range refusals {
		if r == ReasonInsufficientEvidence && byAuthor {
			continue
		}
		if !nearMissLifts[r] || (r == ReasonIdentityStale && !staleExplained) {
			return v, false
		}
	}

	sec, known := rt.KnownSeconds()
	if !known || sec <= 0 || c.DurationSec <= 0 {
		return v, false
	}
	off := float64(max(sec-c.DurationSec, c.DurationSec-sec)) / float64(sec)
	if off > NearMissRuntimeRatio {
		return v, false
	}

	heard, heardAuthor := derefStr(book.TranscribedTitle), strings.TrimSpace(derefStr(book.TranscribedAuthor))
	if !byAuthor && checkNamed(v.Evidence, "author_evidence").Outcome != OutcomeAgree &&
		(heardAuthor == "" || authorRepeatsTitle(book, c) || !util.AuthorAgrees(c.Author, heardAuthor)) {
		return v, false
	}

	ours := nearMissOwnText(book, c, heard)
	mainTitle := nearMissTitle(book, c)
	words := tokens(mainTitle, true)
	volume, volumeInSubtitle := agreedVolume(book, c)
	// "Game of Stars (Kiranmala #2)": our series field says the 2.
	delete(words, volume)
	if len(words) == 0 || loses(words, tokens(ours, false)) {
		return v, false
	}
	// A title that is only the series name does not say which volume it is,
	// unless the subtitle does ("Atopia, Book 1") and it is ours.
	if titleSeriesNames(book, c)[strings.Join(formTokens(mainTitle), " ")] && !volumeInSubtitle {
		return v, false
	}
	// A part, a box set or a special edition the book does not say it is.
	ourMarks := set(editionMarks(ours))
	if graphicAudioRe.MatchString(book.FilePath + " " + ours + " " + derefStr(book.IntroTranscription)) {
		ourMarks["dramatized"] = true
	}
	for _, m := range editionMarks(c.Title + " " + c.Subtitle) {
		if !ourMarks[m] {
			return v, false
		}
	}
	if metafetch.IsCollectedEdition(c.Title, c.Subtitle, c.SeriesPosition) != metafetch.IsCollectedEdition(book.Title, "", "") {
		return v, false
	}
	// The audio itself names a volume the match is not.
	if n, ok := seqnum.Parse(heard); ok && !numbered(CandidateNumbers(c), n.Text) {
		return v, false
	}

	// The audio names this author or narrator, so it was heard well, with a
	// title that shares no word with the match ("Summers Cove" for "Winter's
	// Harbor"), or only a word of the series name ("Blind Faith" for "Blind
	// Curves" of the Blind Eye series): another of their books, not a mis-heard one. The narrator
	// counts because that intro's author was heard as "Aurora Ray", not Rey.
	heardWell := (heardAuthor != "" && util.AuthorAgrees(c.Author, heardAuthor)) || heardNarratorOf(book, c)
	if heardWords := tokens(heard, true); len(heardWords) > 0 && heardWell &&
		!heardNamesMatch(heardWords, c) && !heardJoined(heard, mainTitle) {
		return v, false
	}

	v.NearMiss = &NearMiss{Lifted: refusals,
		Detail: "author, title words and length (" + strconv.FormatFloat(off*100, 'f', 1, 64) + "% off) all fit; set aside: " + strings.Join(refusals, ", ")}
	v.Allowed, v.Reason, v.Detail = true, "", ""
	return v, true
}

// titledByAuthor reports whether the book's title is the match's author and not
// its title too ("Mara Quill" for The Paper Garden by Mara Quill).
func titledByAuthor(book *database.Book, c *metafetch.MetadataCandidate) bool {
	return personname.NamesCredit(book.Title, c.Author) && !personname.NamesCredit(c.Title, c.Author) && !personname.NamesCredit(c.Title, book.Title)
}

// nearMissOwnText is everything that says what the book is: its stored title,
// its file and folder names and the title heard in its audio.
//
// A folder that is only the author's name ("Honor Reclaimed/Radclyffe/") says
// nothing, so the one above it is read as well.
func nearMissOwnText(book *database.Book, c *metafetch.MetadataCandidate, heard string) string {
	dir := book.FilePath
	text := []string{book.Title, derefStr(book.Subtitle), heard, filepath.Base(dir)}
	if metadata.IsFileExt(filepath.Ext(dir)) {
		dir = filepath.Dir(dir)
	}
	text = append(text, filepath.Base(dir), filepath.Base(filepath.Dir(book.FilePath)))
	if personname.NamesCredit(filepath.Base(dir), c.Author) {
		text = append(text, filepath.Base(filepath.Dir(dir)))
	}
	return strings.Join(text, " | ")
}

// heardNarratorOf reports whether a narrator heard in the audio is one the
// match credits.
func heardNarratorOf(book *database.Book, c *metafetch.MetadataCandidate) bool {
	heard := derefStr(book.TranscribedNarrator)
	for _, p := range append(personname.SplitCompositeAuthorName(heard), heard) {
		if personname.NamesCredit(p, c.Narrator) {
			return true
		}
	}
	return false
}

func editionMarks(s string) []string {
	found := editionMarkRe.FindAllString(normText(s), -1)
	for i, m := range found {
		m = strings.NewReplacer(".", " ", "volume", "vol", "part", "pt", "dramatised", "dramatized").Replace(m)
		found[i] = strings.Join(strings.Fields(m), " ")
	}
	return found
}

// agreedVolume is the one volume number every number of the book and of the
// match gives, "" when either side has none or two differ. inSubtitle: the
// match's subtitle is one of the places that name it.
func agreedVolume(book *database.Book, c *metafetch.MetadataCandidate) (volume string, inSubtitle bool) {
	ours, theirs := BookNumbers(book), CandidateNumbers(c)
	if len(ours) == 0 || len(theirs) == 0 {
		return "", false
	}
	volume = theirs[0].Number
	for _, n := range ours {
		if n.Number != volume {
			return "", false
		}
	}
	for _, n := range theirs {
		if n.Number != volume {
			return "", false
		}
		inSubtitle = inSubtitle || n.Source == "subtitle"
	}
	return volume, inSubtitle
}

func numbered(src []SourceNumber, want string) bool {
	for _, s := range src {
		if s.Number == want {
			return true
		}
	}
	return false
}

// heardJoinedMin is the shortest title, in letters, heardJoined looks for: a
// shorter one turns up inside other words ("Reach" in "Preacher").
const heardJoinedMin = 8

// heardJoined reports whether the title was heard with its words split or
// joined another way ("Earth Side" for Earthside, "Dreamers Throne" for
// Dreamer's Throne). Only letters are compared; the volume check has compared
// the numbers.
func heardJoined(heard, title string) bool {
	letters := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) {
				return unicode.ToLower(r)
			}
			return -1
		}, s)
	}
	t := letters(title)
	return utf8.RuneCountInString(t) >= heardJoinedMin && strings.Contains(letters(heard), t)
}

// heardNamesMatch reports whether the words heard fit the match: one of them is
// a word of its title or subtitle that the series name lacks, or they are all
// words of the match (the audio said only the series), or the series name was
// heard whole, two words or more, with the title itself misheard ("Moonwreck The
// Slaver Wars Book One"). When the title is made of the series name and numbers
// alone, any word in common will do: the volume check has compared the numbers.
func heardNamesMatch(heard map[string]bool, c *metafetch.MetadataCandidate) bool {
	series := tokens(c.Series, true)
	all := tokens(strings.Join([]string{c.Title, c.Subtitle, c.Series}, " "), true)
	own := tokens(c.Title+" "+c.Subtitle, true)
	for w := range series {
		delete(own, w)
	}
	maps.DeleteFunc(own, func(w string, _ bool) bool { return strings.Trim(w, "0123456789") == "" })
	if len(own) == 0 {
		return sharesWord(heard, all)
	}
	return sharesWord(heard, own) || !loses(heard, all) || (len(series) >= 2 && !loses(series, heard))
}

func sharesWord(a, b map[string]bool) bool {
	for w := range a {
		if b[w] {
			return true
		}
	}
	return false
}
