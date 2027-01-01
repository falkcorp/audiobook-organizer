// file: internal/plugins/maintenance/link_copies_identity.go
// guid: 787467f5-6cd3-4537-8a38-041a4456653a

package maintenance

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/regroup"
)

// What the lengths and the texts of two copies say about them being one
// recording. The rules come from the first preview on a real library (236 rows):
// every wrong row joined two volumes or parts whose lengths were 38 seconds or
// more apart, while 83 of the 144 others agreed to within lcSameSecs.

// lcTitle is the title lcCompare reads: "" for a placeholder ("read by
// narrator"), which many books share.
func lcTitle(title string) string {
	if authorname.IsPlaceholderTitle(title) {
		return ""
	}
	return title
}

// lcPlayLength is how long the files play the recording once, and whether they
// hold it more than once: the whole book in every file, the whole book in one
// file beside its chapters, or every chapter twice. audible is the length
// Audible lists, 0 when it is unknown: files that add up to it are the parts of
// one book, however equal they are.
func lcPlayLength(lens []int, audible int) (secs int, repeats bool) {
	for _, n := range lens {
		secs += n
	}
	if len(lens) < 2 || audible > 0 && secs*1000 >= audible*hcMinPermille && secs*1000 <= audible*hcMaxPermille {
		return secs, false
	}
	l := slices.Sorted(slices.Values(lens))
	longest := l[len(l)-1]
	if longest-l[0] <= lcSameSecs && regroup.IsBookLength(l[0]) {
		return longest, true
	}
	if len(l) > 2 && regroup.IsBookLength(longest) && lcSameLength(longest, secs-longest) {
		return longest, true
	}
	// Files cut to one length pair up too, so the pairs have to differ.
	if len(l) >= 6 && len(l)%2 == 0 {
		distinct := map[int]bool{}
		for i := 0; i < len(l); i += 2 {
			if l[i+1]-l[i] > 1 {
				return secs, false
			}
			distinct[l[i]] = true
		}
		if len(distinct)*3 >= len(l) {
			return secs / 2, true
		}
	}
	return secs, false
}

// lcLengthsAgree reports whether the lengths of two copies can only be those of
// one recording: equal totals, or as many files with equal lengths.
func lcLengthsAgree(a, b *lcCopy) bool {
	if a.secs <= 0 || b.secs <= 0 {
		return false
	}
	if max(a.secs, b.secs)-min(a.secs, b.secs) <= lcSameSecs {
		return true
	}
	if len(a.lens) < 2 || len(a.lens) != len(b.lens) {
		return false
	}
	for i := range a.lens {
		x, y := a.lens[i], b.lens[i]
		if (max(x, y)-min(x, y)-lcSameSecs)*200 > max(x, y) {
			return false
		}
	}
	return true
}

// lcRelated says what, besides the author and the length, makes two books with
// different titles one: "" when nothing does.
func lcRelated(a, b *lcCopy) string {
	if x, y := dcStr(a.core.ASIN), dcStr(b.core.ASIN); x != "" && strings.EqualFold(x, y) {
		return "the same ASIN"
	}
	if lcSameSeries(a, b) && a.core.SeriesSequence != nil && b.core.SeriesSequence != nil && *a.core.SeriesSequence == *b.core.SeriesSequence && *a.core.SeriesSequence > 0 {
		return "the same series and number"
	}
	if a.heardAs(b.core.Title) || b.heardAs(a.core.Title) {
		return "the title heard in the other copy"
	}
	x, y := lcWords(lcTitle(a.core.Title)), lcWords(lcTitle(b.core.Title))
	if lcSubset(x, y) || lcSubset(y, x) {
		return "one title inside the other"
	}
	return ""
}

func lcSameSeries(a, b *lcCopy) bool {
	return a.core.SeriesID != nil && b.core.SeriesID != nil && *a.core.SeriesID == *b.core.SeriesID
}

// lcFiller are the words of a title that name no book.
var lcFiller = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "and": true, "in": true, "to": true, "amp": true,
	"book": true, "volume": true, "vol": true, "part": true, "pt": true, "chapter": true, "disc": true, "cd": true, "track": true,
	"unabridged": true, "novel": true, "series": true, "prologue": true, "intro": true, "introduction": true,
	"credits": true, "opening": true, "unknown": true, "author": true, "audiobook": true, "mp3": true, "m4b": true,
}

// lcWords is the words of a title that say which book it is.
func lcWords(title string) map[string]bool {
	title = strings.NewReplacer("'", "", "’", "").Replace(strings.ToLower(title))
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(title, func(r rune) bool { return !unicode.IsLetter(r) }) {
		if !lcFiller[w] {
			out[w] = true
		}
	}
	return out
}

