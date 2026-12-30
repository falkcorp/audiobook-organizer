// file: internal/server/restore_points_test.go
// guid: b9cbde1e-cebd-4562-8151-d47cbcd09209

package server

import (
	"context"
	"encoding/json"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	deduphandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"
)

type runPoints struct {
	backup.RestorePoints
	taken, released []string
	refusal         error
}

func (p *runPoints) List(context.Context) ([]backup.Point, error) { return nil, nil }
func (p *runPoints) Take(_ context.Context, id, reason string) (backup.Point, error) {
	p.taken = append(p.taken, id)
	return backup.Point{Name: "before", RunID: id, Reason: reason}, p.refusal
}
func (p *runPoints) Release(_ context.Context, name string) error {
	p.released = append(p.released, name)
	return nil
}

type pointWriter struct {
	t7Writer
	probe   *batchApplyCtxProbe
	journal *string // the operation id the writer journals under
}

func (w pointWriter) Ready() error                                               { return nil }
func (w pointWriter) OpenBatchApply(context.Context) (batchApplyRun, error)      { return w.probe, nil }
func (w pointWriter) FlushActivityOp(string)                                     {}
func (w pointWriter) EmitActivityInfo(string, string, string, string, ...string) {}
func (w pointWriter) WriteBackBooks(_ context.Context, opID string, ids []string, _ bool, _ int, _ operations.ProgressReporter, done func(string)) error {
	*w.journal = opID
	for _, id := range ids {
		done(id)
	}
	return nil
}

type organizePointWriter struct {
	t7Writer
	rec     recordingOrganizeWriter
	journal *string
}

func (w *organizePointWriter) PerformOrganize(ctx context.Context, r *OrganizeRequest, l logger.Logger) (*organizer.Stats, error) {
	*w.journal = r.OperationID
	return w.rec.PerformOrganize(ctx, r, l)
}

func TestWriteRunRestorePoints(t *testing.T) {
	withBulkApplyCapServer(t, 100)
	s := &Server{dedupHandler: deduphandler.New(nil, nil, &database.EmbeddingStore{}, taskstart.Starter{}, nil, struct{ deduphandler.DedupEngine }{}, nil, nil)}
	deps := t7TestDeps(t)
	var journal string
	deps.NewWriter = func(rc *tasks.RC) t7Writer {
		if rc.Kind() == t7KindFor(libraryOrganizeOpID) {
			return &organizePointWriter{journal: &journal}
		}
		return pointWriter{probe: &batchApplyCtxProbe{seen: map[string][2]bool{}}, journal: &journal}
	}
	for _, tc := range []struct {
		d       tasks.Definition
		params  string
		refusal error
	}{
		{s.libraryOrganizeNative(deps, nil), `{}`, nil},
		{s.libraryOrganizeNative(deps, nil), `{}`, backup.ErrRestorePointSpace},
		{s.batchApplyNative(deps, nil), `{"book_ids":["a","b"],"write_back":true}`, nil},
		{s.bulkWriteBackNative(deps, nil), `{"book_ids":["a","b"]}`, nil},
		{s.dedupMergeJobNative(), `{"scope":"candidates"}`, nil},
	} {
		t.Run(string(tc.d.Kind()), func(t *testing.T) {
			p := &runPoints{refusal: tc.refusal}
			journal = ""
			s.SetRestorePoints(p)
			h := &renewHost{FakeRun: taskstest.NewFakeRun(context.Background(), tc.d.Kind())}
			_, task, _, _ := tc.d.(interface {
				ExecutorRunners() (func(json.RawMessage) (any, error), *tasks.TaskSpec[any, json.RawMessage], *tasks.BatchSpec[any, any, json.RawMessage], *tasks.FixerSpec[any, any])
			}).ExecutorRunners()
			raw, err := task.Run(tasks.NewRC(h), json.RawMessage(tc.params))
			require.NoError(t, err)
			require.Equal(t, []string{string(h.RunID())}, p.taken)
			if kind := tc.d.Kind(); kind == t7KindFor(libraryOrganizeOpID) || kind == t7KindFor(bulkWriteBackOpID) {
				require.Equal(t, string(h.RunID()), journal, "a run's changes are journaled under its own id")
			}
			if tc.refusal != nil {
				require.Empty(t, p.released)
				require.NotContains(t, string(raw), "restore_point")
				return
			}
			require.Equal(t, []string{"before"}, p.released)
			require.Contains(t, string(raw), `"restore_point":"before"`)
		})
	}
}

