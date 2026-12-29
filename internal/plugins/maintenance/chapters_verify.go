// file: internal/plugins/maintenance/chapters_verify.go
// guid: 5e8a3c71-0b42-4d96-9f17-c2a6d8e40b53

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/chapterverify"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/falkcorp/mediacore/tasks"
)

const chaptersVerifyID = "maintenance.chapters-verify"

// chaptersVerifyDefaultLimit is the size of the cohort when the caller names
// none: the plan's 20-book sample, which is what a first run is for.
const chaptersVerifyDefaultLimit = 20

// chaptersVerifyMaxLimit and chaptersVerifyMaxBookIDs cap the cohort a start may
// name. The result is one JSON document on the op's row, and it carries a row
// per book: a cohort of hundreds would not be a sample, and a request past the
// cap is refused at start (an HTTP 400 through the preview's StartCheck, and
// again in the run) rather than cut to fit.
const (
	chaptersVerifyMaxLimit   = 200
	chaptersVerifyMaxBookIDs = 200
)

// chaptersVerifyMaxUnconfirmed caps the unconfirmed boundaries listed on one
// row. A book of a few hundred chapters whose narration announces none of them
// would otherwise put every boundary in the result; the row keeps the first ones
// by index and counts the rest (chaptersVerifyRow.UnconfirmedTruncated).
const chaptersVerifyMaxUnconfirmed = 25

// chaptersVerifyMaxErrLogs is how many worker-unavailable errors a run logs in
// full. Every book of an outage fails with the same error; the first few say
// why and the rest are the count in the summary.
const chaptersVerifyMaxErrLogs = 5

// minVerifiableChapters is the fewest chapters worth checking. One chapter is
// the whole book, which has no boundary to hear; chapters-backfill does not
// store a set below two for the same reason (minPersistableChapters).
const minVerifiableChapters = minPersistableChapters

// Outcome strings of a row beyond chapterverify's own: a preview plans and
// judges nothing, and says so.
const chaptersVerifyPlanned = "planned"

// Reasons a book is left out of the cohort. They are counted, never silent.
const (
	cvSkipRetired     = "retired"
	cvSkipNoChapters  = "no_chapters"
	cvSkipMultiFile   = "multi_file"
	cvSkipNoFile      = "no_file"
	cvSkipOwnerManual = "owner_manual"
	cvSkipUnreadable  = "guard_unreadable"
)

type chaptersVerifyParams struct {
	// Limit is how many books are checked, taken in book-id order from the
	// eligible ones of the whole library (0 = the default of 20, at most 200).
	// The choice is by id so that two runs name the same cohort and a repeat run
	// is served from the journal. It does not apply to book_ids, and the two are
	// not combined: an explicit list is checked in full, never cut to a limit.
	Limit int `json:"limit,omitempty"`
	// BookIDs is an explicit cohort (at most 200; the same eligibility rules
	// apply to each). Every eligible book in it is checked.
	BookIDs []string `json:"book_ids,omitempty"`
}

// chaptersVerifyBoundary is one boundary the narration did not confirm, with
// the reason it did not.
type chaptersVerifyBoundary struct {
	Index  int     `json:"index"`
	AtSec  float64 `json:"at_sec"`
	Reason string  `json:"reason"`
}

// chaptersVerifyRow is the record of one book.
type chaptersVerifyRow struct {
	BookID   string `json:"book_id"`
	Chapters int    `json:"chapters"`
	// Outcome is pass, shift_suggested, fail, unannounced or incomplete (the
	// verdicts), or planned (a preview).
	Outcome string `json:"outcome"`
	// Cause and Detail say why for an incomplete, and for a fail that needed no
	// transcript. A worker address never appears in them.
	Cause     string `json:"cause,omitempty"`
	Detail    string `json:"detail,omitempty"`
	Windows   int    `json:"windows"`
	AudioSec  int    `json:"audio_sec"`
	Truncated int    `json:"truncated,omitempty"`
	// Confirmed, Total, Fraction and Threshold are the judgement of a book that
	// reached one (a pass, a shift or a refusal).
	Confirmed int     `json:"confirmed,omitempty"`
	Total     int     `json:"total,omitempty"`
	Fraction  float64 `json:"fraction,omitempty"`
	Threshold float64 `json:"threshold,omitempty"`
	// ShiftSec is the offset a shift_suggested set is consistently off by.
	ShiftSec *float64 `json:"shift_sec,omitempty"`
	// Unconfirmed lists the boundaries a failed set did not announce, with the
	// reason for each: the per-boundary numbers of the refusal.
	Unconfirmed []chaptersVerifyBoundary `json:"unconfirmed,omitempty"`
	// UnconfirmedTruncated is how many unconfirmed boundaries beyond the first
	// chaptersVerifyMaxUnconfirmed are not listed (the counts above are complete).
	UnconfirmedTruncated int `json:"unconfirmed_truncated,omitempty"`
	// UnmatchedHeadings is the recall signal: chapter headings the narrator
	// speaks in the transcribed windows that no boundary of the set reaches. On a
	// pass it means the set may skip chapters; on a fail, that it is offset.
	UnmatchedHeadings int `json:"unmatched_headings,omitempty"`
}

