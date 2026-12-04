// file: internal/plugins/maintenance/chapters_verify.go
// version: 1.0.0
// guid: 5e8a3c71-0b42-4d96-9f17-c2a6d8e40b53
// last-edited: 2026-12-04

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/ai/resultjournal"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chapterverify"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// maintenance.chapters-verify is step C2 of the chapters plan
// (docs/plans/2026-12-01-single-m4b-chapters-and-disk-reclaim.md, section 8a):
// it checks a book's proposed chapter boundaries against what the narrator says
// there. Each boundary gets a short window of audio, starting a few seconds
// before it, transcribed by the whisper pool; a chapter set passes when enough
// of its boundaries are announced (chapterverify.Judge). The verdict, with the
// numbers behind it, is recorded in the op's result.
//
// It WRITES NO CHAPTER. Deciding what to store is step C3, which acts on a
// verdict; this op only produces one. The one thing it writes is the whisper
// result journal, so that a repeat run over the same files asks the pool for
// nothing it has already been told: a window the worker reported as silent is
// journalled too (internal/transcribe completePath), so a silent stretch is not
// asked again either.
//
// What it transcribes is a window of a file the WORKER reads itself, by path
// (transcribe.TranscribeByPathBatch): the server decodes no audio, and with no
// worker that can take timed path jobs the run stops before it starts rather
// than falling back to a local decode.
//
// The proposed set is, for now, the one already stored for the book
// (chapters:<id>, the embedded markers chapters-backfill reads from the
// container). A set from the other rungs of the source ladder (a provider's, a
// detected one) enters through the same chapterverify.Book.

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
	opmode.DryRunParams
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

// chapterReader is the read half of chapterPersister. Resolve it with
// database.AsCapability, never a bare assertion (see chapterPersister).
type chapterReader interface {
	GetChaptersForBook(bookID string) ([]database.Chapter, error)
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
	// Reporter receives progress, logs and the result.
	Reporter sdk.Reporter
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

// chaptersVerifyStartCheck refuses at start (an HTTP 400) the cohorts
// checkChaptersVerifyCohort refuses in the run.
func chaptersVerifyStartCheck(params map[string]json.RawMessage, _ bool) error {
	var limit int
	var ids []string
	if raw, ok := params["limit"]; ok {
		if err := json.Unmarshal(raw, &limit); err != nil {
			return fmt.Errorf("limit must be a whole number")
		}
	}
	if raw, ok := params["book_ids"]; ok {
		if err := json.Unmarshal(raw, &ids); err != nil {
			return fmt.Errorf("book_ids must be a list of book ids")
		}
	}
	return checkChaptersVerifyCohort(limit, ids)
}

func (p *Plugin) chaptersVerifyDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          chaptersVerifyID,
		Preview:     sdk.PreviewSpec{Params: chaptersVerifyParams{}, StartCheck: chaptersVerifyStartCheck},
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Check chapter boundaries against the narration",
		Description: "Checks a single-file book's stored chapter set against what the narrator says at each boundary: " +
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
			"Galactica). dry_run defaults to true: a run that states no mode plans the windows and reports their " +
			"cost, and calls no worker. A live run refuses to start while no worker can take timed path jobs.",
		// Drop, not Restart: a verdict lives only in this run's result, so a
		// restart redoes the cohort. That is cheap: every window already
		// transcribed is in the whisper journal, so the repeat asks the pool
		// for only what is left.
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  chaptersVerifyID,
		// NO Writes declaration, on purpose, as on fileIntroTranscribeDef: the op
		// writes no book, file or chapter row, only whisper journal entries, so
		// the dispatcher's write-set gate has nothing to hold it behind.
		Cancellable:     true,
		Isolate:         false,
		Timeout:         6 * time.Hour,
		ProgressTimeout: 30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite, sdk.CapFilesRead},
		Run:             p.runChaptersVerify,
	}
}

