// file: internal/maintenance/jobs/kinds_native_test.go
// guid: e2745473-88af-4f8a-a81d-54e5e9a3b2d2

package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/jobs"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nativeKind returns the native definition of job id built by jobs.Kinds.
func nativeKind(t *testing.T, defs []tasks.Definition, id string) tasks.Definition {
	t.Helper()
	for _, d := range defs {
		if d.Kind() == tasks.Kind("books.maintenance."+id) {
			return d
		}
	}
	t.Fatalf("no native kind for %s", id)
	return nil
}

// runNative runs d's own Run with the params the executor would decode.
func runNative(t *testing.T, d tasks.Definition, rc *tasks.RC, params string) (json.RawMessage, error) {
	t.Helper()
	r, ok := d.(interface {
		ExecutorRunners() (func(json.RawMessage) (any, error), *tasks.TaskSpec[any, json.RawMessage], *tasks.BatchSpec[any, any, json.RawMessage], *tasks.FixerSpec[any, any])
	})
	require.True(t, ok, "%T has no ExecutorRunners", d)
	decode, task, _, _ := r.ExecutorRunners()
	require.NotNil(t, task)
	var raw json.RawMessage
	if params != "" {
		raw = json.RawMessage(params)
	}
	p, err := decode(raw)
	require.NoError(t, err)
	return task.Run(rc, p)
}

// logHost is a FakeRun that records the run log.
type logHost struct {
	*taskstest.FakeRun
	mu   sync.Mutex
	logs []string
}

type logHandler struct{ h *logHost }

func (l logHandler) Enabled(context.Context, slog.Level) bool { return true }
func (l logHandler) Handle(_ context.Context, r slog.Record) error {
	l.h.mu.Lock()
	l.h.logs = append(l.h.logs, r.Message)
	l.h.mu.Unlock()
	return nil
}
func (l logHandler) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l logHandler) WithGroup(string) slog.Handler      { return l }

func (h *logHost) Log() *slog.Logger { return slog.New(logHandler{h}) }

func newLogHost(kind tasks.Kind) (*logHost, *tasks.RC) {
	h := &logHost{FakeRun: taskstest.NewFakeRun(context.Background(), kind)}
	return h, tasks.NewRC(h)
}

func (h *logHost) joined() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.logs, "\n")
}

// headCheckpoint is the bytes HEAD's operations.SaveCheckpoint wrote to the
// legacy state family (the side-records step moves them to books.state): the
// bytes the native Restore must decode.
func headCheckpoint(t *testing.T, opType, phase string, idx, total int) []byte {
	t.Helper()
	data, err := json.Marshal(operations.OperationState{OperationID: "run-1", Type: opType, Phase: phase,
		PhaseIndex: idx, PhaseTotal: total, Status: "running", UpdatedAt: time.Now()})
	require.NoError(t, err)
	return data
}

// markerStore is a MockStore that also carries recompute-book-aggregates'
// backfill sentinel.
type markerStore struct {
	*database.MockStore
}

func (markerStore) IsBookAggregatesBackfillDone() bool    { return false }
func (markerStore) MarkBookAggregatesBackfillDone() error { return nil }

func newRecomputeStore(ids []string) (markerStore, *[]string, *[]string) {
	var mu sync.Mutex
	var recomputed, saves []string
	var state []byte
	m := &database.MockStore{
		ListBookIDsFunc: func() ([]string, error) { return ids, nil },
		RecomputeBookAggregatesFunc: func(id string) error {
			mu.Lock()
			recomputed = append(recomputed, id)
			mu.Unlock()
			return nil
		},
		SaveOperationStateFunc: func(opID string, data []byte) error {
			mu.Lock()
			defer mu.Unlock()
			state = data
			var st operations.OperationState
			_ = json.Unmarshal(data, &st)
			saves = append(saves, st.Phase+"@"+string(rune('0'+st.PhaseIndex/100)))
			return nil
		},
		GetOperationStateFunc: func(string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			return state, nil
		},
		DeleteOperationStateFunc: func(string) error { return nil },
	}
	return markerStore{m}, &recomputed, &saves
}

