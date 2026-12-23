// file: internal/metafetch/search_title_clean.go
// guid: d49bbfe9-c316-413c-a4f2-12e5f71d88fa

package metafetch

import (
	"regexp"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

var (
	// trackOfTotalRe is a three-digit track and the set's last one ("Winds Of
	// Change 001 - 99").
	trackOfTotalRe = regexp.MustCompile(`^(.*\pL.*?)\s+0\d{2}\s+[-–—]\s+\d{2,3}$`)
	// labelledSlotTrackRe is a track behind a labelled slot ("The Halcyon
	// System Book 03 001"): the slot gave the position, so the zero-padded
	// number is not one.
	labelledSlotTrackRe = regexp.MustCompile(`(?i)^(.*\pL.*?\b(?:book|bk|vol(?:ume)?)\.?\s*#?\d{1,3})\s+(?:[-–—]\s+)?0\d{1,2}$`)
	// parenTrackRe is a track behind a closing parenthesis ("Surviving Home
	// (Survivalist 02) — 01").
	parenTrackRe = regexp.MustCompile(`^(.*\pL.*\))\s+(?:[-–—]\s+)?0\d{1,2}$`)
	// parenSlotRe is "<series> [#]<n>" inside a trailing parenthesis ("The
	// Hollywood Series #3").
	parenSlotRe = regexp.MustCompile(`^(.*\pL.*?)[\s,]+#?(\d{1,3}(?:\.\d+)?)$`)
	// fileCodeRe is a series code a ripper put in front of the name ("EV01
	// Dies the Fire", "TMW 02 Winds Of Change"): capitals and a zero-padded
	// number, so "MI5", "AK47" and "WW2" are never one.
	fileCodeRe = regexp.MustCompile(`^[A-Z]{2,5}\s?0\d\s+(?:[-–—]\s+)?(\pL.*)$`)
	// zeroPaddedTailRe is a zero-padded number ending a title ("Prism,
	// Mirror, Lens 01", "Grave Peril - 01").
	zeroPaddedTailRe = regexp.MustCompile(`^(.*\pL.*?)[\s,]+(?:[-–—]\s+)?0\d{1,2}$`)
)

// cleanSearchTitle rewrites the file-name shapes the 2026-12-22 no-match
// census found asked of the catalogs as written, into ones
// parseSearchTitleWith reads. It serves the search only: an import keeps
// metadata.ParseBookName's reading, and the title as stored is still asked as
// the literal question. A title with none of the shapes comes back unchanged.
//
//   - "The_Halcyon_System_Book_03_001": underscores for spaces;
//   - a track number behind a position ("... Book 03 001", "(Survivalist 02) —
//     01"), and a track with its total ("... 001 - 99");
//   - "Just Physical (The Hollywood Series #3)": the slot moves to the front,
//     "The Hollywood Series 3 - Just Physical";
//   - "EV01 Dies the Fire": a file code;
//   - "Jim Butcher - Grave Peril - 01": the book's own author in front of a
//     name and a track, which the parser would read as "<series> - <title>"
//     and search for "01".
//
// readFileName reads the further shapes first; fileNames false leaves them out
// (resolveOpts.preFileName).
func cleanSearchTitle(raw, author string, fileNames bool) string {
	t := strings.TrimSpace(raw)
	if t == "" || metadata.IsUnsearchableTitle(t) {
		return raw
	}
	if fileNames {
		t = readFileName(t, author)
	}
	if !strings.ContainsAny(t, " \t") && strings.Count(t, "_") >= 2 {
		t = strings.Join(strings.Fields(strings.ReplaceAll(t, "_", " ")), " ")
	}
	for _, re := range []*regexp.Regexp{trackOfTotalRe, labelledSlotTrackRe, parenTrackRe} {
		if m := re.FindStringSubmatch(t); m != nil {
			t = strings.TrimSpace(m[1])
		}
	}
	if m := trailingParenRe.FindStringSubmatch(t); m != nil && !seriesDecoration.MatchString(m[2]) {
		if s := parenSlotRe.FindStringSubmatch(strings.TrimSpace(m[2])); s != nil {
			// A name that only repeats the series ("Dune (Dune Chronicles #2)")
			// keeps its slot in place: without it any book of the series fits.
			name, series := strings.TrimSpace(m[1]), strings.Trim(strings.TrimSpace(s[1]), " ,#")
			if !slotWordRe.MatchString(series) && usableSlotName(name, series) && !titleNumberRe.MatchString(name) {
				t = series + " " + s[2] + " - " + name
			}
		}
	}
	if m := fileCodeRe.FindStringSubmatch(t); m != nil && len(SignificantWords(m[1])) >= 2 {
		t = strings.TrimSpace(m[1])
	}
	if f := dashSegment.Split(t, -1); len(f) == 3 && samePerson(f[0], author) && zeroPaddedTailRe.MatchString(f[1]+" "+strings.TrimSpace(f[2])) {
		t = strings.TrimSpace(f[1]) + " - " + strings.TrimSpace(f[2])
	}
	if t == strings.TrimSpace(raw) {
		return raw
	}
	return t
}

// numberFreeTitle returns p's title without the zero-padded number that ends
// it, "" when it has none. "Prism, Mirror, Lens 01" may be a track and "Rogue
// Ascension 08" a position; nothing in the name tells them apart, so the
// number stays p's position and the name is asked a second time without it
// (parsedTitle.NumberFree).
func numberFreeTitle(p parsedTitle) string {
	if p.Junk || p.NameSplit || p.TitleIsSeries || !p.BareSlot {
		return ""
	}
	m := zeroPaddedTailRe.FindStringSubmatch(p.Title)
	if m == nil {
		return ""
	}
	name := strings.Trim(m[1], " ,:-–—")
	if len(anchorWords(name, "")) == 0 {
		return ""
	}
	return name
}

// keepRuntimeExact returns the answers that run as long as the book does
// (runtimeExact), the one evidence that tells a whole book from a chapter or
// a sibling of its series.
func (c strongCriteria) keepRuntimeExact(rs []metadata.BookMetadata) []metadata.BookMetadata {
	return slices.DeleteFunc(slices.Clone(rs), func(r metadata.BookMetadata) bool { return !c.runtimeExact(r) })
}
