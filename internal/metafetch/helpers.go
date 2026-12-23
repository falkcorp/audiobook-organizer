// file: internal/metafetch/helpers.go
// guid: 9a0b1c2d-3e4f-5a6b-7c8d-9e0f1a2b3c4d

package metafetch

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"

	"github.com/falkcorp/audiobook-organizer/internal/seqnum"

	"context"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

// importRootsRead is one read of the import-path list, taken on first use and
// then fixed: the roots, or the error that read failed with. A caller that makes
// several decisions about one book (resolveLibraryCopy) takes it once and passes
// it down, so every decision sees the same list. Two reads can disagree (the
// first failing, the second not), and a copy made on the strength of the second
// would copy a book the first read had only ever called protected for want of a
// list. It is lazy so a decision that never reaches a protected-path question
// (a book already under root_dir) reads nothing, as before.
type importRootsRead struct {
	mfs   *Service
	once  sync.Once
	roots []string
	err   error
}

// readImportRoots returns an import-path read that has not happened yet.
func (mfs *Service) readImportRoots() *importRootsRead {
	return &importRootsRead{mfs: mfs}
}

// get performs the read on the first call and returns the same result after.
func (r *importRootsRead) get() ([]string, error) {
	r.once.Do(func() { r.roots, r.err = r.mfs.importPathRoots() })
	return r.roots, r.err
}

// protectedListLoadedIn reports whether the protected-path lists the service
// checks (the Deluge save paths and the import-path list r) are usable; true
// when none is wired. An import-path list that cannot be read counts as not
// loaded, the same condition isProtectedPathIn fails closed on, so a caller that
// creates a library copy because "every book outside root_dir looks protected"
// refuses instead.
func (mfs *Service) protectedListLoadedIn(r *importRootsRead) bool {
	if mfs == nil {
		return true
	}
	if _, err := r.get(); err != nil {
		return false
	}
	return tagger.ProtectedListLoaded(mfs.safeWriteDeps.ProtectedCache)
}

// importPathRoots reads the import paths from the store: the one read
// isProtectedPath and the importRootsRead behind protectedListLoadedIn share. A failed read is logged (at
// most once a minute) and returned; nil roots and a nil error when no store is
// wired.
func (mfs *Service) importPathRoots() ([]string, error) {
	if mfs == nil || mfs.db == nil {
		return nil, nil
	}
	importPaths, err := roots.Installed().List(context.Background())
	if err != nil {
		logImportPathReadFailure(err)
		return nil, err
	}
	roots := make([]string, 0, len(importPaths))
	for _, ip := range importPaths {
		roots = append(roots, ip.Path)
	}
	return roots, nil
}

// The stripChapterFromTitle patterns, compiled once. They were compiled on
// every call -- ten regexps per title, 70% of what a legacy cache row's
// read-time filter allocated (BenchmarkGetCachedCandidates) and paid by every
// search's input resolution.
var (
	chapterTrackNumPrefixRe  = regexp.MustCompile(`^\d{1,3}\s*[-–.]\s*`)
	chapterBareNumPrefixRe   = regexp.MustCompile(`^\d{1,3}\s+`)
	chapterTrackWordPrefixRe = regexp.MustCompile(`(?i)^[Tt]rack\s*\d+\s*[-–.]\s*`)
	chapterDiscWordPrefixRe  = regexp.MustCompile(`(?i)^[Dd]is[ck]\s*\d+\s*[-–.]\s*`)
	chapterBracketPrefixRe   = regexp.MustCompile(`^\[.*?\]\s*[-–]?\s*`)
	chapterBracketSuffixRe   = regexp.MustCompile(`\s*\[.*?\]\s*$`)
	chapterSuffixRes         = []*regexp.Regexp{
		regexp.MustCompile(`(?i)[,:\s]*-?\s*(?:Book|Chapter|Part|Volume|Vol\.?|Pt\.?)\s*\d+[\.\d]*\s*$`),
		regexp.MustCompile(`(?i)\s*\((?:Book|Chapter|Part|Volume)\s*\d+[\.\d]*\)`),
		regexp.MustCompile(`(?i)\s*#\d+[\.\d]*\s*$`),
	}
	chapterQualifierRe = regexp.MustCompile(`(?i)\s*\((un)?abridged\)`)
)

func stripChapterFromTitle(title string) string {
	cleaned := title

	// Strip leading track/disc number prefixes from filenames
	// e.g. "01 - Title", "01. Title", "1 - Title", "123 - Title"
	cleaned = chapterTrackNumPrefixRe.ReplaceAllString(cleaned, "")
	// e.g. "01 Title" (bare number prefix followed by non-numeric text)
	if stripped := strings.TrimSpace(chapterBareNumPrefixRe.ReplaceAllString(cleaned, "")); stripped != "" {
		cleaned = stripped
	}
	// e.g. "Track 01 - Title", "Track01 - Title"
	cleaned = chapterTrackWordPrefixRe.ReplaceAllString(cleaned, "")
	// e.g. "Disc 1 - Title", "Disc01 - Title"
	cleaned = chapterDiscWordPrefixRe.ReplaceAllString(cleaned, "")

	// Strip leading bracketed series info like "[The Expanse 9.0]" or "[Series Name]"
	cleaned = chapterBracketPrefixRe.ReplaceAllString(cleaned, "")

	// Strip trailing bracketed info like "Title [Unabridged]"
	cleaned = chapterBracketSuffixRe.ReplaceAllString(cleaned, "")

	// Common patterns for chapters/books/parts/volumes
	for _, re := range chapterSuffixRes {
		cleaned = re.ReplaceAllString(cleaned, "")
	}

	// Strip audiobook qualifiers like "(Unabridged)", "(Abridged)", etc.
	cleaned = chapterQualifierRe.ReplaceAllString(cleaned, "")

	// Strip leading/trailing " - " artifacts from removals
	cleaned = strings.TrimLeft(cleaned, " -–")
	cleaned = strings.TrimRight(cleaned, " -–")
	cleaned = strings.TrimSpace(cleaned)

	// If stripping removed everything, return the original title
	if cleaned == "" {
		return strings.TrimSpace(title)
	}
	return cleaned
}