type chaptersVerifyResult struct {
	DryRun bool `json:"dry_run"`
	// Limit is the cap applied to the library walk; 0 when explicit book_ids were
	// named, which are checked in full.
	Limit   int `json:"limit,omitempty"`
	Scanned int `json:"scanned"`
	// Eligible is every book that could be checked; Selected the cohort: the
	// first Limit of them, or all of an explicit book_ids list.
	Eligible int `json:"eligible"`
	Selected int `json:"selected"`
	// Skipped counts the books left out, by reason.
	Skipped map[string]int `json:"skipped"`
	// Windows and AudioSec are what the cohort asks (live) or would ask
	// (preview) of the whisper pool.
	Windows  int `json:"windows"`
	AudioSec int `json:"audio_sec"`
	// Journal is whether a result journal was in use (live runs only).
	Journal bool `json:"journal"`
	// Outcomes counts the cohort by outcome; Causes the incomplete (and the
	// need-no-transcript fail) rows by cause.
	Outcomes map[string]int      `json:"outcomes"`
	Causes   map[string]int      `json:"causes,omitempty"`
	Rows     []chaptersVerifyRow `json:"rows"`
}

// chaptersVerifyReads is what the cohort selection reads. OpsStore satisfies it
// (the repairs guard reads the same methods); it is spelled out so the op names
// what it uses.
type chaptersVerifyReads interface {
	repairs.GuardReader
	ListBookIDs() ([]string, error)
	GetAllSeries() ([]database.Series, error)
}

// chaptersVerifyEnv is everything the op body reaches outside itself through,
// so a test runs it against fakes with no process-global seam.
type chaptersVerifyEnv struct {
	Reads    chaptersVerifyReads
	Chapters func(bookID string) ([]database.Chapter, error)
	// Tags is the guard's franchise-tag reader (nil: the tag check is skipped,
	// as repairs.GuardOwnerManualBooks documents). Production passes one.
	Tags repairs.GuardTagReader
	// Transcribe sends window jobs to the whisper pool.
	Transcribe chapterverify.Transcriber
	// Journal, when non-nil, serves windows already transcribed.
	Journal transcribe.ResultJournal
	// Resolves reports whether path is a regular file on this server. A book whose
	// file is not there is answered without a worker round trip. Required.
	Resolves func(path string) bool
	// Preflight reports why no worker can take timed path jobs (nil = it can).
	Preflight func(ctx context.Context) error
	// Slots is how many books may be in flight, the whisper pool's own size.
	Slots func() int
	// t6g4Base is the engine around the core: the run's mode (Live), its log,
	// progress, item note and liveness, and the loop runner (Each). HEAD's shell
	// fills it from the reporter, the native shell from rc.
	t6g4Base
}

// checkChaptersVerifyCohort refuses a cohort the result cannot carry or a pair of
// params that disagree. It never trims: a request over a cap is the caller's to
// shorten, because a silently shortened cohort reports on books nobody asked
// about and leaves out books somebody did.
func checkChaptersVerifyCohort(limit int, bookIDs []string) error {
	switch {
	case limit < 0:
		return fmt.Errorf("%s: limit must not be negative (0 = the default of %d)", chaptersVerifyID, chaptersVerifyDefaultLimit)
	case limit > chaptersVerifyMaxLimit:
		return fmt.Errorf("%s: limit %d is over the cap of %d books per run", chaptersVerifyID, limit, chaptersVerifyMaxLimit)
	case len(bookIDs) > chaptersVerifyMaxBookIDs:
		return fmt.Errorf("%s: %d book_ids is over the cap of %d per run; split the list", chaptersVerifyID, len(bookIDs), chaptersVerifyMaxBookIDs)
	case limit > 0 && len(bookIDs) > 0:
		return fmt.Errorf("%s: name either limit or book_ids, not both: an explicit list is checked in full and is never cut to a limit", chaptersVerifyID)
	}
	return nil
}

