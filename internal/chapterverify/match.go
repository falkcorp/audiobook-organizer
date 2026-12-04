// file: internal/chapterverify/match.go
// version: 1.0.0
// guid: 4d7a9c15-e2b6-4f38-8a01-b9c5d3e7f204
// last-edited: 2026-12-03

package chapterverify

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// MatchConfig bounds where an announcement may sit relative to the boundary.
// An offset is the announcement's time minus the proposed boundary, so a
// positive offset means the narrator says it AFTER the proposed boundary.
type MatchConfig struct {
	// EarlySec is how far BEFORE the boundary an announcement still counts. It
	// matches the planner's lead: the window cannot show anything earlier.
	EarlySec float64
	// LateSec is how far AFTER the boundary an announcement still counts.
	LateSec float64
}

// DefaultMatchConfig accepts an announcement from 5 s before to 10 s after the
// boundary: inside the default window (-5 s to +15 s) with margin to the end,
// and wide enough for a narrator's pause and a provider's few-second error.
func DefaultMatchConfig() MatchConfig { return MatchConfig{EarlySec: 5, LateSec: 10} }

// Validate reports a config that accepts nothing.
func (c MatchConfig) Validate() error {
	if !finite(c.EarlySec, c.LateSec) || c.EarlySec < 0 || c.LateSec < 0 {
		return fmt.Errorf("chapterverify: match config needs EarlySec >= 0 and LateSec >= 0 (got %v, %v)", c.EarlySec, c.LateSec)
	}
	return nil
}

// Reason says why a boundary was or was not confirmed.
type Reason string

const (
	// ReasonConfirmed: an announcement sits within tolerance of the boundary.
	ReasonConfirmed Reason = "confirmed"
	// ReasonNoTranscript: no transcribed window covers the boundary at all (the
	// job did not run, or failed, for it). Not evidence about the set.
	ReasonNoTranscript Reason = "no_transcript"
	// ReasonNoSpeech: a window covers the boundary but recognised no speech
	// within tolerance of it (a silent stretch, or a failed recognition).
	ReasonNoSpeech Reason = "no_speech"
	// ReasonNoAnnouncement: there is speech near the boundary and none of it is
	// a chapter announcement or the chapter's title.
	ReasonNoAnnouncement Reason = "no_announcement"
	// ReasonTooClose and ReasonDuplicate are only produced by DetectChapters.
	ReasonTooClose  Reason = "too_close"
	ReasonDuplicate Reason = "duplicate_announcement"
)

// EvidenceKind is what confirmed a boundary.
type EvidenceKind string

const (
	// EvidenceMarker is a spoken heading: chapter/part/book/section/episode with
	// a number, or prologue, epilogue, interlude, afterword and the like.
	EvidenceMarker EvidenceKind = "marker"
	// EvidenceTitle is the provider's chapter title, spoken as a heading.
	EvidenceTitle EvidenceKind = "title"
)

// Evidence is the announcement found for a boundary.
type Evidence struct {
	Kind EvidenceKind
	// Keyword and Number describe a marker ("chapter", 7); Number is meaningful
	// only when HasNumber. For title evidence Keyword is empty.
	Keyword   string
	Number    int
	HasNumber bool
	// Heard is the words that were matched, as the recogniser wrote them.
	Heard string
	// SpokenTitle is the chapter title spoken right after a marker, "" when none
	// was stated or its end was ambiguous.
	SpokenTitle string
	// ExpectedNumber is the number in the provider's own title ("Chapter 7"), and
	// NumberMismatch is true when the narrator announced a different number under
	// the same keyword. A mismatch does not unconfirm the boundary: provider sets
	// number their chapters their own way (a counted "Opening Credits", an
	// unnumbered prologue) and every time can be right while every number is one
	// off. The mismatch is recorded so the caller can see it, and Judge counts it.
	ExpectedNumber int
	NumberMismatch bool
	// AtSec is the announcement's time on the book's timeline, and OffsetSec is
	// AtSec minus the proposed boundary. Both are interpolated across the
	// segment by character position, so a heading late in a long segment is not
	// credited with the segment's start.
	AtSec, OffsetSec float64
}

