// file: internal/chaptersource/source.go
// version: 1.0.0
// guid: 6c1d8e52-3f0a-4b97-8a64-d2e5b7013c9f
// last-edited: 2026-12-03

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
//	synthesized   one chapter per file; the fallback when the rest fail
//
// Unknown is not a source anyone writes. It is what a row stored before this
// field existed reads as, and what an unrecognised value reads as.
package chaptersource

import (
	"regexp"
	"strings"
)

const (
	// Embedded: the markers came from the container's own chapter atoms.
	Embedded = "embedded"
	// Detected: boundaries found by the chapter detector (silence candidates
	// confirmed by a transcript window). The detector itself is not part of
	// this package.
	Detected = "detected"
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
	case Embedded, Detected, Synthesized:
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

// Reasons ClassifyEmbedded gives for a set that is not a real chapter list.
const (
	ReasonEmpty             = "empty"
	ReasonSingleChapter     = "single_chapter"
	ReasonMalformedSpans    = "malformed_spans"
	ReasonPlaceholderTitles = "placeholder_titles"
)

// Verdict is ClassifyEmbedded's answer. Reason is "" when Real.
type Verdict struct {
	Real   bool
	Reason string
}

// ClassifyEmbedded decides whether markers read from a file count as a real
// embedded chapter source. A set is NOT real when:
//
//   - it is empty;
//   - it has a single chapter (one marker cannot be navigated, and a lone
//     whole-book marker is what the synthesized fallback would show anyway);
//   - its spans are malformed: a negative or non-increasing start, or a
//     zero-length or backwards chapter (the "junk rows" shape the chapters
//     backfill documents);
//   - EVERY title is a placeholder, such as "Track 03" or "CD 2 - Track 11":
//     a rip that marks each file or each ten minutes. Those markers exist but
//     are not chapters, so the set must fall through the ladder rather than
//     be treated as the book's chapters.
//
// "Every" is deliberate. A set with even one real title among placeholders is
// somebody's hand-edited chapter list and stays real; the cost of the opposite
// error is a book whose good chapters get replaced. Titles such as "Chapter 7"
// are NOT placeholders: that is what real chapter lists look like.
func ClassifyEmbedded(spans []Span) Verdict {
	switch {
	case len(spans) == 0:
		return Verdict{Reason: ReasonEmpty}
	case len(spans) == 1:
		return Verdict{Reason: ReasonSingleChapter}
	}
	for i, s := range spans {
		if s.StartSec < 0 || s.EndSec <= s.StartSec || (i > 0 && s.StartSec <= spans[i-1].StartSec) {
			return Verdict{Reason: ReasonMalformedSpans}
		}
	}
	allPlaceholder := true
	for _, s := range spans {
		if !IsPlaceholderTitle(s.Title) {
			allPlaceholder = false
			break
		}
	}
	if allPlaceholder {
		return Verdict{Reason: ReasonPlaceholderTitles}
	}
	return Verdict{Real: true}
}

var (
	// "Track 3", "track03", "Audio Track 12", "Track 3 of 40", "Track 3/40".
	trackTitle = regexp.MustCompile(`^(?:audio[\s._-]*)?track[\s._-]*\d+(?:\s*(?:of|/)\s*\d+)?$`)
	// "CD 2", "Disc 1 - Track 4", "Disk 3 04", "CD1-Track09".
	discTitle = regexp.MustCompile(`^(?:cd|disc|disk)[\s._-]*\d+(?:[\s._:-]*(?:track[\s._-]*)?\d+)?$`)
)

// IsPlaceholderTitle reports whether a chapter title carries no information
// about the chapter: empty, or a track or disc counter. See ClassifyEmbedded.
func IsPlaceholderTitle(title string) bool {
	t := strings.ToLower(strings.TrimSpace(title))
	if t == "" {
		return true
	}
	return trackTitle.MatchString(t) || discTitle.MatchString(t)
}
