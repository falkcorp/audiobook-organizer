// file: internal/chapterverify/match.go
// version: 1.0.0
// guid: 4d7a9c15-e2b6-4f38-8a01-b9c5d3e7f204
// last-edited: 2026-12-03

package chapterverify

import (
	"fmt"
	"strconv"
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
	// ReasonDuplicate: there was an announcement within tolerance, but every one
	// of them is nearer to another boundary and was given to that one. One
	// spoken heading confirms one boundary.
	ReasonDuplicate Reason = "duplicate_announcement"
	// ReasonTooClose and ReasonTrailingGap are only produced by DetectChapters.
	ReasonTooClose Reason = "too_close"
	// ReasonTrailingGap: the gap runs to the end of the book, so no chapter
	// follows it.
	ReasonTrailingGap Reason = "trailing_gap"
)

// EvidenceKind is what confirmed a boundary.
type EvidenceKind string

const (
	// EvidenceMarker is a spoken heading: chapter/part/book/section/episode with
	// a number, or prologue, epilogue, interlude, afterword and the like.
	EvidenceMarker EvidenceKind = "marker"
	// EvidenceTitle is the provider's chapter title, spoken as a heading.
	EvidenceTitle EvidenceKind = "title"
	// EvidenceNumber is a narrator who announces a chapter by its number alone
	// ("Seven."), accepted only when it is the whole sentence and equals the
	// number in the provider's own title ("Chapter 7", "7", "07").
	EvidenceNumber EvidenceKind = "number"
)

