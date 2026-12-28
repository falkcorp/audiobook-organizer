// file: internal/plugins/dedup/kinds_test.go
// guid: 74d898af-e4c2-4b28-9fc7-5a2b749513d4

package dedup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// F5-04's shared test kit. Each group's test file (kinds_<group>_test.go) owns
// its fakes and supplies three things to the four shared tests below:
//
//	<group>FakeDeps(t)      its XKindDeps over recording fakes
//	<group>WriteProbes(t)   one writeProbe per kind that declares writes (rule R10)
//
// The shared tests are exactly four top-level TestDedupKinds_ functions, because
// the brief's acceptance counts them; a group's own tests use another prefix.

// fakeKindDeps is every group's fake deps.
func fakeKindDeps(t *testing.T) KindDeps {
	t.Helper()
	return KindDeps{
		Scoring:   scoringFakeDeps(t),
		Embedding: embeddingFakeDeps(t),
		Labels:    labelFakeDeps(t),
		Index:     indexFakeDeps(t),
		Chain:     chainFakeDeps(t),
	}
}

// byKind finds the definition of a kind in defs.
func byKind(t *testing.T, defs []tasks.Definition, kind tasks.Kind) tasks.Definition {
	t.Helper()
	for _, d := range defs {
		if d.Kind() == kind {
			return d
		}
	}
	t.Fatalf("no definition of kind %s", kind)
	return nil
}

// TestDedupKinds_Conformance: taskstest.Conformance over every native kind
// (05-tasks 5T.9 last row).
func TestDedupKinds_Conformance(t *testing.T) {
	taskstest.Conformance(t, (&Plugin{}).Kinds(fakeKindDeps(t), nil)...)
}

func refStrings2(refs []entity.Ref) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, tasks.FormatRef(r))
	}
	sort.Strings(out)
	return out
}

// kindHost is a taskstest.FakeRun with the mode, writer and child-run behaviour a
// test chooses (FakeRun is pinned to ModeLive with no writer and refuses
// Enqueue and Await).
type kindHost struct {
	*taskstest.FakeRun
	mode tasks.Mode
	w    tasks.Writer

	mu       sync.Mutex
	enqueued []enqueuedRun
	// onAwait, when set, answers rc.Await; nil answers a succeeded outcome.
	onAwait func(ref tasks.RunRef) (tasks.Outcome, error)
	// enqueueErr, when set, fails rc.Enqueue.
	enqueueErr error
	// emptyRunID, when set, makes rc.Enqueue return a ref with no id.
	emptyRunID bool
	notes      []string
	awaited    []string
	logs       bytes.Buffer
	bar        []barFrame
	// capObserver, when set, sees every worker count a run's pool declared.
	capObserver func(declared int)
}

// barFrame is one progress-bar report: a run's rc.Progress().Set.
type barFrame struct {
	Done, Total int64
	Known       bool
}

// ReportProgress records the bar frames (FakeRun drops them).
func (h *kindHost) ReportProgress(done int64, total tasks.Total) {
	n, known := total.Value()
	h.mu.Lock()
	h.bar = append(h.bar, barFrame{Done: done, Total: n, Known: known})
	h.mu.Unlock()
}

// bars is every bar frame the run reported, in order.
func (h *kindHost) bars() []barFrame {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]barFrame(nil), h.bar...)
}

// Log is a logger over the host's own buffer (FakeRun discards), so a test can
// read what the run logged with logged().
func (h *kindHost) Log() *slog.Logger {
	return slog.New(slog.NewTextHandler(&lockedWriter{mu: &h.mu, w: &h.logs}, nil))
}

// logged is everything the run logged.
func (h *kindHost) logged() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.logs.String()
}

// lockedWriter serialises writes to the host's log buffer.
type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Note records the run's progress notes (FakeRun drops them).
func (h *kindHost) Note(s string) {
	h.mu.Lock()
	h.notes = append(h.notes, s)
	h.mu.Unlock()
}

// allNotes is every progress note, in order.
func (h *kindHost) allNotes() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.notes...)
}

// lastNote is the last progress note, or "", without tasks.SummaryPrefix: a
// kind's closing line is also its run summary (nativeEnv), and these tests
// pin the kind's words, not the prefix the UI reads.
func (h *kindHost) lastNote() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.notes) == 0 {
		return ""
	}
	return strings.TrimPrefix(h.notes[len(h.notes)-1], tasks.SummaryPrefix)
}