// stripSubtitle removes subtitle portions from a title, e.g.
// "Title: A Subtitle" -> "Title", "Title - A Subtitle" -> "Title".
// Returns the original title if no subtitle separator is found.
func stripSubtitle(title string) string {
	// Try colon separator first: "Title: Subtitle"
	if idx := strings.Index(title, ": "); idx > 0 {
		return strings.TrimSpace(title[:idx])
	}
	// Try dash separator: "Title - Subtitle"
	if idx := strings.Index(title, " - "); idx > 0 {
		return strings.TrimSpace(title[:idx])
	}
	// Try em-dash: "Title — Subtitle"
	if idx := strings.Index(title, " — "); idx > 0 {
		return strings.TrimSpace(title[:idx])
	}
	return title
}

// seriesDecoration matches a series-position decoration wherever it sits in a
// title: ", Book 04", "BK07", " Vol. 3", "(Spellheart Book 6)" → "(Spellheart)".
// Library titles carry these because the folder or tag named the series slot,
// but no provider indexes them, so a literal search for "Eternal Dominion, Book
// 04 - Assertions" returns nothing from all four providers while "Assertions" +
// author is an exact Audible hit (measured on prod 2026-09-05: the first 100
// books of a bulk fetch came back 73% not_found with every provider live, and
// each spot-checked miss was a real, findable book carrying a decoration).
// It deliberately leaves a preceding " - " alone so "Pip & Flinx - Book 1 For
// Love of Mother Not" keeps its separator ("Pip & Flinx - For Love of Mother
// Not") and can still be split; a separator left dangling is trimmed afterwards.
var seriesDecoration = regexp.MustCompile(`(?i)[\s,:]*\b(?:book|bk|vol(?:ume)?|part|pt|episode|ep)\.?\s*#?\d+(?:[.\d]*)\b`)

// separatorRun collapses the " - - " / " - : " debris a decoration removal
// leaves behind into a single " - ".
var separatorRun = regexp.MustCompile(`\s*[-–:,]\s*(?:[-–:,]\s*)+`)

// titleSegment splits a title at its subtitle separators.
var titleSegment = regexp.MustCompile(`\s+[-–—]\s+|:\s+`)

// bareSlot is a segment that is nothing but a series slot ("BK07", "Book 4", "3").
var bareSlot = regexp.MustCompile(`(?i)^(?:book|bk|vol(?:ume)?|part|pt)?\.?\s*#?\d+(?:[.\d]*)$`)

// tidyTitle cleans the debris a removal leaves behind and never returns "":
// a title that was nothing but the removed text comes back as orig.
func tidyTitle(cleaned, orig string) string {
	cleaned = separatorRun.ReplaceAllString(cleaned, " - ")
	cleaned = strings.ReplaceAll(cleaned, "()", "")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	cleaned = strings.Trim(cleaned, " -–—:,")
	if cleaned == "" {
		return strings.TrimSpace(orig)
	}
	return cleaned
}

// stripSeriesDecoration removes every series-position decoration from title and
// tidies the separators it leaves behind. It never returns "".
func stripSeriesDecoration(title string) string {
	return tidyTitle(seriesDecoration.ReplaceAllString(title, ""), title)
}

// bareSeriesNumber is the other folder convention: "The Expanse 04 - Cibola
// Burn", "Bobiverse 2 - For We Are Many" — a series name, a bare number, a
// separator, the book's own name. The number may be a decimal ("Stormlight
// Archive 2.5: Edgedancer", a novella between books).
var bareSeriesNumber = regexp.MustCompile(`^([^-–—:]+?)\s+(\d{1,3}(?:\.\d+)?)\s*[-–—:]\s+(.+)$`)

// slotOfSeries matches " of <series>" right after a decoration: "A Game of
// Thrones: Book 1 of A Song of Ice and Fire" names the BOOK first and the
// series after the slot.
var slotOfSeries = regexp.MustCompile(`^\s+of\s+(.+?)(?:\s+[-–—]\s+|:\s+|\)|$)`)

// genericTitleWords are words that name a KIND of book, not a book: an anchor
// made only of these ("A Novel") would accept any book of that kind.
var genericTitleWords = map[string]bool{
	"novel": true, "novella": true, "story": true, "stories": true, "book": true, "books": true,
	"series": true, "edition": true, "unabridged": true, "abridged": true, "audiobook": true,
	"collection": true, "volume": true, "complete": true, "tale": true, "tales": true,
	"trilogy": true, "saga": true, "chronicles": true, "omnibus": true, "anthology": true,
}