// chaptersVerifyPreflight is the worker check of a live run: some configured
// endpoint advertises timed path jobs.
func chaptersVerifyPreflight(ctx context.Context) error {
	if ok, reason := transcribe.PathWindowsAvailable(ctx); !ok {
		return fmt.Errorf("%s: no whisper worker can take timed path jobs: %s", chaptersVerifyID, reason)
	}
	return nil
}

// cvCandidate is one eligible book on its way to being checked.
type cvCandidate struct {
	book chapterverify.Book
}

// cvSelection is what the cohort scan found.
type cvSelection struct {
	eligible []cvCandidate
	skipped  map[string]int
}

func (env chaptersVerifyEnv) log(level slog.Level, msg string) {
	if env.Log != nil {
		env.Log(level, msg)
	}
}

func runChaptersVerifyCore(ctx context.Context, params chaptersVerifyParams, env chaptersVerifyEnv) (chaptersVerifyResult, error) {
	res := chaptersVerifyResult{Skipped: map[string]int{}, Outcomes: map[string]int{}, Rows: []chaptersVerifyRow{}}
	dryRun := !env.Live
	res.DryRun = dryRun
	var err error
	if err := checkChaptersVerifyCohort(params.Limit, params.BookIDs); err != nil {
		return res, err
	}
	explicit := len(params.BookIDs) > 0
	if !explicit {
		res.Limit = params.Limit
		if res.Limit == 0 {
			res.Limit = chaptersVerifyDefaultLimit
		}
	}
	if env.Reads == nil || env.Chapters == nil || env.Resolves == nil {
		return res, fmt.Errorf("%s: cannot run: the store does not persist chapters, or no file check is wired", chaptersVerifyID)
	}
	slots := 0
	if !dryRun {
		if env.Transcribe == nil {
			return res, fmt.Errorf("%s: no transcriber", chaptersVerifyID)
		}
		// Before anything is read: a run that cannot reach a worker says so now,
		// and does not walk the library to find out.
		if env.Preflight != nil {
			if err := env.Preflight(ctx); err != nil {
				return res, err
			}
		}
		if slots = env.Slots(); slots < 1 {
			return res, fmt.Errorf("%s: no whisper endpoint is configured", chaptersVerifyID)
		}
	} else {
		env.log(slog.LevelInfo, "DRY RUN: windows are planned and costed, no worker is called")
	}
	res.Journal = env.Journal != nil

	ids := params.BookIDs
	if !explicit {
		if ids, err = env.Reads.ListBookIDs(); err != nil {
			return res, fmt.Errorf("ListBookIDs: %w", err)
		}
	}
	ids = dedupeSorted(ids)
	res.Scanned = len(ids)

	sel, err := selectChaptersVerifyCohort(ctx, env, ids)
	if err != nil {
		return res, err
	}
	res.Skipped = sel.skipped
	res.Eligible = len(sel.eligible)
	// The cohort is the first Limit by id, so a repeat run names the same books.
	// An explicit list is not cut: every eligible book in it is checked.
	sort.Slice(sel.eligible, func(i, j int) bool { return sel.eligible[i].book.ID < sel.eligible[j].book.ID })
	cohort := sel.eligible
	if !explicit && len(cohort) > res.Limit {
		cohort = cohort[:res.Limit]
	}
	res.Selected = len(cohort)
	limitNote := fmt.Sprintf("limit %d", res.Limit)
	if explicit {
		limitNote = "explicit book_ids, no limit"
	}
	env.log(slog.LevelInfo, fmt.Sprintf("scanned %d books: %d eligible, checking %d (%s); skipped %s",
		res.Scanned, res.Eligible, res.Selected, limitNote, formatCounts(res.Skipped)))

	verifier := chapterverify.Verifier{Transcribe: env.Transcribe, Journal: env.Journal, Cfg: chapterverify.DefaultConfig()}
	rows := make([]chaptersVerifyRow, len(cohort))
	var done, windows, audio, unreachable, errLogs atomic.Int64
	// A live run checks as many books at once as the whisper pool has slots; a
	// preview plans in memory, one worker per core, no whisper pool involved.
	each := t6g4EachOpts{Concurrency: max(slots, 1), Reason: "the whisper pool's size (its slots)"}
	if dryRun {
		each = t6g4EachOpts{Concurrency: t6g4CPU}
	}
	// HEAD's label reads running counters; the native runner drops a counter
	// label (t6g4EachOpts.Label says why) and shows its own item count.
	each.Label = func(i, total int) string {
		return fmt.Sprintf("Books %d/%d (checked=%d windows=%d)", i+1, total, done.Load(), windows.Load())
	}
	// CONCURRENCY (CLAUDE.md): one book per worker, and the pool is sized to the
	// whisper pool (fileIntroSlots), since each worker spends its time waiting on
	// the endpoints and the transport enforces the per-endpoint limits itself.
	// Every worker writes only rows[i] for its own i and the shared tallies are
	// atomics, so the pool needs no lock. Label runs inside the workers too, so it
	// reads only atomics.
	runErr := env.Each(ctx, len(cohort), each, func(ctx context.Context, i int) error {
		row, werr := cohort[i].check(ctx, env, verifier, dryRun, &errLogs)
		if werr != nil {
			return werr
		}
		rows[i] = row
		windows.Add(int64(row.Windows))
		audio.Add(int64(row.AudioSec))
		if row.Outcome == string(chapterverify.OutcomeIncomplete) && row.Cause == string(chapterverify.CauseWorkerUnavailable) {
			unreachable.Add(1)
		}
		done.Add(1)
		return nil
	})
	// Rows are filled for the books that finished; a cancelled run reports those.
	for i := range rows {
		if rows[i].BookID == "" {
			continue
		}
		res.Rows = append(res.Rows, rows[i])
		res.Outcomes[rows[i].Outcome]++
		if rows[i].Cause != "" {
			if res.Causes == nil {
				res.Causes = map[string]int{}
			}
			res.Causes[rows[i].Cause]++
		}
	}
	res.Windows, res.AudioSec = int(windows.Load()), int(audio.Load())
	summary := fmt.Sprintf("%d of %d books %s: %s; %d windows, %d s of audio",
		len(res.Rows), res.Selected, map[bool]string{true: "planned", false: "checked"}[dryRun],
		formatCounts(res.Outcomes), res.Windows, res.AudioSec)
	env.log(slog.LevelInfo, summary)
	if env.Progress != nil {
		env.Progress(len(res.Rows), res.Selected, summary)
	}
	if runErr != nil {
		return res, runErr
	}
	// A run in which the pool answered nothing did not check anything: say so as
	// a failure, not as a clean run with an empty verdict list. Nothing is lost
	// (no book was marked, nothing struck); a later run asks again.
	if !dryRun && res.Selected > 0 && int(unreachable.Load()) == res.Selected {
		return res, fmt.Errorf("%s: no book could be checked: the whisper pool did not answer; try again later", chaptersVerifyID)
	}
	return res, nil
}

