// file: internal/plugins/maintenance/version_group_primary_fixer_test.go
// guid: 7b2d9e46-0c81-4a37-b5f9-1e6c3a8d4f20

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbtest "github.com/falkcorp/audiobook-organizer/internal/books/store/storetest"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// ---- fakes ----

// scriptedScan is a scan controller: a scan is "running" until an acquire
// succeeds (it is then paused) and resumes on release. failAcquires acquires
// fail first; renewsLeft (-1 = unlimited) counts successful renewals.
type scriptedScan struct {
	mu                  sync.Mutex
	failAcquires        int
	acquires, releases  int
	renewsLeft          int
	running, pausedByUs bool
	// renews counts every renewal call. ttl > 0 adds the registry's expiry
	// rule on top: a renewal later than ttl after the previous one (or the
	// acquire) fails, and the holder stays lost.
	//
	// The lease clock (now) is NOT the wall clock: it moves only when a test
	// calls advanceAfterRenewal. A wall-clock ttl short enough to test with
	// (400ms) also bounded every gap between two writes of the row under
	// test, and a slow CI runner took longer than that over one store write,
	// so the lease "lapsed" in a place the test was not about.
	renews  int
	ttl     time.Duration
	now     time.Time
	expires time.Time
	lapsed  bool
	// advancedAt is renews as of the last advanceAfterRenewal.
	advancedAt int
	// failWhen, when non-nil, is asked on every renewal (under mu, so it must
	// not call back into the scan): true refuses that renewal. It lets a test
	// lose the lease at a beat it identifies by library state instead of by
	// counting renewals, which drifts whenever a fixer gains or loses a beat.
	failWhen func() bool
	// afterRenew, when non-nil, runs after every renewal (outside mu, on the
	// renewing goroutine) with the renewal's running count. Set both fields
	// before the apply starts.
	afterRenew func(n int)
}

// advanceAfterRenewal moves the lease clock forward by d if the holder has
// renewed since the clock last moved, and reports whether it did. Checking
// and moving under one lock is what makes a d below ttl safe for a holder
// that keeps renewing: the renewal counted here stamped its expiry at the
// current clock, so the lease still has ttl-d left after the move. A holder
// that stops renewing stops the clock too; the caller sees false.
func (s *scriptedScan) advanceAfterRenewal(d time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.renews == s.advancedAt {
		return false
	}
	s.advancedAt = s.renews
	s.now = s.now.Add(d)
	return true
}

func (s *scriptedScan) AcquireScanStandDown(_ context.Context, holder, _ string) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acquires++
	if holder == "" {
		return nil, errors.New("empty holder")
	}
	if s.failAcquires > 0 {
		s.failAcquires--
		return nil, errors.New("scan stand-down: scan did not park within 60s")
	}
	if s.running {
		s.running, s.pausedByUs = false, true
	}
	if s.ttl > 0 {
		s.expires = s.now.Add(s.ttl)
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.releases++
		if s.pausedByUs {
			s.running = true
		}
	}, nil
}

func (s *scriptedScan) RenewScanStandDown(h string) bool {
	ok, n := s.renew(h)
	if s.afterRenew != nil {
		s.afterRenew(n)
	}
	return ok
}

func (s *scriptedScan) renew(string) (bool, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ok := s.renewLocked()
	return ok, s.renews
}

func (s *scriptedScan) renewLocked() bool {
	s.renews++
	if s.failWhen != nil && s.failWhen() {
		return false
	}
	if s.ttl > 0 {
		if s.lapsed || s.now.After(s.expires) {
			s.lapsed = true
			return false
		}
		s.expires = s.now.Add(s.ttl)
	}
	if s.renewsLeft < 0 {
		return true
	}
	if s.renewsLeft == 0 {
		return false
	}
	s.renewsLeft--
	return true
}

func (s *scriptedScan) ScanStandDownValid(string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewsLeft != 0
}