// rawLastNote is the last progress note as written, prefix and all.
func (h *kindHost) rawLastNote() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.notes) == 0 {
		return ""
	}
	return h.notes[len(h.notes)-1]
}

// CapWorkers records the declared count and applies the fake's own cap.
func (h *kindHost) CapWorkers(declared int) int {
	if h.capObserver != nil {
		h.capObserver(declared)
	}
	return h.FakeRun.CapWorkers(declared)
}

// enqueuedRun is one rc.Enqueue a native run made.
type enqueuedRun struct {
	Kind   tasks.Kind
	Params json.RawMessage
	// Mode is what the start options stated for the child (ModeRequestUnset when
	// none did, which the kernel resolves to the parent's mode).
	Mode tasks.ModeRequest
	// ID is the run id the host answered.
	ID string
}

func (h *kindHost) Mode() tasks.Mode     { return h.mode }
func (h *kindHost) Writer() tasks.Writer { return h.w }

func (h *kindHost) Enqueue(k tasks.Kind, params any, opts ...tasks.StartOption) (tasks.RunRef, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.enqueueErr != nil {
		return tasks.RunRef{}, h.enqueueErr
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return tasks.RunRef{}, err
	}
	var req tasks.StartRequest
	for _, o := range opts {
		o(&req)
	}
	id := fmt.Sprintf("child-%d", len(h.enqueued)+1)
	if h.emptyRunID {
		return tasks.RunRef{}, nil
	}
	h.enqueued = append(h.enqueued, enqueuedRun{Kind: k, Params: raw, Mode: req.Mode, ID: id})
	return tasks.RunRef{ID: tasks.RunID(id)}, nil
}

func (h *kindHost) Await(ref tasks.RunRef) (tasks.Outcome, error) {
	h.mu.Lock()
	h.awaited = append(h.awaited, string(ref.ID))
	fn := h.onAwait
	h.mu.Unlock()
	if fn != nil {
		return fn(ref)
	}
	return tasks.Outcome{State: tasks.StateSucceeded}, nil
}

// awaitedIDs are the run ids the run waited on, in order.
func (h *kindHost) awaitedIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.awaited)
}

func (h *kindHost) enqueuedRuns() []enqueuedRun {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.enqueued)
}

// newKindHost is a host in mode with writer w.
func newKindHost(d tasks.Definition, mode tasks.Mode, w tasks.Writer) *kindHost {
	return &kindHost{FakeRun: taskstest.NewFakeRun(context.Background(), d.Kind()), mode: mode, w: w}
}

// runKind runs d's own Run, the function the executor would call, on a fresh
// host. The host comes back with any error the run returned.
func runKind(t *testing.T, d tasks.Definition, mode tasks.Mode, w tasks.Writer, params string) (*kindHost, error) {
	t.Helper()
	h := newKindHost(d, mode, w)
	return h, runKindOn(t, d, h, params)
}

// runKindOn runs d on h.
func runKindOn(t *testing.T, d tasks.Definition, h tasks.RunHost, params string) error {
	t.Helper()
	r, ok := d.(interface {
		ExecutorRunners() (func(json.RawMessage) (any, error), *tasks.TaskSpec[any, json.RawMessage], *tasks.BatchSpec[any, any, json.RawMessage], *tasks.FixerSpec[any, any])
	})
	require.True(t, ok, "%T has no ExecutorRunners", d)
	decode, task, _, _ := r.ExecutorRunners()
	require.NotNil(t, task, "%s is not a Task", d.Kind())
	var raw json.RawMessage
	if params != "" {
		raw = json.RawMessage(params)
	}
	p, err := decode(raw)
	if err != nil {
		return err
	}
	_, err = task.Run(tasks.NewRC(h), p)
	return err
}

// sentinelWriter is a tasks.Writer only its identity matters for: a probe asserts
// that the writer the deps factory saw is the very writer the run's rc.Writer()
// returned.
type sentinelWriter struct{ tasks.Writer }

// writeProbe is one Live run of a kind that declares writes (rule R10).
type writeProbe struct {
	Kind   tasks.Kind
	Def    tasks.Definition
	Params string
	// Writers are the tasks.Writer values the deps factory (NewWriter or
	// NewEngine) was handed, in order.
	Writers func() []tasks.Writer
	// Calls are the writes that reached the recording writer or engine.
	Calls func() []string
}

// allProbes is every group's probes.
func allProbes(t *testing.T) []writeProbe {
	var ps []writeProbe
	ps = append(ps, scoringWriteProbes(t)...)
	ps = append(ps, embeddingWriteProbes(t)...)
	ps = append(ps, labelWriteProbes(t)...)
	ps = append(ps, indexWriteProbes(t)...)
	ps = append(ps, chainWriteProbes(t)...)
	return ps
}

