// file: internal/chaptersource/source.go
// guid: 6c1d8e52-3f0a-4b97-8a64-d2e5b7013c9f

// Package chaptersource names where a stored chapter set came from and decides
// whether a set of embedded markers is a real chapter list.
//
// It is a leaf package (standard library only) because three layers need the
// same words: the chapter store records a source on each stored chapter, the
// ABS mapper and the review queue read it, and the writers (scanner, chapters
// backfill, the future detector and provider fetch) choose one. Defining the
// vocabulary in the store would force the writers to import it just for four
// strings; defining it in audioutil would put it next to a type that is
// serialized to ABS clients, which must not grow a field by accident.
//
// The ladder (docs/plans/2026-12-01-single-m4b-chapters-and-disk-reclaim.md
// section 8a), first rung that passes validation wins:
//
//	embedded      markers already in the file
//	provider:<n>  a metadata provider's chapters (Audnexus, ...), aligned
//	detected      boundaries found from the audio (silence plus transcript)
//	copied        another copy's embedded markers, after chaptercopy measured
//	              both files as the same recording (same length, same opening)
//	synthesized   one chapter per file; the fallback when the rest fail
//
// Unknown is not a source anyone writes. It is what a row stored before this
// field existed reads as, and what an unrecognised value reads as.
package chaptersource

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

const (
	// Embedded: the markers came from the container's own chapter atoms.
	Embedded = "embedded"
	// Detected: boundaries found by the chapter detector (silence candidates
	// confirmed by a transcript window). The detector itself is not part of
	// this package.
	Detected = "detected"
	// Copied: the markers came from another copy of the same recording
	// (chaptercopy: same length, same first 90 seconds), copied onto a book
	// whose own container has none.
	Copied = "copied"
	// Synthesized: one chapter per file, built from file durations and titles.
	Synthesized = "synthesized"
	// Unknown is the READ-time value for a legacy or unrecognised source. It is
	// never valid to write.
	Unknown = "unknown"

	// ProviderPrefix starts every provider source: "provider:audnexus".
	ProviderPrefix = "provider:"
)

// Provider returns the source string for chapters fetched from the named
// provider. The name is lower-cased and trimmed; an empty or unusable name
// yields "" (which Valid rejects), so a caller with no provider name cannot
// store a provider source by accident.
func Provider(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || strings.ContainsAny(name, " \t\r\n:") {
		return ""
	}
	return ProviderPrefix + name
}

// IsProvider reports whether s is a well-formed provider source.
func IsProvider(s string) bool {
	if !strings.HasPrefix(s, ProviderPrefix) {
		return false
	}
	return Provider(strings.TrimPrefix(s, ProviderPrefix)) == s
}

// Valid reports whether s may be WRITTEN as a chapter source. The empty string
// and Unknown are not valid: callers that have no source to record leave the
// field empty (the legacy shape), and the store accepts that separately.
func Valid(s string) bool {
	switch s {
	case Embedded, Detected, Copied, Synthesized:
		return true
	}
	return IsProvider(s)
}

// Effective maps a stored value to the source it is read as: an empty or
// unrecognised value is Unknown, so a row written before provenance existed
// reads as a legacy row instead of as a guess.
func Effective(stored string) string {
	if Valid(stored) {
		return stored
	}
	return Unknown
}

// Authoritative reports whether a set with this (effective) source is a real
// chapter list rather than the per-file fallback or a legacy row of unknown
// origin. It does not look at the markers: an embedded set can still fail
// ClassifyEmbedded.
func Authoritative(src string) bool {
	return src == Embedded || src == Detected || IsProvider(src)
}

// Span is the part of a chapter ClassifyEmbedded needs. The stored chapter and
// the audioutil chapter are different types; both convert to this one.
type Span struct {
	StartSec float64
	EndSec   float64
	Title    string
}

// Reasons ClassifyEmbedded gives. All but ReasonPlaceholderTitles mean the set
// is not a real chapter list; ReasonPlaceholderTitles is advisory on a real one.
const (
	ReasonEmpty         = "empty"
	ReasonSingleChapter = "single_chapter"
	// ReasonMalformedSpans: a negative or decreasing start, or a zero-length or
	// backwards chapter that is not the one trailing span ClassifyEmbedded
	// tolerates. The "junk rows" shape the chapters backfill documents.
	ReasonMalformedSpans = "malformed_spans"
	// ReasonFakeGrid: every title is a placeholder AND the boundaries sit on a
	// regular grid (every span the same length but the last), the signature of a
	// rip that drops a "Track N" marker every N minutes. The markers exist but
	// are not chapters, so the set falls through the ladder.
	ReasonFakeGrid = "fake_grid"
	// ReasonPlaceholderTitles: every title is a placeholder but the boundaries
	// are NOT a grid (a rip with one marker per source file, say). The boundaries
	// are kept and the set is Real; it only needs retitling.
	ReasonPlaceholderTitles = "placeholder_titles"
)

