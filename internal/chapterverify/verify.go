// file: internal/chapterverify/verify.go
// guid: 3c7e1a94-d2f5-4b68-8e03-a9b4c6d1f270

package chapterverify

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
)

// This file is the per-book job of the transcript check (plan section 8a, C2):
// plan the windows, ask the whisper pool for them, and judge the answer. The
// pure pieces (PlanWindows, MatchChapters, Judge) are in the sibling files; the
// only thing here that touches the outside world is the Transcriber it is
// handed, so the whole job runs against a fake in tests.
//
// What it never does: decode audio (the worker cuts and transcribes the clips
// itself, from a path on the library mount), write a chapter, or record a
// strike against a file. A book it cannot judge is Incomplete, with the reason,
// and is simply asked again by a later run.

// Transcriber sends path jobs (a window of one file each) to the whisper pool
// and returns one result per key. It has the shape, and in production is,
// transcribe.TranscribeByPathBatch: a per-window failure is a BatchResult.Error
// inside a successful return, and a non-nil error is about the batch as a
// whole (the pool did not answer). On an error the map may still hold the
// results that settled before it.
type Transcriber func(ctx context.Context, jobs map[string]transcribe.PathJob, opts transcribe.BatchOptions) (map[string]transcribe.BatchResult, error)

// maxClipSec is the longest clip a worker accepts for one job
// (whisper_path_pipeline.py MAX_CLIP_SECONDS, advertised as max_seconds in its
// /health). A planned window is split below it: a book whose chapters are a few
// seconds apart merges into one long window, and the worker would answer
// seconds_invalid for the whole of it.
const maxClipSec = 600

// Outcome is the verdict recorded for one book.
type Outcome string

const (
	// OutcomePass: enough boundaries are announced, and the set is not
	// consistently off.
	OutcomePass Outcome = "pass"
	// OutcomeShift: the set passes and is consistently off by one amount
	// (Verdict.Shift). The shifted set, not this one, is what would be written.
	OutcomeShift Outcome = "shift_suggested"
	// OutcomeFail: the narration announces chapters and the set does not line up
	// with them: too few boundaries are announced AND either the narrator is
	// heard announcing chapters at times the set does not reach
	// (Result.UnmatchedHeadings > 0: a set offset by more than the tolerance, or
	// one that skips chapters), or the boundaries are crowded onto one heading
	// (duplicate announcements); Verdict.Refusal has the per-boundary numbers.
	// Also the set that is not a timeline at all (CauseInvalidSet). A fail is
	// evidence about the SET and sends the book to the next rung of the source
	// ladder.
	OutcomeFail Outcome = "fail"
	// OutcomeUnannounced: too few boundaries are announced, and the reason is
	// that the narrator does not announce chapters: at most boundaries there is
	// speech and no heading, and no heading is heard anywhere else in the
	// transcribed windows either. That is no evidence about the set (many
	// narrators never say a chapter heading), so it is not a Fail and is no
	// reason to drop the set for the next rung's: it is a set the transcript
	// cannot confirm. Verdict.Refusal and the unconfirmed boundaries are kept.
	OutcomeUnannounced Outcome = "unannounced"
	// OutcomeIncomplete: the book was not judged. The Cause says why; it is
	// never evidence about the set and never a strike against the file, and a
	// later run asks again.
	OutcomeIncomplete Outcome = "incomplete"
)

// Cause says why an Outcome is what it is when the verdict itself does not
// (Incomplete, and a Fail that did not need a transcript).
type Cause string