// splitSeriesDecoration reads the series slot out of rawTitle: base is the
// decoration-free title, series the name the slot belongs to, and bookName the
// book's own name — or "" when the title names nothing but the series and its
// number, or when no series can be told apart. found is false when there is no
// slot at all.
//
//	"Eternal Dominion, Book 04 - Assertions"      → series "Eternal Dominion", book "Assertions"
//	"Pip & Flinx - Book 1 For Love of Mother Not" → "Pip & Flinx", "For Love of Mother Not"
//	"Champion of Deania: A Cult… (Spellheart Book 6)" → "Spellheart", "Champion of Deania: A Cult…"
//	"A Game of Thrones: Book 1 of A Song of Ice and Fire" → "A Song of Ice and Fire", "A Game of Thrones"
//	"Foundation and Empire (Foundation Book 2)"   → "Foundation", "Foundation and Empire"
//	"The Expanse 04 - Cibola Burn"                → "The Expanse", "Cibola Burn"
//	"Path Of The Voidwalker - BK07"               → "Path Of The Voidwalker", "" (no book name)
//	"Mistborn: The Final Empire (Book 1)"         → "", "" (a bare slot names no series)
func splitSeriesDecoration(rawTitle string) (base, series, bookName string, found bool) {
	base = stripChapterFromTitle(stripSeriesDecoration(rawTitle))
	loc := seriesDecoration.FindStringIndex(rawTitle)
	if loc == nil {
		if m := bareSeriesNumber.FindStringSubmatch(rawTitle); m != nil {
			series = strings.TrimSpace(m[1])
			bookName = tidyTitle(stripChapterFromTitle(stripSeriesDecoration(m[3])), "")
			return base, series, usableBookName(bookName, series, base), true
		}
		return base, "", "", false
	}
	before, after := rawTitle[:loc[0]], rawTitle[loc[1]:]
	// "Book 1 of <series>": the book is what precedes the slot.
	if m := slotOfSeries.FindStringSubmatch(after); m != nil {
		series = strings.Trim(strings.TrimSpace(m[1]), " -–—:,()")
		bookName = tidyTitle(stripChapterFromTitle(stripSeriesDecoration(before)), "")
		return base, series, usableBookName(bookName, series, base), true
	}
	// Otherwise the series is the tail of the segment the slot sits in.
	segs := titleSegment.Split(before, -1)
	tail := segs[len(segs)-1]
	if i := strings.LastIndex(tail, "("); i >= 0 {
		tail = tail[i+1:]
	}
	series = strings.Trim(strings.TrimSpace(tail), " -–—:,(")
	if series == "" {
		return base, "", "", true
	}
	// Remove THAT occurrence of the series name — the one adjacent to the slot,
	// not the first one in the title ("Foundation and Empire (Foundation Book 2)").
	at := strings.LastIndex(strings.ToLower(before), strings.ToLower(series))
	bookName = tidyTitle(stripChapterFromTitle(stripSeriesDecoration(rawTitle[:at]+after)), "")
	return base, series, usableBookName(bookName, series, base), true
}

// usableBookName returns bookName when it can anchor a search, else "".
func usableBookName(bookName, series, base string) string {
	if len(bookName) < 3 || bareSlot.MatchString(bookName) || strings.EqualFold(bookName, base) || strings.EqualFold(bookName, series) {
		return ""
	}
	if len(anchorWords(bookName, series)) == 0 {
		return ""
	}
	return bookName
}

// anchorWords are the significant words of bookName, minus kind-of-book
// words, that a result must carry. The set is usable only if at least one of
// them is not the series' own word — every sibling carries those, so a name
// made of nothing else ("Foundation") cannot tell the book from another. When
// it is usable the series words stay IN the anchor: "Foundation and Empire"
// must match both, or "The Complete Empire Trilogy" would do.
func anchorWords(bookName, series string) map[string]bool {
	seriesWords := SignificantWords(series)
	anchor := map[string]bool{}
	distinguishing := false
	for w := range SignificantWords(bookName) {
		if genericTitleWords[w] {
			continue
		}
		anchor[w] = true
		if !seriesWords[w] {
			distinguishing = true
		}
	}
	if !distinguishing {
		return map[string]bool{}
	}
	return anchor
}

// titleVariant is one further query to try after the literal titles miss.
type titleVariant struct {
	Query string
	// Anchor is the set of words a result's title must carry for the result
	// to count (see keepAnchored). Every variant is anchored on BOTH search
	// paths: the bulk walk caches and ledgers a hit unseen, and the
	// interactive search shares its result path with it. Neither may be
	// handed the series' other books as this one.
	Anchor map[string]bool
	// Exact additionally refuses a result whose title carries a significant
	// word the anchor lacks. Set for a part-suffix stem ("Rogue Lawyer" from
	// "Rogue Lawyer - 001"): the stem may be a series name ("Wheel of Time -
	// 003"), and "The Wheel of Time Companion" carries every anchor word.
	Exact bool
	// Allowed, when set, widens what Exact accepts: a result title may carry
	// any word of the book's full title, not only the anchor's. Set for a
	// title segment ("The Final Empire" from "Brandon Sanderson - Mistborn 01 -
	// The Final Empire"), where the provider's title may keep the series word
	// ("Mistborn: The Final Empire") but a sibling's never names only words
	// our own title has.
	Allowed map[string]bool
	// Nums is the numbers an Exact result's title may carry (numberSet of
	// the text Allowed came from; the query's when nil). SignificantWords
	// drops tokens of two characters or fewer, so a number would otherwise
	// never count against a result: "Mistborn 2" would pass for book 1.
	Nums map[string]bool
	// Strict narrows keepVariant's generic-word exemption: a set-naming word
	// (omnibusWords: "complete", "collection", "series", "trilogy", "box
	// set") must be one of ours too, and a result naming a set
	// (omnibusTitle) is refused unless our own title does. Other generic
	// words stay exempt: "(Unabridged)", "A Novel", "Unabridged Edition". Set for a subtitle head ("Harry Potter" from "Harry Potter: The
	// Philosopher's Stone"), which is so often the series name that
	// "Harry Potter: The Complete Collection" would otherwise pass.
	Strict bool
}