// BoundaryResult is the outcome for one boundary. Evidence is set when it was
// confirmed.
type BoundaryResult struct {
	Index       int
	BoundarySec float64
	Title       string
	Confirmed   bool
	Reason      Reason
	Evidence    *Evidence
}

// MatchChapters runs MatchBoundary for every chapter, in order. Invalid config
// is an error rather than a set of silently unconfirmed boundaries.
func MatchChapters(chapters []Chapter, transcripts []Transcript, cfg MatchConfig) ([]BoundaryResult, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	segs, windows := collect(transcripts)
	out := make([]BoundaryResult, len(chapters))
	for i, c := range chapters {
		if !finite(c.StartSec) {
			return nil, fmt.Errorf("chapterverify: chapter %d has a non-finite start", i)
		}
		out[i] = matchBoundary(i, c, segs, windows, cfg)
	}
	return out, nil
}

// MatchBoundary decides whether the transcripts announce chapter ch at its
// proposed boundary. index is carried into the result.
func MatchBoundary(index int, ch Chapter, transcripts []Transcript, cfg MatchConfig) (BoundaryResult, error) {
	if err := cfg.Validate(); err != nil {
		return BoundaryResult{}, err
	}
	if !finite(ch.StartSec) {
		return BoundaryResult{}, fmt.Errorf("chapterverify: chapter %d has a non-finite start", index)
	}
	segs, windows := collect(transcripts)
	return matchBoundary(index, ch, segs, windows, cfg), nil
}

type span struct{ start, end float64 }

func collect(transcripts []Transcript) ([]absSegment, []span) {
	var segs []absSegment
	var windows []span
	for _, t := range transcripts {
		segs = append(segs, t.absolute()...)
		windows = append(windows, span{t.Window.StartSec, t.Window.EndSec})
	}
	sort.SliceStable(segs, func(i, j int) bool { return segs[i].start < segs[j].start })
	return segs, windows
}

// candidate is one announcement found in a sentence.
type candidate struct {
	ev Evidence
}

func matchBoundary(index int, ch Chapter, segs []absSegment, windows []span, cfg MatchConfig) BoundaryResult {
	b := ch.StartSec
	res := BoundaryResult{Index: index, BoundarySec: b, Title: ch.Title}

	covered := false
	for _, w := range windows {
		if w.start <= b && b <= w.end {
			covered = true
			break
		}
	}
	if !covered {
		res.Reason = ReasonNoTranscript
		return res
	}

	exp := expectOf(ch.Title)
	var cands []candidate
	speech := false
	for i, s := range segs {
		// A segment can hold a heading anywhere inside it, so keep any segment
		// that overlaps the tolerance range; each heading is range-checked below.
		if s.end < b-cfg.EarlySec || s.start > b+cfg.LateSec {
			continue
		}
		if strings.TrimSpace(s.text) == "" {
			continue
		}
		speech = true
		var next *absSegment
		if i+1 < len(segs) {
			next = &segs[i+1]
		}
		cands = append(cands, scanSegment(s, next, b, exp, cfg)...)
	}

	// A spoken heading outranks a title read as a heading, whatever their
	// distances: the heading is where the announcement starts, and a title that
	// follows it in the same breath would otherwise pull the offset toward the
	// boundary.
	var best, bestTitle *candidate
	for i := range cands {
		c := &cands[i]
		if c.ev.Kind == EvidenceMarker {
			if best == nil || nearer(c, best) {
				best = c
			}
		} else if bestTitle == nil || nearer(c, bestTitle) {
			bestTitle = c
		}
	}
	if best == nil {
		best = bestTitle
	}
	switch {
	case best != nil:
		ev := best.ev
		res.Confirmed, res.Reason, res.Evidence = true, ReasonConfirmed, &ev
	case !speech:
		res.Reason = ReasonNoSpeech
	default:
		res.Reason = ReasonNoAnnouncement
	}
	return res
}