// lcSubset reports whether every word of a is in b; no words are in nothing.
func lcSubset(a, b map[string]bool) bool {
	for w := range a {
		if !b[w] {
			return false
		}
	}
	return len(a) > 0
}

// heardAs reports whether the spoken intro of c names title, in any order of
// its words, and no other volume.
func (c *lcCopy) heardAs(title string) bool {
	heard := dcStr(c.core.TranscribedTitle)
	if heard == "" || lcTitle(title) == "" || !lcSubset(lcWords(title), lcWords(heard)) {
		return false
	}
	want, got := lcNumbers(title), metadata.DetectVolumeNumber(heard)
	return len(want) == 0 || got == 0 || want[got]
}

// lcOtherPart says why two copies with one title or one length are different
// volumes or parts, "" when nothing does.
func lcOtherPart(a, b *lcCopy) string {
	x, y := metadata.DetectVolumeNumber(dcStr(a.core.TranscribedTitle)), metadata.DetectVolumeNumber(dcStr(b.core.TranscribedTitle))
	if x > 0 && y > 0 && x != y {
		return "are heard as volume " + strconv.Itoa(x) + " and volume " + strconv.Itoa(y)
	}
	if len(a.files) == 0 || len(b.files) == 0 {
		return ""
	}
	p, q := lcPartOf(a.files[0]), lcPartOf(b.files[0])
	if p != nil && q != nil && p[1] != q[1] && p[2] == q[2] {
		return "are in folders named " + p[0] + " and " + q[0]
	}
	m, n := lcTrackNumbers(a.files), lcTrackNumbers(b.files)
	if len(m) > 1 && len(n) > 1 && !slices.ContainsFunc(m, func(t int) bool { return slices.Contains(n, t) }) {
		return "have no track number in common"
	}
	return ""
}

var lcPartOfRe = regexp.MustCompile(`(?i)\b(\d+)\s+of\s+(\d+)\b`)

// lcPartOf is the "2 of 3" in the name of the folder of f.
func lcPartOf(f database.BookFileCore) []string {
	dirs := strings.Split(strings.ReplaceAll(f.FilePath, `\`, "/"), "/")
	if len(dirs) < 2 {
		return nil
	}
	return lcPartOfRe.FindStringSubmatch(dirs[len(dirs)-2])
}

// lcTrackNumbers is the last number in the name of each file, nil when one has
// none or all have the same.
func lcTrackNumbers(files []database.BookFileCore) []int {
	out := make([]int, 0, len(files))
	for _, f := range files {
		all := lcNumberRe.FindAllString(lcStem(f.FilePath), -1)
		if len(all) == 0 {
			return nil
		}
		n, err := strconv.Atoi(all[len(all)-1])
		if err != nil {
			return nil
		}
		out = append(out, n)
	}
	if len(slices.Compact(slices.Clone(out))) == 1 {
		return nil // the number of the book, not of a track
	}
	return out
}

// lcTrackTitleRe is a title taken from a track or a file: "Opening Credits -
// Elf Empire", "Dreamcatcher - 001", "The Salt Grows Heavy.mp3".
var lcTrackTitleRe = regexp.MustCompile(`(?i)^(?:opening|end|closing) credits\b|[-_ ]\d{3}$|\.(?:mp3|m4b|m4a)$`)

// lcBestTitled narrows copies of one file to the ones with the surest title:
// with applied metadata, then named by the spoken intro, then any title that is
// not a track's or the author's. Copies that carry
// different titles with nothing to tell them apart are a person's choice: sure
// is false.
func lcBestTitled(copies []*lcCopy) (best []*lcCopy, sure bool) {
	for stage := range 3 {
		if lcOneTitle(copies) {
			break
		}
		var some []*lcCopy
		for _, c := range copies {
			if stage == 0 && c.matched() || stage == 1 && c.heardAs(c.core.Title) || stage == 2 && c.title != "" && c.title != c.author && !lcTrackTitleRe.MatchString(c.core.Title) {
				some = append(some, c)
			}
		}
		if len(some) > 0 {
			copies = some
		}
	}
	sure = lcOneTitle(copies) && copies[0].title != ""
	return lcPrefer(copies), sure
}

// lcPrefer narrows copies with one title to those with applied metadata, or
// else with an ASIN.
func lcPrefer(copies []*lcCopy) []*lcCopy {
	var matched, asin []*lcCopy
	for _, c := range copies {
		if c.matched() {
			matched = append(matched, c)
		}
		if dcStr(c.core.ASIN) != "" {
			asin = append(asin, c)
		}
	}
	switch {
	case len(matched) > 0:
		return matched
	case len(asin) > 0:
		return asin
	}
	return copies
}

func lcOneTitle(copies []*lcCopy) bool {
	return !slices.ContainsFunc(copies, func(c *lcCopy) bool { return c.title != copies[0].title })
}