type scanPointClient struct {
	tasks.Client
	tasks.RunRecords
	parent *tasks.RC
}

func (c scanPointClient) Get(context.Context, tasks.RunID) (tasks.RunView, error) {
	return tasks.RunView{Parent: c.parent.RunID()}, nil
}
func (c scanPointClient) Checkpoint(_ context.Context, _ tasks.RunID, key string) ([]byte, bool, error) {
	var name string
	ok, err := c.parent.RestoreAs(key, &name)
	b, _ := json.Marshal(name)
	return b, ok, err
}

func TestScanRestorePointBatchesAndRestart(t *testing.T) {
	old := config.AppConfig.AutoOrganize
	config.AppConfig.AutoOrganize = true
	t.Cleanup(func() { config.AppConfig.AutoOrganize = old })
	for _, err := range []error{nil, backup.ErrRestorePointSpace} {
		points := &runPoints{refusal: err}
		parent := taskstest.NewFakeRun(context.Background(), t7KindFor(libraryScanOpID)).RC()
		s := &Server{restorePoints: points, taskClient: func() tasks.Client { return scanPointClient{parent: parent} }}
		deps := t7TestDeps(t)
		deps.NewWriter = func(*tasks.RC) t7Writer { return pointDiscovery{} }
		first, e := s.libraryScanRun(parent, parent.Kind(), deps, scanner.LibraryScanParams{})
		require.NoError(t, e)
		require.Empty(t, points.released)
		var point taskkit.PointHandle
		if err == nil {
			require.Equal(t, "before", first["restore_point"])
			point.Name = "before"
		}
		for i := 0; i < 50; i++ {
			child := taskstest.NewFakeRun(context.Background(), scanProcessKind)
			next := s.scanPoint(child.RC())
			require.Equal(t, point.Name, next.Name)
			var name string
			found, e := child.Restore(taskkit.PointCheckpoint, &name)
			require.NoError(t, e)
			require.True(t, found)
			resumed := taskstest.NewFakeRun(context.Background(), scanProcessKind)
			require.NoError(t, resumed.SetCheckpoint(taskkit.PointCheckpoint, name))
			point = taskkit.RunPoint(resumed.RC(), points, nil)
			require.Equal(t, next.Name, point.Name)
			parent = resumed.RC()
		}
		require.Len(t, points.taken, 1)
		require.Empty(t, points.released)
		s.store = drainedScan{}
		s.scanService = &scanner.ScanService{}
		require.NoError(t, parent.Checkpoint(scanner.PendingProgress{Done: 1, Finished: map[string]bool{"last": true}}))
		last := map[string]any{}
		require.NoError(t, s.runPending(parent, processParams{IDs: []string{"last"}}, last))
		require.Equal(t, first["restore_point"], last["restore_point"])
		if err == nil {
			require.Equal(t, []string{"before"}, points.released)
		} else {
			require.Empty(t, points.released)
		}
	}
}

// Simulate the last batch restarting after its final folder checkpoint,
// before the task has published its result or released the shared point.
type drainedScan struct {
	database.Store
	database.ScanPendingStore
}

func (drainedScan) ReclaimStaleScanPending(context.Context, func(string) bool) error { return nil }
func (drainedScan) CountScanPending(context.Context) (int, int, error)               { return 0, 0, nil }
func (drainedScan) ClaimScanPending(context.Context, []string, string) ([]database.ScanPending, error) {
	return nil, nil
}
func (drainedScan) ListScanPending(context.Context, string, string, int) ([]database.ScanPending, error) {
	return nil, nil
}

type pointDiscovery struct{ t7FakeWriter }

func (pointDiscovery) PerformFastScan(context.Context, *scanner.ScanRequest, logger.Logger) (scanner.FastScanResult, error) {
	return scanner.FastScanResult{PendingFolders: 50}, nil
}