// check plans (preview) or checks (live) one book and returns its row. The
// error is only ever a cancelled context.
//
// A file that is not on this server is answered here, before a window is planned
// or anything is sent: the worker would only report it unreadable, after a round
// trip and a place in the pool's queue.
func (c cvCandidate) check(ctx context.Context, env chaptersVerifyEnv, v chapterverify.Verifier, dryRun bool, errLogs *atomic.Int64) (chaptersVerifyRow, error) {
	row := chaptersVerifyRow{BookID: c.book.ID, Chapters: len(c.book.Chapters)}
	if !env.Resolves(c.book.Path) {
		return fillVerifyRow(row, chapterverify.Result{
			Outcome: chapterverify.OutcomeIncomplete, Cause: chapterverify.CauseFileMissing,
			Detail: "the book's file is not a regular file at its stored path on this server",
		}), nil
	}
	if dryRun {
		pl, early, err := v.Plan(c.book)
		if err != nil {
			return row, err
		}
		if early != nil {
			return fillVerifyRow(row, *early), nil
		}
		row.Outcome, row.Windows, row.AudioSec = chaptersVerifyPlanned, len(pl.Order), pl.AudioSec()
		return row, nil
	}
	// A book queued behind the whisper pool can wait longer than the op's
	// ProgressTimeout with no book finishing; say the run is alive while it waits,
	// as the transcribe ops do (tickWhileWaiting covers only this call, which the
	// transport supervises, so the tick cannot outlive the work it vouches for).
	//
	// The journal is wrapped per book so the silent windows this book was served
	// or journalled can be forgotten again if the verdict is no_speech (below).
	var silent *cvSilentJournal
	if v.Journal != nil {
		silent = &cvSilentJournal{ResultJournal: v.Journal}
		v.Journal = silent
	}
	var r chapterverify.Result
	var err error
	func() {
		defer tickWhileWaiting(whisperWaitTickInterval, func(elapsed time.Duration) {
			env.heartbeat(fmt.Sprintf("waiting on whisper: book %s for %s", c.book.ID, elapsed.Round(time.Second)))
		})()
		r, err = v.Verify(ctx, c.book)
	}()
	if err != nil {
		return row, err
	}
	if r.Cause == chapterverify.CauseNoSpeech && silent != nil {
		// no_speech is incomplete: the contract is that a later run asks again. A
		// silent window is journalled like any other (a stretch with nothing in it
		// is a fact about the audio, and asking the pool again would only repeat it
		// -- internal/transcribe completePath), so left alone the next run would be
		// served these same windows and land on no_speech for good. A book whose
		// verdict was reached WITHOUT being mostly silent keeps its cached silence.
		if ierr := silent.forget(); ierr != nil {
			env.log(slog.LevelWarn, fmt.Sprintf("%s: book %s: its silent windows could not be removed from the journal, so a later run will be served them again: %v", chaptersVerifyID, c.book.ID, ierr))
		}
	}
	if r.Err != nil && errLogs.Add(1) <= chaptersVerifyMaxErrLogs {
		// The stored record keeps no worker address (Result.Err is not part of
		// it); the op's log is where the operator reads why the pool did not answer.
		env.log(slog.LevelWarn, fmt.Sprintf("%s: book %s: the whisper pool did not answer: %v", chaptersVerifyID, c.book.ID, r.Err))
	}
	return fillVerifyRow(row, r), nil
}