// Verdict is ClassifyEmbedded's answer. Real is whether the markers count as a
// chapter list. Reason is "" for a real set with nothing to say; it is also set
// on a Real set for ReasonPlaceholderTitles (boundaries kept, needs retitle) and
// is the cause otherwise.
type Verdict struct {
	Real   bool
	Reason string
}

// msRound is the resolution chapter starts are compared at: container chapter
// atoms are millisecond-based, and two starts that differ by float noise are the
// same start.
func msRound(sec float64) int64 { return int64(math.Round(sec * 1000)) }

// ClassifyEmbedded decides whether markers read from a file count as a real
// embedded chapter source. The spans are first cleaned of two harmless defects
// that real files carry: spans that share a start (after ms rounding) are
// collapsed to the longer one, and ONE degenerate (zero-length or backwards) span
// at the very end is dropped. Then a set is NOT real when:
//
//   - it is empty;
//   - it has a single chapter after cleaning (one marker cannot be navigated, and
//     a lone whole-book marker is what the synthesized fallback shows anyway);
//   - a span is still malformed: a negative start, a start before the previous
//     one, or a zero-length or backwards chapter anywhere but that trailing slot;
//   - the boundaries are a regular grid AND every span carries the same title,
//     compared trimmed and case-folded (ReasonFakeGrid), whatever that title is: a
//     rip tool that names every track after the book ("<book> - 2019") leaves N
//     identical chapters that navigate nowhere;
//   - EVERY title is a placeholder AND the boundaries are a regular grid
//     (ReasonFakeGrid).
//
// Identical titles on irregular boundaries are Real (the boundaries are somebody's),
// and so is a grid whose titles differ, even by one character: a 1939/1974/1986
// list is a list of years. Every title a placeholder with irregular boundaries is
// Real with ReasonPlaceholderTitles: the boundaries are somebody's, only the titles
// need replacing. "Every" is deliberate: one real title among placeholders is a
// hand-edited list and stays real with no reason. Titles such as "Chapter 7" are
// NOT placeholders: that is what real chapter lists look like.
func ClassifyEmbedded(in []Span) Verdict {
	spans := cleanSpans(in)
	switch {
	case len(spans) == 0:
		return Verdict{Reason: ReasonEmpty}
	case len(spans) == 1:
		if spans[0].StartSec < 0 || spans[0].EndSec <= spans[0].StartSec {
			return Verdict{Reason: ReasonMalformedSpans}
		}
		return Verdict{Reason: ReasonSingleChapter}
	}
	for i, s := range spans {
		if s.StartSec < 0 || s.EndSec <= s.StartSec || (i > 0 && msRound(s.StartSec) <= msRound(spans[i-1].StartSec)) {
			return Verdict{Reason: ReasonMalformedSpans}
		}
	}
	// One title on every span of a regular grid is a placeholder by repetition even
	// when the title is not one by shape: a rip tool that names every track after the
	// book ("<book> - 2019", "Gotham Central") leaves a grid of N identical chapters
	// that navigates nowhere. Distinct titles on a grid stay real (a 1939/1974/1986
	// list is a list of years), and identical titles on irregular boundaries stay
	// real (the boundaries are somebody's).
	if identicalTitles(spans) && isGrid(spans) {
		return Verdict{Reason: ReasonFakeGrid}
	}
	for _, s := range spans {
		if !IsPlaceholderTitle(s.Title) {
			return Verdict{Real: true}
		}
	}
	if isGrid(spans) {
		return Verdict{Reason: ReasonFakeGrid}
	}
	return Verdict{Real: true, Reason: ReasonPlaceholderTitles}
}

// identicalTitles reports whether every span carries the same title, compared
// trimmed and case-folded.
func identicalTitles(spans []Span) bool {
	first := strings.ToLower(strings.TrimSpace(spans[0].Title))
	for _, s := range spans[1:] {
		if strings.ToLower(strings.TrimSpace(s.Title)) != first {
			return false
		}
	}
	return true
}

