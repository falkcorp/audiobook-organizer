// file: internal/metafetch/search_file_name.go
// guid: b200fc01-5bdf-432e-806e-55d07ca92e43

package metafetch

import (
	"regexp"
	"strings"
)

// The file-name shapes readFileName reads. They come from the 2026-12-23 look at
// the whole books without a cover.
var (
	audioExtRe = regexp.MustCompile(`(?i)\.(?:mp3|m4[ab]|ogg|opus|flac|wma|aac)$`)
	// asinNoteRe is an Audible id, and what a converter put behind it
	// ("B0FSJ8CRVD-converted").
	asinNoteRe = regexp.MustCompile(`\s*[\[(]?\bB0[A-Z0-9]{8}\b[\])]?(?:-converted)?$`)
	// frontLabelRe is a shop's label ("FREE: ", "Audiobook: "). Capitals only
	// for FREE: "Free: A Memoir" is a title.
	frontLabelRe = regexp.MustCompile(`^(?:FREE|Audiobook|AUDIOBOOK)\s*:\s+(\S.*)$`)
	// formatParenRe is an edition's format, never part of an audiobook's name.
	formatParenRe = regexp.MustCompile(`(?i)\s*\((?:light novel|manga|full audiobook)\)`)
	// inUniverseYearRe is "~ 1282 AD" behind a title.
	inUniverseYearRe = regexp.MustCompile(`\s+~\s*\d{3,4}\s*(?:AD|BC)$`)
	// chapterRangeRe is the range of chapters a file holds ("Omega Rising
	// 01-21"): it starts at a padded 0 or 1, has no spaces, and ends at 10 or
	// more, so a set of volumes ("Books 01-06", "44-97") is never one.
	chapterRangeRe = regexp.MustCompile(`^(.*\pL.*?)\s+0[01]-([1-9]\d{1,2})$`)
	// zeroDecimalSlotRe is "Book 5.0".
	zeroDecimalSlotRe = regexp.MustCompile(`(?i)(\b(?:book|bk|vol(?:ume)?)\.?\s*#?\d{1,3})\.0\b`)
	// dashSlotRe is "<series> - Book 5 - <title>".
	dashSlotRe = regexp.MustCompile(`(?i)^(\pL.*?)\s+[-–—]\s+(?:book|bk|vol(?:ume)?)\.?\s*#?(\d{1,3}(?:\.\d+)?)\s+[-–—]\s+(\pL.*)$`)
	// semicolonSeriesRe is "<title>; <series>, Book 2".
	semicolonSeriesRe = regexp.MustCompile(`(?i)^([^;:]*\pL[^;:]*);\s+([^;:]*\pL[^;:]*,\s*(?:book|bk|vol(?:ume)?)\.?\s*#?\d{1,3})$`)
	// slotByRe is somebody's name behind a slot ("..., Book 2 by Borgy60").
	slotByRe = regexp.MustCompile(`(?i)^(.*\pL.*?\b(?:book|bk|vol(?:ume)?)\.?\s*#?\d{1,3})\s+by\s+\pL.*$`)
	// seriesNovelRe is "In Enemy Hands An Honor Harrington Novel": the name
	// between is capitalised, so "A Novel" and "a love story novel" are not.
	seriesNovelRe = regexp.MustCompile(`^(.*\pL.*?)[\s,:]+An?\s+\p{Lu}[\pL'’.]*(?:\s+\p{Lu}[\pL'’.]*)+\s+Novel$`)
	// bracketSlotRe is "<series> [04] <title>", with an optional part of the
	// recording behind it ("[01]", "[01-01]").
	bracketSlotRe = regexp.MustCompile(`^(\pL.*?)\s*\[(\d{1,3})\]\s*(\pL.*?)(?:\s*\[\d{1,2}(?:-\d{1,2})?\])?$`)
	// authorBracketRe is "<author> [<series> - 04] <title>".
	authorBracketRe = regexp.MustCompile(`^(\pL[^\[\]]*?)\s*\[(\pL[^\[\]]*?)\s+-\s+(\d{1,3})\]\s*(\pL.*)$`)
	// hashDashRe is "[<author>-]<series>-#2-<title>".
	hashDashRe = regexp.MustCompile(`^(.*\pL.*?)-\s?#(\d{1,3}(?:\.\d+)?)-\s?(.*\pL.*)$`)
	// halfDashRe is a dash with a space on its right side only.
	halfDashRe = regexp.MustCompile(`([\pL\d])- `)
	ripNoteRe  = regexp.MustCompile(`(?i)\b(?:mp3|\d+\s?kbps|chapterized)\b`)
	// paddedSlotRe is "<series> 01 <title>": only a padded number, so "Apollo
	// 13 Lost" and "Agent 007 Returns" are not.
	paddedSlotRe = regexp.MustCompile(`^(\pL.*?)\s+0(\d)\s+(\pL.*)$`)
	// notATitleRe starts what follows a number that is a count or a part.
	notATitleRe = regexp.MustCompile(`(?i)^(?:of|to|and|part|parts|chapter|chapters|ch|disc|disk|cd|track|book|volume|vol|hours?|opening|intro|prologue)\b`)
	// notASeriesRe ends what stands before a number that is a slot already, or
	// a part.
	notASeriesRe  = regexp.MustCompile(`(?i)(?:\b(?:part|chapter|ch|disc|disk|cd|track|book|bk|volume|vol|of|the|a|an|and)\.?|[-–—:,#])$`)
	paddedTrackRe = regexp.MustCompile(`\s+0\d{1,2}$`)
	// linkWordRe ends a title an author's name belongs to ("The Life of ...").
	linkWordRe = regexp.MustCompile(`(?i)(?:\b(?:of|by|and|with|to|for|from|the|a|an|on|in|meets?|vs|versus)\.?|&|['’]s|[-–—:,])$`)
	// fileNameAuthorRe is an author credit that is a file name: "<author>-
	// <series>-#2-<title>" or "<author>-<series>[1-14]".
	fileNameAuthorRe = regexp.MustCompile(`^(\pL[\pL.'’]*(?:\s+\pL[\pL.'’]*)+)\s?-\s?[^-].*?(?:-\s?#\d{1,3}(?:\.\d+)?-.+|\[\d{1,3}-\d{1,3}\])$`)
)