// cvSilentJournal is a transcribe.ResultJournal that remembers which entries of
// one book's call were "no speech" answers (an empty transcript): the ones it
// served from the journal and the ones it was asked to journal. forget removes
// them. One per book, so the keys are the book's own.
type cvSilentJournal struct {
	transcribe.ResultJournal
	mu   sync.Mutex
	keys map[string]struct{}
}

// cvSilentPayload reports whether a journalled result is an empty transcript. An
// entry that does not decode is not treated as silent.
func cvSilentPayload(raw []byte) bool {
	var p struct {
		Text string `json:"text"`
	}
	return json.Unmarshal(raw, &p) == nil && p.Text == ""
}

func (j *cvSilentJournal) note(key string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.keys == nil {
		j.keys = map[string]struct{}{}
	}
	j.keys[key] = struct{}{}
}

func (j *cvSilentJournal) Lookup(key string) (json.RawMessage, bool, error) {
	raw, ok, err := j.ResultJournal.Lookup(key)
	if ok && err == nil && cvSilentPayload(raw) {
		j.note(key)
	}
	return raw, ok, err
}

func (j *cvSilentJournal) Complete(key, endpoint, model string, result any) error {
	err := j.ResultJournal.Complete(key, endpoint, model, result)
	if err == nil {
		if raw, merr := json.Marshal(result); merr == nil && cvSilentPayload(raw) {
			j.note(key)
		}
	}
	return err
}

// forget removes every silent entry the book touched from the journal.
func (j *cvSilentJournal) forget() error {
	j.mu.Lock()
	keys := make([]string, 0, len(j.keys))
	for k := range j.keys {
		keys = append(keys, k)
	}
	j.keys = nil
	j.mu.Unlock()
	if len(keys) == 0 {
		return nil
	}
	return j.ResultJournal.Invalidate(keys)
}