const (
	// CauseInvalidSet (Fail): the chapter starts are not finite, not at or
	// after zero, or not strictly increasing, so the set is not a timeline and
	// nothing was sent to a worker.
	CauseInvalidSet Cause = "invalid_set"
	// CauseNoFile (Incomplete): the book has no file to read.
	CauseNoFile Cause = "no_file"
	// CauseFileMissing (Incomplete): the book has a file path and nothing
	// readable is there (the path does not resolve to a regular file on the
	// server). Set by the caller that stats the file before it sends anything to
	// a worker; Verify itself never opens a file. Not evidence about the chapters.
	CauseFileMissing Cause = "file_missing"
	// CauseStaleDuration (Incomplete): the stored duration does not match the
	// file: it is missing, a chapter starts at or past it, or the worker says a
	// window starts past the end of the file (bad_request: offset_past_end).
	// It is the caller's arithmetic that is wrong, not the file; re-measure the
	// file and ask again.
	CauseStaleDuration Cause = "stale_duration"
	// CauseWorkerUnavailable (Incomplete): the pool did not answer, or answered
	// that it could not take the job (no answer, abandoned, worker fault).
	CauseWorkerUnavailable Cause = "worker_unavailable"
	// CauseWindowRejected (Incomplete): the worker refused a window as a bad
	// request other than offset_past_end.
	CauseWindowRejected Cause = "window_rejected"
	// CauseWindowFailed (Incomplete): a window failed for a reason about the
	// file or the decoder (unreadable, undecodable, a decoder timeout). Detail
	// has the worker's error code. No strike is recorded: this job keeps no
	// strike state.
	CauseWindowFailed Cause = "window_failed"
	// CauseSegmentsUnusable (Incomplete): the other windows did not confirm the
	// set, and a window came back without usable
	// timestamped segments (an older worker, a malformed list, or segments
	// that lie outside the clip).
	CauseSegmentsUnusable Cause = "segments_unusable"
	// CauseNoSpeech (Incomplete): the windows were answered, but at most of the
	// boundaries (more than VerdictConfig.MaxNoSpeechFraction) the recogniser
	// heard no speech: a silent stretch, or a recognition that failed quietly
	// and returned nothing. Not evidence about the set; the audio at the
	// boundaries is not known.
	CauseNoSpeech Cause = "no_speech"
	// CauseMissingResult (Incomplete): the answer held nothing for a window.
	CauseMissingResult Cause = "missing_result"
	// CauseClipShort (Incomplete): every window was answered but some boundary
	// lies beyond the end of the clip the worker cut, so the file is shorter
	// than its stored duration. Stale-duration in another guise, found by
	// the worker's own measurement.
	CauseClipShort Cause = "clip_short"
)

// causeOrder ranks the causes when different windows of one book fail for
// different reasons: the first is the one reported, because it is the one the
// operator can act on (an unreachable pool explains every other symptom).
var causeOrder = []Cause{
	CauseWorkerUnavailable, CauseStaleDuration, CauseWindowRejected,
	CauseWindowFailed, CauseSegmentsUnusable, CauseMissingResult,
}

// Book is one book to verify: a single file, the proposed chapter set on its
// timeline, and the file's duration. A multi-file book is not a Book: its
// boundaries do not lie in one file, so a window offset would not be a file
// offset.
type Book struct {
	// ID names the book in the job keys the worker sees; it is not a path.
	ID string
	// Path is the file, a path on the server (the worker maps it to its own
	// mount of the library). It is never opened here.
	Path string
	// DurationSec is the file's stored duration, which clamps the windows to
	// the book.
	DurationSec float64
	// Chapters is the proposed set, ordered by StartSec.
	Chapters []Chapter
}

// Result is the recorded verdict for one book.
type Result struct {
	Outcome Outcome
	// Cause and Detail say why, for an Incomplete and for a Fail that needed no
	// transcript. Detail never carries a worker address or a path: it is
	// stored.
	Cause  Cause
	Detail string
	// Windows and AudioSec are what was (or, for a Plan, would be) asked of the
	// worker: the number of clips and their total length.
	Windows  int
	AudioSec int
	// Truncated counts clips the worker cut shorter than asked because the file
	// ends inside them. A truncated clip is not an error; it is reported
	// because a file shorter than its stored duration usually means the
	// duration is stale.
	Truncated int
	// Verdict is the judgement of the transcripts when there was one (Pass,
	// Shift, a Fail by refusal and an Unannounced).
	Verdict *Verdict
	// UnmatchedHeadings is the recall signal: how many chapter headings the
	// narrator speaks in the transcribed windows that lie within tolerance of no
	// boundary of the set (MatchWithUnmatched). Set whenever the transcripts were
	// matched, and meaningful on a Pass too: a set can pass with every one of its
	// boundaries announced and still skip chapters the narrator announces.
	UnmatchedHeadings int
	// Err is the full error behind a CauseWorkerUnavailable, for the caller's
	// log. It can name worker addresses, so it is not part of the stored record.
	Err error `json:"-"`
}

// Planned is what a book needs from the worker, before anything is sent.
type Planned struct {
	// Jobs is keyed by job key, in plan order via Order.
	Jobs  map[string]transcribe.PathJob
	Order []string
	// windows[i] is the window Jobs[Order[i]] was cut from.
	windows []Window
}

