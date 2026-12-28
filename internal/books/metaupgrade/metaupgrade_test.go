// file: internal/books/metaupgrade/metaupgrade_test.go
// guid: 6e80510a-91e5-407b-a8cf-c873596cb2e4

package metaupgrade

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
)

const scanKey = tasks.Key("books.library.scan")

// fakeUpgrader records the sweeps it was asked for.
type fakeUpgrader struct {
	runs  int
	limit int
	err   error
	held  func() bool // whether the scan stand-down is held
	// ranHeld is whether it was when the sweep ran.
	ranHeld bool
}

func (u *fakeUpgrader) RunUpgrade(_ context.Context, limit int, progress operations.ProgressReporter) (*metabatch.UpgradeResult, error) {
	u.runs++
	u.limit = limit
	u.ranHeld = u.held != nil && u.held()
	_ = progress.UpdateProgress(1, 3, "sweep")
	return &metabatch.UpgradeResult{Checked: 3, Upgraded: 1}, u.err
}

func inputs(u Upgrader) Inputs {
	return Inputs{Upgrader: u, StandDownKey: scanKey, Schedules: func(tasks.Kind) *tasks.Schedule { return nil }}
}

func kindOf(t *testing.T, in Inputs) tasks.Definition {
	t.Helper()
	defs, err := BooksTaskLists(in)
	require.NoError(t, err)
	require.Len(t, defs, 1)
	require.Equal(t, Kind, defs[0].Kind())
	return defs[0]
}

type recordingHold struct{ released int }

func (h *recordingHold) Release()     { h.released++ }
func (h *recordingHold) Renew() error { return nil }

// host is a taskstest.FakeRun with the mode, writer and stand-down a test chooses.
type host struct {
	*taskstest.FakeRun
	mode     tasks.Mode
	w        tasks.Writer
	hold     *recordingHold
	standErr error
	standKey tasks.Key
	updates  []string
}

func (h *host) Mode() tasks.Mode                              { return h.mode }
func (h *host) Writer() tasks.Writer                          { return h.w }
func (h *host) ReportUpdate(_ int64, _ tasks.Total, m string) { h.updates = append(h.updates, m) }
func (h *host) StandDown(k tasks.Key) (tasks.Hold, error) {
	h.standKey = k
	if h.standErr != nil {
		return nil, h.standErr
	}
	h.hold = &recordingHold{}
	return h.hold, nil
}

func newHost(mode tasks.Mode, w tasks.Writer) *host {
	return &host{FakeRun: taskstest.NewFakeRun(context.Background(), Kind), mode: mode, w: w}
}

// runKind runs d's own Run, the function the executor would call.
func runKind(t *testing.T, d tasks.Definition, h *host, params string) error {
	t.Helper()
	r, ok := d.(interface {
		ExecutorRunners() (func(json.RawMessage) (any, error), *tasks.TaskSpec[any, json.RawMessage], *tasks.BatchSpec[any, any, json.RawMessage], *tasks.FixerSpec[any, any])
	})
	require.True(t, ok, "%T has no ExecutorRunners", d)
	decode, task, _, _ := r.ExecutorRunners()
	require.NotNil(t, task)
	p, err := decode(json.RawMessage(params))
	if err != nil {
		return err
	}
	_, err = task.Run(tasks.NewRC(h), p)
	return err
}