// heartbeat tells the registry watchdog the run is alive while a request is
// outstanding (see bookIntroHeartbeat for why a timer-driven touch is acceptable).
func (env chaptersVerifyEnv) heartbeat(msg string) {
	if env.Touch != nil {
		env.Touch()
	}
	if env.SetItem != nil {
		env.SetItem(msg)
	}
}

// fillVerifyRow copies a verdict onto its row: the numbers and the reason, and
// for a refused set the boundaries it did not hear announced.
func fillVerifyRow(row chaptersVerifyRow, r chapterverify.Result) chaptersVerifyRow {
	row.Outcome, row.Cause, row.Detail = string(r.Outcome), string(r.Cause), r.Detail
	row.Windows, row.AudioSec, row.Truncated = r.Windows, r.AudioSec, r.Truncated
	row.UnmatchedHeadings = r.UnmatchedHeadings
	if r.Verdict == nil {
		return row
	}
	v := r.Verdict
	row.Confirmed, row.Total, row.Fraction, row.Threshold = v.Confirmed, v.Total, v.Fraction, v.Threshold
	if v.Shift != nil {
		sh := v.Shift.ShiftSec
		row.ShiftSec = &sh
	}
	if r.Outcome == chapterverify.OutcomeFail || r.Outcome == chapterverify.OutcomeUnannounced {
		for _, b := range v.Boundaries {
			if b.Confirmed {
				continue
			}
			if len(row.Unconfirmed) == chaptersVerifyMaxUnconfirmed {
				row.UnconfirmedTruncated++
				continue
			}
			row.Unconfirmed = append(row.Unconfirmed, chaptersVerifyBoundary{Index: b.Index, AtSec: b.BoundarySec, Reason: string(b.Reason)})
		}
	}
	return row
}

// selectChaptersVerifyCohort reads every book once and sorts it into eligible
// or skipped, on one worker per core: a store read per book is the per-item
// work of a whole-library loop. The error is the run's, never a book's.
func selectChaptersVerifyCohort(ctx context.Context, env chaptersVerifyEnv, ids []string) (cvSelection, error) {
	all, err := env.Reads.GetAllSeries()
	if err != nil {
		// The series name feeds two owner-manual checks; without it a held book
		// could be let through, so a failed read stops the run.
		return cvSelection{}, fmt.Errorf("GetAllSeries: %w", err)
	}
	names := repairs.SeriesNamesFrom(all)
	resolver := repairs.NewPathResolver()

	var mu sync.Mutex // guards eligible and skipped; the per-book work is outside it
	sel := cvSelection{skipped: map[string]int{}}
	skip := func(reason string) {
		mu.Lock()
		sel.skipped[reason]++
		mu.Unlock()
	}
	err = env.Each(ctx, len(ids), t6g4EachOpts{
		Concurrency: t6g4CPU,
		// An id whose book cannot be read is a store fault, not a skip; collect so
		// the other books are still classified, and the run reports every fault.
		Collect:   true,
		PureLabel: func(i, total int) string { return fmt.Sprintf("Selecting books %d/%d", i+1, total) },
	}, func(ctx context.Context, i int) error {
		id := ids[i]
		book, reason, cerr := env.candidate(id, names, resolver)
		switch {
		case cerr != nil:
			return cerr
		case reason != "":
			skip(reason)
		default:
			mu.Lock()
			sel.eligible = append(sel.eligible, cvCandidate{book: book})
			mu.Unlock()
		}
		return nil
	})
	if err != nil {
		return cvSelection{}, err
	}
	return sel, nil
}

// candidate classifies one book: the Book to check, or the reason it is left
// out. An error is a store read that failed, which is never read as "skip".
func (env chaptersVerifyEnv) candidate(id string, series repairs.SeriesNamer, res *repairs.PathResolver) (chapterverify.Book, string, error) {
	var none chapterverify.Book
	b, err := env.Reads.GetBookByID(id)
	if err != nil {
		return none, "", fmt.Errorf("read book %s: %w", id, err)
	}
	if b == nil {
		return none, cvSkipNoFile, nil
	}
	if b.IsRetired() {
		return none, cvSkipRetired, nil
	}
	stored, err := env.Chapters(id)
	if err != nil {
		return none, "", fmt.Errorf("read chapters of %s: %w", id, err)
	}
	if len(stored) < minVerifiableChapters {
		return none, cvSkipNoChapters, nil
	}
	out, reason, err := env.singleFile(b, series, res)
	if err != nil || reason != "" {
		return none, reason, err
	}
	out.Chapters = make([]chapterverify.Chapter, len(stored))
	for i, ch := range stored {
		out.Chapters[i] = chapterverify.Chapter{StartSec: ch.StartSec, Title: ch.Title}
	}
	return out, "", nil
}