// titleOnlyAllowed reports whether the variant may be searched WITHOUT an
// author: a single anchor word ("Assertions") is too little to accept a
// title-only answer on, so such a variant is tried only with the author.
func (v titleVariant) titleOnlyAllowed() bool { return len(v.Anchor) >= 2 }

// extraTitleVariants returns the further search titles worth trying, in
// order, after searchTitle (the chapter-stripped title) and rawTitle have both
// come back empty from a provider: the book's own name, then the
// decoration-free title, both anchored on the book name's distinguishing
// words. Callers try them only on that miss, so a book the first two queries
// find costs no extra provider calls. Nothing comes back when the title has
// no series slot, or names only a series and a number ("Path Of The
// Voidwalker - BK07" cannot be told from its siblings by any query, so the
// book stays not_found and retryable), or has a book name made only of
// generic words ("A Novel").
func extraTitleVariants(rawTitle, searchTitle string) []titleVariant {
	base, series, bookName, found := splitSeriesDecoration(rawTitle)
	if !found {
		if v := partSuffixVariant(rawTitle, searchTitle); v != nil {
			return v
		}
		seen := map[string]bool{
			strings.ToLower(strings.TrimSpace(searchTitle)): true,
			strings.ToLower(strings.TrimSpace(rawTitle)):    true,
		}
		out := segmentVariant(rawTitle, seen)
		return append(out, subtitleVariant(rawTitle, seen)...)
	}
	if bookName == "" {
		return nil
	}
	anchor := anchorWords(bookName, series)
	seen := map[string]bool{
		strings.ToLower(strings.TrimSpace(searchTitle)): true,
		strings.ToLower(strings.TrimSpace(rawTitle)):    true,
	}
	var out []titleVariant
	for _, q := range []string{bookName, base} {
		q = strings.Trim(strings.TrimSpace(q), " -–—:,")
		key := strings.ToLower(q)
		if len(q) < 3 || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, titleVariant{Query: q, Anchor: anchor})
	}
	return append(out, segmentVariant(rawTitle, seen)...)
}

// dashSegment and spacedColon split a rip-style title into its fields. A
// spaced colon ("Knaves over Queens : Wild Cards") is the rip convention for
// "Title : Series"; an unspaced one is a real subtitle and is left alone.
var (
	dashSegment = regexp.MustCompile(`\s+[-–—]\s+`)
	spacedColon = regexp.MustCompile(`\s+:\s+`)
	// seriesNumber is a standalone position token ("01", "Book 03"); "1984"
	// or "11/22/63" is a title, so "1984 - George Orwell" is not a rip title.
	seriesNumber = regexp.MustCompile(`(?:^|\s)#?\d{1,3}(?:\s|$)`)
	hasLetter    = regexp.MustCompile(`\pL`)
)

// segmentVariant returns the book's own name out of a rip-style title as an
// Exact variant: the last dash field of "Legend of Drizzt Book 03 - The Dark
// Elf Trilogy - Sojourn", "The Sorcerer's Ring - 04 - A Cry of Honor" or
// "Brandon Sanderson - Mistborn 01 - The Final Empire", and the field before a
// spaced colon. A dash title qualifies only with three or more fields or a
// number before the last one, so "Dune - Frank Herbert" is not searched as
// "Frank Herbert". The result must carry every word of the field and nothing
// our full title lacks, so a sibling ("The Well of Ascension") never passes;
// one that keeps the series word ("Mistborn: The Final Empire") does.
func segmentVariant(rawTitle string, seen map[string]bool) []titleVariant {
	title := stripChapterFromTitle(rawTitle)
	var field string
	if parts := spacedColon.Split(title, 2); len(parts) == 2 {
		field = parts[0]
	} else {
		parts := dashSegment.Split(title, -1)
		if len(parts) < 2 {
			return nil
		}
		if len(parts) < 3 && !seriesNumber.MatchString(strings.Join(parts[:len(parts)-1], " ")) {
			return nil
		}
		field = parts[len(parts)-1]
	}
	field = strings.Trim(strings.TrimSpace(field), " -–—:,")
	key := strings.ToLower(field)
	anchor := anchorWords(field, "")
	if len(field) < 3 || !hasLetter.MatchString(field) || len(anchor) == 0 || seen[key] {
		return nil
	}
	seen[key] = true
	allowed := SignificantWords(title)
	for w := range anchor {
		allowed[w] = true
	}
	return []titleVariant{{Query: field, Anchor: anchor, Exact: true, Allowed: allowed, Nums: numberSet(title)}}
}

// unspacedSubtitle splits "Title: Subtitle" at a colon with no space before
// it -- the shape of a real subtitle ("In Fire Forged: Worlds of Honor V").
// A spaced colon is the rip convention segmentVariant reads.
var unspacedSubtitle = regexp.MustCompile(`^(.*\S):\s+\S`)