// planOps serves stored op rows to repairs.apply.
type planOps struct {
	// MemOpRows is the plan row store: a plan's rows live beside its op row.
	*dbtest.MemOpRows
	mu   sync.Mutex
	rows map[string]*database.OperationV2Row
}

func (q *planOps) ListActiveOperationsV2() ([]database.OperationV2Row, error) { return nil, nil }
func (q *planOps) GetOperationV2(id string) (*database.OperationV2Row, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.rows[id], nil
}

// scanDeps is fakeDeps with a scripted scan controller and a plan store.
type scanDeps struct {
	fakeDeps
	scan *scriptedScan
	ops  *planOps
}

func (d scanDeps) AcquireScanStandDown(ctx context.Context, h, r string) (func(), error) {
	return d.scan.AcquireScanStandDown(ctx, h, r)
}
func (d scanDeps) RenewScanStandDown(h string) bool { return d.scan.RenewScanStandDown(h) }
func (d scanDeps) ScanStandDownValid(h string) bool { return d.scan.ScanStandDownValid(h) }
func (d scanDeps) OperationQueueStore() OpQueueReader {
	if d.ops != nil {
		return d.ops
	}
	return d.fakeDeps.OperationQueueStore()
}

type repairsOpReporter struct {
	fakeReporter
	id     string
	mu     sync.Mutex
	result any
}

func (r *repairsOpReporter) OpID() string { return r.id }
func (r *repairsOpReporter) SetResult(v any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.result = v
	return nil
}

// noWait is the stand-down wait every fixture test uses: no sleeping, and no
// ticker renewals while a row waits for a process-wide lock. LockWaiting's
// 30s default tick would fire whenever a parallel test holds the merge lock
// for longer than that on a slow runner, and each tick is one more lease
// renewal than the test scripted: the tests that spend an exact renewal
// budget (renewsLeft = N) then had the lease refused N ticks early. A test
// that wants the ticker sets LockRenewEvery on its own copy
// (holdMergeLockPastTheLease does).
var noWait = repairs.WaitOptions{
	Sleep:          func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	LockRenewEvery: 24 * time.Hour,
}

func (f *vgRepairFixture) plugin(deps ServerDeps) *Plugin {
	return &Plugin{deps: deps, standDownWait: noWait}
}

// withRoot points config.AppConfig.RootDir at the fixture root for the
// fixer, which reads it the way the op's Run does.
func withRoot(t *testing.T, root string) {
	t.Helper()
	old := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(old) }) })
}

// stubFixerProbe makes the fixer's ffprobe the fixture's stub.
func (f *vgRepairFixture) fixer(p *Plugin) *vgPrimaryFixer {
	fx := newVGPrimaryFixer(p)
	fx.probe = f.probe
	return fx
}

// ---- adapter == op ----

type vgPlanView struct {
	kind, winner, demoted, fills string
}