// singleFile is the part of the eligibility every chapter kind shares: b has
// exactly one file and is not held for the owner. The Book it returns has no
// chapters yet.
func (env chaptersVerifyEnv) singleFile(b *database.Book, series repairs.SeriesNamer, res *repairs.PathResolver) (chapterverify.Book, string, error) {
	var none chapterverify.Book
	id := b.ID
	files, err := env.Reads.GetBookFiles(id)
	if err != nil {
		return none, "", fmt.Errorf("read files of %s: %w", id, err)
	}
	switch {
	case len(files) > 1:
		// The boundaries of a multi-file book do not lie in one file, so a window
		// offset would not be a file offset.
		return none, cvSkipMultiFile, nil
	case len(files) == 0 || strings.TrimSpace(files[0].FilePath) == "":
		return none, cvSkipNoFile, nil
	}

	// The owner applies these franchises by hand. This op only reads and listens,
	// but its verdict is acted on, so a held book is not even a candidate.
	// GuardOwnerManualBooks lifts the iTunes write-hold (nothing here writes a
	// file) and checks trashed books too; Battlestar Galactica is the owner's own
	// extra, held by the added-at fixer the same way (aaBSG).
	kind, _, gerr := repairs.GuardOwnerManualBooks(env.Reads, env.Tags, series, res, []string{id})
	switch {
	case gerr != nil:
		return none, "", fmt.Errorf("guard %s: %w", id, gerr)
	case kind == repairs.SkipGuardUnreadable:
		return none, cvSkipUnreadable, nil
	case kind != "":
		return none, cvSkipOwnerManual, nil
	}
	// The book row's path and the file row's path can differ (the book row is the
	// stale one, see book.file_path), and the file row's is the one a window is cut
	// from: both are checked.
	f := files[0]
	core := b.Core()
	for _, path := range []string{core.FilePath, f.FilePath} {
		held := core
		held.FilePath = path
		if aaBSG(aaReader{series: series}, &held) != "" {
			return none, cvSkipOwnerManual, nil
		}
	}

	dur, _ := f.DurationSec() // an unmeasured duration is a stale_duration verdict, not a skip
	return chapterverify.Book{ID: id, Path: strings.TrimSpace(f.FilePath), DurationSec: float64(dur)}, "", nil
}

func dedupeSorted(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func formatCounts(m map[string]int) string {
	if len(m) == 0 {
		return "nothing"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, m[k])
	}
	return strings.Join(parts, " ")
}

// chaptersVerifyHelpBody is the help HEAD's description and the native kind's
// Help share: everything but the sentence about the run's mode.
const chaptersVerifyHelpBody = "Checks a single-file book's stored chapter set against what the narrator says at each boundary: " +
	"a window of audio starting 5 seconds before every boundary goes to the whisper worker, which reads the " +
	"file itself (the server decodes nothing), and the set passes when enough boundaries are announced. " +
	"Records a verdict per book in the result: pass, shift_suggested (the set is right but consistently " +
	"off by one amount), fail (the narrator announces chapters and the set does not line up with them, with " +
	"the per-boundary numbers), unannounced (the narrator does not announce chapters, so the set is neither " +
	"confirmed nor refuted: no evidence about it) or incomplete (with the reason: the worker did not " +
	"answer, the file is missing or its stored duration does not match, a window came back unusable, or no " +
	"speech was recognised at most boundaries). An incomplete book is never evidence about its chapters and " +
	"is asked again by a later run. Each row also counts the chapter headings the narrator speaks that no " +
	"boundary of the set reaches (unmatched_headings), the signal that a set skips chapters. " +
	"WRITES NO CHAPTER; it only produces a verdict. Checks the first `limit` eligible books of the library " +
	"in id order (default 20, at most 200), or every eligible book of an explicit book_ids list (at most " +
	"200, never cut to a limit; naming both is refused, as is a request over a cap); skips multi-file " +
	"books and the franchises held for manual handling (Doctor Who, Big Finish, Torchwood, Battlestar " +
	"Galactica)."

