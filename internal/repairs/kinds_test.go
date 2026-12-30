// file: internal/repairs/kinds_test.go
// guid: 7d2e9a40-5c1b-4f86-b3a7-0e4d8c6a1f52

package repairs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit/enqtest"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
)

// The real executor lives in core/internal/executor, which the root module may
// not import, so these tests drive the definitions with a small driver that
// does what the executor's fixer runner does around the callbacks (fixerApply:
// Load, Evaluate, fingerprint compare, Apply, MarkRowApplied, the marks that
// skip an applied row, ExclusiveRefs from Row.Subjects). The driver is the
// executor's code reduced to what these callbacks can observe.

// ---- fakes ----

// fakePlanRows is the kernel's plan row reader over rows a test planned.
type fakePlanRows struct {
	mu      sync.Mutex
	rows    map[string]tasks.Row
	bytes   map[string]json.RawMessage // overrides rows: HEAD's stored bytes
	readErr error
	planErr error // PlanOf fails
}

func (p *fakePlanRows) PlanOf(context.Context, tasks.RunID) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.planErr != nil {
		return "", p.planErr
	}
	return "plan-1", nil
}

func (p *fakePlanRows) PlannedRow(_ context.Context, _ tasks.RunID, id string) (json.RawMessage, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.readErr != nil {
		return nil, false, p.readErr
	}
	if b, ok := p.bytes[id]; ok {
		return b, true, nil
	}
	r, ok := p.rows[id]
	return r.State, ok, nil
}

// fakeTaskWriter is the executor's tasks.Writer: it records what is written,
// refuses in the way a fenced run does, and records nothing in Preview.
type fakeTaskWriter struct {
	mu       sync.Mutex
	preview  bool
	fenced   error
	writes   []tasks.Write
	marked   map[string]bool
	markList []string
}

func (w *fakeTaskWriter) Do(ctx context.Context, wr tasks.Write, fn func(context.Context) ([]tasks.Change, error)) error {
	w.mu.Lock()
	w.writes = append(w.writes, wr)
	fenced, preview := w.fenced, w.preview
	w.mu.Unlock()
	if fenced != nil {
		return fenced
	}
	if preview {
		return tasks.ErrPreview
	}
	_, err := fn(ctx)
	return err
}

func (w *fakeTaskWriter) MarkRowApplied(_ context.Context, id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.marked == nil {
		w.marked = map[string]bool{}
	}
	w.marked[id] = true
	w.markList = append(w.markList, id)
}

func (w *fakeTaskWriter) RowApplied(_ context.Context, id string) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.marked[id], nil
}

// testRouteScopes is what testScopes resolves library.view (RouteGate) to: books'
// two scopes for it, in the atom table's order.
var testRouteScopes = []rbac.Permission{"books:view", "core:tasks.view"}

// scopes resolves the atoms the tests use: the two fixer atoms and the route
// gate every kind's read rule also needs.
func testScopes(atom auth.Permission) ([]rbac.Permission, bool) {
	switch atom {
	case RouteGate:
		return testRouteScopes, true
	case auth.PermLibraryEditMetadata:
		return []rbac.Permission{"books:edit"}, true
	case auth.PermUsersManage:
		return []rbac.Permission{"core:users.manage", "core:roles.view"}, true
	}
	return nil, false
}

// kit is one fixer's definition callbacks over a test store.
type kit struct {
	t    *testing.T
	s    *memStore
	k    *repairKind
	rows *fakePlanRows
	w    *fakeTaskWriter
	// bound counts BindStores calls; the stores are the string "shell".
	bound atomic.Int64
}

func newKit(t *testing.T, s *memStore, f Fixer) *kit {
	t.Helper()
	kt := &kit{t: t, s: s, rows: &fakePlanRows{rows: map[string]tasks.Row{}, bytes: map[string]json.RawMessage{}}, w: &fakeTaskWriter{}}
	kt.k = newKind(f, KindDeps{
		Guard:  s,
		Series: seriesNamer,
		NewWriter: func(_ context.Context, _ tasks.RunID, f Fixer) (*Writer, error) {
			return NewWriter(s, s, f.ID(), "bulk_update", "rp-"), nil
		},
		PlanRows: kt.rows,
		BindStores: func(ctx context.Context) context.Context {
			kt.bound.Add(1)
			return WithStores(ctx, "shell")
		},
		Scopes:       testScopes,
		StandDownKey: "books.scan",
		Concurrency:  4,
	})
	return kt
}

// liveRC is the RC of a Live run whose scan stand-down the executor grants:
// the hold is returned so a test can see it released. The fake run on its own
// refuses a stand-down.
func liveRC(ctx context.Context, kind tasks.Kind) (*tasks.RC, *recordedHold) {
	hold := &recordedHold{}
	run := &modeRun{FakeRun: taskstest.NewFakeRun(ctx, kind), mode: tasks.ModeLive,
		standDown: func(tasks.Key) (tasks.Hold, error) { return hold, nil }}
	return tasks.NewRC(run), hold
}

func (kt *kit) kind() tasks.Kind { return tasks.Kind(KindPrefix + kt.k.f.ID()) }

// plan runs the definition's plan: Candidates, then Evaluate over every
// candidate on a pool, as the executor does. Rows come back sorted by id and
// are stored for the apply's reads.
func (kt *kit) plan(ctx context.Context) []tasks.Row {
	kt.t.Helper()
	rc := taskstest.NewFakeRun(ctx, kt.kind()).RC()
	src, err := kt.k.candidates(rc, nil)
	require.NoError(kt.t, err)
	total, known := src.Total.Value()
	require.True(kt.t, known)
	require.EqualValues(kt.t, len(src.Items), total)
	var (
		mu  sync.Mutex
		out []tasks.Row
	)
	_, err = tasks.RunItems(rc, tasks.Fixed(4, "test"), src.Items, func(ic *tasks.ItemRC, c candidate) error {
		r, err := kt.k.evaluate(ic, nil, c)
		if err != nil {
			return err
		}
		mu.Lock()
		out = append(out, r)
		mu.Unlock()
		return nil
	})
	require.NoError(kt.t, err)
	slices.SortFunc(out, func(a, b tasks.Row) int { return strings.Compare(a.ID, b.ID) })
	kt.rows.mu.Lock()
	for _, r := range out {
		kt.rows.rows[r.ID] = r
	}
	kt.rows.mu.Unlock()
	return out
}

// applyResult is what one apply run did.
type applyResult struct {
	Applied []string
	Skipped map[string]string // row -> reason the executor skipped it
	Failed  map[string]error
	Saved   map[string]RowResult // row -> the outcome the kind recorded on the run
}

// apply is the executor's fixerApply over the named rows.
func (kt *kit) apply(ctx context.Context, ids []string) applyResult {
	kt.t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rc, _ := liveRC(ctx, kt.kind())
	res := applyResult{Skipped: map[string]string{}, Failed: map[string]error{}}
	var mu sync.Mutex
	opts := tasks.ItemsOptions[string]{
		OnError: tasks.Collect,
		ExclusiveRefs: func(id string) []entity.Ref {
			kt.rows.mu.Lock()
			defer kt.rows.mu.Unlock()
			return kt.rows.rows[id].Subjects
		},
	}
	_, _ = tasks.RunItems(rc, tasks.Fixed(4, "test"), ids, func(ic *tasks.ItemRC, id string) error {
		// A row an earlier run of this plan marked is not applied again.
		if ok, _ := kt.w.RowApplied(ctx, id); ok {
			mu.Lock()
			res.Skipped[id] = "marked"
			mu.Unlock()
			return nil
		}
		kt.rows.mu.Lock()
		planned := kt.rows.rows[id]
		kt.rows.mu.Unlock()
		c, ok, err := kt.k.load(rc, nil, id)
		if err != nil {
			mu.Lock()
			res.Failed[id] = err
			mu.Unlock()
			return err
		}
		if !ok {
			mu.Lock()
			res.Skipped[id] = "gone"
			mu.Unlock()
			return nil
		}
		row, err := kt.k.evaluate(ic, nil, c)
		if err != nil {
			mu.Lock()
			res.Failed[id] = err
			mu.Unlock()
			return err
		}
		if row.Fingerprint() != planned.Fingerprint() {
			mu.Lock()
			res.Skipped[id] = "changed_since_plan"
			mu.Unlock()
			return nil
		}
		if err := kt.k.apply(ic, kt.w, nil, row); err != nil && !errors.Is(err, tasks.ErrPreview) {
			mu.Lock()
			res.Failed[id] = err
			mu.Unlock()
			return err
		}
		kt.w.MarkRowApplied(ic.Context(), id)
		mu.Lock()
		res.Applied = append(res.Applied, id)
		mu.Unlock()
		return nil
	}, opts)
	slices.Sort(res.Applied)
	require.NoError(kt.t, kt.k.afterApply(rc, res.Applied))
	res.Saved = map[string]RowResult{}
	for _, id := range ids {
		var r RowResult
		found, err := rc.RestoreAs(RowOutcomePrefix+id, &r)
		require.NoError(kt.t, err)
		if found {
			res.Saved[id] = r
		}
	}
	return res
}

// ---- plan ----

func TestRepairsKinds_PlanRowsReadBackAsPlanned(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &trimFixer{s: s}
	kt := newKit(t, s, f)
	native := kt.plan(context.Background())
	read, err := readPlan(f, native)
	require.NoError(t, err)

	require.Len(t, native, len(read.Rows))
	for i, h := range read.Rows {
		n := native[i]
		require.Equal(t, h.RowID, n.ID, "same rows in the same order")
		require.Equal(t, h.Skipped, n.Hold, "a skipped row is held, not dropped: %s", h.RowID)
		stored, err := json.Marshal(h)
		require.NoError(t, err)
		require.JSONEq(t, string(stored), string(n.State), "the stored State is the row: %s", h.RowID)
		require.Equal(t, h.Fingerprint, n.Inputs[inputFingerprint])
		require.Equal(t, h.Class, n.Class)
		require.Equal(t, h.Title, n.Title)
		require.Empty(t, n.Subjects, "book locks must be expandable")
	}
	// The guards hold what they must.
	byID := map[string]tasks.Row{}
	for _, n := range native {
		byID[n.ID] = n
	}
	require.Empty(t, byID["b1"].Hold)
	require.Equal(t, SkipITunes, byID["b4"].Hold)
	require.Equal(t, SkipOwnerManual, byID["b5"].Hold)
	require.Equal(t, SkipOwnerManual, byID["b6"].Hold)
	require.Equal(t, tasks.RiskLow, byID["b1"].Risk)
}