// TestDedupKinds_WritesThroughShell: for every kind whose Effects declare
// writes, one ModeLive run on a fake host shows the deps factory called with that
// run's rc.Writer() and a write reaching the recording writer (rule R10).
func TestDedupKinds_WritesThroughShell(t *testing.T) {
	defs := (&Plugin{}).Kinds(fakeKindDeps(t), nil)
	probed := map[tasks.Kind]bool{}
	writerOracle := oracleWriters(t)
	usedWriterWords := map[string]bool{}
	for _, pr := range allProbes(t) {
		t.Run(string(pr.Kind), func(t *testing.T) {
			require.False(t, probed[pr.Kind], "two probes for %s", pr.Kind)
			probed[pr.Kind] = true
			w := &sentinelWriter{}
			_, err := runKind(t, pr.Def, tasks.ModeLive, w, pr.Params)
			require.NoError(t, err)
			ws := pr.Writers()
			require.NotEmpty(t, ws, "the deps factory was never called with the run's writer")
			for _, got := range ws {
				require.Same(t, w, got, "the factory must be handed this run's rc.Writer()")
			}
			require.NotEmpty(t, pr.Calls(), "no write reached the recording writer")
			// The oracle (kinds_oracle_test.go): what the run actually wrote is
			// inside what the kind declares.
			observed, words := observedWrites(t, pr, writerOracle)
			requireDeclaredCoversObserved(t, pr.Def, pr.Kind, observed)
			for _, w := range words {
				usedWriterWords[w] = true
			}
		})
	}
	for word := range writerOracle {
		require.True(t, usedWriterWords[word], "oracleWriters entry %q is recorded by no probe: stale", word)
	}
	// Every kind that declares writes has a probe, and no read-only kind has one.
	for _, d := range defs {
		c := tasks.CommonOf(d)
		if c.Effects.IsReadOnly() {
			require.False(t, probed[d.Kind()], "%s is ReadOnly but has a write probe", d.Kind())
			continue
		}
		require.True(t, probed[d.Kind()], "%s declares writes but has no write probe", d.Kind())
	}
}

// TestDedupKinds_ChildWaitsUseAwait: the native shells of the child-waiting
// definitions call rc.Enqueue then rc.Await on a native books.dedup.* kind
// (05-tasks 5T.8.1 childop row); HEAD's shells keep childop.
func TestDedupKinds_ChildWaitsUseAwait(t *testing.T) {
	chainChildWaitChecks(t)
}

var _ = strings.Contains

// ReportUpdate is Progress.Update: the position, then the status line when
// there is one, recorded the way ReportProgress and Note record them.
func (h *kindHost) ReportUpdate(done int64, total tasks.Total, msg string) {
	h.ReportProgress(done, total)
	if msg != "" {
		h.Note(msg)
	}
}

// TestDedupPools: the size of each worker pool a job's body runs, in body
// order, read from the code's own parallelism functions.
func TestDedupPools(t *testing.T) {
	for _, tc := range []struct {
		kind string
		want []string
		got  []tasks.Parallelism
	}{
		{"dedup.embed-scan", []string{"fixed(4): network-bound against rate-limited embedding endpoints; sized from the routed pool (Engine.EmbedConcurrency), default 4"}, []tasks.Parallelism{embedScanParallelism(embedScanConcurrency)}},
		{"dedup.breakdown-backfill", []string{"cpu"}, []tasks.Parallelism{breakdownBackfillParallelism()}},
		{"dedup.dataset-backfill", []string{"cpu"}, []tasks.Parallelism{datasetBackfillParallelism()}},
		{"dedup.window-index-build", []string{fmt.Sprintf("fixed(%d): one worker per CPU and never fewer than two, never the sequential default RunItems falls back to",
			min(max(runtime.NumCPU(), 2), tasks.MaxFixed))}, []tasks.Parallelism{windowIndexBuildParallelism()}},
		{"dedup.quarantine-chapter-artifacts", []string{"cpu", "cpu"}, []tasks.Parallelism{quarantineScanPar(), quarantineApplyPar()}},
	} {
		require.Len(t, tc.got, len(tc.want), tc.kind)
		for i, p := range tc.got {
			require.Equal(t, tc.want[i], p.String(), "%s pool %d", tc.kind, i)
		}
	}
}