// nearer reports whether a sits closer to the boundary than b.
func nearer(a, b *candidate) bool {
	return math.Abs(a.ev.OffsetSec) < math.Abs(b.ev.OffsetSec)
}

// expectation is what the provider's own title says about the chapter.
type expectation struct {
	keyword   string
	number    int
	hasNumber bool
	bare      string // the title without its "Chapter N" prefix; "" if none
}

// expectOf reads a provider title: "Chapter 7" and "Chapter 7: The Cowl" carry
// a number, the second also a bare title; "The Cowl" is only a bare title.
func expectOf(title string) expectation {
	title = strings.TrimSpace(title)
	a, ok := transcribe.ParseAnnouncement(title)
	if !ok || a.FromBareNumber {
		return expectation{bare: title}
	}
	e := expectation{keyword: a.Keyword, number: a.Number, hasNumber: a.HasNumber}
	e.bare = strings.TrimSpace(strings.Trim(a.Rest, " \t.,:;!?-–—()\"'"))
	return e
}

// headingKeywords are the announcements that count. "disc" and "track" are
// container words, not narration: "Track 7" is the rip whose markers the plan
// wants to fall through, not a chapter the narrator announces.
func headingCounts(a transcribe.Announcement) bool {
	if a.FromBareNumber {
		return false
	}
	switch a.Keyword {
	case "disc", "track":
		return false
	}
	return true
}

// headingTailOK reports whether what follows a heading ends it: nothing,
// punctuation, or a capitalised word or digit after a space. "Chapter seven of
// the manual described the cowl" is narration that happens to start with a
// heading; "Chapter Seven. The Long Halloween" and "Chapter Seven The Long
// Halloween" are headings. A lowercase run with no punctuation is ambiguous
// and refused: a missed heading costs one boundary, a false one confirms a
// boundary that is not there.
func headingTailOK(rest string) bool {
	if strings.TrimSpace(rest) == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	if strings.ContainsRune(".,:;!?-–—)…", r) {
		return true
	}
	if !unicode.IsSpace(r) {
		return false
	}
	for _, c := range rest {
		if unicode.IsSpace(c) {
			continue
		}
		return unicode.IsUpper(c) || unicode.IsDigit(c) || strings.ContainsRune(".,:;!?-–—(…", c)
	}
	return true
}

type sentence struct{ start, end int } // byte offsets into the segment text

// splitSentences returns the sentence spans of text. A sentence starts at the
// beginning of the text and after sentence-ending punctuation (or a newline)
// followed by whitespace.
func splitSentences(text string) []sentence {
	var out []sentence
	start := 0
	skip := func(i int) int {
		for i < len(text) && (text[i] == ' ' || text[i] == '\t' || text[i] == '\n' || text[i] == '\r') {
			i++
		}
		return i
	}
	start = skip(0)
	for i := start; i < len(text); i++ {
		c := text[i]
		if c != '.' && c != '!' && c != '?' && c != '\n' && !strings.HasPrefix(text[i:], "…") {
			continue
		}
		end := i + 1
		if c != '\n' && strings.HasPrefix(text[i:], "…") {
			end = i + len("…")
		}
		// Closing quotes belong to the sentence they close.
		for end < len(text) && (text[end] == '"' || text[end] == '\'' || text[end] == ')') {
			end++
		}
		if end < len(text) && !unicode.IsSpace(rune(text[end])) {
			continue // "7.5", "U.S.A", an ellipsis inside a word
		}
		if start < end {
			out = append(out, sentence{start, end})
		}
		start = skip(end)
		i = start - 1
	}
	if start < len(text) {
		out = append(out, sentence{start, len(text)})
	}
	return out
}

// timeAt interpolates the time of byte offset pos inside segment s by
// character position.
func timeAt(s absSegment, pos int) float64 {
	n := utf8.RuneCountInString(s.text)
	if n == 0 || s.end <= s.start {
		return s.start
	}
	frac := float64(utf8.RuneCountInString(s.text[:pos])) / float64(n)
	return s.start + frac*(s.end-s.start)
}