func TestRepairsKinds_PlanRefusesWithoutGuardOrOnBadRows(t *testing.T) {
	s := newMemStore()
	seed(s)
	kt := newKit(t, s, &trimFixer{s: s})
	rc := taskstest.NewFakeRun(context.Background(), kt.kind()).RC()

	noGuard := newKind(&trimFixer{s: s}, KindDeps{})
	_, err := noGuard.candidates(rc, nil)
	require.ErrorContains(t, err, "no guard reader", "fail closed: a row the guard cannot see is not applicable")

	dup := newKit(t, s, dupRowFixer{&trimFixer{s: s}})
	_, err = dup.k.candidates(rc, nil)
	require.ErrorContains(t, err, "empty or duplicate row id")

	empty := newKit(t, s, emptyPlanFixer{&trimFixer{s: s}})
	src, err := empty.k.candidates(rc, nil)
	require.NoError(t, err)
	require.Empty(t, src.Items)
}

type dupRowFixer struct{ *trimFixer }

func (dupRowFixer) ID() string { return "dup-rows" }
func (dupRowFixer) Plan(context.Context, json.RawMessage, Reporter) ([]Row, error) {
	return []Row{{RowID: "x"}, {RowID: "x"}}, nil
}

type emptyPlanFixer struct{ *trimFixer }

func (emptyPlanFixer) ID() string { return "empty-plan" }
func (emptyPlanFixer) Plan(context.Context, json.RawMessage, Reporter) ([]Row, error) {
	return nil, nil
}

func TestPlanRowOf_Mapping(t *testing.T) {
	r := Row{RowID: "r1", BookIDs: []string{"b2", "b1"}, Title: "Year One", Fingerprint: "fp1", Risk: RiskReview,
		Skipped: "held", RetryLater: true, OwnerApplicable: true, Class: "moved",
		OwnerITunesDatabaseOnly: []string{"b2", "b1"}, Evidence: []string{"e"}}
	got, err := PlanRowOf(r)
	require.NoError(t, err)
	require.Equal(t, "r1", got.ID)
	require.Equal(t, []string{"books:books:b2", "books:books:b1"}, subjectStrings(got), "every book of the row is a subject, in the row's order")
	require.Equal(t, tasks.RiskMedium, got.Risk, "review is medium")
	require.Equal(t, "held", got.Hold)
	require.True(t, got.Retry)
	require.True(t, got.OwnerOnly)
	require.Equal(t, "b1,b2", got.Inputs[inputOwnerDBOnly], "the owner's iTunes-database books are fingerprinted, sorted")
	require.Equal(t, "fp1", got.Inputs[inputFingerprint])
	// A row with no books still encodes book_ids as an array.
	got, err = PlanRowOf(Row{RowID: "r2"})
	require.NoError(t, err)
	require.Contains(t, string(got.State), `"book_ids":[]`)
	// Unknown risk words grade medium, never low.
	require.Equal(t, tasks.RiskMedium, taskRisk("whatever"))
	require.Equal(t, tasks.RiskLow, taskRisk(RiskLow))
}

func subjectStrings(r tasks.Row) []string {
	out := make([]string, len(r.Subjects))
	for i, s := range r.Subjects {
		out[i] = s.Module + ":" + s.Kind + ":" + s.ID
	}
	return out
}

// A different fingerprint, owner set, hold or retry flag each move the
// executor's fingerprint of the row; the same inputs do not.
func TestPlanRowOf_FingerprintTracksWhatApplyRechecks(t *testing.T) {
	base := Row{RowID: "r", BookIDs: []string{"b"}, Fingerprint: "fp"}
	fp := func(r Row) string {
		row, err := PlanRowOf(r)
		require.NoError(t, err)
		return row.Fingerprint()
	}
	same := base
	same.Title, same.Reason = "other words", "other reason"
	require.Equal(t, fp(base), fp(same), "display text is not an input")
	moved := base
	moved.Fingerprint = "fp2"
	require.NotEqual(t, fp(base), fp(moved))
	owner := base
	owner.OwnerITunesDatabaseOnly = []string{"b"}
	require.NotEqual(t, fp(base), fp(owner))
	held := base
	held.Skipped = "held"
	require.NotEqual(t, fp(base), fp(held))
	transient := held
	transient.RetryLater = true
	require.Equal(t, fp(base), fp(transient), "a transient hold is not part of the fingerprint")
}

// ---- apply ----

func TestRepairsKinds_ApplyWritesRowsAndMarksThem(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &trimFixer{s: s}
	kt := newKit(t, s, f)
	kt.plan(context.Background())

	res := kt.apply(context.Background(), []string{"b1", "b2"})
	require.Equal(t, []string{"b1", "b2"}, res.Applied)
	require.Empty(t, res.Failed)
	require.Equal(t, "One", s.title("b1"))
	require.Equal(t, "Two", s.title("b2"))
	require.Equal(t, " iTunes Copy ", s.title("b4"), "an unselected row is untouched")
	require.Len(t, kt.w.writes, 2, "one gated write per applied row")
	for _, w := range kt.w.writes {
		require.Equal(t, tasks.Res("books", "books"), w.Resource, "the write is inside the definition's Effects")
		require.Equal(t, "books.repairs.trim-titles", w.Name)
	}
	require.Equal(t, []string{"b1", "b2"}, sortedMarks(kt.w))
}

func sortedMarks(w *fakeTaskWriter) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := slices.Clone(w.markList)
	slices.Sort(out)
	return out
}

func TestRepairsKinds_ChangedSincePlanIsNotApplied(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &trimFixer{s: s}
	kt := newKit(t, s, f)
	kt.plan(context.Background())

	// Another writer edits b1 after the plan was made.
	_, err := s.ModifyBook("b1", func(b *database.Book) error { b.Title = " One, Revised "; return nil })
	require.NoError(t, err)

	res := kt.apply(context.Background(), []string{"b1", "b2"})
	require.Equal(t, []string{"b2"}, res.Applied)
	require.Equal(t, "changed_since_plan", res.Skipped["b1"])
	require.Equal(t, " One, Revised ", s.title("b1"), "a stale plan row is never applied")
	require.Equal(t, []string{"b2"}, sortedMarks(kt.w), "a refused row is not marked")
}

// Two apply runs of one plan never double-apply a row: a second run's
// re-evaluation finds the row already fixed, whose fingerprint is not the
// planned one. Marks are per run, so the second run has none: this is the
// only guard across runs, and it is HEAD's.
func TestRepairsKinds_SecondApplyOfSamePlanDoesNotDoubleApply(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &trimFixer{s: s}
	kt := newKit(t, s, f)
	kt.plan(context.Background())

	first := kt.apply(context.Background(), []string{"b1", "b2"})
	require.Equal(t, []string{"b1", "b2"}, first.Applied)
	history := len(s.history)

	// A second run: fresh marks (marks are per run), the same plan.
	kt.w = &fakeTaskWriter{}
	second := kt.apply(context.Background(), []string{"b1", "b2"})
	require.Empty(t, second.Applied)
	require.Equal(t, "changed_since_plan", second.Skipped["b1"])
	require.Equal(t, "changed_since_plan", second.Skipped["b2"])
	require.Empty(t, kt.w.writes, "nothing is written")
	require.Len(t, s.history, history, "no history row is added")
}