// TestVGPrimaryFixer_PlanMatchesTheOpDryRun is the no-duplication proof: on
// the same fixture, every group the op's dry run reports appears as one row
// with the same decision, winner, demotions and carried fields.
func TestVGPrimaryFixer_PlanMatchesTheOpDryRun(t *testing.T) {
	f := newVGRepairFixture(t)
	f.seed(t)
	withRoot(t, f.root)
	rep, err := f.run(t, fakeDeps{store: f.s}, vgPrimaryRepairParams{})
	require.NoError(t, err)

	p := f.plugin(fakeDeps{store: f.s})
	rows, err := f.fixer(p).Plan(context.Background(), nil, &opIDReporter{id: "op-plan"})
	require.NoError(t, err)
	require.Len(t, rows, len(rep.Groups))

	fromOp := map[string]vgPlanView{}
	for i := range rep.Groups {
		g := &rep.Groups[i]
		fromOp[g.GroupID] = viewOf(g)
	}
	for _, r := range rows {
		require.Nil(t, r.Detail, "a stored plan row carries no in-memory detail")
		op := fromOp[r.RowID]
		require.NotEmpty(t, r.Fingerprint)
		if !vgWritable(op.kind) {
			require.False(t, r.Applicable(), "group %s", r.RowID)
			continue
		}
		require.True(t, r.Applicable(), "group %s", r.RowID)
		require.Equal(t, op.kind, r.Proposed["decision"], "group %s", r.RowID)
		require.Equal(t, op.winner, r.Proposed["primary"], "group %s", r.RowID)
		require.Equal(t, op.demoted, strings.ReplaceAll(r.Proposed["demote"], ", ", ","), "group %s", r.RowID)
		var fillFields []string
		for kv := range strings.SplitSeq(op.fills, ";") {
			if kv != "" {
				fillFields = append(fillFields, strings.SplitN(kv, "=", 2)[0])
			}
		}
		var rowFill []string
		for k, v := range r.Proposed {
			if strings.HasPrefix(k, "fill_from_") {
				rowFill = strings.Split(v, ", ")
			}
		}
		require.ElementsMatch(t, fillFields, rowFill, "group %s", r.RowID)
	}
	// Replan reproduces the stored fingerprint on unchanged state.
	for _, r := range rows {
		fresh, err := f.fixer(p).Replan(context.Background(), nil, r, &opIDReporter{id: "op-plan"})
		require.NoError(t, err)
		require.Equal(t, r.Fingerprint, fresh.Fingerprint, "group %s", r.RowID)
	}

	byID := map[string]repairs.Row{}
	for _, r := range rows {
		byID[r.RowID] = r
	}
	double := byID["vg-double"]
	require.Equal(t, []string{"A", "B", "C"}, double.BookIDs, "every live member, not only the changed ones")
	require.Equal(t, "A", double.Proposed["primary"])
	require.Equal(t, "B, C", double.Proposed["demote"])
	require.Equal(t, "description, publisher, asin", double.Proposed["fill_from_B"])
	require.Equal(t, "A, B", double.Current["primaries"])
	require.Equal(t, repairs.RiskReview, double.Risk, "carried fields make it a review row")
	require.Equal(t, "Book A", double.Title)
	held := byID["vg-held"]
	require.False(t, held.Applicable())
}

func viewOf(g *vgRepairGroupReport) vgPlanView {
	v := vgPlanView{kind: g.Kind, winner: g.WinnerID, demoted: strings.Join(g.DemotedIDs, ",")}
	if g.CarryOver != nil {
		var fs []string
		for _, fl := range g.CarryOver.Fills {
			fs = append(fs, fl.Field+"="+fl.Value)
		}
		sort.Strings(fs)
		v.fills = strings.Join(fs, ";")
	}
	return v
}

// ---- through the framework ops ----

func runPlanOp(t *testing.T, p *Plugin, ops *planOps, opID string) *repairs.PlanResult {
	t.Helper()
	params, err := json.Marshal(repairs.PlanParams{FixerID: vgPrimaryFixerID})
	require.NoError(t, err)
	rep := &repairsOpReporter{id: opID}
	require.NoError(t, p.runRepairsPlan(context.Background(), params, rep))
	res, ok := rep.result.(*repairs.PlanResult)
	require.True(t, ok)
	data, err := json.Marshal(res)
	require.NoError(t, err)
	s := string(data)
	ops.mu.Lock()
	ops.rows[opID] = &database.OperationV2Row{ID: opID, DefID: repairs.PlanOpID, Status: "completed", ResultData: &s}
	ops.mu.Unlock()
	return res
}

func runApplyOp(t *testing.T, p *Plugin, planOpID string, rowIDs []string, dryRun *bool) (*repairs.ApplyResult, error) {
	t.Helper()
	params, err := json.Marshal(repairs.ApplyParams{FixerID: vgPrimaryFixerID, PlanOpID: planOpID, RowIDs: rowIDs, DryRun: dryRun})
	require.NoError(t, err)
	rep := &repairsOpReporter{id: "op-apply"}
	runErr := p.runRepairsApply(context.Background(), params, rep)
	res, _ := rep.result.(*repairs.ApplyResult)
	return res, runErr
}

