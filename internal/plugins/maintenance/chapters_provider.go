// file: internal/plugins/maintenance/chapters_provider.go
// guid: 25e2a2e0-6a12-407d-9b18-7b7b94aa80cb

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/falkcorp/audiobook-organizer/internal/chapterverify"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/falkcorp/mediacore/tasks"
)

// chaptersProviderKind fills the chapters of single-file books whose file has no
// usable markers from Audible's own chapter list (plan 2026-12-01, section 8a,
// step C3): the list is fetched by the book's ASIN, placed on the file's timeline
// by its length (chapterverify.AlignListed), checked against the narration by the
// same transcript check chapters-verify runs, and stored only when that passes.
// With detect, a book that no list fills is listened to instead (chapters_listen.go).
const chaptersProviderKind tasks.Kind = "books.maintenance.chapters-provider"

const (
	chaptersProviderDefaultLimit = 20
	chaptersProviderMaxLimit     = 1000
	// chaptersProviderToleranceSec is how far the list's recording and the file
	// may differ in length. A preview reports the difference for every book, so
	// the value can be set from what the library shows. Editions differ by
	// minutes; maxToleranceSec is where the plan says two of them can be confused.
	chaptersProviderToleranceSec    = 5.0
	chaptersProviderMaxToleranceSec = 30.0
	// chaptersProviderFetchers is how many books a preview has in flight: what the
	// provider's own gate lets through at once.
	chaptersProviderFetchers = 3
)

// Outcomes of a row beyond the transcript check's own.
const (
	cpNotFound    = "not_found"
	cpFetchFailed = "fetch_failed"
	cpChanged     = "changed_meanwhile"
	cpRemoved     = "removed"
)

// Reasons a book is left out, beyond chapters-verify's.
const (
	cpSkipHasChapters = "has_chapters"
	cpSkipNoASIN      = "no_asin"
	cpSkipNoDuration  = "no_duration"
	cpSkipRefused     = "refused_before"
	cpSkipNotProvider = "not_from_provider"
)

var cpSource = chaptersource.Provider(metadata.SourceIDAudnexus)

type chaptersProviderParams struct {
	// Limit is how many books are looked up, in book-id order from the eligible
	// ones (0 = 20, at most 1000). After continues where an earlier run ended:
	// only books with a greater id are considered. Neither goes with book_ids.
	Limit int    `json:"limit,omitempty"`
	After string `json:"after,omitempty"`
	// BookIDs is an explicit cohort (at most 1000). A named book is looked up
	// again even when its list was refused before.
	BookIDs []string `json:"book_ids,omitempty"`
	// ToleranceSec overrides the length tolerance (0 = 5 s, at most 30).
	ToleranceSec float64 `json:"tolerance_sec,omitempty"`
	// Detect also takes the books the provider cannot fill: no ASIN, no list, or a
	// list that was refused. The worker looks for silences in the whole file and
	// listens for a spoken heading after each one.
	Detect bool `json:"detect,omitempty"`
	// Remove undoes a fill: it deletes the stored chapters of the named books when
	// they came from this provider or from listening. Requires book_ids.
	Remove bool `json:"remove,omitempty"`
}

func (p chaptersProviderParams) check() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%s: "+format, append([]any{chaptersProviderKind}, args...)...)
	}
	switch {
	case p.Limit < 0 || p.Limit > chaptersProviderMaxLimit:
		return bad("limit must be from 0 to %d (0 = %d)", chaptersProviderMaxLimit, chaptersProviderDefaultLimit)
	case len(p.BookIDs) > chaptersProviderMaxLimit:
		return bad("%d book_ids is over the cap of %d; split the list", len(p.BookIDs), chaptersProviderMaxLimit)
	case len(p.BookIDs) > 0 && (p.Limit > 0 || p.After != ""):
		return bad("book_ids is processed in full; it does not go with limit or after")
	case math.IsNaN(p.ToleranceSec) || p.ToleranceSec < 0 || p.ToleranceSec > chaptersProviderMaxToleranceSec:
		return bad("tolerance_sec must be from 0 to %v (0 = %v)", chaptersProviderMaxToleranceSec, chaptersProviderToleranceSec)
	case p.Remove && len(p.BookIDs) == 0:
		return bad("remove deletes stored chapters and needs book_ids")
	case p.Remove && p.Detect:
		return bad("remove does not go with detect")
	}
	return nil
}