func (p *Plugin) runChaptersVerify(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params chaptersVerifyParams
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("%s: decode params: %w", chaptersVerifyID, err)
		}
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	env := chaptersVerifyEnv{
		Reads:      store,
		Tags:       repairsGuardTags(p.deps),
		Transcribe: transcribe.TranscribeByPathBatch,
		Resolves:   chaptersBackfillResolves,
		Preflight:  chaptersVerifyPreflight,
		Slots:      fileIntroSlots,
		Reporter:   reporter,
	}
	if r, ok := database.AsCapability[chapterReader](store); ok {
		env.Chapters = r.GetChaptersForBook
	}
	// The journal is opened only by a run that will use it: a preview calls no
	// worker and must not touch the journal keyspace.
	if dryRun, err := opmode.ResolveDryRun(chaptersVerifyID, params.DryRun, params.DryRunCamel); err == nil && !dryRun {
		if kv, ok := database.AsCapability[resultjournal.KVStore](store); ok {
			if j, jerr := resultjournal.New(kv, whisperJournalKind); jerr == nil {
				env.Journal = j
			} else {
				_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("%s: whisper journal not opened, every window will be sent: %v", chaptersVerifyID, jerr))
			}
		} else {
			_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("%s: the store keeps no result journal, every window will be sent", chaptersVerifyID))
		}
	}
	res, err := runChaptersVerifyCore(ctx, params, env)
	if serr := opsregistry.ReporterSetResult(reporter, res); serr != nil {
		_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("could not persist result data: %v", serr))
	}
	return err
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
	if env.Reporter != nil {
		_ = env.Reporter.Log(level, msg)
	}
}

func runChaptersVerifyCore(ctx context.Context, params chaptersVerifyParams, env chaptersVerifyEnv) (chaptersVerifyResult, error) {
	res := chaptersVerifyResult{Skipped: map[string]int{}, Outcomes: map[string]int{}, Rows: []chaptersVerifyRow{}}
	dryRun, err := opmode.ResolveDryRun(chaptersVerifyID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return res, err
	}
	res.DryRun = dryRun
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
	workers := slots
	if dryRun {
		// A preview plans in memory: one worker per core, no whisper pool involved.
		workers = runtime.NumCPU()
	}
	// CONCURRENCY (CLAUDE.md): one book per worker, and the pool is sized to the
	// whisper pool (fileIntroSlots), since each worker spends its time waiting on
	// the endpoints and the transport enforces the per-endpoint limits itself.
	// Every worker writes only rows[i] for its own i and the shared tallies are
	// atomics, so the pool needs no lock. Label runs inside the workers too, so it
	// reads only atomics.
	idx := make([]int, len(cohort))
	for i := range idx {
		idx[i] = i
	}
	runErr := opsregistry.RunItems(ctx, env.Reporter, idx, func(ctx context.Context, i int) error {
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
	}, opsregistry.RunItemsOptions{
		Concurrency: max(workers, 1),
		Label: func(i, total int) string {
			return fmt.Sprintf("Books %d/%d (checked=%d windows=%d)", i+1, total, done.Load(), windows.Load())
		},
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
	if env.Reporter != nil {
		_ = env.Reporter.UpdateProgress(len(res.Rows), res.Selected, summary)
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
	if env.Reporter != nil {
		bookIntroHeartbeat(env.Reporter)(msg)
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
	err = opsregistry.RunItems(ctx, env.Reporter, ids, func(ctx context.Context, id string) error {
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
	}, opsregistry.RunItemsOptions{
		Concurrency: runtime.NumCPU(),
		// An id whose book cannot be read is a store fault, not a skip; collect so
		// the other books are still classified, and the run reports every fault.
		ErrMode: opsregistry.ErrModeCollect,
		Label:   func(i, total int) string { return fmt.Sprintf("Selecting books %d/%d", i+1, total) },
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
	// but its verdict is what C3 acts on, so a held book is not even a candidate.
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
	out := chapterverify.Book{ID: id, Path: strings.TrimSpace(f.FilePath), DurationSec: float64(dur), Chapters: make([]chapterverify.Chapter, len(stored))}
	for i, ch := range stored {
		out.Chapters[i] = chapterverify.Chapter{StartSec: ch.StartSec, Title: ch.Title}
	}
	return out, "", nil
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