// cleanSpans collapses spans that share a start after ms rounding (keeping the
// longer one) and drops one degenerate span at the end. It copies; the input is
// not modified. A start that goes BACKWARDS is left for ClassifyEmbedded to
// reject.
func cleanSpans(in []Span) []Span {
	out := make([]Span, 0, len(in))
	for _, s := range in {
		if n := len(out); n > 0 && msRound(s.StartSec) == msRound(out[n-1].StartSec) {
			if s.EndSec > out[n-1].EndSec {
				out[n-1] = s
			}
			continue
		}
		out = append(out, s)
	}
	if n := len(out); n > 1 && out[n-1].EndSec <= out[n-1].StartSec {
		out = out[:n-1]
	}
	return out
}

// isGrid reports whether at least three spans are the same length, the last one
// allowed to be shorter (the remainder of the book). The tolerance is one second
// or one percent, whichever is larger.
func isGrid(spans []Span) bool {
	if len(spans) < 3 {
		return false
	}
	first := spans[0].EndSec - spans[0].StartSec
	tol := math.Max(1, 0.01*first)
	for _, s := range spans[1 : len(spans)-1] {
		if math.Abs((s.EndSec-s.StartSec)-first) > tol {
			return false
		}
	}
	last := spans[len(spans)-1]
	return last.EndSec-last.StartSec <= first+tol
}

var (
	// "Track 3", "track03", "Audio Track 12", "Track 3 of 40", "Track 3/40".
	trackTitle = regexp.MustCompile(`^(?:audio[\s._-]*)?track[\s._-]*\d+(?:\s*(?:of|/)\s*\d+)?$`)
	// "CD 2", "Disc 1 - Track 4", "Disk 3 04", "CD1-Track09".
	discTitle = regexp.MustCompile(`^(?:cd|disc|disk)[\s._-]*\d+(?:[\s._:-]*(?:track[\s._-]*)?\d+)?$`)
	// A bare counter: "1", "01", "001". The digits are captured so a plausible
	// year can be told apart (see counterIsYear).
	bareNumber = regexp.MustCompile(`^(\d{1,4})$`)
	// A counter leading a track label: "01. Track 1", "02 - Audio Track 2".
	numberedTrack = regexp.MustCompile(`^\d{1,4}[\s._-]+(?:audio[\s._-]*)?track[\s._-]*\d+$`)
	// A file-name stem with a counter: "<title> - 01", "<title> 01 - 07". The
	// separator before the counter must be spaced so "Batman-2" style titles
	// are not swept in. The digits are captured for counterIsYear.
	titleDashNumber = regexp.MustCompile(`^.+\s-\s(\d{1,4})$`)
	// "Part 3", "part03": a digit part marker. Spelled-out parts ("Part One") are
	// real titles of real books and are NOT placeholders.
	partNumber = regexp.MustCompile(`^part[\s._-]*\d{1,3}$`)
)

// IsPlaceholderTitle reports whether a chapter title carries no information
// about the chapter: empty, a bare counter, a track, disc or part counter, or a
// file-name-like "<title> - 01". See ClassifyEmbedded.
func IsPlaceholderTitle(title string) bool {
	t := strings.ToLower(strings.TrimSpace(title))
	if t == "" {
		return true
	}
	for _, re := range placeholderPatterns {
		if re.MatchString(t) {
			return true
		}
	}
	for _, re := range counterPatterns {
		if m := re.FindStringSubmatch(t); m != nil && !counterIsYear(m[1]) {
			return true
		}
	}
	return false
}

// placeholderPatterns are the placeholder shapes that never read as real titles.
var placeholderPatterns = []*regexp.Regexp{trackTitle, discTitle, numberedTrack, partNumber}

// counterPatterns are the shapes whose trailing number is either a counter
// ("01", "Year One - 01") or a year ("1974", "Gotham - 1939"). Group 1 is the
// number.
var counterPatterns = []*regexp.Regexp{bareNumber, titleDashNumber}

// counterIsYear reports whether digits, the number a counter pattern captured,
// is a plausible year (four digits, 1900 through 2099). A chapter named after a
// year ("1974", "Gotham - 1939") is a real title; a leading zero ("0007") or
// fewer digits is a counter. A track number never gets near four digits starting
// 19 or 20, and a book with that many files is not the case this guards.
func counterIsYear(digits string) bool {
	if len(digits) != 4 {
		return false
	}
	n, err := strconv.Atoi(digits)
	return err == nil && n >= 1900 && n <= 2099
}