// subtitleVariant returns the title before an unspaced colon ("In Fire
// Forged: Worlds of Honor V" -> "In Fire Forged") as an Exact variant whose
// Allowed words are the full title's: a provider that lists the book under
// its main title alone, or with the same subtitle, is accepted; a sibling
// carrying another subtitle ("Mistborn: The Well of Ascension") is not, and
// neither is the series' omnibus ("Harry Potter: The Complete Collection",
// "The Wheel of Time Series", "Star Wars Trilogy"; titleVariant.Strict).
// Allowed makes keepVariant require a person of ours to vouch, so it is
// anchored on the author (or narrator). The main title needs two or more
// distinguishing words: a one-word head is usually the series ("Mistborn:
// The Final Empire", "Dune: House Atreides"), and would accept the series'
// omnibus. A chapter fragment (metadata.IsLikelyChapterFragment) or an
// unsearchable head offers nothing: a fragment is skipped, never cleaned
// into its parent's title.
func subtitleVariant(rawTitle string, seen map[string]bool) []titleVariant {
	if metadata.IsLikelyChapterFragment(rawTitle) {
		return nil
	}
	m := unspacedSubtitle.FindStringSubmatch(strings.TrimSpace(rawTitle))
	if m == nil {
		return nil
	}
	head := strings.Trim(strings.TrimSpace(m[1]), " -–—:,")
	key := strings.ToLower(head)
	anchor := anchorWords(head, "")
	// A head that may be a part ("Cobra 100 of 151", "The Sunrise Lands 1";
	// metadata.NeedsFolderEvidence) is not tried: this ladder has no folder
	// to judge it by.
	if len(anchor) < 2 || seen[key] || metadata.MayBeUnsearchableTitle(head) || metadata.NeedsFolderEvidence(head) {
		return nil
	}
	seen[key] = true
	allowed := SignificantWords(rawTitle)
	for w := range anchor {
		allowed[w] = true
	}
	return []titleVariant{{Query: head, Anchor: anchor, Exact: true, Allowed: allowed, Nums: numberSet(rawTitle), Strict: true}}
}

// omnibusWords name a set of books rather than one: "The Complete
// Collection", "The Wheel of Time Series", "Star Wars Trilogy", "Box Set".
var omnibusWords = map[string]bool{
	"collection": true, "omnibus": true, "series": true, "trilogy": true, "quartet": true,
	"complete": true, "box": true, "boxed": true, "boxset": true, "anthology": true, "books": true,
}

// omnibusTitle reports whether title names a set of books (omnibusWords).
func omnibusTitle(title string) bool {
	return omnibusTitleIn(SignificantWords(title))
}

func omnibusTitleIn(words map[string]bool) bool {
	for w := range words {
		if omnibusWords[w] {
			return true
		}
	}
	return false
}

// partSuffixVariant returns the title without its part number ("Rogue Lawyer -
// 001" → "Rogue Lawyer") as an Exact variant. Multi-part rips carry the suffix
// in the book title, and no provider finds the title with it.
func partSuffixVariant(rawTitle, searchTitle string) []titleVariant {
	_, stem, ok := seqnum.PartSuffix(rawTitle)
	if !ok {
		return nil
	}
	stem = strings.Trim(strings.TrimSpace(stem), " -–—:,")
	anchor := anchorWords(stem, "")
	if len(stem) < 3 || len(anchor) == 0 || strings.EqualFold(stem, strings.TrimSpace(searchTitle)) {
		return nil
	}
	return []titleVariant{{Query: stem, Anchor: anchor, Exact: true}}
}

// keepVariant returns the results v accepts: an Exact variant first drops any
// result whose title has a significant, non-generic word outside the anchor
// or that names no author, then keepAnchored applies. With no person of the
// book's own to vouch, an Exact hit stands only when every result names the
// same author: two authors' books of one title are ambiguous, so none is kept.
func keepVariant(results []metadata.BookMetadata, v titleVariant, people string) []metadata.BookMetadata {
	if v.Exact {
		allowed := v.Anchor
		var peopleWords map[string]bool
		if v.Allowed != nil {
			// A segment is searched only with a person of ours to vouch, and a
			// title word naming that person ("Brandon Sanderson - …" puts the
			// author in our title) is not a title word the result may carry.
			if strings.TrimSpace(people) == "" {
				return nil
			}
			allowed = v.Allowed
			peopleWords = SignificantWords(people)
		}
		nums := v.Nums
		if nums == nil {
			nums = numberSet(v.Query)
		}
		var exact []metadata.BookMetadata
		for _, r := range results {
			ok := strings.TrimSpace(r.Author) != ""
			for _, n := range titleNumbers(r.Title) {
				if !nums[n] {
					ok = false
				}
			}
			if v.Strict && omnibusTitle(r.Title) && !omnibusTitleIn(allowed) {
				ok = false
			}
			for w := range SignificantWords(r.Title) {
				exempt := genericTitleWords[w] && !(v.Strict && omnibusWords[w])
				if !exempt && (!allowed[w] || (peopleWords[w] && !v.Anchor[w])) {
					ok = false
					break
				}
			}
			if ok {
				exact = append(exact, r)
			}
		}
		results = exact
		if strings.TrimSpace(people) == "" {
			for _, r := range results[min(1, len(results)):] {
				if !strings.EqualFold(strings.TrimSpace(r.Author), strings.TrimSpace(results[0].Author)) {
					return nil
				}
			}
		}
	}
	return keepAnchored(results, v.Anchor, people)
}