func newRepairsFixture(t *testing.T, scan *scriptedScan) (*vgRepairFixture, *Plugin, *planOps) {
	t.Helper()
	f := newVGRepairFixture(t)
	f.seed(t)
	withRoot(t, f.root)
	ops := &planOps{MemOpRows: dbtest.NewMemOpRows(), rows: map[string]*database.OperationV2Row{}}
	p := f.plugin(scanDeps{store: f.s, scan: scan, ops: ops})
	fx := p.Repairs()
	vf, _ := fx.Get(vgPrimaryFixerID)
	vf.(*vgPrimaryFixer).probe = f.probe
	return f, p, ops
}

func TestRepairsOps_ApplyWritesThroughTheOpWriterWithHistory(t *testing.T) {
	scan := &scriptedScan{renewsLeft: -1, running: true}
	f, p, ops := newRepairsFixture(t, scan)
	plan := runPlanOp(t, p, ops, "op-plan")
	require.Equal(t, 2, plan.Total)
	require.Equal(t, 1, plan.Applicable)

	// Omitted mode is a preview: nothing written, no stand-down.
	res, err := runApplyOp(t, p, "op-plan", []string{"vg-double"}, nil)
	require.NoError(t, err)
	require.True(t, res.DryRun)
	require.Equal(t, 1, res.ByOutcome[repairs.OutcomeWouldApply])
	require.Zero(t, scan.acquires)
	require.Equal(t, "true", f.flag(t, "B"))

	no := false
	res, err = runApplyOp(t, p, "op-plan", []string{"vg-double", "vg-held"}, &no)
	require.NoError(t, err, "a running scan is paused, not a refusal")
	require.Equal(t, 1, res.Applied)
	require.Equal(t, 1, res.ByOutcome[repairs.OutcomeNotApplicable])
	require.True(t, scan.pausedByUs)
	require.Equal(t, 1, scan.releases)
	require.True(t, scan.running, "the scan resumes after the apply")

	require.Equal(t, "true", f.flag(t, "A"))
	require.Equal(t, "false", f.flag(t, "B"))
	require.Equal(t, "false", f.flag(t, "C"))
	require.Equal(t, "true", f.flag(t, "S"), "held group untouched")
	a, err := f.s.GetBookByID("A")
	require.NoError(t, err)
	require.Equal(t, "donor description", *a.Description)
	require.Equal(t, "Keep", *a.Narrator)

	// This fixer journals no operation change, so its batches carry no
	// apply_op_journaled marker: "undo last apply" must keep working on them.
	fieldRows := func(book string) (rows []database.MetadataChangeRecord, markers int) {
		hist, err := f.s.GetBookChangeHistory(book, 100)
		require.NoError(t, err)
		for _, h := range hist {
			if h.ChangeType == repairs.ChangeTypeApplyOpJournaled {
				markers++
				continue
			}
			rows = append(rows, h)
		}
		return rows, markers
	}
	hist, markers := fieldRows("B")
	require.Len(t, hist, 1)
	require.Zero(t, markers)
	require.Equal(t, "is_primary_version", hist[0].Field)
	require.Equal(t, vgPrimaryFixerID, hist[0].Source)
	require.True(t, strings.HasPrefix(hist[0].BatchID, "repairs-"))
	histA, markers := fieldRows("A")
	require.Len(t, histA, 3, "one row per carried field")
	require.Zero(t, markers)
	// A: 3 carried fields; B: flag true→false; C: flag nil→false.
	require.Equal(t, 5, res.HistoryRows)

	// Per-book undo of the Repairs apply works (the batch is not marked).
	undone, err := metafetch.NewService(f.s).UndoLastApply("B")
	require.NoError(t, err)
	require.NotEmpty(t, undone.Reverted)
	require.Equal(t, "true", f.flag(t, "B"), "B's flag is back")
}