// AudioSec is the total length of the clips Jobs ask for.
func (p Planned) AudioSec() int {
	n := 0
	for _, j := range p.Jobs {
		n += j.Seconds
	}
	return n
}

// Verifier runs the transcript check for one book at a time. It holds no
// per-book state, so one Verifier serves concurrent Verify calls.
type Verifier struct {
	// Transcribe is how a window gets transcribed. Required for Verify; Plan
	// does not use it.
	Transcribe Transcriber
	// Journal, when non-nil, is the durable result cache the pool consults: a
	// window of an unchanged file is served from it and never sent again, so a
	// restarted or repeated run costs only the windows not yet transcribed.
	Journal transcribe.ResultJournal
	Cfg     Config
}

// Config groups the tunables of the three stages.
type Config struct {
	Plan    PlanConfig
	Match   MatchConfig
	Verdict VerdictConfig
}

// DefaultConfig is the three stages' own defaults.
func DefaultConfig() Config {
	return Config{Plan: DefaultPlanConfig(), Match: DefaultMatchConfig(), Verdict: DefaultVerdictConfig()}
}

// Validate reports a config that cannot verify anything.
func (c Config) Validate() error {
	if err := c.Plan.Validate(); err != nil {
		return err
	}
	if err := c.Match.Validate(); err != nil {
		return err
	}
	return c.Verdict.Validate()
}

// jobKey names window i of a book in the job map.
func jobKey(bookID, kind string, i int) string { return fmt.Sprintf("%s#%s%d", bookID, kind, i) }

// Plan decides what to ask of the worker for b, with no worker involved. When
// the book cannot be planned the Result is already the verdict (an invalid set
// is a Fail, a missing file or a duration the chapters do not fit is an
// Incomplete) and Planned is the zero value; otherwise the Result is nil.
//
// It is what a preview runs: the cost of a live run (clips and seconds of
// audio) and every verdict that needs no transcript.
func (v Verifier) Plan(b Book) (Planned, *Result, error) {
	if err := v.Cfg.Validate(); err != nil {
		return Planned{}, nil, err
	}
	if res := checkBook(b); res != nil {
		return Planned{}, res, nil
	}
	wins, err := PlanWindows(b.Chapters, b.DurationSec, v.Cfg.Plan)
	if err != nil {
		// checkBook already ruled out every start the planner refuses, so this
		// is a config the planner will not take: the caller's error, not the book's.
		return Planned{}, nil, err
	}
	return plannedFor(b, "w", splitWindows(wins)), nil, nil
}

// plannedFor makes one timed job per window. kind keeps the job keys of two
// batches of one book apart.
func plannedFor(b Book, kind string, wins []Window) Planned {
	pl := Planned{Jobs: make(map[string]transcribe.PathJob, len(wins)), windows: wins}
	for i, w := range wins {
		key := jobKey(b.ID, kind, i)
		pl.Order = append(pl.Order, key)
		pl.Jobs[key] = transcribe.PathJob{
			Path:    b.Path,
			Seconds: clipSeconds(wins, i),
			Window:  &transcribe.PathWindow{Offset: w.StartSec},
		}
	}
	return pl
}

// ask sends the plan's windows to the pool, and those whose answer has unusable
// segment times once more, a second shorter. The recogniser gives the same bad
// time for the same clip on every worker, and good ones for a clip of another
// length, so asking for the same clip again would not help. Shorter, because a
// longer clip could run into the next window. A window whose second answer is no
// better keeps its first; the retry's own failure is not the batch's.
func (p Planned) ask(ctx context.Context, transcriber Transcriber, journal transcribe.ResultJournal) (map[string]transcribe.BatchResult, error) {
	opts := transcribe.BatchOptions{Journal: journal}
	answers, err := transcriber(ctx, p.Jobs, opts)
	if err != nil || ctx.Err() != nil {
		return answers, err
	}
	// No segments in any of several windows is an older worker that never sends
	// them; asking it again would only double the work.
	timed := len(p.Order) == 1
	for _, r := range answers {
		timed = timed || r.SegmentsReported || r.SegmentsProblem != ""
	}
	again := map[string]transcribe.PathJob{}
	for _, key := range p.Order {
		job := p.Jobs[key]
		if r, ok := answers[key]; ok && timed && job.Seconds > 1 && segmentFault(r, job) != "" {
			job.Seconds--
			again[key] = job
		}
	}
	if len(again) == 0 {
		return answers, nil
	}
	second, _ := transcriber(ctx, again, opts)
	for key, r := range second {
		if job, ok := again[key]; ok && r.Error == "" && segmentFault(r, job) == "" {
			answers[key], p.Jobs[key] = r, job
		}
	}
	return answers, nil
}