// anchorNamed reports whether r names every anchor word in its title, subtitle
// or series: providers list "The Saga of Tanya the Evil, Vol. 8" with the
// book's own name as the subtitle. The series alone never names a book, as
// every sibling carries it, so one of the words must be in the title or
// subtitle and not in the series' name, unless those two carry them all.
func anchorNamed(r metadata.BookMetadata, anchor map[string]bool) bool {
	own := SignificantWords(r.Title + " " + r.Subtitle)
	if coversWords(r.Title+" "+r.Subtitle, anchor) {
		return true
	}
	series := SignificantWords(r.Series)
	distinct := false
	for w := range anchor {
		if !own[w] && !series[w] {
			return false
		}
		distinct = distinct || (own[w] && !series[w])
	}
	return distinct
}

// keepAnchored returns the results that name this book: every anchor word in
// its names (anchorNamed), and a person in common with people (the book's author and
// narrator — the two are often swapped in audiobook tags) whenever the result
// names one. A one-word anchor ("Assertions") is too little on its own, so
// such a result must ALSO name a matching person; a provider that omits the
// author cannot vouch for it.
func keepAnchored(results []metadata.BookMetadata, anchor map[string]bool, people string) []metadata.BookMetadata {
	var kept []metadata.BookMetadata
	for _, r := range results {
		if !anchorNamed(r, anchor) {
			continue
		}
		ok := true
		if r.Author != "" && strings.TrimSpace(people) != "" {
			// The same person (sharesPerson: full name or surname), not a
			// shared word: "Michael Grant" does not vouch for "Michael
			// Connelly"'s book.
			ok = sharesPerson(r.Author, people)
		} else if len(anchor) < 2 {
			ok = false
		}
		if ok {
			kept = append(kept, r)
		}
	}
	return kept
}

// LedgerResultJSON is the per-book ledger row the bulk fetchers write. Built
// with the JSON encoder because variant is library title data: %q would turn
// a stray byte into an escape JSON does not have.
func LedgerResultJSON(status, source, variant string) string {
	b, err := json.Marshal(struct {
		Status  string `json:"status"`
		Source  string `json:"source"`
		Variant string `json:"variant,omitempty"`
	}{status, source, variant})
	if err != nil {
		return `{"status":"","source":""}`
	}
	return string(b)
}

// providerSentinel reports a control-plane refusal — a gate hold, an open
// circuit breaker, a spent daily quota or no usable instance — that every
// later attempt against the same source in this ladder would repeat
// verbatim. Callers stop the ladder on one.
func providerSentinel(err error) bool {
	return metadata.IsGateRefusal(err)
}

// keepDiagnosis is the error to carry forward after next: a sentinel never
// displaces a real diagnosis (the 4xx body, the decode failure) already held,
// so what the ledger and the dialog show is what the provider actually said.
func keepDiagnosis(cur, next error) error {
	if cur != nil && providerSentinel(next) {
		return cur
	}
	return next
}

// protectedPathLog reports a path that was treated as protected because its symlinks
// could not be resolved (pathutil.UnderProtectedPath fails closed).
var protectedPathLog = logger.New("metafetch.protected-path")

// importPathReadFailureRelog is how often an unreadable import-path list is
// reported: every path checked while the read fails is refused, so one line per
// check would flood the log during a whole-library run.
const importPathReadFailureRelog = time.Minute

var (
	importPathReadFailureMu   sync.Mutex
	importPathReadFailureLast time.Time
)

// logImportPathReadFailure reports a failed import-path read at most once per
// importPathReadFailureRelog.
func logImportPathReadFailure(err error) {
	importPathReadFailureMu.Lock()
	defer importPathReadFailureMu.Unlock()
	if !importPathReadFailureLast.IsZero() && time.Since(importPathReadFailureLast) < importPathReadFailureRelog {
		return
	}
	importPathReadFailureLast = time.Now()
	protectedPathLog.Warn("treating paths as protected: cannot read the import-path list: error=%s",
		logger.SanitizeLogValue(err.Error()))
}

// isProtectedPath returns true if the file path is within import or iTunes paths.
// Method on *Service so it uses mfs.db rather than database.GetGlobalStore
// (SERVER-GLOBAL-STORE-AUDIT phase 4).
func (mfs *Service) isProtectedPath(filePath string) bool {
	return mfs.isProtectedPathIn(mfs.readImportRoots(), filePath)
}

