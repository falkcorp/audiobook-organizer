// file: internal/server/new_book_fill_op.go
// guid: 9b3997d5-5dd5-4d88-a935-443309025e64

package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"

	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/util"
	"github.com/falkcorp/mediacore/tasks"
)

// newBookFillKind fills the blank details of recently added books from the match
// the scheduled search already saved for them (books.metadata.candidate-fetch
// saves, it never applies). It is stricter than the bulk apply: nobody looks at
// these matches, so title, author and length must each agree.
const newBookFillKind tasks.Kind = "books.metadata.new-book-fill"

// newBookFillSource is the source its change-history rows record. A book that
// has one is never filled again, so a person's undo stands.
const newBookFillSource = "new-book fill"

const (
	// newBookFillAge is how long after a book was added it counts as new.
	newBookFillAge = 14 * 24 * time.Hour
	// newBookFillLimit is the most books one run fills. The rest wait for the
	// next run.
	newBookFillLimit = 200
	// newBookFillMaxLimit is the most a person can ask one run to fill.
	newBookFillMaxLimit = 1000
	// newBookFillListCap bounds the books a result lists as left alone.
	newBookFillListCap = 2000
	// newBookFillLengthSec is the largest difference between the book's length
	// and the match's. The gate's own check is a share of the length, which on
	// a long book lets another recording through.
	newBookFillLengthSec = 5 * 60
	newBookFillWorkers   = 4
)

// newBookFillFields is what a fill may write, each only where the book has
// nothing. The names (title, author) come from the files or a person. The ASIN
// is the match's, so the Audible fill (books.metafetch.audible-fill) gives the
// book the rest; newBookNotFilled says why each other field is left out.
var newBookFillFields = []string{
	metafetch.ApplyFieldNarrator, metafetch.ApplyFieldPublisher, metafetch.ApplyFieldYear,
	metafetch.ApplyFieldDescription, metafetch.ApplyFieldLanguage, metafetch.ApplyFieldGenre,
	metafetch.ApplyFieldSubtitle, metafetch.ApplyFieldAbridged, metafetch.ApplyFieldExplicit,
	metafetch.ApplyFieldASIN,
}

// newBookNotFilled is every other field a match can carry, with why the fill
// does not write it. TestNewBookFill_EveryFieldIsDecided fails for a field in
// neither list.
var newBookNotFilled = map[string]string{
	metafetch.ApplyFieldTitle:           "what the match is checked against",
	metafetch.ApplyFieldAuthor:          "what the match is checked against",
	metafetch.ApplyFieldSeries:          "joining a series picks or creates one, which a person decides",
	metafetch.ApplyFieldSeriesPosition:  "means nothing without the series",
	metafetch.ApplyFieldSeriesSecondary: "joining a series picks or creates one, which a person decides",
	metafetch.ApplyFieldISBN:            "a match's ISBN is often the print edition's; the Audible fill writes the audiobook's",
	metafetch.ApplyFieldCoverURL:        "the Audible fill downloads the cover",
	metafetch.ApplyFieldPageCount:       "the print edition's",
	metafetch.ApplyFieldDuration:        "the Audible fill writes Audible's length",
}

// Why a new book is left for a person to review. Besides these a decision
// carries the bulk apply's own reasons (applySkip*, applygate.Reason*).
const (
	newBookFillNearMiss       = "near_miss"
	newBookFillNotConfirmed   = "not_confirmed"
	newBookFillLength         = "length_differs"
	newBookFillAbridged       = "abridged"
	newBookFillNarrator       = "narrator_differs"
	newBookFillOtherEdition   = "another_edition_fits"
	newBookFillRecordInUse    = "record_used_by_another_book"
	newBookFillFilledBefore   = "filled_before"
	newBookFillHistoryUnknown = "history_unreadable"
	newBookFillNothingLeft    = "nothing_to_fill"
	newBookFillChanged        = "changed_since_check"
)

var errNewBookChanged = errors.New("the book changed since it was checked")

// newBookFillLibrary is what the fill reads besides the certainty gate's inputs.
type newBookFillLibrary interface {
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetBookChangeHistory(bookID string, limit int) ([]database.MetadataChangeRecord, error)
}