// segmentFault says what is wrong with the segment times of an answer, or "".
// Segments that are left out are a fault too: our workers drop the whole list
// when one of its times is bad (shape_segments in whisper_path_pipeline.py).
func segmentFault(r transcribe.BatchResult, job transcribe.PathJob) string {
	if r.Error != "" {
		return ""
	}
	if !r.SegmentsReported {
		return cmp.Or(r.SegmentsProblem, "the worker did not report segments")
	}
	length := float64(job.Seconds)
	if r.ClipSeconds > 0 {
		length = min(length, r.ClipSeconds)
	}
	for i, s := range r.Segments {
		if s.End > length+segmentSlackSec {
			return fmt.Sprintf("segment %d ends at %.1f s, outside its %.1f s clip", i, s.End, length)
		}
	}
	return ""
}

// unheard are the windows with a segmentFault, as transcripts with no speech.
func (p Planned) unheard(answers map[string]transcribe.BatchResult) []Transcript {
	var out []Transcript
	for i, key := range p.Order {
		if r, ok := answers[key]; ok && segmentFault(r, p.Jobs[key]) != "" {
			w := p.windows[i]
			out = append(out, Transcript{Window: Window{StartSec: w.StartSec, EndSec: clipEnd(p.windows, i, float64(p.Jobs[key].Seconds)), Boundaries: w.Boundaries}})
		}
	}
	return out
}

// collect turns the pool's answers into transcripts on the book's timeline, with
// the number of clips the file cut short and the windows that had no usable answer.
func (p Planned) collect(answers map[string]transcribe.BatchResult) (transcripts []Transcript, truncated int, problems map[Cause][]string) {
	problems = map[Cause][]string{}
	note := func(c Cause, detail string) { problems[c] = append(problems[c], detail) }
	transcripts = make([]Transcript, 0, len(p.Order))
	for i, key := range p.Order {
		w, job := p.windows[i], p.Jobs[key]
		r, ok := answers[key]
		if !ok {
			note(CauseMissingResult, "no answer for a window")
			continue
		}
		if r.Error != "" {
			c, detail := classifyWindowError(r.Error)
			note(c, detail)
			continue
		}
		if fault := segmentFault(r, job); fault != "" {
			note(CauseSegmentsUnusable, fault)
			continue
		}
		length := float64(job.Seconds)
		if r.ClipSeconds > 0 && r.ClipSeconds < length {
			length = r.ClipSeconds
			truncated++
		}
		t := Transcript{Window: Window{StartSec: w.StartSec, EndSec: clipEnd(p.windows, i, length), Boundaries: w.Boundaries}}
		for _, s := range r.Segments {
			t.Segments = append(t.Segments, Segment(s))
		}
		transcripts = append(transcripts, t)
	}
	return transcripts, truncated, problems
}

// checkBook returns the verdict that needs no transcript, or nil.
func checkBook(b Book) *Result {
	if len(b.Chapters) == 0 {
		return &Result{Outcome: OutcomeFail, Cause: CauseInvalidSet, Detail: "the set has no chapters"}
	}
	prev := math.Inf(-1)
	for i, c := range b.Chapters {
		switch {
		case !finite(c.StartSec) || c.StartSec < 0:
			return &Result{Outcome: OutcomeFail, Cause: CauseInvalidSet, Detail: fmt.Sprintf("chapter %d does not start at a finite time of zero or more (%v s)", i, c.StartSec)}
		case c.StartSec <= prev:
			return &Result{Outcome: OutcomeFail, Cause: CauseInvalidSet, Detail: fmt.Sprintf("chapter %d starts at %.1f s, not after the previous chapter (%.1f s)", i, c.StartSec, prev)}
		}
		prev = c.StartSec
	}
	if strings.TrimSpace(b.Path) == "" {
		return &Result{Outcome: OutcomeIncomplete, Cause: CauseNoFile, Detail: "the book has no file path"}
	}
	if !finite(b.DurationSec) || b.DurationSec <= 0 {
		return &Result{Outcome: OutcomeIncomplete, Cause: CauseStaleDuration, Detail: "the file has no usable stored duration"}
	}
	if last := b.Chapters[len(b.Chapters)-1].StartSec; last >= b.DurationSec {
		return &Result{Outcome: OutcomeIncomplete, Cause: CauseStaleDuration,
			Detail: fmt.Sprintf("the last chapter starts at %.1f s but the stored duration is %.1f s", last, b.DurationSec)}
	}
	return nil
}