// readFileName rewrites a title that is a file's name into one
// parseSearchTitleWith reads, for the search only; cleanSearchTitle calls it
// first. A title with none of the shapes comes back unchanged.
func readFileName(t, author string) string {
	if !strings.ContainsAny(t, " \t") && strings.Count(t, "_") >= 2 {
		t = strings.Join(strings.Fields(strings.ReplaceAll(t, "_", " ")), " ")
	}
	t = strings.TrimSpace(audioExtRe.ReplaceAllString(t, ""))
	t = cutIfNamed(t, asinNoteRe)
	t = cutIfNamed(t, inUniverseYearRe)
	if m := frontLabelRe.FindStringSubmatch(t); m != nil {
		t = m[1]
	}
	t = strings.TrimSpace(formatParenRe.ReplaceAllString(t, ""))
	t = zeroDecimalSlotRe.ReplaceAllString(t, "$1")
	t = semicolonSeriesRe.ReplaceAllString(t, "$1: $2")
	t = cutAuthorTail(t, author)
	for _, re := range []*regexp.Regexp{slotByRe, seriesNovelRe} {
		if m := re.FindStringSubmatch(t); m != nil {
			t = strings.TrimSpace(m[1])
		}
	}
	if len(halfDashRe.FindAllString(t, -1)) >= 2 {
		f := dashSegment.Split(halfDashRe.ReplaceAllString(t, "$1 - "), -1)
		for len(f) > 1 && ripNoteRe.MatchString(f[len(f)-1]) {
			f = f[:len(f)-1]
		}
		if len(f) > 2 && samePerson(f[0], author) {
			f = f[1:]
		}
		t = strings.Join(f, " - ")
	}
	if m := chapterRangeRe.FindStringSubmatch(t); m != nil && !omnibusTitle(m[1]) && !notASeriesRe.MatchString(m[1]) {
		t = m[1]
	}
	if m := authorBracketRe.FindStringSubmatch(t); m != nil && samePerson(m[1], author) {
		return slotTitle(m[2], m[3], m[4])
	}
	for _, re := range []*regexp.Regexp{bracketSlotRe, dashSlotRe} {
		if m := re.FindStringSubmatch(t); m != nil {
			return slotTitle(m[1], m[2], m[3])
		}
	}
	if m := hashDashRe.FindStringSubmatch(t); m != nil {
		series := m[1]
		if who, rest, ok := strings.Cut(series, "-"); ok && (samePerson(who, author) || personShaped(strings.TrimSpace(who))) {
			series = rest
		}
		return slotTitle(series, m[2], m[3])
	}
	if m := paddedSlotRe.FindStringSubmatch(t); m != nil && !fileCodeRe.MatchString(t) && !notATitleRe.MatchString(m[3]) &&
		!notASeriesRe.MatchString(m[1]) && len(SignificantWords(m[1])) > 0 && len(SignificantWords(m[3])) >= 2 {
		return slotTitle(m[1], m[2], m[3])
	}
	return t
}