// newBookFillParams is what a run is started with. The schedule sends none.
type newBookFillParams struct {
	// AllAges takes books of any age, not only new ones: the same checks, for a
	// library whose older books have a saved match nobody applied.
	AllAges bool `json:"all_ages,omitempty"`
	// Limit is the most books to fill, at most newBookFillMaxLimit; 0 means
	// newBookFillLimit.
	Limit int `json:"limit,omitempty"`
}

func (p newBookFillParams) limit() int {
	if p.Limit <= 0 {
		return newBookFillLimit
	}
	return min(p.Limit, newBookFillMaxLimit)
}

// newBookFills is one run's view of the library.
type newBookFills struct {
	svc    cachedApplyService
	books  bookReader
	lib    newBookFillLibrary
	claims func(context.Context) (*applygate.ClaimIndex, error)
	lock   itemBookLocker
}

// newBookFillDecision is what the run decided for one book.
type newBookFillDecision struct {
	BookID    string `json:"book_id"`
	Title     string `json:"title"`
	Candidate string `json:"candidate,omitempty"`
	Source    string `json:"source,omitempty"`
	// Reason is empty for a book that is (or, in a preview, would be) filled.
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`

	cand *metafetch.MetadataCandidate
}

func (d newBookFillDecision) leave(reason, detail string) newBookFillDecision {
	d.Reason, d.Detail = reason, detail
	return d
}

type newBookFillResult struct {
	// Filled counts the books written, or in a preview the books that would be.
	Filled       int                   `json:"filled"`
	Failed       int                   `json:"failed"`
	Left         map[string]int        `json:"left"`
	Books        []newBookFillDecision `json:"books"`
	RestorePoint string                `json:"restore_point,omitempty"`
	RestoreOffer *taskkit.Offer        `json:"restore_offer,omitempty"`
}

// pickNewBooks is the ids of the live, primary books added in the last
// newBookFillAge that nobody (person or job) has matched or ruled on, the
// longest waiting first. allAges takes older books too.
func pickNewBooks(books []database.BookCore, now time.Time, allAges bool) []string {
	var picks []*database.BookCore
	for i := range books {
		b := &books[i]
		added := b.EffectiveAddedAt()
		if added == nil || (!allAges && now.Sub(*added) > newBookFillAge) || b.IsRetired() ||
			!database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion) || !database.MetadataRuledNothing(b.MetadataReviewStatus) {
			continue
		}
		picks = append(picks, b)
	}
	slices.SortFunc(picks, func(a, b *database.BookCore) int {
		return cmp.Or(a.EffectiveAddedAt().Compare(*b.EffectiveAddedAt()), cmp.Compare(a.ID, b.ID))
	})
	ids := make([]string, len(picks))
	for i, b := range picks {
		ids[i] = b.ID
	}
	return ids
}

// judge decides one book, reading only. With nil claims it is the cheap first
// pass: what it leaves stays left, and what it accepts must be judged again with
// the claim index, which alone shows a sibling part or another book after the
// same record.
func (f *newBookFills) judge(id string, claims *applygate.ClaimIndex) newBookFillDecision {
	d := newBookFillDecision{BookID: id}
	plan := planCachedApply(f.svc, f.books, id, claims, nil)
	if plan.Book != nil {
		d.Title = plan.Book.Title
	}
	if plan.Candidate != nil {
		d.Candidate, d.Source, d.cand = plan.Candidate.Title, plan.Candidate.Source, plan.Candidate
	}
	if plan.Reason != "" {
		reason, detail := plan.Reason, ""
		if plan.Err != nil {
			detail = plan.Err.Error()
		}
		if plan.Reason == applySkipGateBlocked && plan.Gate != nil && plan.Gate.Reason != "" {
			reason = plan.Gate.Reason
		}
		return d.leave(reason, detail)
	}
	if plan.Gate == nil || plan.Gate.NearMiss != nil {
		return d.leave(newBookFillNearMiss, "the match only passes with a rule meant for reviewed lists")
	}
	for _, name := range []string{"title", "author_evidence", "runtime"} {
		i := slices.IndexFunc(plan.Gate.Evidence.Checks, func(c applygate.CheckResult) bool { return c.Name == name })
		if i < 0 {
			return d.leave(newBookFillNotConfirmed, name+" was not checked")
		}
		if c := plan.Gate.Evidence.Checks[i]; c.Outcome != applygate.OutcomeAgree {
			return d.leave(newBookFillNotConfirmed, strings.TrimSpace(name+" "+c.Outcome+": "+c.Detail))
		}
	}
	length, known := gateRuntime(f.books, plan.Book).KnownSeconds()
	if !known || plan.Candidate.DurationSec <= 0 || absInt(length-plan.Candidate.DurationSec) > newBookFillLengthSec {
		return d.leave(newBookFillLength, fmt.Sprintf("the book is %d s, the match %d s", length, plan.Candidate.DurationSec))
	}
	if plan.Candidate.Abridged != nil && *plan.Candidate.Abridged {
		return d.leave(newBookFillAbridged, "the match is an abridged recording")
	}
	if plan.Book.Narrator != nil {
		if agree, known := metafetch.PeopleAgree(*plan.Book.Narrator, plan.Candidate.Narrator); known && !agree {
			return d.leave(newBookFillNarrator, fmt.Sprintf("the book says %q, the match %q", *plan.Book.Narrator, plan.Candidate.Narrator))
		}
	}
	other, err := f.otherEdition(id, plan.Candidate, length)
	if err != nil {
		return d.leave(applySkipDecodeFailed, err.Error())
	}
	if other != "" {
		return d.leave(newBookFillOtherEdition, other)
	}
	history, err := f.lib.GetBookChangeHistory(id, 0)
	if err != nil {
		return d.leave(newBookFillHistoryUnknown, err.Error())
	}
	if slices.ContainsFunc(history, func(r database.MetadataChangeRecord) bool { return r.Source == newBookFillSource }) {
		return d.leave(newBookFillFilledBefore, "an earlier fill of this book was undone or reset")
	}
	if claims != nil && couldMerge(f.books, plan.Book, plan.Candidate, claims) {
		return d.leave(newBookFillRecordInUse, "another book has, or would take, the same record")
	}
	return d
}

// otherEdition describes a second saved match that fits the book as well as top
// does but names another reader, or is "" when there is none. Length alone
// cannot tell two such recordings apart.
func (f *newBookFills) otherEdition(id string, top *metafetch.MetadataCandidate, length int) (string, error) {
	entry, _, err := f.svc.GetCachedCandidates(id)
	if err != nil || entry == nil || len(entry.Candidates) == 0 {
		return "", err
	}
	for _, raw := range entry.Candidates[1:] {
		var c metafetch.MetadataCandidate
		if err := json.Unmarshal(raw, &c); err != nil {
			return "", err
		}
		if util.NormalizeTitle(c.Title) == util.NormalizeTitle(top.Title) && util.AuthorAgrees(c.Author, top.Author) &&
			!strings.EqualFold(strings.TrimSpace(c.Narrator), strings.TrimSpace(top.Narrator)) &&
			(c.DurationSec <= 0 || absInt(c.DurationSec-length) <= newBookFillLengthSec) {
			return fmt.Sprintf("read by %q or by %q", top.Narrator, c.Narrator), nil
		}
	}
	return "", nil
}

func absInt(n int) int { return max(n, -n) }

// fill writes one accepted book while holding it. The book is judged again under
// the lock, so a match or a book that changed since the check is left alone.
func (f *newBookFills) fill(ctx context.Context, d newBookFillDecision, claims *applygate.ClaimIndex) (newBookFillDecision, error) {
	book, release, err := f.lock(ctx, d.BookID)
	if err != nil {
		return d, err
	}
	if book == nil {
		return d.leave(applySkipBookNotFound, ""), nil
	}
	defer release()
	now := f.judge(d.BookID, claims)
	if now.Reason != "" {
		return now, nil
	}
	if metafetch.CandidateHash(*now.cand) != metafetch.CandidateHash(*d.cand) {
		return now.leave(newBookFillChanged, "a new search saved another match"), nil
	}
	_, err = f.svc.ApplyMetadataCandidateWithOptions(d.BookID, *now.cand, newBookFillFields, metafetch.ApplyOptions{
		FillOnly:         true,
		RefuseEmptyWrite: true,
		SkipHashElection: true,
		BookRowOnly:      true,
		RequireHistory:   true,
		HistorySource:    newBookFillSource,
		Guard: func(fresh *database.Book) error {
			if !database.MetadataRuledNothing(fresh.MetadataReviewStatus) || !database.EffectiveIsPrimaryVersion(fresh.IsPrimaryVersion) || fresh.Title != book.Title {
				return errNewBookChanged
			}
			return nil
		},
	})
	switch {
	case errors.Is(err, metafetch.ErrNothingToApply):
		return now.leave(newBookFillNothingLeft, ""), nil
	case errors.Is(err, errNewBookChanged), errors.Is(err, metafetch.ErrBookRetired), errors.Is(err, metafetch.ErrMarkedNoMatch):
		return now.leave(newBookFillChanged, err.Error()), nil
	}
	return now, err
}

// newBookFillWriter opens the run's reads and makes its one kind of write.
type newBookFillWriter interface {
	NewBookFills() (*newBookFills, error)
	FillNewBook(ctx context.Context, f *newBookFills, d newBookFillDecision, claims *applygate.ClaimIndex) (newBookFillDecision, error)
}

type newBookFillHead struct{ s *Server }

func (h newBookFillHead) NewBookFills() (*newBookFills, error) {
	store, svc := h.s.storeForWiring(), h.s.metadataFetchService
	if store == nil || svc == nil {
		return nil, fmt.Errorf("%s requires storage and the metadata service", newBookFillKind)
	}
	return &newBookFills{svc: svc, books: withCachedImportPaths(store), lib: store, lock: h.s.lockApplyBook,
		claims: func(ctx context.Context) (*applygate.ClaimIndex, error) { return cachedClaimIndex(ctx, svc, store) }}, nil
}

// newBookFillEnv is what the core takes from its shell.
type newBookFillEnv struct {
	t7Env
	// Read is the pool for the read-only checks, Items the one that writes.
	Read      t7ItemsFunc
	Writer    newBookFillWriter
	StandDown t7StandDown
	// Point takes the run's restore point. Called once, before the first write.
	Point func()
	Now   time.Time
}

func newBookFillCore(ctx context.Context, params newBookFillParams, env newBookFillEnv, res *newBookFillResult) (runErr error) {
	f, err := env.Writer.NewBookFills()
	if err != nil {
		return err
	}
	all, err := f.lib.GetAllBooksCore(0, 0)
	if err != nil {
		return fmt.Errorf("list books: %w", err)
	}
	ids := pickNewBooks(all, env.Now, params.AllAges)
	res.Books = make([]newBookFillDecision, len(ids))
	defer func() { res.count(); env.Summary(res.summary(env.Live)); res.trim() }()
	if err := env.Read(ctx, len(ids), t7ItemsOptions{Concurrency: runtime.NumCPU()}, func(_ context.Context, i int) error {
		res.Books[i] = f.judge(ids[i], nil)
		return nil
	}); err != nil {
		return err
	}
	accepted := res.accepted()
	if len(accepted) == 0 {
		return nil
	}
	// Reading every saved match is the slow part, so only for a run that has
	// something to fill.
	claims, err := f.claims(ctx)
	if err != nil {
		return err
	}
	if err := env.Read(ctx, len(accepted), t7ItemsOptions{Concurrency: runtime.NumCPU()}, func(_ context.Context, i int) error {
		res.Books[accepted[i]] = f.judge(ids[accepted[i]], claims)
		return nil
	}); err != nil {
		return err
	}
	accepted = res.accepted()
	if len(accepted) > params.limit() {
		for _, i := range accepted[params.limit():] {
			res.Books[i] = res.Books[i].leave("next_run", "")
		}
		accepted = accepted[:params.limit()]
	}
	if len(accepted) == 0 || !env.Live {
		return nil
	}
	hold, err := env.StandDown(ctx, "fill the details of new books")
	if err != nil {
		return err
	}
	defer func() { runErr = hold.Finish(runErr) }()
	runCtx, runEnv := t7Rebind(ctx, env.t7Env, hold)
	env.Point()
	written := make([]bool, len(ids))
	// A run that stops early must not report the books it never reached.
	defer func() {
		for _, i := range accepted {
			if !written[i] && res.Books[i].Reason == "" {
				res.Books[i] = res.Books[i].leave("not_reached", "")
			}
		}
	}()
	return runEnv.Items(runCtx, len(accepted), t7ItemsOptions{Concurrency: newBookFillWorkers}, func(ctx context.Context, n int) error {
		i := accepted[n]
		if err := hold.Check(ctx); err != nil {
			return err
		}
		d, err := env.Writer.FillNewBook(ctx, f, res.Books[i], claims)
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			env.Log(slog.LevelWarn, "new book not filled", slog.String("book_id", logger.SanitizeLogValue(ids[i])), slog.String("error", logger.SanitizeLogValue(err.Error())))
			d = d.leave("failed", err.Error())
		}
		res.Books[i], written[i] = d, true
		return nil
	})
}

func (r *newBookFillResult) accepted() []int {
	var out []int
	for i := range r.Books {
		if r.Books[i].Reason == "" {
			out = append(out, i)
		}
	}
	return out
}

// trim keeps the result readable once it is counted: books with no saved match
// are only counted, and the ones left alone are listed up to a cap.
func (r *newBookFillResult) trim() {
	left := 0
	r.Books = slices.DeleteFunc(r.Books, func(d newBookFillDecision) bool {
		if d.Reason == "" || d.Reason == "failed" {
			return false
		}
		if d.Reason == applySkipNoCachedCandidates {
			return true
		}
		left++
		return left > newBookFillListCap
	})
}

func (r *newBookFillResult) count() {
	r.Filled, r.Failed, r.Left = 0, 0, map[string]int{}
	for _, d := range r.Books {
		switch d.Reason {
		case "":
			r.Filled++
		case "failed":
			r.Failed++
		default:
			r.Left[d.Reason]++
		}
	}
}

func (r *newBookFillResult) summary(live bool) string {
	verb := "filled"
	if !live {
		verb = "would be filled"
	}
	left := 0
	var why []string
	for _, reason := range slices.Sorted(maps.Keys(r.Left)) {
		left += r.Left[reason]
		why = append(why, fmt.Sprintf("%d %s", r.Left[reason], strings.ReplaceAll(reason, "_", " ")))
	}
	out := fmt.Sprintf("%d new books %s, %d left for review", r.Filled, verb, left)
	if len(why) > 0 {
		out += " (" + strings.Join(why, ", ") + ")"
	}
	if r.Failed > 0 {
		out += fmt.Sprintf(", %d failed", r.Failed)
	}
	return out
}

func (s *Server) newBookFillNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := newBookFillKind
	c := t7Common(kind, sched, tasks.Common{
		Title:    "Fill details of new books",
		Help:     "Fill the blank details of books added in the last 14 days from their saved match, when title, author and length all agree. Never changes a filled field or an audio file. A preview lists what it would do. Params: all_ages (books of any age), limit (default 200, at most 1000).",
		Priority: tasks.PriorityLow,
		Timeout:  2 * time.Hour,
		// A filled book is no longer picked, so starting over repeats nothing.
		Resume:         tasks.ResumeFromZero,
		ConcurrencyKey: tasks.Key(kind),
		// The search replaces the matches this reads.
		NotWhile: []tasks.Kind{"books.library.scan", "books.library.scan-full", scanProcessKind, candidateFetchKind, staleRefetchKind},
		Perms:    t7Perms(auth.PermLibraryEditMetadata),
		Ready:    []tasks.ReadySignal{t7SignalMemDB},
	})
	c.Effects = t7HeldBookWrites(bookres.Activity)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, newBookFillResult]{Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (newBookFillResult, error) {
			var res newBookFillResult
			params, err := t7DecodeNative[newBookFillParams](kind, raw)
			if err != nil {
				return res, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return res, err
			}
			env := newBookFillEnv{t7Env: t7NativeEnv(rc), Writer: w, StandDown: tagWriteStandDown(rc, deps), Now: time.Now(),
				Read: t7NativeItems(rc, tasks.Fixed(runtime.NumCPU(), "reads and compares saved matches"))}
			env.Items = t7NativeItems(rc, tasks.Fixed(newBookFillWorkers, "database writes, each under its book's lock"))
			var point taskkit.PointHandle
			env.Point = func() { point = taskkit.RunPoint(rc, s.restorePoints, nil) }
			err = newBookFillCore(rc.Context(), params, env, &res)
			res.RestorePoint = point.Name
			if rc.Mode() == tasks.ModeLive {
				res.RestoreOffer = s.finishPoint(rc, point, taskkit.Outcome{Attempted: res.Filled + res.Failed, Failed: res.Failed, Written: res.Filled, Err: err})
			}
			return res, err
		}})
}