// splitEpsilonSec absorbs the float error of subtracting two window starts that
// were each computed by addition: it is far above the error (about 1e-13 s at the
// scale of a book) and far below anything a clip length could resolve.
const splitEpsilonSec = 1e-9

// splitWindows cuts every window longer than maxClipSec into pieces that touch
// end to start. Touching windows are legal to the matcher (only an overlap is
// refused), and a heading that straddles a cut is the only thing lost.
//
// Piece k of a window starts at its StartSec + k*maxClipSec and every piece but
// the last is exactly maxClipSec long. The starts are computed from the window's
// own start, never by accumulating, so that a start such as 429.323 gives
// 1029.323, 1629.323, ... to the last bit that float addition allows, and
// clipSeconds then reads each gap as 600 s. Accumulating start += maxClipSec in
// float, and flooring the difference of two starts, read it as 599 and left a
// second of the book that no clip covered.
func splitWindows(wins []Window) []Window {
	var out []Window
	for _, w := range wins {
		pieces := max(int(math.Ceil((w.EndSec-w.StartSec)/maxClipSec-splitEpsilonSec)), 1)
		for k := 0; k < pieces; k++ {
			end := w.EndSec
			if k < pieces-1 {
				end = w.StartSec + float64(k+1)*maxClipSec
			}
			out = append(out, Window{StartSec: w.StartSec + float64(k)*maxClipSec, EndSec: end, Boundaries: w.Boundaries})
		}
	}
	return out
}

// clipSeconds is the whole-second length asked for window i. A job's length is
// an integer, so the window is rounded up, but never so far that it runs into
// the next window: two transcripts of the same stretch would give one spoken
// heading two identities (newPool refuses overlapping windows for that
// reason). The gap to the next window is at least the window's own length, so
// the cap costs at most the rounding. The gap is floored with splitEpsilonSec
// of slack: it is a difference of two floats, and 599.9999999999999 is a 600 s
// gap, not a 599 s one.
func clipSeconds(wins []Window, i int) int {
	w := wins[i]
	n := int(math.Ceil(w.EndSec - w.StartSec))
	if i+1 < len(wins) {
		n = min(n, int(math.Floor(wins[i+1].StartSec-w.StartSec+splitEpsilonSec)))
	}
	return min(max(n, 1), maxClipSec)
}

// clipEnd is where the clip cut for window i ends on the book's timeline: its
// start plus length, but never past the start of the next window. A clip that
// runs exactly up to the next one can come out an ulp past it in float, and
// newPool refuses overlapping stretches.
func clipEnd(wins []Window, i int, length float64) float64 {
	end := wins[i].StartSec + length
	if i+1 < len(wins) && end > wins[i+1].StartSec && end-wins[i+1].StartSec <= splitEpsilonSec {
		return wins[i+1].StartSec
	}
	return end
}

