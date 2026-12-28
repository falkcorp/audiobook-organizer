// file: internal/plugins/maintenance/repairs_run_test.go
// guid: 2b940e1c-c0ac-4014-a908-c6de1f562de0

package maintenance

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
	"github.com/falkcorp/mediacore/tasks"
)

// repairsDeps is what a repairs run of p reads for the framework's guards.
func (p *Plugin) repairsDeps(store OpsStore, series []database.Series) repairrun.Deps {
	return repairrun.Deps{Guard: store, Tags: repairsGuardTags(p.deps), Series: repairs.SeriesNamesFrom(series)}
}

// planRun runs the fixer's kind as a Preview over params.
func (p *Plugin) planRun(t *testing.T, fixerID string, params json.RawMessage) (*repairs.PlanResult, error) {
	t.Helper()
	f, ok := p.Repairs().Get(fixerID)
	require.True(t, ok, "fixer %s", fixerID)
	store := p.deps.OpsStore()
	series, err := store.GetAllSeries()
	require.NoError(t, err)
	return repairrun.Plan(t.Context(), f, params, p.repairsDeps(store, series))
}

// applyRun runs the fixer's kind Live over the rows rowIDs of plan, as run
// opID, with every write path the server gives a repairs Writer. A fixture
// with a scan controller has it asked for the stand-down and before every
// write (repairrun.Deps.Beat).
func (p *Plugin) applyRun(ctx context.Context, t *testing.T, fixerID string, plan *repairs.PlanResult, planOpID, opID string, rowIDs []string) (*repairs.ApplyResult, error) {
	t.Helper()
	f, ok := p.Repairs().Get(fixerID)
	require.True(t, ok, "fixer %s", fixerID)
	store := p.deps.OpsStore()
	series, err := store.GetAllSeries()
	require.NoError(t, err)
	d := p.repairsDeps(store, series)
	d.OpID = opID
	d.Writer = repairs.NewWriter(store, p.deps.VersionPrimaryStore(), f.ID(), "bulk_update", "repairs-").
		WithJournal(store, store, opID).WithCredits(store).WithFieldStates(store).WithTags(p.deps.BookTagWriter())
	if us := p.deps.UserReadStateStore(); us != nil {
		d.Writer.WithUserState(us)
	}
	if sd, ok := p.deps.(scanDeps); ok {
		d.StandDown = holdOf(sd.scan)
		d.Beat = func() bool { return sd.scan.RenewScanStandDown(opID) }
	}
	return repairrun.Apply(ctx, f, plan, planOpID, rowIDs, d)
}

// holdOf asks sd for the scan stand-down an apply holds.
func holdOf(sd *scriptedScan) func(tasks.Key) (tasks.Hold, error) {
	return func(tasks.Key) (tasks.Hold, error) {
		release, err := sd.AcquireScanStandDown(context.Background(), "apply", "test")
		if err != nil {
			return nil, err
		}
		return fakeHold(release), nil
	}
}

type fakeHold func()

func (h fakeHold) Release()   { h() }
func (fakeHold) Renew() error { return nil }

// logTo is a run logger that hands every line to rep.
func logTo(rep repairs.Reporter) *slog.Logger { return slog.New(reporterHandler{rep}) }

type reporterHandler struct{ rep repairs.Reporter }

func (reporterHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h reporterHandler) WithAttrs([]slog.Attr) slog.Handler     { return h }
func (h reporterHandler) WithGroup(string) slog.Handler          { return h }
func (h reporterHandler) Handle(_ context.Context, r slog.Record) error {
	var attrs []slog.Attr
	r.Attrs(func(a slog.Attr) bool { attrs = append(attrs, a); return true })
	return h.rep.Log(r.Level, r.Message, attrs...)
}

// plan is planStored with the in-memory Detail put back on the rows it
// returns, which reads the fixer's inputs a second time.
func (q *planOps) plan(t *testing.T, p *Plugin, fixerID, opID string, params any) *repairs.PlanResult {
	t.Helper()
	res := q.planStored(t, p, fixerID, opID, params)
	f, _ := p.Repairs().Get(fixerID)
	require.NoError(t, repairrun.AttachDetail(t.Context(), f, res))
	return res
}

// planStored runs a plan of fixerID as run opID and keeps it for apply.
func (q *planOps) planStored(t *testing.T, p *Plugin, fixerID, opID string, params any) *repairs.PlanResult {
	t.Helper()
	var raw json.RawMessage
	if params != nil {
		var err error
		raw, err = json.Marshal(params)
		require.NoError(t, err)
	}
	res, err := p.planRun(t, fixerID, raw)
	require.NoError(t, err)
	stored := roundTripPlan(t, res)
	data, err := json.Marshal(res)
	require.NoError(t, err)
	s := string(data)
	q.mu.Lock()
	q.rows[opID] = &database.OperationV2Row{ID: opID, DefID: repairs.PlanOpID, Status: "completed", ResultData: &s}
	if q.plans == nil {
		q.plans = map[string]*repairs.PlanResult{}
	}
	q.plans[opID] = &stored
	q.mu.Unlock()
	return res
}

// apply runs an apply of the rows rowIDs of the plan planOpID as run opID.
func (q *planOps) apply(t *testing.T, p *Plugin, fixerID, planOpID, opID string, rowIDs []string) (*repairs.ApplyResult, error) {
	t.Helper()
	return p.applyRun(t.Context(), t, fixerID, q.stored(t, planOpID), planOpID, opID, rowIDs)
}

// stored is the plan of run opID as it reads back from the store.
func (q *planOps) stored(t *testing.T, opID string) *repairs.PlanResult {
	t.Helper()
	q.mu.Lock()
	defer q.mu.Unlock()
	require.NotNil(t, q.plans[opID], "plan %s", opID)
	return q.plans[opID]
}