// Within one run an applied row carries its mark, so it is not applied again
// even when its row is named twice.
func TestRepairsKinds_ApplyRowTakenOnce(t *testing.T) {
	s := newMemStore()
	seed(s)
	kt := newKit(t, s, &trimFixer{s: s})
	kt.plan(context.Background())
	rc, _ := liveRC(context.Background(), kt.kind())

	var applied, secondErr error
	_, err := tasks.RunItems(rc, tasks.Fixed(1, "test"), []string{"b1"}, func(ic *tasks.ItemRC, id string) error {
		c, ok, err := kt.k.load(rc, nil, id)
		require.NoError(t, err)
		require.True(t, ok)
		row, err := kt.k.evaluate(ic, nil, c)
		require.NoError(t, err)
		applied = kt.k.apply(ic, kt.w, nil, row)
		secondErr = kt.k.apply(ic, kt.w, nil, row)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, applied)
	require.ErrorContains(t, secondErr, "no fresh evaluation", "one evaluation backs one apply")
	require.Len(t, kt.w.writes, 1)
}

func TestRepairsKinds_ApplyWithoutEvaluateWritesNothing(t *testing.T) {
	s := newMemStore()
	seed(s)
	kt := newKit(t, s, &trimFixer{s: s})
	rows := kt.plan(context.Background())
	rc, _ := liveRC(context.Background(), kt.kind())
	_, err := tasks.RunItems(rc, tasks.Fixed(1, "test"), []string{"b1"}, func(ic *tasks.ItemRC, _ string) error {
		var planned tasks.Row
		for _, r := range rows {
			if r.ID == "b1" {
				planned = r
			}
		}
		// The planned row itself, as a caller that skipped Evaluate would have it.
		err := kt.k.apply(ic, kt.w, nil, planned)
		require.ErrorContains(t, err, "was not evaluated by this run")
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, kt.w.writes)
	require.Equal(t, " One ", s.title("b1"))
}

func TestRepairsKinds_LoadNeedsPlanRows(t *testing.T) {
	s := newMemStore()
	seed(s)
	kt := newKit(t, s, &trimFixer{s: s})
	rc, _ := liveRC(context.Background(), kt.kind())

	noRows := newKind(&trimFixer{s: s}, KindDeps{Guard: s})
	_, _, err := noRows.load(rc, nil, "b1")
	require.ErrorContains(t, err, "no plan row reader")

	kt.rows.readErr = errors.New("plan store down")
	_, _, err = kt.k.load(rc, nil, "b1")
	require.ErrorContains(t, err, "plan store down")
	kt.rows.readErr = nil

	_, ok, err := kt.k.load(rc, nil, "no-such-row")
	require.NoError(t, err)
	require.False(t, ok, "a row the plan does not hold is gone")

	kt.rows.bytes["bad"] = json.RawMessage(`{not json`)
	_, _, err = kt.k.load(rc, nil, "bad")
	require.ErrorIs(t, err, ErrPlanRowsUnreadable, "an undecodable stored row is refused, never guessed")
}

// The bytes HEAD stored for a plan row are what a native apply reads: the same
// JSON as State, so a plan made before the cutover applies after it.
func TestRepairsKinds_LoadsHEADRowBytes(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &trimFixer{s: s}
	head := planFor(t, s, f)
	kt := newKit(t, s, f)
	for _, h := range head.Rows {
		b, err := json.Marshal(h) // what HEAD's plan store keeps under "opv2:row:"
		require.NoError(t, err)
		kt.rows.bytes[h.RowID] = b
		mapped, err := PlanRowOf(h)
		require.NoError(t, err)
		kt.rows.rows[h.RowID] = mapped
	}
	res := kt.apply(context.Background(), []string{"b1", "b3"})
	require.Equal(t, []string{"b1"}, res.Applied, "b3 is already clean and was planned held: its stored fingerprint shows it")
	require.Equal(t, "One", s.title("b1"))
}

func TestRepairsKinds_GuardsHoldARowAtApply(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &trimFixer{s: s}
	kt := newKit(t, s, f)
	kt.plan(context.Background())

	// After the plan, b1 gains a file under books/itunes, and b2 becomes Doctor Who.
	s.mu.Lock()
	s.files["b1"] = []database.BookFile{{ID: "f1", BookID: "b1", FilePath: "/mnt/books/itunes/Music/one.m4b"}}
	s.books["b2"].FilePath = "/lib/Doctor Who/Two/two.m4b"
	s.mu.Unlock()

	res := kt.apply(context.Background(), []string{"b1", "b2"})
	require.Empty(t, res.Applied)
	require.Equal(t, "changed_since_plan", res.Skipped["b1"])
	require.Equal(t, "changed_since_plan", res.Skipped["b2"])
	require.Equal(t, OutcomeGuarded, res.Saved["b1"].Outcome, "the result names the guard, not a change")
	require.Equal(t, SkipITunes, res.Saved["b1"].Skipped)
	require.NotEmpty(t, res.Saved["b1"].Error)
	require.Equal(t, OutcomeGuarded, res.Saved["b2"].Outcome)
	require.Equal(t, " One ", s.title("b1"))
	require.Equal(t, " Two ", s.title("b2"))
	require.Empty(t, kt.w.writes)
}

func TestRepairsKinds_GuardUnreadableFailsClosed(t *testing.T) {
	s := newMemStore()
	seed(s)
	kt := newKit(t, s, &trimFixer{s: s})
	kt.plan(context.Background())
	s.authorErr = errors.New("author store down")
	s.mu.Lock()
	s.bookAuthors = map[string][]database.BookAuthor{"b1": {{BookID: "b1", AuthorID: 1}}}
	s.mu.Unlock()
	res := kt.apply(context.Background(), []string{"b1"})
	require.Empty(t, res.Applied, "a row the guard cannot read is not applied")
	require.Equal(t, " One ", s.title("b1"))
}

// A guard-held row is held at plan time with the guard's own reason.
func TestRepairsKinds_PlanGuardUnreadableHoldsRow(t *testing.T) {
	s := newMemStore()
	seed(s)
	s.authorErr = errors.New("author store down")
	s.bookAuthors = map[string][]database.BookAuthor{"b1": {{BookID: "b1", AuthorID: 1}}}
	kt := newKit(t, s, &trimFixer{s: s})
	rows := kt.plan(context.Background())
	for _, r := range rows {
		if r.ID == "b1" {
			require.Equal(t, SkipGuardUnreadable, r.Hold)
		}
	}
}

// A plan-only fixer applies nothing, dry or live.
type planOnlyFixer struct{ *trimFixer }

func (planOnlyFixer) ID() string     { return "plan-only" }
func (planOnlyFixer) PlanOnly() bool { return true }

func TestRepairsKinds_PlanOnlyFixerNeverWrites(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := planOnlyFixer{&trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(context.Background())
	res := kt.apply(context.Background(), []string{"b1"})
	require.Empty(t, res.Applied)
	require.Empty(t, kt.w.writes)
	require.Equal(t, " One ", s.title("b1"))
}

// A fixer whose Replan answers "retry later" writes nothing and is not marked;
// the same plan applies once the condition clears.
type retryFixer struct {
	*trimFixer
	retry atomic.Bool
}

func (f *retryFixer) ID() string { return "retry-later" }
func (f *retryFixer) Replan(ctx context.Context, p json.RawMessage, planned Row, rep Reporter) (Row, error) {
	fresh, err := f.trimFixer.Replan(ctx, p, planned, rep)
	if err != nil || !f.retry.Load() {
		return fresh, err
	}
	fresh.Skipped, fresh.SkipReason, fresh.RetryLater = "index_warming", "the index is warming up", true
	fresh.RetryFingerprint = planned.Fingerprint
	fresh.Fingerprint = "held:" + planned.Fingerprint
	return fresh, nil
}

func TestRepairsKinds_RetryLaterWritesNothingAndIsNotMarked(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &retryFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(context.Background())

	f.retry.Store(true)
	res := kt.apply(context.Background(), []string{"b1"})
	require.Empty(t, res.Applied)
	require.Error(t, res.Failed["b1"])
	require.ErrorIs(t, res.Failed["b1"], ErrRetryLater)
	require.Empty(t, kt.w.writes)
	require.Empty(t, kt.w.markList, "retry_later is not settled")
	require.Equal(t, OutcomeRetryLater, res.Saved["b1"].Outcome)
	require.Contains(t, res.Saved["b1"].Error, "the index is warming up")

	f.retry.Store(false)
	res = kt.apply(context.Background(), []string{"b1"})
	require.Equal(t, []string{"b1"}, res.Applied)
	require.Equal(t, "One", s.title("b1"))
}

// A retry-later hold whose row also changed is a change, not a retry.
func TestRepairsKinds_RetryLaterWithOtherChangeIsChanged(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &retryFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(context.Background())
	f.retry.Store(true)
	_, err := s.ModifyBook("b1", func(b *database.Book) error { b.Title = " One, Revised "; return nil })
	require.NoError(t, err)
	// Replan's RetryFingerprint is the planned one, so make it differ as a real
	// change would: the fixer computes it from the changed inputs.
	f2 := &retryChangedFixer{retryFixer: f}
	kt.k.f = f2
	res := kt.apply(context.Background(), []string{"b1"})
	require.Empty(t, res.Applied)
	require.Equal(t, "changed_since_plan", res.Skipped["b1"])
	require.Empty(t, kt.w.writes)
}

type retryChangedFixer struct{ *retryFixer }

func (f *retryChangedFixer) Replan(ctx context.Context, p json.RawMessage, planned Row, rep Reporter) (Row, error) {
	fresh, err := f.retryFixer.Replan(ctx, p, planned, rep)
	fresh.RetryFingerprint = "other-input:" + fresh.RetryFingerprint
	return fresh, err
}

// An empty RetryFingerprint never matches, even a planned row with an empty
// fingerprint: fail closed.
func TestRepairsKinds_RetryLaterWithoutFingerprintIsChanged(t *testing.T) {
	s := newMemStore()
	s.add("b1", " One ", "/lib/A/One/one.m4b", nil)
	f := &emptyRetryFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(context.Background())
	res := kt.apply(context.Background(), []string{"b1"})
	require.Empty(t, res.Applied)
	require.Equal(t, "changed_since_plan", res.Skipped["b1"])
	require.Empty(t, kt.w.writes)
}

type emptyRetryFixer struct{ *trimFixer }

func (f *emptyRetryFixer) ID() string { return "retry-empty" }
func (f *emptyRetryFixer) Plan(ctx context.Context, p json.RawMessage, rep Reporter) ([]Row, error) {
	rows, err := f.trimFixer.Plan(ctx, p, rep)
	for i := range rows {
		rows[i].Fingerprint = ""
	}
	return rows, err
}
func (f *emptyRetryFixer) Replan(ctx context.Context, p json.RawMessage, planned Row, rep Reporter) (Row, error) {
	fresh, err := f.trimFixer.Replan(ctx, p, planned, rep)
	fresh.Fingerprint = ""
	fresh.Skipped, fresh.RetryLater, fresh.RetryFingerprint = "warming", true, ""
	return fresh, err
}

func TestRepairsKinds_ReplanErrorFailsTheRowAndWrongIDIsRefused(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &replanBrokenFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(context.Background())

	f.mode.Store(1)
	res := kt.apply(context.Background(), []string{"b1"})
	require.ErrorContains(t, res.Failed["b1"], "replan: boom")
	require.Equal(t, RowResult{RowID: "b1", Outcome: OutcomeFailed, Error: "replan: boom"}, res.Saved["b1"])
	f.mode.Store(2)
	res = kt.apply(context.Background(), []string{"b1"})
	require.ErrorContains(t, res.Failed["b1"], `replan returned row "other" for "b1"`)
	require.Empty(t, kt.w.writes)
	require.Equal(t, " One ", s.title("b1"))
}

// applyFixer's Apply answers do's error (or panics in it).
type applyFixer struct {
	*trimFixer
	do func() error
}

func (f *applyFixer) ID() string                                { return "apply-answers" }
func (f *applyFixer) Apply(context.Context, *Writer, Row) error { return f.do() }

// Each row the apply did not write leaves its outcome and reason on the run
// (#6067): the executor keeps only a count of them.
func TestRepairsKinds_ApplyRecordsWhyARowWasNotWritten(t *testing.T) {
	for name, tc := range map[string]struct {
		do      func() error
		outcome string
		why     string
	}{
		"failed": {func() error { return errors.New("permission denied; the move was undone") },
			OutcomeFailed, "permission denied; the move was undone"},
		"changed under the lock": {func() error { return fmt.Errorf("%w: title moved", ErrChangedSincePlan) },
			OutcomeChangedSincePlan, "title moved"},
		"partly written, then changed": {func() error { return fmt.Errorf("%w: after 1 step: %w", ErrPartiallyApplied, ErrChangedSincePlan) },
			OutcomePartial, "after 1 step"},
		"not checkable now": {func() error { return fmt.Errorf("%w: warming up", ErrRetryLater) },
			OutcomeRetryLater, "warming up"},
		"fenced": {func() error { return fmt.Errorf("step 2: %w", tasks.ErrFenced) },
			OutcomeCanceledSkip, "step 2"},
		"panicked": {func() error { panic("nil map") }, OutcomeFailed, errPanicked.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMemStore()
			seed(s)
			kt := newKit(t, s, &applyFixer{&trimFixer{s: s}, tc.do})
			kt.plan(context.Background())
			res := kt.apply(context.Background(), []string{"b1"})
			require.Empty(t, res.Applied)
			require.Equal(t, tc.outcome, res.Saved["b1"].Outcome)
			require.Contains(t, res.Saved["b1"].Error, tc.why)
		})
	}

	s := newMemStore()
	seed(s)
	kt := newKit(t, s, &trimFixer{s: s})
	kt.plan(context.Background())
	res := kt.apply(context.Background(), []string{"b1"})
	require.Equal(t, []string{"b1"}, res.Applied)
	require.Empty(t, res.Saved, "an applied row has its mark and nothing else")
}

type replanBrokenFixer struct {
	*trimFixer
	mode atomic.Int32
}

func (f *replanBrokenFixer) ID() string { return "replan-broken" }
func (f *replanBrokenFixer) Replan(ctx context.Context, p json.RawMessage, planned Row, rep Reporter) (Row, error) {
	switch f.mode.Load() {
	case 1:
		return Row{}, errors.New("boom")
	case 2:
		r, err := f.trimFixer.Replan(ctx, p, planned, rep)
		r.RowID = "other"
		return r, err
	}
	return f.trimFixer.Replan(ctx, p, planned, rep)
}

// A re-plan that adds a book to the row puts that book through the guard.
type growingFixer struct{ *trimFixer }

func (f *growingFixer) ID() string { return "growing" }
func (f *growingFixer) Replan(ctx context.Context, p json.RawMessage, planned Row, rep Reporter) (Row, error) {
	r, err := f.trimFixer.Replan(ctx, p, planned, rep)
	r.BookIDs = append(r.BookIDs, "b5") // a Big Finish book, owner-manual
	return r, err
}

func TestRepairsKinds_ReplanAddedBookIsGuarded(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &growingFixer{&trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(context.Background())
	res := kt.apply(context.Background(), []string{"b1"})
	require.Empty(t, res.Applied)
	require.Equal(t, " One ", s.title("b1"))
	require.Empty(t, kt.w.writes)
}

// A re-plan that lists other owner iTunes books than the plan did is a change.
func TestRepairsKinds_OwnerITunesBooksDifferFromPlan(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &ownerSetFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(context.Background())
	f.extra.Store(true)
	res := kt.apply(context.Background(), []string{"b1"})
	require.Empty(t, res.Applied)
	require.Empty(t, kt.w.writes)
}

type ownerSetFixer struct {
	*trimFixer
	extra atomic.Bool
}

func (f *ownerSetFixer) ID() string { return "owner-set" }
func (f *ownerSetFixer) Replan(ctx context.Context, p json.RawMessage, planned Row, rep Reporter) (Row, error) {
	r, err := f.trimFixer.Replan(ctx, p, planned, rep)
	if f.extra.Load() {
		r.OwnerITunesDatabaseOnly = []string{"b1"}
	}
	return r, err
}

// A row Apply finds changed under its own lock is ErrChangedSincePlan on the
// executor's side too, and a fenced write is tasks.ErrFenced.
func TestRepairsKinds_ApplyErrorsAreMapped(t *testing.T) {
	require.NoError(t, mapApplyError(nil))
	changed := mapApplyError(fmt.Errorf("row: %w", ErrChangedSincePlan))
	require.ErrorIs(t, changed, tasks.ErrChangedSincePlan)
	require.ErrorIs(t, changed, ErrChangedSincePlan, "the fixer's own sentinel stays in the chain")
	fenced := mapApplyError(fmt.Errorf("step 2 of 3 written: %w", tasks.ErrFenced))
	require.ErrorIs(t, fenced, tasks.ErrFenced)
	require.ErrorIs(t, mapApplyError(tasks.ErrPreview), tasks.ErrPreview)
	other := errors.New("disk on fire")
	require.Equal(t, other, mapApplyError(other))
	require.False(t, errors.Is(mapApplyError(other), tasks.ErrFenced))
}

// The executor routes a Preview run to the plan stage and never applies in it,
// so no run reaches apply in Preview. This pins what the callback does if its
// Writer ever answers tasks.ErrPreview: the intent is recorded and the fixer is
// not called.
func TestRepairsKinds_WriterAnsweringPreviewWritesNothing(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &trimFixer{s: s}
	kt := newKit(t, s, f)
	kt.plan(context.Background())
	kt.w.preview = true
	res := kt.apply(context.Background(), []string{"b1"})
	require.Equal(t, []string{"b1"}, res.Applied, "the executor counts a previewed row, as HEAD's would_apply")
	require.Equal(t, " One ", s.title("b1"), "the fixer's Apply is not called when the Writer answers Preview")
	require.Len(t, kt.w.writes, 1, "the intent is recorded")
}

func TestRepairsKinds_FencedRunWritesNothingMore(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &trimFixer{s: s}
	kt := newKit(t, s, f)
	kt.plan(context.Background())
	kt.w.fenced = fmt.Errorf("%w: run stopped", tasks.ErrFenced)
	res := kt.apply(context.Background(), []string{"b1", "b2"})
	require.Empty(t, res.Applied)
	require.Len(t, res.Failed, 2)
	require.ErrorIs(t, res.Failed["b1"], tasks.ErrFenced)
	require.Equal(t, " One ", s.title("b1"))
}

// The inner writer's own fence refuses once the run's context is done, and the
// refusal is a tasks.ErrFenced.
func TestRepairsKinds_WriterFenceFollowsTheRunContext(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &trimFixer{s: s}
	kt := newKit(t, s, f)
	kt.plan(context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	rc, _ := liveRC(ctx, kt.kind())
	rs, err := kt.k.runState(rc)
	require.NoError(t, err)
	// The run's writer refuses books no item holds, so hold both, as a row would.
	release, err := rs.tracker.Hold(ctx, "b1", "b2")
	require.NoError(t, err)
	defer release()
	_, err = rs.writer.Modify("b1", func(b *database.Book) error { b.Title = "Edited"; return nil })
	require.NoError(t, err, "a live run writes")
	cancel()
	_, err = rs.writer.Modify("b2", func(b *database.Book) error { b.Title = "Edited"; return nil })
	require.Error(t, err)
	require.ErrorIs(t, err, tasks.ErrFenced)
	require.Equal(t, " Two ", s.title("b2"))
	require.Eventually(t, func() bool { _, ok := kt.k.runs.Load(rc.RunID()); return !ok }, 2*time.Second, 5*time.Millisecond,
		"the run's state is released when its context ends")
}

// ---- stores, scope, follow-up ----

// probeFixer records what its context carried and asks for ApplyScoped and
// AfterApply.
type probeFixer struct {
	*trimFixer
	mu        sync.Mutex
	storesAt  map[string]bool
	scopedAt  map[string]bool
	begun     atomic.Int64
	ended     atomic.Int64
	dryBegin  atomic.Bool
	afterIDs  []string
	afterErr  error
	afterSeen bool
	// undeclaredErr is what starting undeclaredKind answered.
	undeclaredErr error
}

type probeScopeKey struct{}

func (f *probeFixer) ID() string { return "probe" }

func (f *probeFixer) note(where string, ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.storesAt == nil {
		f.storesAt, f.scopedAt = map[string]bool{}, map[string]bool{}
	}
	s, ok := StoresFrom[string](ctx)
	f.storesAt[where] = ok && s == "shell"
	f.scopedAt[where] = ctx.Value(probeScopeKey{}) == "scope"
}

func (f *probeFixer) Plan(ctx context.Context, p json.RawMessage, rep Reporter) ([]Row, error) {
	f.note("plan", ctx)
	return f.trimFixer.Plan(ctx, p, rep)
}

func (f *probeFixer) Replan(ctx context.Context, p json.RawMessage, planned Row, rep Reporter) (Row, error) {
	f.note("replan", ctx)
	return f.trimFixer.Replan(ctx, p, planned, rep)
}

func (f *probeFixer) Apply(ctx context.Context, w *Writer, fresh Row) error {
	f.note("apply", ctx)
	return f.trimFixer.Apply(ctx, w, fresh)
}

func (f *probeFixer) BeginApply(ctx context.Context, dry bool) (context.Context, func()) {
	f.begun.Add(1)
	f.dryBegin.Store(dry)
	f.note("begin", ctx)
	return context.WithValue(ctx, probeScopeKey{}, "scope"), func() { f.ended.Add(1) }
}

// followKind is the kind the probe's follow-up starts; undeclaredKind is one it
// does not name in FollowUpKinds.
const (
	followKind     = tasks.Kind("books.probe-follow-up")
	undeclaredKind = tasks.Kind("books.probe-undeclared")
)

func (f *probeFixer) FollowUpKinds() []tasks.Kind { return []tasks.Kind{followKind} }

func (f *probeFixer) AfterApply(ctx context.Context, start StartFollowUp, ids []string) (tasks.RunID, error) {
	f.note("after", ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.afterIDs, f.afterSeen = ids, true
	if f.afterErr != nil {
		return "", f.afterErr
	}
	_, f.undeclaredErr = start(undeclaredKind, nil)
	return start(followKind, ids)
}

// enqueueRun is a FakeRun that records the children it is asked for.
type enqueueRun struct {
	*taskstest.FakeRun
	kinds  []tasks.Kind
	params []any
}

func (r *enqueueRun) Enqueue(k tasks.Kind, params any, _ ...tasks.StartOption) (tasks.RunRef, error) {
	r.kinds, r.params = append(r.kinds, k), append(r.params, params)
	return tasks.RunRef{ID: "follow-1"}, nil
}

// The follow-up is a child of the apply run (RC.Enqueue), of a kind the
// fixer's kind declares; any other is refused before it reaches the executor.
func TestRepairsKinds_FollowUpIsADeclaredChildOfTheApply(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &probeFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	require.Equal(t, []tasks.Kind{followKind}, kt.k.common().Enqueues)
	require.Empty(t, newKit(t, s, &trimFixer{s: s}).k.common().Enqueues, "a fixer with no follow-up declares no child")
	// The kit cell runs Task bodies only: it names the declaration as one it did
	// not see enqueued, and the rest of this test is the pin that covers it.
	enqtest.AssertUnseen(t, enqtest.Check(t, kt.k.definition()), map[tasks.Kind][]tasks.Kind{kt.kind(): {followKind}})

	kt.plan(context.Background())
	host := &enqueueRun{FakeRun: taskstest.NewFakeRun(context.Background(), kt.kind())}
	require.NoError(t, kt.k.afterApply(tasks.NewRC(host), []string{"b2", "b1"}))
	require.Equal(t, []tasks.Kind{followKind}, host.kinds)
	require.Equal(t, []any{[]string{"b1", "b2"}}, host.params)
	require.ErrorContains(t, f.undeclaredErr, string(undeclaredKind))
}

func TestRepairsKinds_StoresScopeAndFollowUp(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &probeFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(context.Background())
	res := kt.apply(context.Background(), []string{"b2", "b1"})
	require.Equal(t, []string{"b1", "b2"}, res.Applied)

	for _, where := range []string{"plan", "replan", "apply", "begin", "after"} {
		require.True(t, f.storesAt[where], "the shell's stores are on the %s context", where)
	}
	for _, where := range []string{"replan", "apply", "after"} {
		require.True(t, f.scopedAt[where], "the ApplyScoped scope reaches %s", where)
	}
	require.False(t, f.scopedAt["plan"])
	require.EqualValues(t, 1, f.begun.Load(), "BeginApply runs once per run, not per row")
	require.False(t, f.dryBegin.Load())
	require.EqualValues(t, 1, f.ended.Load(), "the scope ends with the run")
	require.Equal(t, []string{"b1", "b2"}, f.afterIDs, "the follow-up gets the books of the applied rows, sorted")
}

func TestRepairsKinds_FollowUpErrorFailsNothingAndPreviewHasNone(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &probeFixer{trimFixer: &trimFixer{s: s}, afterErr: errors.New("queue full")}
	kt := newKit(t, s, f)
	kt.plan(context.Background())
	res := kt.apply(context.Background(), []string{"b1"})
	require.Equal(t, []string{"b1"}, res.Applied, "a failed follow-up fails no row")
	require.True(t, f.afterSeen)

	// Preview: no write run, so no follow-up and a dry BeginApply.
	f2 := &probeFixer{trimFixer: &trimFixer{s: s}}
	kt2 := newKit(t, s, f2)
	kt2.w.preview = true
	kt2.plan(context.Background())
	// The FakeRun is Live; drive a Preview run through a host override.
	pv := &modeRun{FakeRun: taskstest.NewFakeRun(context.Background(), kt2.kind()), mode: tasks.ModePreview}
	rc := tasks.NewRC(pv)
	_, err := kt2.k.runState(rc)
	require.NoError(t, err)
	require.True(t, f2.dryBegin.Load(), "a Preview run's scope is a dry one")
	require.NoError(t, kt2.k.afterApply(rc, []string{"b1"}))
	require.False(t, f2.afterSeen, "a Preview run starts no follow-up")
}

// modeRun is a FakeRun with another mode and an observable stand-down.
type modeRun struct {
	*taskstest.FakeRun
	mode      tasks.Mode
	standDown func(tasks.Key) (tasks.Hold, error)
	log       *slog.Logger // nil: the fake's
	touch     func()       // nil: nothing
}

func (r *modeRun) Touch() {
	if r.touch != nil {
		r.touch()
	}
}

func (r *modeRun) Log() *slog.Logger {
	if r.log != nil {
		return r.log
	}
	return r.FakeRun.Log()
}

func (r *modeRun) Mode() tasks.Mode { return r.mode }
func (r *modeRun) StandDown(k tasks.Key) (tasks.Hold, error) {
	if r.standDown == nil {
		return r.FakeRun.StandDown(k)
	}
	return r.standDown(k)
}

type recordedHold struct{ released atomic.Int64 }

func (h *recordedHold) Release() { h.released.Add(1) }

// Renew succeeds: this hold is never lost.
func (h *recordedHold) Renew() error { return nil }

func TestRepairsKinds_ApplyHoldsTheScanStandDown(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &trimFixer{s: s}
	kt := newKit(t, s, f)
	kt.k.deps.StandDownKey = "books.scan"
	kt.plan(context.Background())

	hold := &recordedHold{}
	var key atomic.Value
	run := &modeRun{FakeRun: taskstest.NewFakeRun(context.Background(), kt.kind()), mode: tasks.ModeLive,
		standDown: func(k tasks.Key) (tasks.Hold, error) { key.Store(k); return hold, nil }}
	rc := tasks.NewRC(run)
	rs, err := kt.k.runState(rc)
	require.NoError(t, err)
	require.Equal(t, tasks.Key("books.scan"), key.Load())
	require.EqualValues(t, 0, hold.released.Load())
	rs.release()
	rs.release()
	require.EqualValues(t, 1, hold.released.Load(), "released once, with the run state")

	// A stand-down the executor refuses fails the run's first row: no write
	// goes ahead of a scan that was not quiesced.
	refusing := &modeRun{FakeRun: taskstest.NewFakeRun(context.Background(), kt.kind()), mode: tasks.ModeLive,
		standDown: func(tasks.Key) (tasks.Hold, error) { return nil, errors.New("scan would not park") }}
	_, _, err = kt.k.load(tasks.NewRC(refusing), nil, "b1")
	require.ErrorContains(t, err, "scan would not park")

	// A NoScanStandDown fixer takes none, and its writer refuses every write.
	nf := &noStandDownFixer{trimFixer: &trimFixer{s: s}}
	nk := newKit(t, s, nf)
	nk.k.deps.StandDownKey = "books.scan"
	nk.plan(context.Background())
	nrun := &modeRun{FakeRun: taskstest.NewFakeRun(context.Background(), nk.kind()), mode: tasks.ModeLive,
		standDown: func(tasks.Key) (tasks.Hold, error) { t.Fatal("a NoScanStandDown fixer holds none"); return nil, nil }}
	nrs, err := nk.k.runState(tasks.NewRC(nrun))
	require.NoError(t, err)
	_, err = nrs.writer.Modify("b1", func(b *database.Book) error { b.Title = "x"; return nil })
	require.Error(t, err, "the writer refuses every write")
}

type noStandDownFixer struct{ *trimFixer }

func (f *noStandDownFixer) ID() string            { return "no-standdown" }
func (f *noStandDownFixer) NoScanStandDown() bool { return true }

func TestRepairsKinds_RunStateErrors(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &trimFixer{s: s}
	rc := taskstest.NewFakeRun(context.Background(), "books.repairs.trim-titles").RC()

	k := newKind(f, KindDeps{Guard: s, PlanRows: &fakePlanRows{}})
	_, err := k.runState(rc)
	require.ErrorContains(t, err, "no writer")

	k = newKind(f, KindDeps{Guard: s, PlanRows: &fakePlanRows{},
		NewWriter: func(context.Context, tasks.RunID, Fixer) (*Writer, error) { return nil, errors.New("store closed") }})
	_, err = k.runState(rc)
	require.ErrorContains(t, err, "store closed")

	k = newKind(f, KindDeps{Guard: s, PlanRows: &fakePlanRows{},
		NewWriter: func(context.Context, tasks.RunID, Fixer) (*Writer, error) { return nil, nil }})
	_, err = k.runState(rc)
	require.ErrorContains(t, err, "no writer")
}

// ---- concurrency ----

// pairFixer plans rows that share books, and records how many applies touch a
// book at once.
type pairFixer struct {
	*trimFixer
	mu       sync.Mutex
	inflight map[string]int
	maxSeen  atomic.Int64
	applies  atomic.Int64
}

func (f *pairFixer) ID() string { return "pairs" }

func (f *pairFixer) Plan(context.Context, json.RawMessage, Reporter) ([]Row, error) {
	var rows []Row
	for i := range 24 {
		// Row i names books i and i+1: neighbours overlap, so no two rows that
		// share a book may run at once.
		a, b := fmt.Sprintf("p%02d", i), fmt.Sprintf("p%02d", i+1)
		rows = append(rows, Row{RowID: fmt.Sprintf("row%02d", i), BookIDs: []string{a, b}, Title: "Pair", Risk: RiskLow,
			Fingerprint: "fp"})
	}
	return rows, nil
}

func (f *pairFixer) Replan(_ context.Context, _ json.RawMessage, planned Row, _ Reporter) (Row, error) {
	return planned, nil
}

func (f *pairFixer) Apply(_ context.Context, _ *Writer, fresh Row) error {
	f.mu.Lock()
	if f.inflight == nil {
		f.inflight = map[string]int{}
	}
	for _, b := range fresh.BookIDs {
		f.inflight[b]++
		if int64(f.inflight[b]) > f.maxSeen.Load() {
			f.maxSeen.Store(int64(f.inflight[b]))
		}
	}
	f.mu.Unlock()
	time.Sleep(2 * time.Millisecond)
	f.mu.Lock()
	for _, b := range fresh.BookIDs {
		f.inflight[b]--
	}
	f.mu.Unlock()
	f.applies.Add(1)
	return nil
}

func TestRepairsKinds_RowsSharingABookNeverApplyAtOnce(t *testing.T) {
	s := newMemStore()
	for i := 0; i <= 24; i++ {
		s.add(fmt.Sprintf("p%02d", i), "Pair", fmt.Sprintf("/lib/Bat/P%02d/p.m4b", i), nil)
	}
	f := &pairFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	rows := kt.plan(context.Background())
	require.Len(t, rows, 24)
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
		require.Empty(t, r.Subjects)
		planned, err := decodePlannedRow(r.ID, r.State)
		require.NoError(t, err)
		require.Len(t, planned.BookIDs, 2)
	}
	res := kt.apply(context.Background(), ids)
	require.Len(t, res.Applied, 24)
	require.EqualValues(t, 24, f.applies.Load())
	require.EqualValues(t, 1, f.maxSeen.Load(), "no book is written by two rows at once")
}

func TestRepairsKinds_ManyRowsApplyConcurrentlyUnderRace(t *testing.T) {
	s := newMemStore()
	for i := range 60 {
		s.add(fmt.Sprintf("c%02d", i), " Gotham ", fmt.Sprintf("/lib/Bat/C%02d/c.m4b", i), nil)
	}
	f := &trimFixer{s: s}
	kt := newKit(t, s, f)
	rows := kt.plan(context.Background())
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	res := kt.apply(context.Background(), ids)
	require.Len(t, res.Applied, 60)
	require.Empty(t, res.Failed)
	for _, id := range ids {
		require.Equal(t, "Gotham", s.title(id))
	}
	require.Len(t, sortedMarks(kt.w), 60)
}

// ---- definitions ----

func TestRepairsKinds_DefinitionShape(t *testing.T) {
	s := newMemStore()
	deps := KindDeps{Guard: s, Scopes: testScopes, Concurrency: 6}
	defs := Kinds([]Fixer{&trimFixer{s: s}, &scopedPermFixer{trimFixer: &trimFixer{s: s}}}, deps)
	require.Len(t, defs, 2)
	taskstest.Conformance(t, defs...)

	d := defs[0]
	require.Equal(t, tasks.Kind("books.repairs.trim-titles"), d.Kind())
	require.Equal(t, tasks.ShapeFixer, d.Shape())
	require.Empty(t, tasks.Problems(d))
	c := tasks.CommonOf(d)
	require.Equal(t, "Trim titles", c.Title)
	require.Equal(t, "test fixer", c.Help)
	require.Equal(t, ApplyConcurrencyKey, c.ConcurrencyKey)
	// A plan writes nothing (TestFixerPlans_WriteNothing measures each
	// fixer's), so its Preview runs claim only reads, on the plan key.
	require.True(t, c.Effects.IsPreviewReads())
	require.Equal(t, PlanConcurrencyKey, c.PreviewKey)
	require.Equal(t, PlanConcurrencyKey, tasks.PreviewKeyOf(d.Kind(), c))
	require.True(t, c.Approval.PlanRequired)
	require.Equal(t, tasks.ResumeContinue, c.Resume)
	require.Equal(t, 6*time.Hour, c.Timeout)
	require.Equal(t, []rbac.Permission{"books:edit"}, c.Perms.Start.Permissions())
	require.Equal(t, c.Perms.Start.Permissions(), c.Perms.Approve.Permissions())
	// Reading the plan rows needs the route's gate (library.view, HEAD's
	// route) AND what applying it does: HEAD passed both, and a live
	// definition decides before any stored snapshot, so a View of the fixer's
	// atoms alone lets a books:edit holder without library.view read the runs.
	require.Equal(t, append(slices.Clone(testRouteScopes), "books:edit"), c.Perms.View.Permissions(), "reading the plan rows needs the route gate and what applying it does")

	// A fixer that names a stronger permission gets every scope of it, for
	// starting, approving and reading.
	scoped := tasks.CommonOf(defs[1])
	want := []rbac.Permission{"core:users.manage", "core:roles.view"}
	require.Equal(t, want, scoped.Perms.Start.Permissions())
	require.Equal(t, want, scoped.Perms.Approve.Permissions())
	require.Equal(t, append(slices.Clone(testRouteScopes), want...), scoped.Perms.View.Permissions())
}

type scopedPermFixer struct{ *trimFixer }

func (f *scopedPermFixer) ID() string { return "admin-only" }
func (f *scopedPermFixer) RequiredPermissions() []auth.Permission {
	return []auth.Permission{auth.PermUsersManage}
}

// A permission the atom table does not know leaves the kind unregistrable, not
// open to everyone.
func TestRepairsKinds_UnresolvedPermissionFailsClosed(t *testing.T) {
	s := newMemStore()
	f := &unknownPermFixer{&trimFixer{s: s}}
	for name, deps := range map[string]KindDeps{
		"unknown atom": {Guard: s, Scopes: testScopes},
		"no resolver":  {Guard: s},
	} {
		defs := Kinds([]Fixer{f}, deps)
		probs := tasks.Problems(defs[0])
		require.NotEmpty(t, probs, name)
		require.ErrorContains(t, errors.Join(probs...), "Perms.Start", name)
	}
}

// A route gate the resolver does not know leaves the kind unregistrable too,
// not readable under the fixer's atoms alone (the rule that has no library.view
// in it).
func TestRepairsKinds_UnresolvedRouteGateFailsClosed(t *testing.T) {
	s := newMemStore()
	noGate := func(atom auth.Permission) ([]rbac.Permission, bool) {
		if atom == RouteGate {
			return nil, false
		}
		return testScopes(atom)
	}
	defs := Kinds([]Fixer{&trimFixer{s: s}}, KindDeps{Guard: s, Scopes: noGate})
	probs := tasks.Problems(defs[0])
	require.NotEmpty(t, probs)
	require.ErrorContains(t, errors.Join(probs...), "Perms.Start")
}

type unknownPermFixer struct{ *trimFixer }

func (f *unknownPermFixer) ID() string { return "unknown-perm" }
func (f *unknownPermFixer) RequiredPermissions() []auth.Permission {
	return []auth.Permission{"nobody.has.this"}
}

func TestRepairsKinds_RegistryKindsFollowTheLaneOrder(t *testing.T) {
	s := newMemStore()
	r := NewRegistry()
	require.NoError(t, r.Register(&trimFixer{s: s}))
	require.NoError(t, r.Register(&scopedPermFixer{trimFixer: &trimFixer{s: s}}))
	defs := r.Kinds(KindDeps{Guard: s, Scopes: testScopes})
	listed := r.List()
	require.Len(t, defs, len(listed))
	for i, f := range listed {
		require.Equal(t, tasks.Kind(KindPrefix+f.ID()), defs[i].Kind())
	}
}

func TestRepairsKinds_StoresRoundTripByType(t *testing.T) {
	type other struct{}
	ctx := WithStores(context.Background(), "shell")
	got, ok := StoresFrom[string](ctx)
	require.True(t, ok)
	require.Equal(t, "shell", got)
	_, ok = StoresFrom[other](ctx)
	require.False(t, ok, "another type's stores are absent, never converted")
	_, ok = StoresFrom[string](context.Background())
	require.False(t, ok)
	//lint:ignore SA1012 a nil context is the case under test
	_, ok = StoresFrom[string](nil)
	require.False(t, ok)
	var none fmt.Stringer
	_, ok = StoresFrom[fmt.Stringer](WithStores(context.Background(), none))
	require.False(t, ok, "a nil interface value carries nothing")
}

func TestRcReporter_RunAndItem(t *testing.T) {
	rc := taskstest.NewFakeRun(context.Background(), "books.repairs.trim-titles").RC()
	rep := newRCReporter(rc)
	require.NoError(t, rep.UpdateProgress(3, 10, "three of ten"))
	require.NoError(t, rep.UpdateProgress(4, 0, ""))
	require.NoError(t, rep.Log(0, "hello"))
	require.NotNil(t, rep.Logger())
	rep.SetCurrentItem("x")
	rep.TouchLiveness()

	crc := taskstest.NewFakeRun(context.Background(), "books.repairs.trim-titles").RC()
	_, err := tasks.RunItems(crc, tasks.Fixed(1, "test"), []int{1}, func(ic *tasks.ItemRC, _ int) error {
		item := newItemReporter(ic, "run-7")
		require.Equal(t, "run-7", item.OpID())
		require.NoError(t, item.UpdateProgress(1, 1, "ignored"))
		require.NoError(t, item.Log(0, "row log"))
		return nil
	})
	require.NoError(t, err)
}

// A re-plan that holds the row, with the same fingerprint, is not applied: the
// row is no longer applicable, whatever else it says.
type holdingFixer struct {
	*trimFixer
	hold atomic.Bool
}

func (f *holdingFixer) ID() string { return "holding" }
func (f *holdingFixer) Replan(ctx context.Context, p json.RawMessage, planned Row, rep Reporter) (Row, error) {
	r, err := f.trimFixer.Replan(ctx, p, planned, rep)
	if f.hold.Load() {
		r.Skipped, r.SkipReason = "now_held", "a hold appeared"
	}
	return r, err
}

func TestRepairsKinds_ReplanHoldWithSameFingerprintIsNotApplied(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &holdingFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(context.Background())
	f.hold.Store(true)
	res := kt.apply(context.Background(), []string{"b1"})
	require.Empty(t, res.Applied)
	require.Empty(t, kt.w.writes)
	require.Equal(t, " One ", s.title("b1"))
}

// The follow-up gets the books sorted and unique whatever order the rows were
// applied in.
func TestRepairsKinds_FollowUpBooksAreSortedAndUnique(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &probeFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	rows := kt.plan(context.Background())
	require.NotEmpty(t, rows)
	kt.rows.mu.Lock()
	// Two rows naming overlapping books.
	for id, books := range map[string][]string{"b2": {"b9", "b2"}, "b1": {"b1", "b9"}} {
		r := Row{RowID: id, BookIDs: books}
		mapped, err := PlanRowOf(r)
		require.NoError(t, err)
		kt.rows.rows[id] = mapped
	}
	kt.rows.mu.Unlock()
	rc := taskstest.NewFakeRun(context.Background(), kt.kind()).RC()
	require.NoError(t, kt.k.afterApply(rc, []string{"b2", "b1"}))
	require.Equal(t, []string{"b1", "b2", "b9"}, f.afterIDs)
}

func TestRepairsKinds_CandidatesAreSortedByRowID(t *testing.T) {
	s := newMemStore()
	for i := 20; i > 0; i-- {
		s.add(fmt.Sprintf("s%02d", i), " Alfred ", fmt.Sprintf("/lib/Bat/S%02d/s.m4b", i), nil)
	}
	kt := newKit(t, s, &trimFixer{s: s})
	rc := taskstest.NewFakeRun(context.Background(), kt.kind()).RC()
	src, err := kt.k.candidates(rc, nil)
	require.NoError(t, err)
	ids := make([]string, len(src.Items))
	for i, c := range src.Items {
		ids[i] = c.row.RowID
		require.Equal(t, c.row.RowID, src.Key(c))
	}
	require.True(t, slices.IsSorted(ids), "the plan's candidates are in row id order: %v", ids)
	require.Equal(t, tasks.Snapshot, src.Order)
}

// Every permission a fixer names must resolve: one that does not leaves the
// kind unregistrable even when the others do, so it is never gated by less
// than HEAD gates it.
type twoAtomFixer struct{ *trimFixer }

func (f *twoAtomFixer) ID() string { return "two-atoms" }
func (f *twoAtomFixer) RequiredPermissions() []auth.Permission {
	return []auth.Permission{auth.PermLibraryEditMetadata, "nobody.has.this"}
}

func TestRepairsKinds_OneUnresolvedPermissionAmongSeveralFailsClosed(t *testing.T) {
	s := newMemStore()
	defs := Kinds([]Fixer{&twoAtomFixer{&trimFixer{s: s}}}, KindDeps{Guard: s, Scopes: testScopes})
	require.NotEmpty(t, tasks.Problems(defs[0]))
}

// A refused run state is kept for the attempt that was refused: the build ran
// once, every row of the attempt gets the same error (the executor records one
// failure per row with it), the refusal is logged once, and the stand-down is
// not asked for again per row. A resumed attempt (a new context) builds again.
func TestRepairsKinds_RefusedRunStateIsKeptForTheAttempt(t *testing.T) {
	s := newMemStore()
	seed(s)
	var fail atomic.Bool
	fail.Store(true)
	var builds, standDowns atomic.Int64
	var standDownBusy atomic.Bool
	k := newKind(&trimFixer{s: s}, KindDeps{Guard: s, PlanRows: &fakePlanRows{},
		BindStores:   func(ctx context.Context) context.Context { return ctx },
		StandDownKey: "books.scan",
		NewWriter: func(context.Context, tasks.RunID, Fixer) (*Writer, error) {
			builds.Add(1)
			if fail.Load() {
				return nil, errors.New("store closed")
			}
			return NewWriter(s, s, "trim-titles", "bulk_update", "rp-"), nil
		}})
	var buf bytes.Buffer
	rcFor := func(ctx context.Context) *tasks.RC {
		run := &modeRun{FakeRun: taskstest.NewFakeRun(ctx, tasks.Kind(KindPrefix+"trim-titles")), mode: tasks.ModeLive,
			standDown: func(tasks.Key) (tasks.Hold, error) {
				standDowns.Add(1)
				if standDownBusy.Load() {
					return nil, errors.New("scan stand-down is busy")
				}
				return &recordedHold{}, nil
			},
			log: slog.New(slog.NewTextHandler(&buf, nil))}
		return tasks.NewRC(run)
	}

	first, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	rc := rcFor(first)
	// Ten rows of the attempt: every one gets the refusal, the build ran once.
	for range 10 {
		_, err := k.runState(rc)
		require.ErrorContains(t, err, "store closed")
	}
	require.EqualValues(t, 1, builds.Load(), "the refusal is built once for the attempt, not once per row")
	require.EqualValues(t, 1, strings.Count(buf.String(), "the apply run state was refused"), "and logged once")
	require.Contains(t, buf.String(), "store closed")

	// Even if the cause went away mid-attempt the attempt keeps its answer.
	fail.Store(false)
	_, err := k.runState(rc)
	require.ErrorContains(t, err, "store closed")
	require.EqualValues(t, 1, builds.Load())

	// A resumed attempt has its own context: it builds again and succeeds, and
	// the state is shared by every row of that attempt.
	cancelFirst()
	second, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()
	rc2 := rcFor(second)
	rs, err := k.runState(rc2)
	require.NoError(t, err, "a new attempt is not held to the refusal of the last one")
	require.NotNil(t, rs.writer)
	require.EqualValues(t, 2, builds.Load())
	again, err := k.runState(rc2)
	require.NoError(t, err)
	require.Same(t, rs, again)

	// A refusal that is the stand-down's own is asked for once per attempt, not
	// once per row.
	cancelSecond()
	standDownBusy.Store(true)
	before := standDowns.Load()
	third, cancelThird := context.WithCancel(context.Background())
	defer cancelThird()
	rc3 := rcFor(third)
	for range 10 {
		_, err := k.runState(rc3)
		require.ErrorContains(t, err, "scan stand-down is busy")
	}
	require.EqualValues(t, 1, standDowns.Load()-before, "the stand-down was asked for once, not once per row")

	// No slot outlives its attempt: ending the attempts removes the built state
	// and the refused one.
	cancelThird()
	require.Eventually(t, func() bool {
		n := 0
		k.runs.Range(func(_, _ any) bool { n++; return true })
		return n == 0
	}, 2*time.Second, 5*time.Millisecond, "no run slot is left behind")
}

// ---- refusals that fail closed ----

// countingFixer counts the calls that reach the fixer.
type countingFixer struct {
	*trimFixer
	plans, replans atomic.Int64
}

func (f *countingFixer) ID() string { return "counting" }
func (f *countingFixer) Plan(ctx context.Context, p json.RawMessage, rep Reporter) ([]Row, error) {
	f.plans.Add(1)
	return f.trimFixer.Plan(ctx, p, rep)
}
func (f *countingFixer) Replan(ctx context.Context, p json.RawMessage, planned Row, rep Reporter) (Row, error) {
	f.replans.Add(1)
	return f.trimFixer.Replan(ctx, p, planned, rep)
}

// A shell with no way to bind the fixer stores refuses a plan and an apply: the
// fixers would otherwise fall back to the legacy plugin's own stores and the
// native run would silently read and write through them.
func TestRepairsKinds_RefusesWithoutBindStores(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &countingFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(context.Background())
	plans := f.plans.Load()
	require.EqualValues(t, 1, plans)
	kt.k.deps.BindStores = nil

	_, err := kt.k.candidates(taskstest.NewFakeRun(context.Background(), kt.kind()).RC(), nil)
	require.ErrorContains(t, err, "no fixer stores to bind")
	require.EqualValues(t, plans, f.plans.Load(), "the fixer's Plan was not called")

	rc, hold := liveRC(context.Background(), kt.kind())
	_, _, err = kt.k.load(rc, nil, "b1")
	require.ErrorContains(t, err, "no fixer stores to bind")
	_, kept := kt.k.runs.Load(rc.RunID())
	require.False(t, kept, "no run state was built")
	require.EqualValues(t, 0, hold.released.Load())
	res := kt.apply(context.Background(), []string{"b1"})
	require.Empty(t, res.Applied)
	require.Len(t, res.Failed, 1)
	require.EqualValues(t, 0, f.replans.Load(), "the fixer's Replan was not called")
	require.Equal(t, " One ", s.title("b1"))

	// The follow-up is refused too: it would run the fixer on an unbound context.
	pf := &probeFixer{trimFixer: &trimFixer{s: s}}
	pk := newKit(t, s, pf)
	pk.k.deps.BindStores = nil
	require.ErrorContains(t, pk.k.afterApply(rc, []string{"b1"}), "no fixer stores to bind")
	require.False(t, pf.afterSeen)
}

// A live apply of a fixer that writes library rows without a scan stand-down
// key would run under a library scan: refused, with nothing written and no
// usable run state.
func TestRepairsKinds_LiveApplyRefusesWithoutStandDownKey(t *testing.T) {
	s := newMemStore()
	seed(s)
	kt := newKit(t, s, &trimFixer{s: s})
	kt.plan(context.Background())
	kt.k.deps.StandDownKey = ""

	// The live attempt gets its own context: the refusal is cached for the
	// attempt under the run's id, and a FakeRun's id is fixed per kind, so the
	// preview run below reuses that id. Ending this attempt first is what the
	// executor does between attempts; without it the preview would be answered
	// with this attempt's cached refusal.
	liveCtx, endAttempt := context.WithCancel(context.Background())
	defer endAttempt()
	rc, hold := liveRC(liveCtx, kt.kind())
	_, _, err := kt.k.load(rc, nil, "b1")
	require.ErrorContains(t, err, "no scan stand-down key")
	// The refusal is remembered for the attempt (TestRepairsKinds_RefusedRunStateIsKeptForTheAttempt)
	// but no run state came of it: nothing can apply, and nothing was held.
	require.Nil(t, kt.k.runStateOfRun(rc.RunID()), "a refused build leaves no usable run state")
	require.EqualValues(t, 0, hold.released.Load())

	res := kt.apply(context.Background(), []string{"b1", "b2"})
	require.Empty(t, res.Applied)
	require.Len(t, res.Failed, 2)
	require.Empty(t, kt.w.writes)
	require.Equal(t, " One ", s.title("b1"))

	// A NoScanStandDown fixer writes nothing a scan writes: no key needed.
	nk := newKit(t, s, &noStandDownFixer{trimFixer: &trimFixer{s: s}})
	nk.k.deps.StandDownKey = ""
	nrc, _ := liveRC(context.Background(), nk.kind())
	_, err = nk.k.runState(nrc)
	require.NoError(t, err)

	// A run that is not Live takes no stand-down, so none is needed.
	endAttempt()
	pv := &modeRun{FakeRun: taskstest.NewFakeRun(context.Background(), kt.kind()), mode: tasks.ModePreview}
	_, err = kt.k.runState(tasks.NewRC(pv))
	require.NoError(t, err)
}

// ---- the end of a run's state ----

// blockingFixer holds its Replan or its Apply (where) until released and counts
// the ends of its scope.
type blockingFixer struct {
	*trimFixer
	where      string // "replan" or "apply"
	entered    chan struct{}
	unblock    chan struct{}
	scopeEnded atomic.Int64
}

func (f *blockingFixer) ID() string { return "blocking" }
func (f *blockingFixer) BeginApply(ctx context.Context, _ bool) (context.Context, func()) {
	return ctx, func() { f.scopeEnded.Add(1) }
}
func (f *blockingFixer) Replan(ctx context.Context, p json.RawMessage, planned Row, rep Reporter) (Row, error) {
	if f.where == "replan" {
		close(f.entered)
		<-f.unblock
	}
	return f.trimFixer.Replan(ctx, p, planned, rep)
}
func (f *blockingFixer) Apply(ctx context.Context, w *Writer, fresh Row) error {
	if f.where == "apply" {
		close(f.entered)
		<-f.unblock
	}
	return f.trimFixer.Apply(ctx, w, fresh)
}

// A stopped run does not end its scope or let go of the scan stand-down while a
// worker is still inside Replan (Evaluate) or Apply: HEAD held both until
// RunApply returned.
func TestRepairsKinds_RunEndWaitsForRowsInFlight(t *testing.T) {
	for _, where := range []string{"replan", "apply"} {
		t.Run(where, func(t *testing.T) {
			s := newMemStore()
			seed(s)
			f := &blockingFixer{trimFixer: &trimFixer{s: s}, where: where, entered: make(chan struct{}), unblock: make(chan struct{})}
			kt := newKit(t, s, f)
			kt.plan(context.Background())
			rc, hold := liveRC(context.Background(), kt.kind())

			done := make(chan error, 1)
			go func() {
				_, err := tasks.RunItems(rc, tasks.Fixed(1, "test"), []string{"b1"}, func(ic *tasks.ItemRC, id string) error {
					c, ok, err := kt.k.load(rc, nil, id)
					if err != nil || !ok {
						return fmt.Errorf("load: %v %v", ok, err)
					}
					row, err := kt.k.evaluate(ic, nil, c)
					if err != nil {
						return err
					}
					return kt.k.apply(ic, kt.w, nil, row)
				})
				done <- err
			}()
			<-f.entered
			rs := kt.k.runStateOfRun(rc.RunID())
			require.NotNil(t, rs)

			rs.release() // what the run's context ending does
			require.EqualValues(t, 0, hold.released.Load(), "the stand-down is held while the row is in flight")
			require.EqualValues(t, 0, f.scopeEnded.Load(), "the scope is not ended under the row")
			_, ok := rs.enter()
			require.False(t, ok, "no new row starts once the state is ending")

			close(f.unblock)
			// The row that was inside Replan finds the run ended when it reaches
			// Apply and is refused; the row inside Apply finishes.
			err := <-done
			if where == "apply" {
				require.NoError(t, err)
			}
			require.EqualValues(t, 1, hold.released.Load(), "released when the last row left")
			require.EqualValues(t, 1, f.scopeEnded.Load())
			_, kept := kt.k.runs.Load(rc.RunID())
			require.False(t, kept)
			rs.release()
			require.EqualValues(t, 1, hold.released.Load(), "and only once")
		})
	}
}

// A resumed attempt of a run gets state of its own while the earlier attempt's
// state is still finishing: it neither inherits the old writer, fence and
// stand-down nor has its slot deleted when the old one ends.
func TestRepairsKinds_ResumedAttemptDoesNotReuseAPendingSlot(t *testing.T) {
	s := newMemStore()
	seed(s)
	kt := newKit(t, s, &trimFixer{s: s})
	kt.plan(context.Background())

	ctx1, cancel1 := context.WithCancel(context.Background())
	rc1, hold1 := liveRC(ctx1, kt.kind())
	rs1, err := kt.k.runState(rc1)
	require.NoError(t, err)
	leave, ok := rs1.enter() // a row still in flight when the attempt is cut off
	require.True(t, ok)
	cancel1()
	require.Eventually(t, func() bool {
		rs1.life.Lock()
		defer rs1.life.Unlock()
		return rs1.closing
	}, 2*time.Second, 5*time.Millisecond, "the attempt's end asks its state to end")

	rc2, hold2 := liveRC(context.Background(), kt.kind())
	require.Equal(t, rc1.RunID(), rc2.RunID(), "the same run, a later attempt")
	rs2, err := kt.k.runState(rc2)
	require.NoError(t, err)
	require.NotSame(t, rs1, rs2, "the pending slot is not reused")
	require.EqualValues(t, 0, hold1.released.Load())

	leave()
	require.EqualValues(t, 1, hold1.released.Load(), "the old state finished ending")
	require.EqualValues(t, 0, hold2.released.Load())
	again, err := kt.k.runState(rc2)
	require.NoError(t, err)
	require.Same(t, rs2, again, "and took the new attempt's slot with it")
}

// A plan op that cannot be read does not fail the run (a record's provenance is
// a label), but it is logged, and the writer's provenance names no plan.
func TestRepairsKinds_PlanOfErrorIsLogged(t *testing.T) {
	s := newMemStore()
	seed(s)
	kt := newKit(t, s, &trimFixer{s: s})
	kt.rows.planErr = errors.New("plan store down")
	var buf bytes.Buffer
	run := &modeRun{FakeRun: taskstest.NewFakeRun(context.Background(), kt.kind()), mode: tasks.ModeLive,
		standDown: func(tasks.Key) (tasks.Hold, error) { return &recordedHold{}, nil },
		log:       slog.New(slog.NewTextHandler(&buf, nil))}
	rs, err := kt.k.runState(tasks.NewRC(run))
	require.NoError(t, err)
	require.Empty(t, rs.writer.Provenance().PlanOpID)
	require.Contains(t, buf.String(), "the plan op of the apply was not read")
	require.Contains(t, buf.String(), "plan store down")

	// With the plan readable the writer names it.
	kt2 := newKit(t, s, &trimFixer{s: s})
	rc2, _ := liveRC(context.Background(), kt2.kind())
	rs2, err := kt2.k.runState(rc2)
	require.NoError(t, err)
	require.Equal(t, "plan-1", rs2.writer.Provenance().PlanOpID)
}

// ---- effects ----

// sharedFixer is a fixer whose Apply also fills a resource no book's lock
// covers.
type sharedFixer struct{ *trimFixer }

func (sharedFixer) Writes() []bookres.Resource { return []bookres.Resource{bookres.ProviderAnswers} }

// perItemFixer lists a per-item resource among its Writes, which must not make
// it kind-wide.
type perItemFixer struct{ *trimFixer }

func (perItemFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.Books, bookres.Operations, bookres.Operations}
}

func refsOf(rs ...bookres.Resource) []entity.Ref {
	out := make([]entity.Ref, 0, len(rs))
	for _, r := range rs {
		out = append(out, tasks.Res("books", string(r)))
	}
	return out
}

// Every fixer writes its rows' books through Writer.Modify (the store's
// ModifyBook), which stages the book's metadata_cache stale stamp and its
// ident: rows in the same batch: all three are per item, because the row's
// item holds those books. What the fixer's Writes lists is kind-wide, and
// nothing else is declared: a fixer that writes only its books conflicts with
// no run on anything else.
func TestRepairsKinds_EffectsAreThePerItemRowsAndTheFixersWrites(t *testing.T) {
	perItem := refsOf(bookres.Books, bookres.MetadataCache, bookres.Indexes)

	plain := fixerEffects(&trimFixer{s: newMemStore()})
	require.ElementsMatch(t, perItem, plain.WriteSet(), "a fixer that writes only its books declares only them")
	require.ElementsMatch(t, perItem, plain.PerItemSet())

	shared := fixerEffects(sharedFixer{&trimFixer{s: newMemStore()}})
	require.ElementsMatch(t, refsOf(bookres.Books, bookres.MetadataCache, bookres.Indexes, bookres.ProviderAnswers), shared.WriteSet())
	require.ElementsMatch(t, perItem, shared.PerItemSet(), "a shared write is never per item: no book's lock covers it")

	listed := fixerEffects(perItemFixer{&trimFixer{s: newMemStore()}})
	require.ElementsMatch(t, refsOf(bookres.Books, bookres.MetadataCache, bookres.Indexes, bookres.Operations), listed.WriteSet(),
		"a per-item resource in Writes stays per item, and a repeated one is declared once")
	require.ElementsMatch(t, perItem, listed.PerItemSet())
}

// Every store method a Writer method calls has a row: the shared tables'
// (internal/maintenance/resources, internal/books/writer) or, for the retire
// surface no converted kind calls, localStoreRows. A local row for a method
// the shared tables gained is a reconciliation waiting to happen: it fails
// here, so the day it moves there is a deletion.
func TestWriterMethodRows_EveryStoreMethodHasARow(t *testing.T) {
	shared := writer.SharedRows()
	for m, r := range writer.MetafetchApplyRows() {
		shared[m] = r
	}
	for m := range localStoreRows {
		_, dup := shared[m]
		require.False(t, dup, "%s has a row in the shared tables now; drop it from localStoreRows", m)
	}
	for wm, stores := range writerMethodStores {
		for _, s := range stores {
			_, inShared := shared[s]
			_, inLocal := localStoreRows[s]
			require.True(t, inShared || inLocal, "Writer.%s calls %s, which has no row", wm, s)
		}
		require.NotContains(t, writerMethodRows()[wm], bookres.Resource(""), wm)
	}
	// The journal is operations wherever a method journals.
	for _, m := range []string{"Journal", "Step", "JournalStep", "JournalSteps", "RecordChange", "SupersedeChanges",
		"RepointBookFile", "SetTrackNumber", "ClearBookFileITunesPath", "ClearBookITunesPath", "MoveBookFiles",
		"RetireVersion", "RehomeRetiredVersion", "ModifyCredits", "ModifyBookAndCredits", "LockFields", "SetUserState", "AddBookTag"} {
		require.Contains(t, writerMethodRows()[m], bookres.Operations, "%s journals", m)
	}
	// What each surface writes beyond the books, by its store methods' rows.
	beyond := func(m string) []bookres.Resource {
		var out []bookres.Resource
		for _, r := range writerMethodRows()[m] {
			if !slices.Contains(perItemResources, r) {
				out = append(out, r)
			}
		}
		return out
	}
	require.Empty(t, beyond("Modify"))
	require.Empty(t, beyond("Recompute"))
	require.Empty(t, beyond("SetPrimaryAuthor"), "the primary-author scalars are the book row (ModifyBook)")
	require.ElementsMatch(t, []bookres.Resource{bookres.BookFiles, bookres.Operations}, beyond("RepointBookFile"))
	require.ElementsMatch(t, []bookres.Resource{bookres.BookFiles, bookres.Operations}, beyond("MoveBookFiles"))
	require.ElementsMatch(t, []bookres.Resource{bookres.BookFiles, bookres.Operations}, beyond("RetireVersion"))
	require.ElementsMatch(t, []bookres.Resource{bookres.Authors, bookres.Operations}, beyond("ModifyCredits"))
	require.ElementsMatch(t, []bookres.Resource{bookres.Authors, bookres.Operations}, beyond("ModifyBookAndCredits"))
	require.ElementsMatch(t, []bookres.Resource{bookres.FieldStates, bookres.UserState, bookres.Operations}, beyond("LockFields"))
	require.ElementsMatch(t, []bookres.Resource{bookres.UserState, bookres.Operations}, beyond("SetUserState"))
	require.ElementsMatch(t, []bookres.Resource{bookres.Operations}, beyond("AddBookTag"))
}

// Every exported method of the Writer is either a write method in
// writerMethodStores (by the name its refusal check uses) or one that writes
// nothing. A new write method fails here until it has a row, so a fixer's
// declaration cannot miss what it writes.
func TestWriterMethodRows_EveryWriteMethodIsListed(t *testing.T) {
	notWrites := map[string]bool{
		"Beat": true, "LockWaiting": true, "Touch": true, "HistoryFailed": true, "HistoryRows": true,
		"Journaled": true, "JournaledValue": true, "JournalsInBatches": true, "OpID": true, "Provenance": true, "ProvenanceOf": true,
		"Writes": true, "WithCredits": true, "WithFieldStates": true, "WithJournal": true, "WithLiveness": true,
		"WithTags": true, "WithUserState": true,
	}
	checkedAs := map[string]string{"ModifyLive": "Modify", "SetPrimaryAuthorFrom": "SetPrimaryAuthor", "SetUserStateChecked": "SetUserState"}
	listed := map[string]bool{}
	for method := range reflect.TypeFor[*Writer]().Methods() {
		name := method.Name
		if notWrites[name] {
			continue
		}
		if as, ok := checkedAs[name]; ok {
			name = as
		}
		_, ok := writerMethodStores[name]
		require.True(t, ok, "Writer.%s writes and has no row in writerMethodStores", method.Name)
		listed[name] = true
	}
	for m := range writerMethodStores {
		require.True(t, listed[m], "writerMethodStores lists %s, which is no Writer method", m)
	}
}

// Writes implements Fixer: it writes nothing.
func (f *pairFixer) Writes() []bookres.Resource { return nil }