// Both maintenance jobs resume from named state and keep the legacy shell usable.
func TestJobKinds_CheckpointerFromRC(t *testing.T) {
	var gotStore database.Store
	defs, err := jobs.Kinds(jobs.KindDeps{NewStore: func(tasks.Writer) jobs.Store { return gotStore.(jobs.Store) }}, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("recompute-book-aggregates saves through rc and resumes from HEAD's bytes", func(t *testing.T) {
		ids := make([]string, 250)
		for i := range ids {
			ids[i] = "bruce-" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		}
		def := nativeKind(t, defs, "recompute-book-aggregates")

		// Fresh run: checkpoints at books 0, 100 and 200 land on the run, none on the store.
		store, recomputed, saves := newRecomputeStore(ids)
		gotStore = store
		h, rc := newLogHost(def.Kind())
		_, err := runNative(t, def, rc, "")
		require.NoError(t, err)
		assert.Len(t, *recomputed, 250)
		assert.Empty(t, *saves, "the v1 helper must not be used under the native shell")
		raw, ok := h.CheckpointJSON("books.state")
		require.True(t, ok)
		assert.JSONEq(t, "null", string(raw), "clean completion clears progress")

		// Resume: HEAD's SaveCheckpoint bytes in the run's checkpoint skip the first 100 books.
		store, recomputed, _ = newRecomputeStore(ids)
		gotStore = store
		h, rc = newLogHost(def.Kind())
		require.NoError(t, h.SetCheckpoint("books.state", json.RawMessage(headCheckpoint(t, "maintenance:recompute-book-aggregates", "scanning", 100, 250))))
		_, err = runNative(t, def, rc, "")
		require.NoError(t, err)
		assert.Equal(t, ids[100:], *recomputed, "a resumed run redoes only the books after the checkpoint")

		// A checkpoint of another phase is not a resume point.
		store, recomputed, _ = newRecomputeStore(ids)
		gotStore = store
		h, rc = newLogHost(def.Kind())
		require.NoError(t, h.SetCheckpoint("", json.RawMessage(headCheckpoint(t, "maintenance:recompute-book-aggregates", "done", 100, 250))))
		_, err = runNative(t, def, rc, "")
		require.NoError(t, err)
		assert.Len(t, *recomputed, 250)
	})

	t.Run("recompute-book-aggregates outside a core run saves no state", func(t *testing.T) {
		ids := make([]string, 150)
		for i := range ids {
			ids[i] = "selina-" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		}
		store, recomputed, saves := newRecomputeStore(ids)
		job, err := maintenance.Get("recompute-book-aggregates")
		require.NoError(t, err)
		ctx := maintenance.WithOperationID(context.Background(), "run-1")
		require.NoError(t, job.Run(ctx, store, nopReporter{}, false))
		assert.Len(t, *recomputed, 150)
		assert.Empty(t, *saves, "the legacy state family is retired (level 5): nothing goes through SaveOperationState")
	})

	t.Run("backfill-file-hashes writes its started marker through rc and reads HEAD's", func(t *testing.T) {
		def := nativeKind(t, defs, "backfill-file-hashes")

		root := hbLibrary(t)
		h := newHBStore(t, database.BookFileCore{ID: "f1", BookID: "b1", FilePath: hbWrite(t, root, "cowl.m4b", "bytes")})
		h.journalSaveErr = errors.New("must write journal through core")
		gotStore = h.store()
		lh, rc := newLogHost(def.Kind())
		h.beforeModify = func(_ *hbStore, _ string) {
			raw, ok := lh.CheckpointJSON("books.state.params")
			assert.True(t, ok)
			assert.Contains(t, string(raw), hbSum("bytes"))
			marker, _ := lh.CheckpointJSON("books.state")
			assert.Contains(t, string(marker), "started")
		}
		_, err := runNative(t, def, rc, "")
		require.NoError(t, err)
		assert.Empty(t, h.phases, "the started marker must not go through SaveOperationState under the native shell")
		raw, ok := lh.CheckpointJSON("books.state")
		require.True(t, ok)
		assert.JSONEq(t, "null", string(raw), "clean completion clears progress")
		assert.NotContains(t, lh.joined(), "started before", "a fresh run is not a resumption")

		// A marker HEAD's SaveCheckpoint wrote is found: with no earlier report the
		// summary says the counts are partial.
		root = hbLibrary(t)
		h = newHBStore(t, database.BookFileCore{ID: "f1", BookID: "b1", FilePath: hbWrite(t, root, "cowl.m4b", "bytes")})
		gotStore = h.store()
		lh, rc = newLogHost(def.Kind())
		require.NoError(t, lh.SetCheckpoint("books.state", json.RawMessage(headCheckpoint(t, "maintenance:backfill-file-hashes", "started", 0, 1))))
		require.NoError(t, lh.SetCheckpoint("books.state.params", map[string]any{
			"version": 1, "op_id": lh.RunID(), "entries": []map[string]any{{"bucket": "hashed", "file_id": "f1", "book_id": "b1", "path": hbPath(root, "cowl.m4b"), "hash": "recovered"}},
		}))
		h.journalGetErr = errors.New("must use core journal")
		_, err = runNative(t, def, rc, "")
		require.NoError(t, err)
		assert.Equal(t, "recovered", h.hashCalls["f1"])
		raw, ok = lh.CheckpointJSON("books.state.params")
		require.True(t, ok)
		assert.JSONEq(t, "null", string(raw))
		assert.Contains(t, lh.joined(), "started before", "HEAD's marker bytes were not decoded by rc.Restore")

		// Outside a core run there is nowhere to keep state: the run saves none.
		root = hbLibrary(t)
		h = newHBStore(t, database.BookFileCore{ID: "f1", BookID: "b1", FilePath: hbWrite(t, root, "cowl.m4b", "bytes")})
		job, err := maintenance.Get("backfill-file-hashes")
		require.NoError(t, err)
		require.NoError(t, job.Run(maintenance.WithOperationID(context.Background(), "run-1"), h.store(), nopReporter{}, false))
		assert.Empty(t, h.phases)
		assert.Empty(t, h.state)
	})
}

type nopReporter struct{}

func (nopReporter) SetTotal(int)                {}
func (nopReporter) Increment()                  {}
func (nopReporter) Log(string, string, *string) {}

// headRestartJobs is the jobs whose policy was ResumeRestart at HEAD; every
// other job was ResumeRequeue.
var headRestartJobs = map[string]bool{
	"backfill-file-hashes":      true,
	"bulk-deluge-import":        true,
	"cleanup-empty-folders":     true,
	"recompute-book-aggregates": true,
	"refetch-missing-authors":   true,
	"retention-and-hygiene":     true,
	"scan-composer-tags":        true,
}

// headWrapperDef is the definition HEAD's wrapper (server
// registerMaintenanceJobOp) built for job, frozen as the last HEAD's rule when
// F5-18 step 4b took the wrapper out of the server's registration: the job's
// name and description, its resume (headRestartJobs), its policy's timeout and key (the def ID when
// it declares none), a preview exactly when the job advertises dry_run=true,
// and settings.manage unless the job names its own permission.
func headWrapperDef(job maintenance.MaintenanceJob) (def opsregistry.OperationDef, previews bool) {
	policy := job.Policy()
	id := "maintenance." + job.ID()
	required := auth.PermSettingsManage
	if pa, ok := job.(maintenance.PermissionAware); ok && pa.Permission() != "" {
		required = auth.Permission(pa.Permission())
	}
	key := policy.ConcurrencyKey
	if key == "" {
		key = id
	}
	resume := opsregistry.ResumeRequeue
	if headRestartJobs[job.ID()] {
		resume = opsregistry.ResumeRestart
	}
	return opsregistry.OperationDef{
		ID:             id,
		DisplayName:    job.Name(),
		Description:    job.Description(),
		Timeout:        policy.Timeout,
		ResumePolicy:   resume,
		ConcurrencyKey: key,
		Permissions:    []auth.Permission{required},
	}, jobs.AdvertisedDryRunDefault(job)
}

// TestJobKinds_MatchHEADWrapper compares every kind with the definition HEAD's
// wrapper registered for the same job (headWrapperDef).
func TestJobKinds_MatchHEADWrapper(t *testing.T) {

	var asked []tasks.Kind
	scheduled := tasks.Kind("books.maintenance.dedup-books")
	defs, err := jobs.Kinds(jobs.KindDeps{}, func(k tasks.Kind) *tasks.Schedule {
		asked = append(asked, k)
		if k == scheduled {
			return &tasks.Schedule{}
		}
		return nil
	})
	require.NoError(t, err)
	all := maintenance.All()
	require.Len(t, all, 32)
	require.Len(t, defs, len(all))

	atoms := map[string]books.Atom{}
	for _, a := range books.AtomTable() {
		atoms[a.Name] = a
	}
	resume := map[opsregistry.ResumePolicy]tasks.ResumePolicy{
		opsregistry.ResumeRestart: tasks.ResumeContinue, opsregistry.ResumeRequeue: tasks.ResumeFromZero,
		opsregistry.ResumeDrop: tasks.ResumeDrop, opsregistry.ResumeAsk: tasks.ResumeAsk,
	}
	checkpoints := map[string]bool{}
	for id, j := range oracleJobs(t) {
		checkpoints[id] = j.checkpoints
	}
	var readOnly []string
	for i, job := range all {
		id := "maintenance." + job.ID()
		head, previews := headWrapperDef(job)
		d := defs[i]
		c := tasks.CommonOf(d)

		assert.Equal(t, tasks.Kind("books."+id), d.Kind(), id)
		assert.Equal(t, head.DisplayName, c.Title, id)
		assert.Equal(t, head.Description, c.Help, id)
		wantResume := resume[head.ResumePolicy]
		if head.ResumePolicy == opsregistry.ResumeRestart && !checkpoints[job.ID()] {
			// HEAD re-enters a restarted job that never checkpoints from the
			// top; that is ResumeFromZero, not "restore a checkpoint".
			wantResume = tasks.ResumeFromZero
		}
		assert.Equal(t, wantResume, c.Resume, "%s: resume", id)
		assert.Equal(t, head.Timeout, c.Timeout, "%s: timeout", id)
		assert.Equal(t, tasks.PriorityNormal, c.Priority, "%s: HEAD's priority is Normal", id)
		assert.Equal(t, []tasks.ReadySignal{"books.memdb"}, c.Ready, "%s: HEAD waits for warmup", id)
		assert.Empty(t, c.Perms.StartableByViewers, id)

		// HEAD derives the key from the def ID when the job declares none; the
		// native zero key is Key(Kind), the same domain.
		if job.Policy().ConcurrencyKey == "" {
			assert.Equal(t, head.ID, head.ConcurrencyKey, "%s: HEAD's derived key", id)
			assert.Equal(t, tasks.Key(""), c.ConcurrencyKey, id)
		} else {
			assert.Equal(t, tasks.Key("books."+head.ConcurrencyKey), c.ConcurrencyKey, id)
		}

		// ReadOnly exactly when HEAD declares no preview (the jobs that advertise
		// dry_run=false); a previewable job is a declared writer.
		assert.Equal(t, !previews, c.Effects.IsReadOnly(), "%s: ReadOnly <=> no preview", id)
		assert.True(t, c.Effects.Declared(), id)
		if c.Effects.IsReadOnly() {
			readOnly = append(readOnly, job.ID())
		}

		// Start requirement: the atom table's route requirement for HEAD's atom.
		require.Len(t, head.Permissions, 1, id)
		atom, ok := atoms[string(head.Permissions[0])]
		require.Truef(t, ok, "%s: HEAD permission %s is in no atom row", id, head.Permissions[0])
		assert.Equal(t, rbac.KindAllOf, c.Perms.Start.Kind(), id)
		assert.Equal(t, atom.Route.Permissions(), c.Perms.Start.Permissions(), "%s: start requirement drifted from the atom table", id)

		if k := d.Kind(); k == scheduled {
			assert.NotNil(t, c.Schedule, "%s: schedule hook result was dropped", id)
		} else {
			assert.Nil(t, c.Schedule, id)
		}
	}
	slices.Sort(readOnly)
	assert.Equal(t, []string{"relink-report", "scan-chapter-groups", "scan-duplicate-files", "scan-duration-mismatch", "scan-metadata-hash-dups"}, readOnly)
	assert.Len(t, asked, 32, "the schedule hook is asked once per kind")
	assert.Equal(t, auth.PermSettingsManage, auth.Permission("settings.manage"))
}

type limitedSummaryHost struct {
	*taskstest.FakeRun
	limit int
}

func (h limitedSummaryHost) ResultLimit() (int, bool) { return h.limit, true }

func TestBookFilesSummaryResultLimit(t *testing.T) {
	store := &database.MockStore{}
	defs, err := jobs.Kinds(jobs.KindDeps{NewStore: func(tasks.Writer) jobs.Store { return store }}, nil)
	require.NoError(t, err)
	def := nativeKind(t, defs, "backfill-book-files")
	host := taskstest.NewFakeRun(t.Context(), def.Kind())
	run := func(limit int) (json.RawMessage, error) {
		return runNative(t, def, tasks.NewRC(limitedSummaryHost{host, limit}), "")
	}
	result, err := run(1024)
	require.NoError(t, err)
	require.NotEmpty(t, result)
	exact, err := run(len(result))
	require.NoError(t, err)
	require.Equal(t, result, exact)
	over, err := run(len(result) - 1)
	require.ErrorContains(t, err, "run limit")
	require.Nil(t, over)
}