// chaptersProviderRow is the record of one book: the transcript check's row for
// the list, and the numbers the list was placed by.
type chaptersProviderRow struct {
	chaptersVerifyRow
	ASIN        string  `json:"asin,omitempty"`
	Region      string  `json:"region,omitempty"`
	Accurate    bool    `json:"accurate,omitempty"`
	RuntimeSec  float64 `json:"runtime_sec,omitempty"`
	DurationSec float64 `json:"duration_sec,omitempty"`
	// Alignment and DiffSec are how the list fits the file: which jingles the file
	// lacks, and how much longer the list's recording is with that allowed for.
	Alignment string  `json:"alignment,omitempty"`
	DiffSec   float64 `json:"diff_sec"`
	Saved     bool    `json:"saved,omitempty"`
	// List is what came of the list of a book that was then listened to. Silences
	// is how many were found (SilencesDropped of them, the shortest, not listened
	// behind), AtSilence how many of the list's chapters start at one, and Heard
	// how many spoken headings follow one.
	List            string `json:"list,omitempty"`
	Silences        int    `json:"silences,omitempty"`
	SilencesDropped int    `json:"silences_dropped,omitempty"`
	AtSilence       int    `json:"at_silence,omitempty"`
	Heard           int    `json:"heard,omitempty"`
}

type chaptersProviderResult struct {
	DryRun   bool           `json:"dry_run"`
	Scanned  int            `json:"scanned"`
	Eligible int            `json:"eligible"`
	Selected int            `json:"selected"`
	Skipped  map[string]int `json:"skipped"`
	// LastBookID is the last book of the cohort: pass it as after to go on.
	LastBookID string                `json:"last_book_id,omitempty"`
	Saved      int                   `json:"saved"`
	Windows    int                   `json:"windows"`
	AudioSec   int                   `json:"audio_sec"`
	Outcomes   map[string]int        `json:"outcomes"`
	Rows       []chaptersProviderRow `json:"rows"`
}

// chaptersProviderEvidence is the refusal's Boundaries: the numbers behind it,
// and the ASIN, so a book whose ASIN is corrected is looked up again.
type chaptersProviderEvidence struct {
	ASIN string              `json:"asin"`
	Row  chaptersProviderRow `json:"row"`
}

// cpRefusal is what an earlier run settled about a book: its list for ASIN was
// refused, and (Listened) its audio gave no list either.
type cpRefusal struct {
	ASIN     string
	Listened bool
}

// chaptersProviderWrites is the run's writes beside the whisper journal.
type chaptersProviderWrites interface {
	SaveChaptersForBook(bookID string, chapters []database.Chapter) error
	RaiseChapterRefusal(p database.ChapterRefusalPayload) error
	ClearChapterRefusal(bookID string) error
}

type chaptersProviderEnv struct {
	chaptersVerifyEnv
	// Fetch asks the provider for one book's list.
	Fetch func(ctx context.Context, asin string) (*metadata.ChapterList, error)
	// Refused is each book's earlier refusal.
	Refused func() (map[string]cpRefusal, error)
	// PreflightListen reports why no worker can look for silences (nil = it can).
	PreflightListen func(ctx context.Context) error
	Writes          chaptersProviderWrites
	// Cohort is what a run cut off by a restart had chosen; nil for a new run.
	Cohort []string
}

type cpCandidate struct {
	book chapterverify.Book
	asin string // "" for a book that can only be listened to
	// listRefused: the list for this ASIN was refused before.
	listRefused bool
}