// Verify runs the transcript check for b. The error is only ever a cancelled
// context or an invalid config; every other failure is an Incomplete result.
func (v Verifier) Verify(ctx context.Context, b Book) (Result, error) {
	if v.Transcribe == nil {
		return Result{}, errors.New("chapterverify: no transcriber")
	}
	pl, early, err := v.Plan(b)
	if err != nil {
		return Result{}, err
	}
	if early != nil {
		return *early, nil
	}
	res := Result{Windows: len(pl.Order), AudioSec: pl.AudioSec()}

	answers, terr := pl.ask(ctx, v.Transcribe, v.Journal)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if terr != nil {
		// Never a verdict: the batch did not finish. Whatever settled is not
		// judged either, since the set is only known once every window is in.
		res.Outcome, res.Cause, res.Err = OutcomeIncomplete, CauseWorkerUnavailable, terr
		res.Detail = "the whisper pool did not answer the batch; ask again later"
		return res, nil
	}

	transcripts, truncated, problems := pl.collect(answers)
	res.Truncated = truncated
	cause, detail, bad := summarise(problems, len(pl.Order))
	incomplete := func() (Result, error) {
		res.Outcome, res.Cause, res.Detail = OutcomeIncomplete, cause, detail
		return res, nil
	}
	if bad {
		// A window with unusable times counts as one where nothing was heard: it
		// confirms no chapter. The others can still confirm the set, never refuse it.
		deaf := pl.unheard(answers)
		if len(problems) > 1 || len(deaf) < len(problems[CauseSegmentsUnusable]) {
			return incomplete()
		}
		transcripts = append(transcripts, deaf...)
	}

	results, unmatched, merr := MatchWithUnmatched(b.Chapters, transcripts, v.Cfg.Match)
	if merr != nil {
		// The segments are not on the clip they came with (newPool's check):
		// a fault of the worker's answer, never a verdict on the set.
		res.Outcome, res.Cause, res.Detail = OutcomeIncomplete, CauseSegmentsUnusable, merr.Error()
		return res, nil
	}
	verdict, jerr := Judge(results, v.Cfg.Verdict)
	if bad && (jerr != nil || !verdict.Pass) {
		return incomplete()
	}
	var inc *IncompleteError
	switch {
	case errors.As(jerr, &inc) && len(inc.Missing) == 0:
		res.Outcome, res.Cause = OutcomeIncomplete, CauseNoSpeech
		res.UnmatchedHeadings = unmatched
		res.Detail = fmt.Sprintf("no speech was recognised near %d of %d boundaries (boundaries %v): the audio there was not heard, so the set was not judged",
			len(inc.Silent), inc.Total, inc.Silent)
		return res, nil
	case errors.As(jerr, &inc):
		res.Outcome, res.Cause = OutcomeIncomplete, CauseClipShort
		res.Detail = fmt.Sprintf("%d of %d boundaries lie beyond the end of the transcribed clips (boundaries %v): the file is shorter than its stored duration",
			len(inc.Missing), inc.Total, inc.Missing)
		return res, nil
	case jerr != nil:
		return Result{}, jerr
	}
	res.Verdict = &verdict
	res.UnmatchedHeadings = unmatched
	switch {
	case !verdict.Pass && unmatched == 0 && verdict.MostlyUnannounced(v.Cfg.Verdict):
		res.Outcome = OutcomeUnannounced
		res.Detail = fmt.Sprintf("%d of %d boundaries have speech and no chapter announcement, and no announcement is heard anywhere else in the windows: the narrator does not announce chapters, so the set is neither confirmed nor refuted",
			verdict.NoAnnouncement, verdict.Total)
	case !verdict.Pass:
		res.Outcome = OutcomeFail
	case verdict.Shift != nil:
		res.Outcome = OutcomeShift
	default:
		res.Outcome = OutcomePass
	}
	return res, nil
}

// classifyWindowError maps one window's worker error to a cause. Only the code
// is kept as detail: the worker's text can name a path.
func classifyWindowError(errText string) (Cause, string) {
	code := transcribe.PathErrorCode(errText)
	switch {
	case transcribe.IsNoAnswer(errText):
		return CauseWorkerUnavailable, "the worker could not take a window (" + code + ")"
	case code == transcribe.PathErrBadRequest && strings.Contains(errText, "offset_past_end"):
		return CauseStaleDuration, "a window starts past the end of the file (offset_past_end)"
	case code == transcribe.PathErrBadRequest:
		return CauseWindowRejected, "a window was refused as a bad request"
	case code == "":
		return CauseWindowFailed, "a window failed (no error code)"
	default:
		return CauseWindowFailed, "a window failed (" + code + ")"
	}
}

// summarise picks the reported cause and states how many of the windows had a
// problem. bad is false when no window had one.
func summarise(problems map[Cause][]string, total int) (cause Cause, detail string, bad bool) {
	for _, c := range causeOrder {
		if d := problems[c]; len(d) > 0 {
			// One representative line, then the count: the lines of one cause are
			// the same text but for the window.
			distinct := map[string]bool{}
			for _, s := range d {
				distinct[s] = true
			}
			lines := make([]string, 0, len(distinct))
			for s := range distinct {
				lines = append(lines, s)
			}
			sort.Strings(lines)
			return c, fmt.Sprintf("%d of %d windows: %s", len(d), total, strings.Join(lines, "; ")), true
		}
	}
	return "", "", false
}