// TestKind_Declaration states the kind's metadata by hand; books'
// native_common.golden pins the rest.
func TestKind_Declaration(t *testing.T) {
	d := kindOf(t, inputs(&fakeUpgrader{}))
	taskstest.Conformance(t, d)
	require.Empty(t, tasks.Problems(d))

	c := tasks.CommonOf(d)
	settingsManage := rbac.AllOf("core:settings.manage", "books:settings.manage", "core:tasks.manage",
		"core:system.view", "core:system.manage", "core:library.manage", "core:library.browse", "core:integrations.manage")
	require.Equal(t, settingsManage, c.Perms.Start)
	require.Equal(t, settingsManage, c.Perms.Manage)
	require.Equal(t, 8*time.Hour, c.Timeout)
	require.Equal(t, tasks.ResumeFromZero, c.Resume, "the sweep keeps its own cursor")

	// The resources the sweep writes, traced call by call at upgradeWrites. A
	// narrower declaration refuses the sweep; a wider one is access it does not use.
	var got []string
	for _, ref := range c.Effects.WriteSet() {
		require.Equal(t, "books", string(ref.Module))
		got = append(got, string(ref.Kind))
	}
	require.ElementsMatch(t, []string{"authors", "book_files", "books", "field_states", "indexes",
		"metadata_cache", "operations", "provider_answers", "series"}, got)
}

func TestBooksTaskLists_MissingInputsRefuse(t *testing.T) {
	for name, mutate := range map[string]func(*Inputs){
		"Upgrader":     func(in *Inputs) { in.Upgrader = nil },
		"StandDownKey": func(in *Inputs) { in.StandDownKey = "" },
		"Schedules":    func(in *Inputs) { in.Schedules = nil },
	} {
		in := inputs(&fakeUpgrader{})
		mutate(&in)
		defs, err := BooksTaskLists(in)
		require.ErrorContains(t, err, name)
		require.Nil(t, defs)
	}
}

// A live run is one gated write the kind's Effects admit, made while the scan's
// stand-down is held; the hold is given back, also after an error.
func TestRun_SweepsOnceUnderTheScanStandDown(t *testing.T) {
	for name, sweepErr := range map[string]error{"success": nil, "sweep error": errors.New("bulk-apply cap exceeded")} {
		t.Run(name, func(t *testing.T) {
			up := &fakeUpgrader{err: sweepErr}
			d := kindOf(t, inputs(up))
			w := writertest.New(d, tasks.ModeLive)
			h := newHost(tasks.ModeLive, w)
			up.held = func() bool { return h.hold != nil && h.hold.released == 0 }

			err := runKind(t, d, h, `{}`)
			require.ErrorIs(t, err, sweepErr)
			require.NoError(t, w.RequireClean(), "the sweep's stamp is wider than the kind's declared Effects")
			require.Len(t, w.Writes(), 1)
			require.Equal(t, 1, up.runs)
			require.True(t, up.ranHeld)
			require.Zero(t, up.limit, "0 leaves the bound to the configured bulk-apply cap")
			require.Equal(t, scanKey, h.standKey)
			require.Equal(t, 1, h.hold.released)
			require.Contains(t, h.updates, "sweep", "the sweep's progress must reach the run")
		})
	}
}

func TestRun_Refusals(t *testing.T) {
	parked := errors.New("scan did not park")
	for name, tc := range map[string]struct {
		mode     tasks.Mode
		params   string
		standErr error
		noWriter bool
		want     string
	}{
		"a preview":                     {mode: tasks.ModePreview, params: `{}`, want: "preview not supported; start with mode live"},
		"dry_run in params":             {mode: tasks.ModeLive, params: `{"dry_run":true}`, want: "the run's mode comes from the start request"},
		"DRYRUN in params":              {mode: tasks.ModeLive, params: `{"DRYRUN":false}`, want: "the run's mode comes from the start request"},
		"params that are not an object": {mode: tasks.ModeLive, params: `[1]`, want: "decode params"},
		"a scan that does not park":     {mode: tasks.ModeLive, params: `{}`, standErr: parked, want: parked.Error()},
		"a run with no writer":          {mode: tasks.ModeLive, params: `{}`, noWriter: true, want: tasks.ErrOutsideEffects.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			up := &fakeUpgrader{}
			d := kindOf(t, inputs(up))
			h := newHost(tc.mode, writertest.New(d, tc.mode))
			h.standErr = tc.standErr
			if tc.noWriter {
				h.w = nil
			}
			require.ErrorContains(t, runKind(t, d, h, tc.params), tc.want)
			require.Zero(t, up.runs)
		})
	}
}