func runChaptersProviderCore(ctx context.Context, params chaptersProviderParams, env chaptersProviderEnv) (chaptersProviderResult, error) {
	res := chaptersProviderResult{DryRun: !env.Live, Skipped: map[string]int{}, Outcomes: map[string]int{}, Rows: []chaptersProviderRow{}}
	if err := params.check(); err != nil {
		return res, err
	}
	if params.ToleranceSec == 0 {
		params.ToleranceSec = chaptersProviderToleranceSec
	}
	if env.Live && env.Writes == nil {
		return res, fmt.Errorf("%s: no writer", chaptersProviderKind)
	}
	if params.Remove {
		err := removeProviderChapters(ctx, dedupeSorted(params.BookIDs), env, &res)
		return res, err
	}

	workers := t6g4EachOpts{Concurrency: chaptersProviderFetchers, Reason: "the requests the provider takes at once"}
	if env.Live {
		if err := env.Preflight(ctx); err != nil {
			return res, err
		}
		if params.Detect {
			if err := env.PreflightListen(ctx); err != nil {
				return res, err
			}
		}
		slots := env.Slots()
		if slots < 1 {
			return res, fmt.Errorf("%s: no whisper endpoint is configured", chaptersProviderKind)
		}
		workers = t6g4EachOpts{Concurrency: slots, Reason: "the whisper pool's size (its slots)"}
	} else {
		env.log(slog.LevelInfo, "DRY RUN: chapter lists are fetched and fitted; no worker is called and nothing is written")
	}

	cohort, err := env.selectCohort(ctx, params, &res)
	if err != nil {
		return res, err
	}
	env.log(slog.LevelInfo, fmt.Sprintf("scanned %d books: %d eligible, looking up %d; skipped %s",
		res.Scanned, res.Eligible, res.Selected, formatCounts(res.Skipped)))

	verifier := chapterverify.Verifier{Transcribe: env.Transcribe, Journal: env.Journal, Cfg: chapterverify.DefaultConfig()}
	rows := make([]chaptersProviderRow, len(cohort))
	var errLogs atomic.Int64
	// CONCURRENCY (CLAUDE.md): one book per worker, each writing only rows[i] and
	// its own book; the provider's gate paces the fetches of all of them.
	runErr := env.Each(ctx, len(cohort), workers, func(ctx context.Context, i int) error {
		row, err := env.fill(ctx, cohort[i], params, verifier, &errLogs)
		if err != nil {
			return err
		}
		rows[i] = row
		return nil
	})
	unanswered := 0
	for _, r := range rows {
		if r.BookID == "" {
			continue // not reached: the run was stopped
		}
		if r.Outcome == cpFetchFailed || r.Cause == string(chapterverify.CauseWorkerUnavailable) {
			unanswered++
		}
		res.add(r)
	}
	summary := fmt.Sprintf("%d of %d books looked up, %d got chapters: %s; %d windows, %d s of audio",
		len(res.Rows), res.Selected, res.Saved, formatCounts(res.Outcomes), res.Windows, res.AudioSec)
	env.log(slog.LevelInfo, summary)
	if env.Progress != nil {
		env.Progress(len(res.Rows), res.Selected, summary)
	}
	if runErr != nil {
		return res, runErr
	}
	if res.Selected > 0 && unanswered == res.Selected {
		return res, fmt.Errorf("%s: no book could be checked: the provider or the whisper pool did not answer; try again later", chaptersProviderKind)
	}
	return res, nil
}

func (r *chaptersProviderResult) add(row chaptersProviderRow) {
	r.Rows = append(r.Rows, row)
	r.Outcomes[row.Outcome]++
	r.Windows += row.Windows
	r.AudioSec += row.AudioSec
	if row.Saved {
		r.Saved++
	}
}