func TestRepairsOps_ApplyRefusesAGroupChangedSincePlan(t *testing.T) {
	f, p, ops := newRepairsFixture(t, &scriptedScan{renewsLeft: -1})
	runPlanOp(t, p, ops, "op-plan")
	// Another writer fixes B's flag after the plan.
	_, err := f.s.ModifyBook("B", func(b *database.Book) error {
		v := false
		b.IsPrimaryVersion = &v
		return nil
	})
	require.NoError(t, err)
	no := false
	res, err := runApplyOp(t, p, "op-plan", []string{"vg-double"}, &no)
	require.NoError(t, err)
	require.Equal(t, 1, res.ChangedSincePlan)
	require.Zero(t, res.Applied)
	require.Equal(t, "nil", f.flag(t, "C"), "nothing written for the changed group")
	hist, err := f.s.GetBookChangeHistory("A", 100)
	require.NoError(t, err)
	require.Empty(t, hist)
}

func TestRepairsOps_AcquireFailureWaitsThenApplies(t *testing.T) {
	scan := &scriptedScan{renewsLeft: -1, running: true, failAcquires: 3}
	f, p, ops := newRepairsFixture(t, scan)
	runPlanOp(t, p, ops, "op-plan")
	no := false
	res, err := runApplyOp(t, p, "op-plan", []string{"vg-double"}, &no)
	require.NoError(t, err)
	require.Equal(t, 4, scan.acquires, "three failed attempts, then the one that held")
	require.Equal(t, 1, res.Applied)
	require.Equal(t, "false", f.flag(t, "B"))
}

func TestRepairsOps_LeaseLapseAbortsAndPersistsTheReport(t *testing.T) {
	scan := &scriptedScan{renewsLeft: 0}
	f, p, ops := newRepairsFixture(t, scan)
	runPlanOp(t, p, ops, "op-plan")
	no := false
	res, err := runApplyOp(t, p, "op-plan", []string{"vg-double"}, &no)
	require.ErrorIs(t, err, repairs.ErrStandDownLost)
	require.NotNil(t, res, "the per-row report is persisted before the abort returns")
	require.Equal(t, 1, res.ByOutcome[repairs.OutcomeAborted])
	require.Equal(t, "true", f.flag(t, "B"))
}

func TestRepairsOps_PlanRunsDuringAScanWithNoStandDown(t *testing.T) {
	scan := &scriptedScan{renewsLeft: -1, running: true}
	_, p, ops := newRepairsFixture(t, scan)
	runPlanOp(t, p, ops, "op-plan")
	require.Zero(t, scan.acquires)
	require.True(t, scan.running)
}

// ---- the old op's stand-down retrofit ----

func TestVGPrimaryRepair_ApplyPausesARunningScanInsteadOfRefusing(t *testing.T) {
	f := newVGRepairFixture(t)
	f.seed(t)
	scan := &scriptedScan{renewsLeft: -1, running: true, failAcquires: 2}
	p := f.plugin(scanDeps{store: f.s, scan: scan})
	rep, err := p.versionGroupPrimaryRepair(context.Background(), p.deps, vgPrimaryRepairParams{
		Apply: true, GroupIDs: []string{"vg-double"},
	}, f.root, f.probe, &opIDReporter{id: "op-vgpr"})
	require.NoError(t, err)
	require.Equal(t, 1, rep.Applied)
	require.Equal(t, 3, scan.acquires, "an acquire failure is waited out, not a refusal")
	require.True(t, scan.pausedByUs)
	require.True(t, scan.running, "resumed on release")
}

func TestVGPrimaryRepair_LeaseLapseAborts(t *testing.T) {
	f := newVGRepairFixture(t)
	f.seed(t)
	scan := &scriptedScan{renewsLeft: 0}
	p := f.plugin(scanDeps{store: f.s, scan: scan})
	rep, err := p.versionGroupPrimaryRepair(context.Background(), p.deps, vgPrimaryRepairParams{
		Apply: true, GroupIDs: []string{"vg-double"},
	}, f.root, f.probe, &opIDReporter{id: "op-vgpr"})
	require.ErrorIs(t, err, errVGRepairStandDownLost)
	require.NotEmpty(t, rep.Aborted)
	require.Equal(t, "true", f.flag(t, "B"))
}