// slotTitle is "<series> <n> - <name>", the form the parser reads best. A track
// behind the name is dropped. A name that only repeats the series is the slot
// itself, and a first book is named as one, since shops leave its number out.
func slotTitle(series, n, name string) string {
	series, name = strings.TrimSpace(series), strings.TrimSpace(name)
	n = strings.TrimLeft(n, "0")
	if n == "" {
		n = "0"
	}
	name = strings.TrimSpace(paddedTrackRe.ReplaceAllString(name, ""))
	if sameNormalizedText(series, strings.TrimSuffix(name, " "+n)) {
		if n == "1" {
			return series + ", Book 1"
		}
		return series + " " + n
	}
	return series + " " + n + " - " + name
}

// cutIfNamed cuts re's match off t when a name is left.
func cutIfNamed(t string, re *regexp.Regexp) string {
	if rest := strings.TrimSpace(re.ReplaceAllString(t, "")); hasLetter.MatchString(rest) {
		return rest
	}
	return t
}

// cutAuthorTail cuts the book's own author off the end of t ("Wintersmith by
// Terry Pratchett", "A Dark and Drowning Tide Allison Saft"). Without "by" the
// author needs two names and the title two words that do not lead up to a
// name, so "The Life of Ada Penn" stays.
func cutAuthorTail(t, author string) string {
	author = strings.TrimSpace(author)
	if author == "" || len(t) <= len(author) || !strings.EqualFold(t[len(t)-len(author):], author) {
		return t
	}
	head := t[:len(t)-len(author)]
	if !strings.HasSuffix(head, " ") {
		return t
	}
	head = strings.TrimSpace(head)
	if by := strings.TrimSpace(strings.TrimSuffix(head, " by")); by != head {
		if len(SignificantWords(by)) > 0 {
			return by
		}
		return t
	}
	if len(strings.Fields(author)) < 2 || len(SignificantWords(head)) < 2 || linkWordRe.MatchString(head) {
		return t
	}
	return head
}

// fileNameAuthor returns the person in front of an author credit that is a
// file name ("Vaughn Heppner-Doom Star-#2-Bio Weapon"), or that is the front of
// title, the book's own file name ("Vaughn Heppner-Lost Starship" before
// "-#4-The Lost Colony"); else the credit.
func fileNameAuthor(author, title string) string {
	author = strings.TrimSpace(author)
	if m := fileNameAuthorRe.FindStringSubmatch(author); m != nil && personShaped(m[1]) {
		return m[1]
	}
	if who, _, ok := strings.Cut(author, "-"); ok && strings.HasPrefix(title, author+"-#") && len(strings.Fields(who)) >= 2 && personShaped(who) {
		return strings.TrimSpace(who)
	}
	return author
}