// selectCohort is the books to look up, in id order.
func (env chaptersProviderEnv) selectCohort(ctx context.Context, params chaptersProviderParams, res *chaptersProviderResult) ([]cpCandidate, error) {
	explicit := len(params.BookIDs) > 0
	ids := params.BookIDs
	refused := map[string]cpRefusal{}
	var err error
	if !explicit {
		if ids, err = env.Reads.ListBookIDs(); err != nil {
			return nil, fmt.Errorf("ListBookIDs: %w", err)
		}
		if refused, err = env.Refused(); err != nil {
			return nil, fmt.Errorf("read earlier refusals: %w", err)
		}
	}
	if env.Cohort != nil {
		ids = env.Cohort
	}
	ids = dedupeSorted(ids)
	if params.After != "" {
		ids = ids[sort.Search(len(ids), func(i int) bool { return ids[i] > params.After }):]
	}
	res.Scanned = len(ids)
	all, err := env.Reads.GetAllSeries()
	if err != nil {
		// The series name feeds the owner-manual guard (selectChaptersVerifyCohort).
		return nil, fmt.Errorf("GetAllSeries: %w", err)
	}
	names, resolver := repairs.SeriesNamesFrom(all), repairs.NewPathResolver()

	var mu sync.Mutex // guards out and res.Skipped
	var out []cpCandidate
	err = env.Each(ctx, len(ids), t6g4EachOpts{
		Concurrency: t6g4CPU, Collect: true,
		PureLabel: func(i, total int) string { return fmt.Sprintf("Selecting books %d/%d", i+1, total) },
	}, func(_ context.Context, i int) error {
		c, reason, err := env.eligible(ids[i], params.Detect, refused, names, resolver)
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		if reason != "" {
			res.Skipped[reason]++
			return nil
		}
		out = append(out, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.Eligible = len(out)
	sort.Slice(out, func(i, j int) bool { return out[i].book.ID < out[j].book.ID })
	limit := params.Limit
	if limit == 0 {
		limit = chaptersProviderDefaultLimit
	}
	if !explicit && len(out) > limit {
		out = out[:limit]
	}
	if res.Selected = len(out); res.Selected > 0 {
		res.LastBookID = out[len(out)-1].book.ID
	}
	if env.Live && env.Cohort == nil && env.SaveCheckpoint != nil {
		state := chaptersProviderState{BookIDs: make([]string, len(out))}
		for i, c := range out {
			state.BookIDs[i] = c.book.ID
		}
		if err := env.SaveCheckpoint(state); err != nil {
			return nil, fmt.Errorf("checkpoint the cohort: %w", err)
		}
	}
	return out, nil
}

// eligible is the book to look up, or why it is left out. It is asked again under
// the book's lock before anything is stored.
func (env chaptersProviderEnv) eligible(id string, detect bool, refused map[string]cpRefusal, series repairs.SeriesNamer, res *repairs.PathResolver) (cpCandidate, string, error) {
	none := cpCandidate{}
	b, err := env.Reads.GetBookByID(id)
	switch {
	case err != nil:
		return none, "", fmt.Errorf("read book %s: %w", id, err)
	case b == nil:
		return none, cvSkipNoFile, nil
	case b.IsRetired():
		return none, cvSkipRetired, nil
	}
	asin := ""
	if b.ASIN != nil {
		if canonical, ok := metadata.CanonicalASIN(*b.ASIN); ok {
			asin = canonical
		}
	}
	if asin == "" && !detect {
		return none, cpSkipNoASIN, nil
	}
	before, listRefused := refused[id]
	listRefused = listRefused && before.ASIN == asin
	if listRefused && (!detect || before.Listened) {
		return none, cpSkipRefused, nil
	}
	stored, err := env.Chapters(id)
	if err != nil {
		return none, "", fmt.Errorf("read chapters of %s: %w", id, err)
	}
	if realChapterSet(stored) {
		return none, cpSkipHasChapters, nil
	}
	book, reason, err := env.singleFile(b, series, res)
	if err != nil || reason != "" {
		return none, reason, err
	}
	if book.DurationSec <= 0 {
		return none, cpSkipNoDuration, nil
	}
	return cpCandidate{book: book, asin: asin, listRefused: listRefused}, "", nil
}

// realChapterSet reports whether a stored set is one the ladder keeps: a set
// from the file, a provider or the detector that is a real chapter list. A set
// stored before sources were recorded is judged by its shape alone, since it can
// only have come from the file. The rows a rip tool drops every ten minutes, and
// the one-per-file fallback, are not real.
func realChapterSet(stored []database.Chapter) bool {
	switch src := database.ChapterSetSource(stored); {
	case len(stored) < minPersistableChapters || src == chaptersource.Synthesized:
		return false
	case src == chaptersource.Detected || chaptersource.IsProvider(src):
		return true
	}
	spans := make([]chaptersource.Span, len(stored))
	for i, c := range stored {
		spans[i] = chaptersource.Span{StartSec: c.StartSec, EndSec: c.EndSec, Title: c.Title}
	}
	return chaptersource.ClassifyEmbedded(spans).Real
}

// fill finds and (live) stores one book's chapters: from the provider's list, and
// with detect from the audio when the list settles nothing. The error ends the
// run: a stopped run, a provider that is switched off, a failed write.
func (env chaptersProviderEnv) fill(ctx context.Context, c cpCandidate, params chaptersProviderParams, v chapterverify.Verifier, errLogs *atomic.Int64) (chaptersProviderRow, error) {
	row := chaptersProviderRow{ASIN: c.asin, DurationSec: c.book.DurationSec}
	row.BookID = c.book.ID
	var fitted []chapterverify.Chapter
	switch {
	case c.asin == "":
		row.Outcome = cpSkipNoASIN
	case c.listRefused:
		row.Outcome = cpSkipRefused
	default:
		var err error
		if row, fitted, err = env.fromList(ctx, c, row, params.ToleranceSec, v, errLogs); err != nil || !params.Detect {
			return row, err
		}
	}
	switch row.Outcome {
	case cpSkipNoASIN, cpSkipRefused, cpNotFound, chapterverify.RefuseRuntime, chapterverify.RefuseList, string(chapterverify.OutcomeFail):
		return env.listen(ctx, c, row, nil, v, errLogs)
	case string(chapterverify.OutcomeUnannounced):
		return env.listen(ctx, c, row, fitted, v, errLogs)
	}
	// Filled, or a provider or a worker that did not answer: a later run asks again.
	return row, nil
}

// fromList looks up, fits, checks and (live) stores the provider's list. The
// chapters returned are the list as it was placed on the file.
func (env chaptersProviderEnv) fromList(ctx context.Context, c cpCandidate, row chaptersProviderRow, tolerance float64, v chapterverify.Verifier, errLogs *atomic.Int64) (chaptersProviderRow, []chapterverify.Chapter, error) {
	list, err := env.Fetch(ctx, c.asin)
	switch {
	case ctx.Err() != nil:
		return row, nil, ctx.Err()
	case errors.Is(err, metadata.ErrNoProvider):
		return row, nil, fmt.Errorf("%s: %w", chaptersProviderKind, err)
	case metadata.IsNotFound(err), metadata.IsBadASIN(err):
		row.Outcome = cpNotFound
		return row, nil, nil
	case err != nil:
		if errLogs.Add(1) <= chaptersVerifyMaxErrLogs {
			env.log(slog.LevelWarn, fmt.Sprintf("book %s: chapter list of %s: %v", c.book.ID, c.asin, err))
		}
		row.Outcome = cpFetchFailed
		return row, nil, nil
	}
	row.Region, row.Accurate, row.RuntimeSec = list.Region, list.Accurate, list.RuntimeSec
	listed := chapterverify.Listed{RuntimeSec: list.RuntimeSec, IntroSec: list.IntroSec, OutroSec: list.OutroSec, Chapters: make([]chapterverify.Chapter, len(list.Chapters))}
	for i, ch := range list.Chapters {
		listed.Chapters[i] = chapterverify.Chapter{StartSec: ch.StartSec, Title: ch.Title}
	}
	fit, err := chapterverify.AlignListed(listed, c.book.DurationSec, tolerance)
	row.Alignment, row.DiffSec, row.Chapters = string(fit.Alignment), math.Round(fit.DiffSec*1000)/1000, len(list.Chapters)
	var refused *chapterverify.AlignError
	if errors.As(err, &refused) {
		row.Outcome, row.Detail = refused.Reason, refused.Detail
		return row, nil, env.refuse(row, cpSource)
	}
	if err != nil {
		return row, nil, fmt.Errorf("fit the chapters of %s: %w", c.book.ID, err)
	}

	proposed := c
	proposed.book.Chapters = fit.Chapters
	checked, err := cvCandidate{book: proposed.book}.check(ctx, env.chaptersVerifyEnv, v, !env.Live, errLogs)
	if err != nil {
		return row, nil, err
	}
	row.chaptersVerifyRow = checked
	if !env.Live {
		return row, nil, nil
	}
	switch chapterverify.Outcome(row.Outcome) {
	case chapterverify.OutcomePass:
		err := env.store(ctx, proposed, cpSource, &row)
		return row, nil, err
	case chapterverify.OutcomeShift:
		shifted, err := shiftChapters(fit.Chapters, *row.ShiftSec, c.book.DurationSec)
		if err != nil {
			row.Outcome, row.Detail = string(chapterverify.OutcomeFail), err.Error()
			return row, nil, env.refuse(row, cpSource)
		}
		proposed.book.Chapters = shifted
		err = env.store(ctx, proposed, cpSource, &row)
		return row, nil, err
	case chapterverify.OutcomeFail:
		return row, nil, env.refuse(row, cpSource)
	}
	// Unannounced and incomplete say nothing against the list: it is not stored
	// and not refused, and a later run asks again.
	return row, fit.Chapters, nil
}

// shiftChapters moves the set by the amount the narration is off by. The first
// chapter keeps starting the book: what lies before its announcement is its own
// (credits, music), and moving it would leave that stretch in no chapter.
func shiftChapters(chapters []chapterverify.Chapter, shiftSec, durationSec float64) ([]chapterverify.Chapter, error) {
	rest, err := chapterverify.ApplyShift(chapters[1:], shiftSec, durationSec)
	if err != nil {
		return nil, err
	}
	if len(rest) > 0 && rest[0].StartSec <= chapters[0].StartSec {
		return nil, fmt.Errorf("a shift of %.1f s puts chapter 1 before chapter 0", shiftSec)
	}
	return append([]chapterverify.Chapter{chapters[0]}, rest...), nil
}

// store writes the checked set, unless the book changed while it was checked:
// nothing is locked during the fetch and the transcription, which can take
// minutes, so the book is read again under its lock.
func (env chaptersProviderEnv) store(ctx context.Context, c cpCandidate, source string, row *chaptersProviderRow) error {
	id := c.book.ID
	release, err := booklock.Hold(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	all, err := env.Reads.GetAllSeries()
	if err != nil {
		return fmt.Errorf("GetAllSeries: %w", err)
	}
	now, reason, err := env.eligible(id, true, nil, repairs.SeriesNamesFrom(all), repairs.NewPathResolver())
	if err != nil {
		return err
	}
	if reason != "" || now.asin != c.asin || now.book.Path != c.book.Path || now.book.DurationSec != c.book.DurationSec {
		row.Outcome, row.Detail = cpChanged, strings.TrimSpace("the book changed while its chapters were checked "+reason)
		return nil
	}
	chs := make([]database.Chapter, len(c.book.Chapters))
	for i, ch := range c.book.Chapters {
		end := c.book.DurationSec
		if i+1 < len(chs) {
			end = c.book.Chapters[i+1].StartSec
		}
		chs[i] = database.Chapter{ID: i, StartSec: ch.StartSec, EndSec: end, Title: ch.Title, Source: source}
	}
	// The set covers the whole file: a jingle before the first chapter is in it.
	chs[0].StartSec = 0
	if err := env.Writes.SaveChaptersForBook(id, chs); err != nil {
		return fmt.Errorf("save chapters of %s: %w", id, err)
	}
	row.Saved = true
	env.log(slog.LevelInfo, fmt.Sprintf("saved %d chapters: %s", len(chs), id))
	if err := env.Writes.ClearChapterRefusal(id); err != nil {
		return fmt.Errorf("clear the refusal of %s: %w", id, err)
	}
	return nil
}

// refuse records a refused list on the book's review item (live runs only). The
// book keeps the chapters it had.
func (env chaptersProviderEnv) refuse(row chaptersProviderRow, source string) error {
	if !env.Live {
		return nil
	}
	raw, err := json.Marshal(chaptersProviderEvidence{ASIN: row.ASIN, Row: row})
	if err != nil {
		return err
	}
	reason := row.Outcome
	if reason == string(chapterverify.OutcomeFail) {
		reason = "boundary_match_below_threshold"
	}
	if err := env.Writes.RaiseChapterRefusal(database.ChapterRefusalPayload{
		BookID: row.BookID, AttemptedSource: source, Reason: reason, Boundaries: raw, RefusedAt: time.Now().UTC(),
	}); err != nil {
		return fmt.Errorf("record the refusal of %s: %w", row.BookID, err)
	}
	return nil
}

// removeProviderChapters is the undo: the named books' chapters go when they came
// from this provider or from listening, and nothing else is touched.
func removeProviderChapters(ctx context.Context, ids []string, env chaptersProviderEnv, res *chaptersProviderResult) error {
	res.Scanned = len(ids)
	for _, id := range ids {
		if err := func() error {
			release, err := booklock.Hold(ctx, id)
			if err != nil {
				return err
			}
			defer release()
			stored, err := env.Chapters(id)
			if err != nil {
				return fmt.Errorf("read chapters of %s: %w", id, err)
			}
			if src := database.ChapterSetSource(stored); src != cpSource && src != chaptersource.Detected {
				res.Skipped[cpSkipNotProvider]++
				return nil
			}
			row := chaptersProviderRow{}
			row.BookID, row.Chapters, row.Outcome = id, len(stored), cpRemoved
			if env.Live {
				if err := env.Writes.SaveChaptersForBook(id, nil); err != nil {
					return fmt.Errorf("remove chapters of %s: %w", id, err)
				}
			}
			res.Eligible++
			res.Selected++
			res.add(row)
			return nil
		}(); err != nil {
			return err
		}
	}
	env.log(slog.LevelInfo, fmt.Sprintf("remove: %s; skipped %s", formatCounts(res.Outcomes), formatCounts(res.Skipped)))
	return nil
}

const chaptersProviderHelp = "Fills the chapters of single-file books that show as one long chapter, from Audible's own chapter list " +
	"(fetched from Audnexus by the book's ASIN). A list is used only when its recording is as long as the file (within " +
	"tolerance_sec, default 5, with or without Audible's opening and closing jingle) and the narrator announces the chapters where " +
	"the list says: about 20 seconds around each chapter start go to the whisper worker, which reads the file itself. " +
	"A list of another length, or one the narration contradicts, is refused and shown in the chapter review queue; when the narrator " +
	"does not announce chapters, nothing is stored and nothing is refused. {\"detect\": true} goes on with the books no list fills " +
	"(no ASIN, no list, a refused one): the worker finds the silences in the whole file and listens after each for a spoken heading, " +
	"and the chapters are stored when the narrator's own numbering runs through with at most a tenth missing. A list whose narrator " +
	"announces nothing is then stored when at least 80% of its chapters start at a pause. It decodes every such book once, so it is slow. Books that already have a real chapter list, multi-file " +
	"books and the franchises held for manual handling are left alone. Preview fetches the lists and reports how each one fits, with " +
	"no worker and no write. limit (default 20, at most 1000) looks up that many books in id order; after goes on from an earlier " +
	"run's last_book_id; book_ids names the books instead. {\"remove\": true} with book_ids undoes a fill."

// chaptersProviderNativeParams refuses the mode keys, as chapters-verify does.
type chaptersProviderNativeParams struct {
	chaptersProviderParams
	t6g4ModeKeys
}

// chaptersProviderState is the run's checkpoint: the cohort. A restarted run
// works through the same books, not the next ones; those already filled are then
// left out as having chapters, and transcribed windows come from the journal.
type chaptersProviderState struct {
	BookIDs []string `json:"book_ids"`
}

func chaptersProviderNative(src OpsStore, g4 t6g4Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	var at *tasks.Schedule
	if sched != nil {
		at = sched(chaptersProviderKind)
	}
	return tasks.Task(chaptersProviderKind, tasks.TaskSpec[chaptersProviderNativeParams, chaptersProviderResult]{
		Title:           "Fill missing chapters",
		Help:            chaptersProviderHelp,
		Effects:         tasks.Writes(t6g4Res(bookres.Books, bookres.ReviewItems, bookres.AIJournal)...).PerItem(t6g3Res(bookres.Books)),
		Perms:           taskkit.Scheduled(tasks.Permissions{Start: t6g4StartRequirement(), Manage: taskmanage.Requirement()}, at),
		Resume:          tasks.ResumeContinue,
		Priority:        tasks.PriorityLow,
		ConcurrencyKey:  tasks.Key(chaptersProviderKind),
		Timeout:         12 * time.Hour,
		ProgressTimeout: 30 * time.Minute,
		Schedule:        at,
		Ready:           []tasks.ReadySignal{t6g4SignalMemDB},
		Run: func(rc *tasks.RC, in chaptersProviderNativeParams) (chaptersProviderResult, error) {
			if err := t6g4RefuseModeKeys(rc.Kind(), in.t6g4ModeKeys); err != nil {
				return chaptersProviderResult{}, err
			}
			base, err := t6g4NativeBase(rc, g4, true)
			if err != nil {
				return chaptersProviderResult{}, err
			}
			env := chaptersProviderEnv{
				chaptersVerifyEnv: chaptersVerifyNativeEnv(base, g4.GuardTags),
				Fetch:             fetchAudnexusChapters,
				Refused:           func() (map[string]cpRefusal, error) { return earlierChapterRefusals(src) },
				PreflightListen: func(ctx context.Context) error {
					if ok, reason := transcribe.PathSilencesAvailable(ctx); !ok {
						return fmt.Errorf("%s: no whisper worker can look for silences: %s", chaptersProviderKind, reason)
					}
					return nil
				},
				Writes: gatedChaptersProviderWrites{gate: newBooksGate(rc.Writer(), writer.SharedRows()), src: src},
			}
			var saved chaptersProviderState
			if ok, err := rc.Restore(&saved); err != nil {
				return chaptersProviderResult{}, fmt.Errorf("%s: restore checkpoint: %w", rc.Kind(), err)
			} else if ok {
				env.Cohort = saved.BookIDs
			}
			return runChaptersProviderCore(rc.Context(), in.chaptersProviderParams, env)
		},
	})
}

func fetchAudnexusChapters(ctx context.Context, asin string) (list *metadata.ChapterList, err error) {
	err = metadata.WithAudnexus(ctx, func(c *metadata.AudnexusClient) error {
		var e error
		list, e = c.ChaptersByASIN(ctx, asin)
		return e
	})
	return list, err
}

// earlierChapterRefusals reads this job's refusals, decided ones too: a reviewer
// who closed one has seen it.
func earlierChapterRefusals(src interface {
	ListReviewItems(database.ReviewFilter) ([]database.ReviewItem, int, error)
}) (map[string]cpRefusal, error) {
	const page = 1000
	out := map[string]cpRefusal{}
	for offset := 0; ; offset += page {
		items, total, err := src.ListReviewItems(database.ReviewFilter{Kind: database.ReviewKindChaptersRefused, Limit: page, Offset: offset})
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			var p database.ChapterRefusalPayload
			var ev chaptersProviderEvidence
			if json.Unmarshal([]byte(it.Payload), &p) != nil || (p.AttemptedSource != cpSource && p.AttemptedSource != chaptersource.Detected) || json.Unmarshal(p.Boundaries, &ev) != nil {
				continue // not a refusal of ours: it does not keep the book from being looked up
			}
			out[p.BookID] = cpRefusal{ASIN: ev.ASIN, Listened: p.AttemptedSource == chaptersource.Detected}
		}
		if offset+len(items) >= total || len(items) == 0 {
			return out, nil
		}
	}
}

type gatedChaptersProviderWrites struct {
	gate booksGate
	src  OpsStore
}

func (w gatedChaptersProviderWrites) SaveChaptersForBook(bookID string, chapters []database.Chapter) error {
	return w.gate.do(runless(), "SaveChaptersForBook", bookRef(bookID), func(context.Context) error {
		c, err := srcCap[chapterPersister](w.src, "chapter table")
		if err != nil {
			return err
		}
		return c.SaveChaptersForBook(bookID, chapters)
	})
}

// RaiseChapterRefusal and ClearChapterRefusal reach the store through its
// UpsertReviewItem and DeleteReviewItemIfPending, and are gated as those.
func (w gatedChaptersProviderWrites) RaiseChapterRefusal(p database.ChapterRefusalPayload) error {
	return w.gate.do(runless(), "UpsertReviewItem", kindRef(bookres.ReviewItems), func(context.Context) error {
		c, err := srcCap[database.ChapterRefusalStore](w.src, "chapter refusals")
		if err != nil {
			return err
		}
		_, err = c.RaiseChapterRefusal(p)
		return err
	})
}

func (w gatedChaptersProviderWrites) ClearChapterRefusal(bookID string) error {
	return w.gate.do(runless(), "DeleteReviewItemIfPending", kindRef(bookres.ReviewItems), func(context.Context) error {
		c, err := srcCap[database.ChapterRefusalStore](w.src, "chapter refusals")
		if err != nil {
			return err
		}
		_, err = c.ClearChapterRefusal(bookID)
		return err
	})
}