// Evidence is the announcement found for a boundary.
type Evidence struct {
	Kind EvidenceKind
	// Keyword and Number describe a marker ("chapter", 7); Number is meaningful
	// only when HasNumber. For title evidence Keyword is empty; for number
	// evidence they are "chapter" and the number heard.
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

// MatchChapters decides, for every chapter, whether the transcripts announce
// it at its proposed boundary. Invalid config, a malformed transcript or a
// non-finite chapter start is an error rather than a set of silently
// unconfirmed boundaries.
//
// It takes the whole set and not one boundary at a time because one spoken
// announcement is evidence for one boundary: every announcement is given to
// the boundary nearest to it (the earlier one on a tie), and a boundary is
// confirmed only by the announcements it was given. Chapters 6 s apart with one
// "Chapter One." between them confirm one of them, not both. A boundary whose
// announcements all went to a nearer neighbour is ReasonDuplicate.
func MatchChapters(chapters []Chapter, transcripts []Transcript, cfg MatchConfig) ([]BoundaryResult, error) {
	results, _, err := MatchWithUnmatched(chapters, transcripts, cfg)
	return results, err
}

// MatchWithUnmatched is MatchChapters plus the recall signal: how many chapter
// headings the narrator speaks in the transcribed windows that lie within
// tolerance of NO boundary of the set. A heading that is near some boundary but
// was given to a nearer one is not counted (that is ReasonDuplicate on the
// boundary that lost it); a heading that no boundary reaches is one the set
// does not account for. It says one of two things: the set is offset by more
// than the tolerance (then the boundaries beside it are unconfirmed), or the
// set skips chapters the narrator announces (then its own boundaries can all be
// confirmed and the set still passes). Windows are only cut around boundaries,
// so this sees the stretch around each, not the whole book: it is a floor on
// what the set misses, never a count of it.
func MatchWithUnmatched(chapters []Chapter, transcripts []Transcript, cfg MatchConfig) ([]BoundaryResult, int, error) {
	if err := cfg.Validate(); err != nil {
		return nil, 0, err
	}
	p, err := newPool(transcripts)
	if err != nil {
		return nil, 0, err
	}
	probes := make([]probe, len(chapters))
	for i, c := range chapters {
		if !finite(c.StartSec) {
			return nil, 0, fmt.Errorf("chapterverify: chapter %d has a non-finite start", i)
		}
		probes[i] = p.probe(i, c.StartSec, c.Title, cfg)
	}
	near := map[annKey]bool{}
	for _, pr := range probes {
		for _, c := range pr.cands {
			near[c.key] = true
		}
	}
	unmatched := 0
	for i := range p.segs {
		if p.continued[i] {
			continue
		}
		for _, k := range p.headingKeys(i) {
			if !near[k] {
				unmatched++
			}
		}
	}
	return resolve(probes), unmatched, nil
}

// headingKeys returns the key of every spoken chapter heading that starts in
// segment i, wherever it lies in time. It reads headings as scan does with no
// provider title to help (a bare number or a title is not a heading), so every
// key it returns is one scan would offer to a boundary whose time was near.
func (p *pool) headingKeys(i int) []annKey {
	s := p.segs[i]
	var out []annKey
	for _, sen := range splitSentences(s.text) {
		start := skipLead(s.text, sen.start, sen.end)
		if start >= sen.end {
			continue
		}
		if _, ok := readHeading(p.segs, i, start); ok {
			out = append(out, annKey{seg: i, pos: start})
			continue
		}
		for _, pos := range wordStarts(s.text, start, sen.end) {
			if _, ok := p.runOn(i, pos, sen.end, expectation{}); ok {
				out = append(out, annKey{seg: i, pos: pos})
			}
		}
	}
	return out
}

// annKey identifies one spoken heading in the pool: the segment it starts in
// and the byte offset of its first letter. It is how two boundaries recognise
// that they are looking at the same announcement.
type annKey struct{ seg, pos int }

// candidate is one announcement found near a boundary.
type candidate struct {
	key annKey
	ev  Evidence
}

// probe is what the transcripts hold near one boundary, before announcements
// are shared out between boundaries.
type probe struct {
	index   int
	at      float64 // the time matched against
	title   string
	covered bool // a transcribed window contains at
	speech  bool // some speech lies within tolerance of at
	cands   []candidate
}

// probe collects every announcement within tolerance of the time at.
func (p *pool) probe(index int, at float64, title string, cfg MatchConfig) probe {
	pr := probe{index: index, at: at, title: title}
	for _, w := range p.windows {
		if w.start <= at && at <= w.end {
			pr.covered = true
			break
		}
	}
	if !pr.covered {
		return pr
	}
	exp := expectOf(title)
	for i, s := range p.segs {
		// A segment can hold a heading anywhere inside it, so keep any segment
		// that overlaps the tolerance range; each heading is range-checked in scan.
		if s.end < at-cfg.EarlySec || s.start > at+cfg.LateSec || strings.TrimSpace(s.text) == "" {
			continue
		}
		pr.speech = true
		if p.continued[i] {
			continue
		}
		pr.cands = append(pr.cands, p.scan(i, at, exp, cfg)...)
	}
	return pr
}

// resolve gives each announcement to the probe nearest to it and turns every
// probe into a result. It is the one place announcements are claimed, shared by
// MatchChapters and DetectChapters.
func resolve(probes []probe) []BoundaryResult {
	type owner struct {
		probe int
		dist  float64
	}
	owners := map[annKey]owner{}
	for pi, pr := range probes {
		for _, c := range pr.cands {
			d := abs(c.ev.OffsetSec)
			cur, taken := owners[c.key]
			// Strictly nearer wins; on a tie the earlier boundary in time keeps it.
			if !taken || d < cur.dist || (d == cur.dist && pr.at < probes[cur.probe].at) {
				owners[c.key] = owner{pi, d}
			}
		}
	}
	out := make([]BoundaryResult, len(probes))
	for pi, pr := range probes {
		res := BoundaryResult{Index: pr.index, BoundarySec: pr.at, Title: pr.title}
		var best *candidate
		for i := range pr.cands {
			c := &pr.cands[i]
			if owners[c.key].probe != pi {
				continue
			}
			if best == nil || outranks(c, best) {
				best = c
			}
		}
		switch {
		case !pr.covered:
			res.Reason = ReasonNoTranscript
		case best != nil:
			ev := best.ev
			res.Confirmed, res.Reason, res.Evidence = true, ReasonConfirmed, &ev
		case len(pr.cands) > 0:
			res.Reason = ReasonDuplicate
		case !pr.speech:
			res.Reason = ReasonNoSpeech
		default:
			res.Reason = ReasonNoAnnouncement
		}
		out[pi] = res
	}
	return out
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// outranks reports whether candidate a should be preferred to b for one
// boundary. A spoken heading outranks a title or a bare number whatever their
// distances: the heading is where the announcement starts, and a title that
// follows it in the same breath would otherwise pull the offset toward the
// boundary. Between candidates of the same rank the nearer one wins.
func outranks(a, b *candidate) bool {
	am, bm := a.ev.Kind == EvidenceMarker, b.ev.Kind == EvidenceMarker
	if am != bm {
		return am
	}
	return abs(a.ev.OffsetSec) < abs(b.ev.OffsetSec)
}

// expectation is what the provider's own title says about the chapter.
type expectation struct {
	keyword   string
	number    int
	hasNumber bool
	bare      string // the title without its "Chapter N" prefix; "" if none
}

// expectOf reads a provider title: "Chapter 7" and "Chapter 7: The Cowl" carry
// a number, the second also a bare title; "The Cowl" is only a bare title. A
// title that is only a number ("1", "01", "7.") is the chapter with that number,
// the same as "Chapter 1": providers that number their chapters write both.
func expectOf(title string) expectation {
	title = strings.TrimSpace(title)
	if digits := strings.Trim(title, " .,:;"); digits != "" && len(digits) <= 3 && strings.Trim(digits, "0123456789") == "" {
		// digits is 1-3 ASCII digits, so Atoi cannot fail; if it ever does, fall
		// through to the announcement/bare-title reading rather than invent a 0.
		if n, err := strconv.Atoi(digits); err == nil {
			return expectation{keyword: "chapter", number: n, hasNumber: true}
		}
	}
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

// headingPunct is what may trail a heading without being part of anything else.
const headingPunct = " \t\r\n.,:;!?…-–—\"')("

// headingEnds reports whether the heading at the start of tail is a heading and
// not the start of a sentence that happens to open with one. What follows the
// number must be the end of the sentence (a full stop, or a comma or colon with
// nothing after it) or a chapter TITLE, as the repo's title reader sees it:
// "Chapter Seven." and "Chapter Seven. The Long Halloween" and "Chapter 12:
// Hush" are headings, "Part Two, Bruce knew, was harder." and "Section 3,
// paragraph 2 states the rule." and "Chapter seven of the manual described the
// cowl." are narration. A missed heading costs one boundary; a false one
// confirms a boundary that is not there.
//
// tail starts at the heading and is trimmed.
func headingEnds(tail string, a transcribe.Announcement) bool {
	e := len(tail) - len(a.Rest)
	end := len(tail)
	if ss := splitSentences(tail); len(ss) > 0 {
		end = ss[0].end
	}
	if end < e {
		end = e
	}
	if strings.Trim(tail[e:end], headingPunct) == "" {
		return true
	}
	return a.Title != ""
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

// leadingPunct is what whisper glues in front of a sentence: ellipses, dashes,
// quotes and brackets ("...Chapter One.", "- Chapter One.").
const leadingPunct = " \t\r\n.…-–—\"'“‘([*_>"

// skipLead returns the first offset in text[from:to] that is not leading
// punctuation, or to when there is none.
func skipLead(text string, from, to int) int {
	for from < to {
		r, n := utf8.DecodeRuneInString(text[from:to])
		if !strings.ContainsRune(leadingPunct, r) {
			return from
		}
		from += n
	}
	return to
}

// maxFollowGapSec is how soon after a segment the next one may start and still
// be read as its continuation: the number of a heading whose keyword ended the
// segment, or the title of a heading that did.
const maxFollowGapSec = 2.5

// heading is a spoken heading read from the segments.
type heading struct {
	a      transcribe.Announcement
	heard  string // the heading's own words, as the recogniser wrote them
	spoken string // the chapter title that followed it, "" when none
	last   int    // the last segment the heading spans
}

// keywordOnly reports a sentence that is only a numbered keyword, the shape of
// a heading split across segments ("Chapter" then "seven.").
func keywordOnly(sentence string) bool {
	switch strings.ToLower(strings.Trim(sentence, headingPunct)) {
	case "chapter", "part", "book", "section", "episode":
		return true
	}
	return false
}

// readHeading reads a heading that starts at byte start of segment i, up to the
// end of the segment. When that is only a keyword it continues into the next
// segment if that follows at once.
func readHeading(segs []absSegment, i, start int) (heading, bool) {
	tail := strings.TrimRight(segs[i].text[start:], " \t\r\n")
	last := i
	if keywordOnly(tail) {
		if i+1 >= len(segs) || segs[i+1].start-segs[i].end > maxFollowGapSec {
			return heading{}, false
		}
		next := strings.TrimSpace(segs[i+1].text)
		if next == "" {
			return heading{}, false
		}
		tail = strings.Trim(tail, headingPunct) + " " + next
		last = i + 1
	}
	return headingFrom(segs, tail, last)
}

// headingFrom reads tail, which starts at a heading, as one. last is the last
// segment tail reaches into.
func headingFrom(segs []absSegment, tail string, last int) (heading, bool) {
	a, ok := transcribe.ParseAnnouncement(tail)
	if !ok || !headingCounts(a) || !headingEnds(tail, a) {
		return heading{}, false
	}
	h := heading{a: a, heard: strings.TrimSpace(tail[:len(tail)-len(a.Rest)]), spoken: a.Title, last: last}
	if h.spoken == "" {
		h.spoken = titleInNext(a, segs, last)
	}
	return h, true
}

// evidence is the marker evidence for h, with the provider's number compared.
func (h heading) evidence(exp expectation) Evidence {
	ev := Evidence{
		Kind: EvidenceMarker, Keyword: h.a.Keyword, Number: h.a.Number, HasNumber: h.a.HasNumber,
		Heard: h.heard, SpokenTitle: h.spoken,
	}
	if exp.hasNumber && h.a.HasNumber && exp.keyword == h.a.Keyword {
		ev.ExpectedNumber = exp.number
		ev.NumberMismatch = exp.number != h.a.Number
	}
	return ev
}

// wordStarts returns the offsets in text[from:to] where a word starts, other
// than at from: a letter or digit that does not continue a word. Glued
// punctuation counts as a break, so "nothing...Chapter" has one at "Chapter".
func wordStarts(text string, from, to int) []int {
	var out []int
	prevWord := false
	for i := from; i < to; {
		r, n := utf8.DecodeRuneInString(text[i:to])
		alnum := unicode.IsLetter(r) || unicode.IsDigit(r)
		if alnum && !prevWord && i > from {
			out = append(out, i)
		}
		// An apostrophe continues a word ("O'Brien") but does not start one.
		prevWord = alnum || (r == '\'' && prevWord)
		i += n
	}
	return out
}

// scan finds every announcement in segment i within tolerance of the time at.
func (p *pool) scan(i int, at float64, exp expectation, cfg MatchConfig) []candidate {
	s := p.segs[i]
	var out []candidate
	add := func(pos int, ev Evidence) {
		t := timeAt(s, pos)
		off := t - at
		if off < -cfg.EarlySec || off > cfg.LateSec {
			return
		}
		ev.AtSec, ev.OffsetSec = t, off
		out = append(out, candidate{key: annKey{seg: i, pos: pos}, ev: ev})
	}
	for _, sen := range splitSentences(s.text) {
		start := skipLead(s.text, sen.start, sen.end)
		if start >= sen.end {
			continue
		}
		if h, ok := readHeading(p.segs, i, start); ok {
			add(start, h.evidence(exp))
			continue
		}
		whole := strings.TrimSpace(s.text[start:sen.end])
		// A narrator who says only the number ("Seven.") announces the chapter
		// whose provider title carries that number, and no other: the number alone
		// is not a heading, so it counts only against an independent claim.
		if exp.hasNumber && exp.keyword == "chapter" {
			if n, ok := transcribe.ParseSpokenNumber(whole); ok && n == exp.number {
				add(start, Evidence{Kind: EvidenceNumber, Keyword: "chapter", Number: n, HasNumber: true, ExpectedNumber: n, Heard: whole})
				continue
			}
		}
		if exp.bare != "" {
			if heard, ok := titleHeard(exp.bare, s.text, sentence{start, sen.end}); ok {
				add(start, Evidence{Kind: EvidenceTitle, Heard: heard})
				continue
			}
		}
		// A heading run on from the sentence before it ("...end of it Chapter
		// Seven The Long Halloween"). It is accepted only when nothing after the
		// number could be narration: the number ends the segment, or what follows
		// it is the provider's title.
		for _, pos := range wordStarts(s.text, start, sen.end) {
			if h, ok := p.runOn(i, pos, sen.end, exp); ok {
				add(pos, h.evidence(exp))
			}
		}
	}
	return out
}

// runOn reads a heading that begins mid-sentence at byte pos of segment i.
func (p *pool) runOn(i, pos, sentenceEnd int, exp expectation) (heading, bool) {
	s := p.segs[i]
	tail := strings.TrimRight(s.text[pos:], " \t\r\n")
	a, ok := transcribe.ParseAnnouncement(tail)
	if !ok || !a.HasNumber || !headingCounts(a) {
		return heading{}, false
	}
	e := len(tail) - len(a.Rest)
	accept := false
	// A capitalised keyword with nothing but punctuation after the number, at the
	// end of the segment. Lowercase unpunctuated text stays refused.
	if r, _ := utf8.DecodeRuneInString(tail); unicode.IsUpper(r) && strings.Trim(a.Rest, headingPunct) == "" {
		accept = true
	}
	if !accept && exp.bare != "" {
		restStart := e + (len(tail[e:]) - len(strings.TrimLeft(tail[e:], headingPunct)))
		if restStart < len(tail) {
			end := len(tail)
			if ss := splitSentences(tail[restStart:]); len(ss) > 0 {
				end = restStart + ss[0].end
			}
			if _, ok := titleHeard(exp.bare, tail, sentence{restStart, end}); ok {
				accept = true
			}
		}
	}
	if !accept {
		return heading{}, false
	}
	h := heading{a: a, heard: strings.TrimSpace(tail[:e]), spoken: a.Title, last: i}
	if h.spoken == "" {
		h.spoken = titleInNext(a, p.segs, i)
	}
	return h, true
}

// titleInNext reads the chapter title from the segment after segs[last] when
// the heading ended its own: recognisers often cut "Chapter 7." and "The
// Joker's Gambit." into two segments. Only a short next segment that follows at
// once and is entirely a title counts.
func titleInNext(a transcribe.Announcement, segs []absSegment, last int) string {
	if last+1 >= len(segs) || strings.TrimSpace(strings.Trim(a.Rest, headingPunct)) != "" {
		return ""
	}
	next := segs[last+1]
	if next.start-segs[last].end > maxFollowGapSec {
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