// isProtectedPathIn is isProtectedPath decided from the import-path read r
// instead of a fresh one; a failed read protects every path.
func (mfs *Service) isProtectedPathIn(r *importRootsRead, filePath string) bool {
	absPath, _ := filepath.Abs(filePath)

	// Deluge save paths and the static protected prefixes: the same cache
	// the tag-write guard uses. Until 2026-09-14 this checked only import
	// roots and the iTunes library, so a book seeding from a Deluge save_path
	// passed as unprotected here. An unloaded Deluge list answers "not
	// protected" for everything, so it counts as protected: nothing is
	// written or moved on that answer.
	if mfs != nil {
		if c := mfs.safeWriteDeps.ProtectedCache; c != nil {
			if !tagger.ProtectedListLoaded(c) || c.IsProtected(absPath) {
				return true
			}
		}
	}

	// The static rules, on the path as spelled and with its symlinks resolved
	// (pathutil.UnderProtectedPath): the import paths, the folders of the iTunes
	// library files, any "iTunes Media" folder and the .failed/ quarantine
	// folder. A path that cannot be resolved counts as protected.
	// Fail closed: without the import paths nothing can be shown to be
	// outside an import folder, and callers write or move on "not protected".
	// True means "leave the file alone" to all of them.
	rootsRead, rerr := r.get()
	if rerr != nil {
		return true
	}
	roots := append([]string(nil), rootsRead...)
	if config.AppConfig.ITunes.LibraryReadPath != "" {
		roots = append(roots, filepath.Dir(config.AppConfig.ITunes.LibraryReadPath))
	}
	if config.AppConfig.ITunes.LibraryITLPath != "" {
		roots = append(roots, filepath.Dir(config.AppConfig.ITunes.LibraryITLPath))
	}
	protected, err := pathutil.UnderProtectedPath(absPath, roots)
	if err != nil && pathutil.ShouldLogProtectedPathError(err) {
		protectedPathLog.Warn("treating path as protected: cannot resolve its symlinks: path=%s error=%s",
			logger.SanitizeLogValue(filePath), logger.SanitizeLogValue(err.Error()))
	}
	return protected
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// MetadataFieldState represents the state of a single metadata field.
type MetadataFieldState struct {
	FetchedValue   any  `json:"fetched_value,omitempty"`
	OverrideValue  any  `json:"override_value,omitempty"`
	OverrideLocked bool `json:"override_locked"`
	// LockSource is database.MetadataFieldState.LockSource: who set the lock
	// when it was not a person ("repair:<op id>"). A path where a person
	// sets, edits, locks or unlocks the field clears it.
	LockSource string    `json:"lock_source,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// metadataFieldState is the unexported spelling of MetadataFieldState, used by
// ~15 call sites in this package. NOT dead: the plan for the 2026-09-01
// provenance unification listed it for deletion "if it has no users left", and
// it has plenty -- checked rather than assumed.
type metadataFieldState = MetadataFieldState

// updateFetchedMetadataState records provider values as each field's fetched
// value, under the book's field-state stripe (WithStateSnapshot). Each field
// written is stamped with the time of this write.
func (mfs *Service) updateFetchedMetadataState(bookID string, values map[string]any) error {
	if mfs == nil || mfs.db == nil {
		return fmt.Errorf("database not initialized")
	}
	return WithStateSnapshot(mfs.db, bookID, func(state map[string]metadataFieldState) error {
		now := time.Now()
		for field, value := range values {
			entry := state[field]
			entry.FetchedValue = value
			entry.UpdatedAt = now
			state[field] = entry
		}
		return nil
	})
}

func stringVal(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func intVal(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// dedupeBookFilesByPath collapses book_file rows that share the same cleaned
// absolute path, keeping the best-evidenced row per path.
//
// This is DUPROW-1, the fix for the 2026-08-21 prod incident: book
// 01KZR9GEH5ZQW9CV1EN130Y7C0 held 42 book_file rows for 21 distinct paths.
// Every apply-pipeline load site fed the raw, duplicated row list straight
// into its downstream logic, so every file's tags were written twice
// ("wrote metadata back to" logged twice per path), the pathOrganizer
// computed 42 target paths for 21 files ("file naming pattern does not
// distinguish... files=42"), and the second rename pass for a given path
// failed with "stat rename source ...: no such file or directory" because
// the first pass had already moved the file out from under it. Calling this
// once, immediately after every GetBookFiles load in the apply pipeline,
// makes it impossible for one path to be processed twice in a single run.
//
// The keeper preference order below is copied by hand from the repo's
// existing, data-loss-reviewed ranking in
// internal/plugins/maintenance/dedupe_book_file_rows.go's rankKeeper: a
// fingerprint costs a full-file decode and cannot be guessed back, so it
// outranks everything; then a known duration; then a file hash; then the
// lexicographically smallest ID, so a dry run and the run that follows it
// pick the same survivor. rankKeeper is unexported in another package and
// cannot be imported here — if either order changes, the other must change
// with it.
func dedupeBookFilesByPath(bookID string, files []database.BookFile) []database.BookFile {
	if len(files) < 2 {
		return files
	}
	// better reports whether cand should replace cur as the keeper for a path.
	// SAME ORDER as maintenance.rankKeeper (see doc comment above).
	better := func(cand, cur database.BookFile) bool {
		cf, uf := len(cand.AcoustIDFingerprint) > 0, len(cur.AcoustIDFingerprint) > 0
		if cf != uf {
			return cf
		}
		_, cd := cand.DurationSec()
		_, ud := cur.DurationSec()
		if cd != ud {
			return cd
		}
		ch, uh := strings.TrimSpace(cand.FileHash) != "", strings.TrimSpace(cur.FileHash) != ""
		if ch != uh {
			return ch
		}
		return cand.ID < cur.ID
	}

	idx := make(map[string]int, len(files))
	out := make([]database.BookFile, 0, len(files))
	for _, f := range files {
		key := strings.TrimSpace(f.FilePath)
		if key == "" {
			// A pathless row is not a duplicate of anything; pass it through
			// so this helper never changes which rows exist, only how many
			// twins of a real path do. Downstream (internal/organizer/pipeline.go)
			// already drops empty-path rows.
			out = append(out, f)
			continue
		}
		// Byte-exact comparison after Clean/TrimSpace — do NOT lowercase. The
		// library lives on a case-sensitive NAS mount, so two case-different
		// paths are two real files, not duplicates.
		key = filepath.Clean(key)
		if at, seen := idx[key]; seen {
			if better(f, out[at]) {
				out[at] = f
			}
			continue
		}
		idx[key] = len(out)
		out = append(out, f)
	}

	if len(out) != len(files) {
		slog.Warn("duplicate book_file rows collapsed",
			"book_id", logger.SanitizeLogValue(bookID), "rows", len(files), "distinct", len(out),
			"collapsed", len(files)-len(out))
	}
	return out
}

// NonEmpty maps "" to a nil `any` and any other string to itself.
//
// Exported and canonical here because BuildMetadataProvenance below depends on
// it: moving the function without it would have meant a THIRD copy of a helper
// that already existed twice (internal/audiobooks, internal/server). Both of
// those are now one-line aliases to this, so there is one implementation and no
// call site had to change.
//
// The nil matters: a provenance entry distinguishes "this field has no value"
// from "this field is the empty string", and a bare "" would collapse them.
func NonEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// BuildMetadataProvenance constructs a per-field provenance map for the
// audiobook metadata panel, combining file-extracted, fetched, stored, and
// override values with their effective resolution.
//
// Lives here because BOTH callers already import metafetch (audiobooks/organize.go,
// audiobooks/rename.go, server/server_metadata.go) and metafetch imports neither,
// so this is a move rather than an extraction -- no new package, no new edge in
// the dependency graph, and MetadataFieldState was already the canonical type.
//
// It was two byte-identical 79-line copies until 2026-09-01, in internal/audiobooks
// and internal/server, differing only in which spelling of the field-state type
// they named. The server copy had ZERO production callers -- its only caller was
// its own test -- which is the same shape as isInitialToken, removed in #3029:
// dead production code kept alive by the test written for it.
func BuildMetadataProvenance(book *database.Book, state map[string]MetadataFieldState, meta metadata.Metadata, authorName, seriesName string, comparisonValues map[string]any) map[string]database.MetadataProvenanceEntry {
	if state == nil {
		state = map[string]MetadataFieldState{}
	}

	provenance := map[string]database.MetadataProvenanceEntry{}

	addEntry := func(field string, fileValue any, storedValue any) {
		entryState := state[field]
		effectiveSource := ""
		var effectiveValue any
		switch {
		case entryState.OverrideValue != nil:
			effectiveSource = "override"
			effectiveValue = entryState.OverrideValue
		case storedValue != nil:
			effectiveSource = "stored"
			effectiveValue = storedValue
		case entryState.FetchedValue != nil:
			effectiveSource = "fetched"
			effectiveValue = entryState.FetchedValue
		case fileValue != nil:
			effectiveSource = "file"
			effectiveValue = fileValue
		}

		var updatedAt *time.Time
		if !entryState.UpdatedAt.IsZero() {
			ts := entryState.UpdatedAt.UTC()
			updatedAt = &ts
		}

		entry := database.MetadataProvenanceEntry{
			FileValue:       fileValue,
			FetchedValue:    entryState.FetchedValue,
			StoredValue:     storedValue,
			OverrideValue:   entryState.OverrideValue,
			OverrideLocked:  entryState.OverrideLocked,
			LockSource:      entryState.LockSource,
			EffectiveValue:  effectiveValue,
			EffectiveSource: effectiveSource,
			UpdatedAt:       updatedAt,
		}

		if comparisonValues != nil {
			if cv, ok := comparisonValues[field]; ok {
				entry.ComparisonValue = cv
			}
		}

		provenance[field] = entry
	}

	addEntry("title", meta.Title, book.Title)
	addEntry("author_name", meta.Artist, authorName)
	addEntry("narrator", meta.Narrator, stringVal(book.Narrator))
	addEntry("series_name", meta.Series, seriesName)
	addEntry("publisher", meta.Publisher, stringVal(book.Publisher))
	addEntry("language", meta.Language, stringVal(book.Language))
	addEntry("audiobook_release_year", meta.Year, intVal(book.AudiobookReleaseYear))
	addEntry("isbn10", meta.ISBN10, stringVal(book.ISBN10))
	addEntry("isbn13", meta.ISBN13, stringVal(book.ISBN13))
	addEntry("genre", meta.Genre, stringVal(book.Genre))
	addEntry("album", meta.Album, book.Title)
	addEntry("asin", NonEmpty(meta.ASIN), stringVal(book.ASIN))
	var seriesIdx any
	if meta.SeriesIndex > 0 {
		seriesIdx = meta.SeriesIndex
	}
	addEntry("series_index", seriesIdx, intVal(book.SeriesSequence))
	addEntry("print_year", NonEmpty(meta.PrintYear), intVal(book.PrintYear))
	addEntry("edition", NonEmpty(meta.Edition), stringVal(book.Edition))
	addEntry("description", NonEmpty(meta.Comments), stringVal(book.Description))
	addEntry("book_id", NonEmpty(meta.BookOrganizerID), book.ID)
	addEntry("open_library_id", NonEmpty(meta.OpenLibraryID), stringVal(book.OpenLibraryID))
	addEntry("hardcover_id", NonEmpty(meta.HardcoverID), stringVal(book.HardcoverID))
	addEntry("google_books_id", NonEmpty(meta.GoogleBooksID), stringVal(book.GoogleBooksID))

	return provenance
}

// pathUnderRoot reports whether p is root itself or inside it, compared on a
// path-separator boundary after cleaning both. A bare strings.HasPrefix made
// "/library-old/x.m4b" count as inside a root of "/library", so a book outside
// the library could be taken for a library copy and have its files moved.
func pathUnderRoot(p, root string) bool {
	if p == "" || root == "" {
		return false
	}
	p, root = filepath.Clean(p), filepath.Clean(root)
	if p == root {
		return true
	}
	if root == string(filepath.Separator) {
		return filepath.IsAbs(p)
	}
	return strings.HasPrefix(p, root+string(filepath.Separator))
}