// scanSegment finds every announcement at a sentence start in s that sits
// within tolerance of boundary b.
func scanSegment(s absSegment, next *absSegment, b float64, exp expectation, cfg MatchConfig) []candidate {
	var out []candidate
	inRange := func(at float64) (float64, bool) {
		off := at - b
		return off, off >= -cfg.EarlySec && off <= cfg.LateSec
	}
	for _, sen := range splitSentences(s.text) {
		at := timeAt(s, sen.start)
		off, ok := inRange(at)
		if !ok {
			continue
		}
		tail := s.text[sen.start:]
		if a, found := transcribe.ParseAnnouncement(tail); found && headingCounts(a) && headingTailOK(a.Rest) {
			ev := Evidence{
				Kind: EvidenceMarker, Keyword: a.Keyword, Number: a.Number, HasNumber: a.HasNumber,
				Heard:       strings.TrimSpace(tail[:len(tail)-len(a.Rest)]),
				SpokenTitle: a.Title,
				AtSec:       at, OffsetSec: off,
			}
			if ev.SpokenTitle == "" {
				ev.SpokenTitle = titleInNext(s, sen, a, next)
			}
			if exp.hasNumber && a.HasNumber && exp.keyword == a.Keyword {
				ev.ExpectedNumber = exp.number
				ev.NumberMismatch = exp.number != a.Number
			}
			out = append(out, candidate{ev: ev})
			continue
		}
		if exp.bare != "" {
			if heard, ok := titleHeard(exp.bare, s.text, sen); ok {
				out = append(out, candidate{ev: Evidence{
					Kind: EvidenceTitle, Heard: heard, AtSec: at, OffsetSec: off,
				}})
			}
		}
	}
	return out
}

// maxNextTitleGapSec is how soon after a heading's segment the next segment
// may start and still be read as that heading's title.
const maxNextTitleGapSec = 2.5

// titleInNext reads the chapter title from the NEXT segment when the heading
// ended its own: recognisers often cut "Chapter 7." and "The Joker's Gambit."
// into two segments. Only a short next segment that is entirely a title counts.
func titleInNext(s absSegment, sen sentence, a transcribe.Announcement, next *absSegment) string {
	if next == nil || strings.TrimSpace(strings.Trim(a.Rest, " \t.,:;!?-–—")) != "" {
		return ""
	}
	if sen.end != len(s.text) && strings.TrimSpace(s.text[sen.end:]) != "" {
		return ""
	}
	if next.start-s.end > maxNextTitleGapSec {
		return ""
	}
	text := strings.TrimSpace(next.text)
	if text == "" {
		return ""
	}
	if _, isHeading := transcribe.ParseAnnouncement(text); isHeading {
		return ""
	}
	title := transcribe.TitleAfterHeading(text)
	if title == "" || !strings.EqualFold(strings.Trim(text, " .!?"), title) {
		return ""
	}
	return title
}

func tokenCount(s string) int {
	return len(strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }))
}

// titleHeard reports whether the sentence is the provider's chapter title read
// as a heading, using the repo's title matcher (util.TitleAgrees: number words
// as digits, one misheard word allowed in a title of three or more words).
//
// A title of up to three words must be the WHOLE sentence: "Fear gripped him" is
// narration that starts with a one-word title. A longer title may start the
// sentence, because four words in a row at a sentence start is not an accident.
func titleHeard(bare, text string, sen sentence) (string, bool) {
	sentenceText := strings.TrimSpace(text[sen.start:sen.end])
	n := tokenCount(bare)
	if n == 0 {
		return "", false
	}
	if util.TitleAgrees(bare, "", sentenceText) {
		return sentenceText, true
	}
	if n <= 3 {
		return "", false
	}
	words := strings.Fields(text[sen.start:sen.end])
	for k := n - 1; k <= len(words) && k <= n+2; k++ {
		if k < 1 {
			continue
		}
		if cand := strings.Join(words[:k], " "); util.TitleAgrees(bare, "", cand) {
			return cand, true
		}
	}
	return "", false
}