// chaptersVerifyNativeHelp is the native kind's Help: the body with the mode
// sentence of a run whose mode is the start request's (a dry_run param is refused).
const chaptersVerifyNativeHelp = chaptersVerifyHelpBody + " A run started in preview mode (the default) plans " +
	"the windows and reports their cost, and calls no worker; start it in live mode to check for real. " +
	"A live run refuses to start while no worker can take timed path jobs."

// chaptersVerifyKind is the native kind of maintenance.chapters-verify.
const chaptersVerifyKind tasks.Kind = "books." + chaptersVerifyID

// chaptersVerifyNativeParams is chaptersVerifyParams for the native run: the mode
// comes from the start request, so dry_run, dryRun and apply are accepted only
// to be refused.
type chaptersVerifyNativeParams struct {
	chaptersVerifyParams
	t6g4ModeKeys
}

// chaptersVerifyNativeKind is the native shell. It runs HEAD's core with the
// group 4 engine: the cohort is read through deps.Store, the franchise tags
// through deps.GuardTags, and a live run's whisper journal is opened through the
// gated writer (OpenWhisperJournal), which is the run's only write.
func (p *Plugin) chaptersVerifyNativeKind(deps t6g4Deps, sched *tasks.Schedule) tasks.Definition {
	return tasks.Task(chaptersVerifyKind, tasks.TaskSpec[chaptersVerifyNativeParams, chaptersVerifyResult]{
		Title: "Check chapter boundaries against the narration",
		Help:  chaptersVerifyNativeHelp,
		// HEAD declared no Writes (it writes no book, file or chapter row). The
		// whisper journal entries it appends and forgets are a write of
		// bookres.AIJournal, and the gated writer refuses an undeclared one.
		Effects: tasks.Writes(t6g4Res(bookres.AIJournal)...),
		Perms:   taskkit.Scheduled(tasks.Permissions{Start: t6g4StartRequirement(), Manage: taskmanage.Requirement()}, sched),
		// FromZero: a verdict lives only in the run's result and nothing else is
		// written but journal entries, so a run cut off by a restart re-runs the
		// same cohort (chosen by id) from the start. Every window already
		// transcribed is served from the journal, so the repeat asks the pool only
		// for what is left.
		Resume:          tasks.ResumeFromZero,
		Priority:        tasks.PriorityLow,
		ConcurrencyKey:  tasks.Key("books." + chaptersVerifyID),
		Timeout:         6 * time.Hour,
		ProgressTimeout: 30 * time.Minute,
		Schedule:        sched,
		Ready:           []tasks.ReadySignal{t6g4SignalMemDB},
		Run: func(rc *tasks.RC, in chaptersVerifyNativeParams) (chaptersVerifyResult, error) {
			if err := t6g4RefuseModeKeys(rc.Kind(), in.t6g4ModeKeys); err != nil {
				return chaptersVerifyResult{}, err
			}
			base, err := t6g4NativeBase(rc, deps, true)
			if err != nil {
				return chaptersVerifyResult{}, err
			}
			return runChaptersVerifyCore(rc.Context(), in.chaptersVerifyParams, chaptersVerifyNativeEnv(base, deps.GuardTags))
		},
	})
}

// chaptersVerifyNativeEnv is the env of a native run. A live run opens the
// whisper journal; a preview calls no worker and must not touch the journal
// keyspace (the gated writer refuses a preview's open anyway).
func chaptersVerifyNativeEnv(base t6g4Base, tags repairs.GuardTagReader) chaptersVerifyEnv {
	env := chaptersVerifyEnv{
		t6g4Base:   base,
		Reads:      base.Store,
		Chapters:   base.Store.GetChaptersForBook,
		Tags:       tags,
		Transcribe: transcribe.TranscribeByPathBatch,
		Resolves:   chaptersBackfillResolves,
		Preflight:  chaptersVerifyPreflight,
		Slots:      fileIntroSlots,
	}
	if base.Live && base.Writer != nil {
		if j, err := base.Writer.OpenWhisperJournal(); err == nil {
			env.Journal = j
		} else {
			env.log(slog.LevelWarn, fmt.Sprintf("%s: whisper journal not opened, every window will be sent: %v", chaptersVerifyID, err))
		}
	}
	return env
}
