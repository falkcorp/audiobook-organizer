// file: internal/plugins/acoustid/kinds_test.go
// guid: 7fde7363-424f-4234-80ee-914af5f156bd

package acoustid

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/acoustid"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
)

// F5-05's shared test kit for the acoustid kinds. Three top-level
// TestAcoustidKinds_ functions use it (the brief's acceptance counts them);
// every other test in the package's new files is TestAcoustidEnv_ or
// TestAcoustidCore_.

// ---- recording fakes ----

// recWriter is the kindWriter a native run is handed: it records every write and
// writes nothing (the store fake t.Fatals on a write, so a write that goes round
// it is a failure, rule R10).
type recWriter struct {
	mu       sync.Mutex
	calls    []string
	resetter fingerprintResetter
}

func (w *recWriter) log(format string, a ...any) {
	w.mu.Lock()
	w.calls = append(w.calls, fmt.Sprintf(format, a...))
	w.mu.Unlock()
}

func (w *recWriter) logged() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.calls)
}

func (w *recWriter) UpdateBookFile(id string, _ *database.BookFile) error {
	w.log("UpdateBookFile:%s", id)
	return nil
}

func (w *recWriter) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	w.log("ModifyBook:%s", id)
	b := &database.Book{ID: id}
	return b, fn(b)
}

func (w *recWriter) ClearBookSignature(id string) error {
	w.log("ClearBookSignature:%s", id)
	return nil
}

func (w *recWriter) ReplaceFingerprintWindows(ref database.FingerprintWindowRef, ws []database.FingerprintWindow) error {
	w.log("ReplaceFingerprintWindows:%s:%d", ref, len(ws))
	return nil
}

func (w *recWriter) RecordFingerprintWindowFailure(f *database.FingerprintWindowFailure) error {
	w.log("RecordFingerprintWindowFailure:%s", f.Ref)
	return nil
}

func (w *recWriter) DeleteCandidates(ids []int64) (int, error) {
	w.log("DeleteCandidates:%d", len(ids))
	return len(ids), nil
}

func (w *recWriter) FingerprintResetter() fingerprintResetter { return w.resetter }

var _ kindWriter = (*recWriter)(nil)

// recResetter is the batched wipe a recWriter hands the reset op.
type recResetter struct {
	w       *recWriter
	cleared int
}

func (r *recResetter) ClearAllAcoustIDFingerprints(_ context.Context, _ int, progress func(processed, cleared, total int)) (int, int, error) {
	r.w.log("ClearAllAcoustIDFingerprints")
	if progress != nil {
		progress(r.cleared, r.cleared, r.cleared)
	}
	return r.cleared, r.cleared, nil
}

// recEngine is the scan engine NewEngine returns.
type recEngine struct {
	w      *recWriter
	failAt error
}

func (e *recEngine) AcoustIDScan(_ context.Context, progress func(done, total int)) error {
	e.w.log("AcoustIDScan")
	progress(1, 2)
	progress(2, 2)
	return e.failAt
}

// fakeCandidates answers the scan's pending-candidate count.
type fakeCandidates struct{ pending int }

func (f fakeCandidates) ListCandidates(database.CandidateFilter) ([]database.DedupCandidate, int, error) {
	return nil, f.pending, nil
}

// guardedStore is a MockStore whose write methods fail the test: the store the
// native runs read from is never written (rule R10).
func guardedStore(t *testing.T) *database.MockStore {
	t.Helper()
	return &database.MockStore{
		UpdateBookFileFunc: func(id string, _ *database.BookFile) error {
			t.Errorf("store.UpdateBookFile(%s) bypassed the writer", id)
			return nil
		},
		ModifyBookFunc: func(id string, _ func(*database.Book) error) (*database.Book, error) {
			t.Errorf("store.ModifyBook(%s) bypassed the writer", id)
			return nil, nil
		},
		ClearBookSignatureFunc: func(id string) error {
			t.Errorf("store.ClearBookSignature(%s) bypassed the writer", id)
			return nil
		},
		ReplaceFingerprintWindowsFunc: func(ref database.FingerprintWindowRef, _ []database.FingerprintWindow) error {
			t.Errorf("store.ReplaceFingerprintWindows(%s) bypassed the writer", ref)
			return nil
		},
		RecordFingerprintWindowFailureFunc: func(f *database.FingerprintWindowFailure) error {
			t.Errorf("store.RecordFingerprintWindowFailure(%s) bypassed the writer", f.Ref)
			return nil
		},
	}
}

// kit is one test's fakes: the writer and engine the deps factories hand out,
// and the tasks.Writer values those factories saw.
type kit struct {
	mu      sync.Mutex
	writers []tasks.Writer
	rec     *recWriter
	eng     *recEngine
}

func newKit() *kit {
	k := &kit{rec: &recWriter{}}
	k.eng = &recEngine{w: k.rec}
	k.rec.resetter = &recResetter{w: k.rec, cleared: 3}
	return k
}

// deps is KindDeps over store with the kit's factories; the hooks are fakes that
// touch no process state.
func (k *kit) deps(store kindStore) KindDeps {
	return KindDeps{
		Store: store,
		NewWriter: func(w tasks.Writer) kindWriter {
			k.mu.Lock()
			k.writers = append(k.writers, w)
			k.mu.Unlock()
			return k.rec
		},
		NewEngine: func(w tasks.Writer) scanEngine {
			k.mu.Lock()
			k.writers = append(k.writers, w)
			k.mu.Unlock()
			return k.eng
		},
		Candidates: fakeCandidates{pending: 2},
		Lookup: LookupDeps{
			APIKey:    func() string { return "api-key-bruce-wayne" },
			NewLookup: func(string) LookupFunc { return fakeLookup },
			Wait:      func(context.Context, time.Duration) error { return nil },
		},
		Fingerprint: fakeFingerprintDeps(),
	}
}

// fakeLookup answers every lookup with one strong Batman-titled match.
func fakeLookup(context.Context, string, int) (acoustid.LookupResult, error) {
	return acoustid.LookupResult{RecordingID: "rec-the-long-halloween", Score: 0.97}, nil
}

func (k *kit) handed() []tasks.Writer {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.writers)
}

// fakeFingerprintDeps is host access that touches no process state: an fpcalc
// backend exists, no reference pair, one worker, a report written nowhere.
func fakeFingerprintDeps() FingerprintDeps {
	return FingerprintDeps{
		ServerDecodeCheck:     func(string) error { return nil },
		FingerprintAvailable:  func() bool { return true },
		Workers:               func() int { return 2 },
		ReferenceToolsSet:     func() bool { return false },
		WriteIneligibleReport: func(string, []ineligibleEntry) (string, error) { return "", nil },
	}
}

// fakeKindDeps is deps over an empty guarded store, for the shape tests.
func fakeKindDeps(t *testing.T) KindDeps {
	t.Helper()
	return newKit().deps(guardedStore(t))
}

// stubFingerprint replaces the fpcalc call so doFingerprintFile writes a print
// without a binary, and restores it.
func stubFingerprint(t *testing.T) {
	t.Helper()
	prev := fileFingerprintLengthFn
	t.Cleanup(func() { fileFingerprintLengthFn = prev })
	fileFingerprintLengthFn = func(string, int) (*fingerprint.WholeFile, error) {
		return &fingerprint.WholeFile{Raw: []byte{1, 2, 3, 4, 5, 6, 7, 8}, DurationSec: 600}, nil
	}
}

// audioFile writes a placeholder .m4b the eligibility stat accepts.
func audioFile(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name+".m4b")
	require.NoError(t, os.WriteFile(p, []byte("audio:"+name), 0o644))
	return p
}

// ---- the literal rows (rule R8) ----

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

func refStrings(rs []bookres.Resource) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, "books/"+string(r))
	}
	sort.Strings(out)
	return out
}

func refStrings2(refs []entity.Ref) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, tasks.FormatRef(r))
	}
	sort.Strings(out)
	return out
}

// TestAcoustidKinds_Conformance: taskstest.Conformance over every native kind
// (05-tasks 5T.9 last row).
func TestAcoustidKinds_Conformance(t *testing.T) {
	taskstest.Conformance(t, (&Plugin{}).Kinds(fakeKindDeps(t), nil)...)
}

// ---- a host with the mode and writer a test chooses ----

type barFrame struct {
	Done, Total int64
	Known       bool
}

type kindHost struct {
	*taskstest.FakeRun
	mode tasks.Mode
	w    tasks.Writer

	mu    sync.Mutex
	notes []string
	// summaries are the run summaries core adds when a run ends
	// (tasks.SummaryPrefix): core's line, not the kind's own progress, so the
	// HEAD parity checks compare notes without them.
	summaries []string
	bar       []barFrame
	logs      bytes.Buffer
}

func (h *kindHost) Mode() tasks.Mode     { return h.mode }
func (h *kindHost) Writer() tasks.Writer { return h.w }

func (h *kindHost) ReportProgress(done int64, total tasks.Total) {
	n, known := total.Value()
	h.mu.Lock()
	h.bar = append(h.bar, barFrame{Done: done, Total: n, Known: known})
	h.mu.Unlock()
}

func (h *kindHost) bars() []barFrame {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.bar)
}

func (h *kindHost) Note(s string) {
	h.mu.Lock()
	if strings.HasPrefix(s, tasks.SummaryPrefix) {
		h.summaries = append(h.summaries, s)
	} else {
		h.notes = append(h.notes, s)
	}
	h.mu.Unlock()
}

func (h *kindHost) allNotes() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.notes)
}

func (h *kindHost) Log() *slog.Logger {
	return slog.New(slog.NewTextHandler(&lockedWriter{mu: &h.mu, w: &h.logs}, nil))
}

func (h *kindHost) logged() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.logs.String()
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func newKindHost(ctx context.Context, d tasks.Definition, mode tasks.Mode, w tasks.Writer) *kindHost {
	return &kindHost{FakeRun: taskstest.NewFakeRun(ctx, d.Kind()), mode: mode, w: w}
}

// runKind runs d's own Run, the function the executor would call, on a fresh host.
func runKind(t *testing.T, d tasks.Definition, mode tasks.Mode, w tasks.Writer, params string) (*kindHost, error) {
	t.Helper()
	h := newKindHost(context.Background(), d, mode, w)
	return h, runKindOn(t, d, h, params)
}

// runKindOn runs d on h and returns the run's error.
func runKindOn(t *testing.T, d tasks.Definition, h *kindHost, params string) error {
	t.Helper()
	_, err := runKindResult(t, d, h, params)
	return err
}

// runKindResult runs d on h and returns the run's result and error.
func runKindResult(t *testing.T, d tasks.Definition, h *kindHost, params string) (any, error) {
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
		return nil, err
	}
	out, err := task.Run(tasks.NewRC(h), p)
	return out, err
}

// sentinelWriter is a tasks.Writer only its identity matters for.
type sentinelWriter struct{ tasks.Writer }

// writeProbe is one Live run of a kind (rule R10).
type writeProbe struct {
	Kind   tasks.Kind
	Def    tasks.Definition
	Params string
	Kit    *kit
	// Want is a write the run must have made through the recording writer.
	Want string
}

// writeProbes builds one probe per kind, each over its own fixture.
func writeProbes(t *testing.T) []writeProbe {
	t.Helper()
	stubFingerprint(t)
	p := &headPlugin{}
	var out []writeProbe
	add := func(k *kit, store kindStore, plug *headPlugin, kind tasks.Kind, params, want string) {
		defs := plug.Kinds(k.deps(store), nil)
		out = append(out, writeProbe{Kind: kind, Def: byKind(t, defs, kind), Params: params, Kit: k, Want: want})
	}

	// acoustid.scan: the engine is built over the run's writer and scans.
	add(newKit(), guardedStore(t), p, scanKind, ``, "AcoustIDScan")

	// acoustid.backfill: one book, one unfingerprinted file.
	path := audioFile(t, "Batman Year One")
	fx := newPagedFixture(1, 1, func(bookID string, _ int) database.BookFile {
		return database.BookFile{ID: "f-year-one", BookID: bookID, FilePath: path, Format: "m4b"}
	})
	fx.store.UpdateBookFileFunc = func(id string, _ *database.BookFile) error {
		t.Errorf("store.UpdateBookFile(%s) bypassed the writer", id)
		return nil
	}
	add(newKit(), fx.store, p, backfillKind, ``, "UpdateBookFile:f-year-one")

	// acoustid.fingerprint-rescan: one book by id, one file.
	rpath := audioFile(t, "The Dark Knight Returns")
	rs := guardedStore(t)
	rs.GetBookByIDFunc = func(id string) (*database.Book, error) {
		return &database.Book{ID: id, Title: "The Dark Knight Returns"}, nil
	}
	rsRows := []database.BookFile{{ID: "f-dkr", BookID: "b-dkr", FilePath: rpath, Format: "m4b"}}
	rs.GetBookFilesFunc = func(string) ([]database.BookFile, error) { return slices.Clone(rsRows), nil }
	rs.GetBookFileByIDFunc = rowsByID(rsRows)
	add(newKit(), rs, p, fingerprintRescanKind, `{"scope":"books","book_ids":["b-dkr"]}`, "UpdateBookFile:f-dkr")

	// acoustid.reset-all: the batched wipe resolved from the writer.
	add(newKit(), guardedStore(t), p, resetAllKind, ``, "ClearAllAcoustIDFingerprints")

	// acoustid.lsh-backfill: one fingerprinted file.
	ls := guardedStore(t)
	ls.GetAllBookFilesCoreFunc = func() ([]database.BookFileCore, error) {
		return []database.BookFileCore{{ID: "f-ra", BookID: "b-ra", AcoustIDFingerprintDurationSec: 1800}}, nil
	}
	ls.GetBookFileByIDFunc = func(_, id string) (*database.BookFile, error) {
		return &database.BookFile{ID: id, BookID: "b-ra", AcoustIDFingerprint: []byte{1, 2, 3, 4}}, nil
	}
	add(newKit(), ls, p, lshBackfillKind, ``, "UpdateBookFile:f-ra")

	// acoustid.lookup-online: one current-era fingerprinted file.
	os := guardedStore(t)
	os.GetAllBookFilesCoreFunc = func() ([]database.BookFileCore, error) {
		return []database.BookFileCore{{ID: "f-hush", BookID: "b-hush", AcoustIDFingerprintDurationSec: 1800, AcoustIDFPVersion: fingerprint.PrintEncodingVersion}}, nil
	}
	osRows := []database.BookFile{{ID: "f-hush", BookID: "b-hush", AcoustIDFingerprint: []byte{1, 2, 3, 4, 5, 6, 7, 8}}}
	os.GetBookFilesFunc = func(string) ([]database.BookFile, error) { return slices.Clone(osRows), nil }
	os.GetBookFileByIDFunc = rowsByID(osRows)
	add(newKit(), os, p, onlineLookupKind, ``, "UpdateBookFile:f-hush")

	// acoustid.fingerprint-duration-repair: one zero-duration file.
	dpath := audioFile(t, "Batman Hush")
	ds := guardedStore(t)
	dsRows := []database.BookFile{{ID: "f-hush2", BookID: "b-hush2", FilePath: dpath, Format: "m4b", AcoustIDFingerprint: []byte{1, 2, 3, 4}}}
	ds.GetFilesWithZeroDurationFingerprintFunc = func(int, int) ([]database.BookFile, int64, error) {
		return slices.Clone(dsRows), 1, nil
	}
	ds.GetBookFileByIDFunc = rowsByID(dsRows)
	add(newKit(), ds, p, durationRepairKind, ``, "UpdateBookFile:f-hush2")

	// acoustid.window-backfill: a real store and fake tools, one present file; the
	// plugin carries the fake tool wiring the default Tools hook resolves.
	e := newWBEnv(t)
	e.addFileWith("", "arkham/Batman Year One.m4b", fakeAudio(1800, 4096), 1800)
	add(newKit(), e.store, e.plugin, windowBackfillKind, ``, "ReplaceFingerprintWindows:")
	return out
}

// TestAcoustidKinds_WritesThroughShell: for every kind, one ModeLive run on a fake
// host shows the deps factory called with that run's rc.Writer() and a write
// reaching the recording writer, while the guarded store is never written (rule
// R10). A Preview run makes no write.
func TestAcoustidKinds_WritesThroughShell(t *testing.T) {
	probes := writeProbes(t)
	probed := map[tasks.Kind]bool{}
	for _, pr := range probes {
		t.Run(string(pr.Kind), func(t *testing.T) {
			require.False(t, probed[pr.Kind], "two probes for %s", pr.Kind)
			probed[pr.Kind] = true
			w := &sentinelWriter{}
			_, err := runKind(t, pr.Def, tasks.ModeLive, w, pr.Params)
			require.NoError(t, err)
			handed := pr.Kit.handed()
			require.NotEmpty(t, handed, "the deps factory was never called with the run's writer")
			for _, got := range handed {
				require.Same(t, w, got, "the factory must be handed this run's rc.Writer()")
			}
			var hit bool
			for _, c := range pr.Kit.rec.logged() {
				hit = hit || strings.HasPrefix(c, pr.Want)
			}
			require.True(t, hit, "no %q write reached the recording writer: %v", pr.Want, pr.Kit.rec.logged())
		})
	}
	require.Len(t, probed, 8, "every kind has a probe")
	for _, d := range (&Plugin{}).Kinds(fakeKindDeps(t), nil) {
		require.True(t, probed[d.Kind()], "%s has no write probe", d.Kind())
	}

	// Preview: a live-only kind refuses (HEAD has no preview), a kind with a dry
	// run reports it, and neither writes.
	for _, pr := range writeProbes(t) {
		t.Run("preview/"+string(pr.Kind), func(t *testing.T) {
			_, err := runKind(t, pr.Def, tasks.ModePreview, &sentinelWriter{}, pr.Params)
			switch pr.Kind {
			case durationRepairKind, windowBackfillKind:
				require.NoError(t, err, "HEAD's dry run is the native Preview")
			default:
				require.ErrorContains(t, err, "preview not supported")
			}
			require.Empty(t, pr.Kit.handed(), "a Preview run builds no writer")
			require.Empty(t, pr.Kit.rec.logged(), "a Preview run makes no write")
		})
	}
}

// ReportUpdate is Progress.Update: the position, then the status line when
// there is one, recorded the way ReportProgress and Note record them.
func (h *kindHost) ReportUpdate(done int64, total tasks.Total, msg string) {
	h.ReportProgress(done, total)
	if msg != "" {
		h.Note(msg)
	}
}

// TestAcoustidPools: the size of each worker pool a job's body runs, in body
// order, read from the code's own parallelism functions.
func TestAcoustidPools(t *testing.T) {
	for _, tc := range []struct {
		kind string
		want []string
		got  []tasks.Parallelism
	}{
		{"acoustid.backfill", []string{"fixed(4): "}, []tasks.Parallelism{backfillParallelism(4)}},
		{"acoustid.fingerprint-rescan", []string{"fixed(4): "}, []tasks.Parallelism{fingerprintRescanParallelism(4)}},
		{"acoustid.reset-all", []string{"cpu", "sequential: "}, []tasks.Parallelism{resetAllSlowParallelism(), resetAllChunkParallelism()}},
		{"acoustid.lsh-backfill", []string{"cpu"}, []tasks.Parallelism{lshBackfillParallelism()}},
		{"acoustid.fingerprint-duration-repair", []string{"fixed(4): "}, []tasks.Parallelism{durationRepairParallelism(4)}},
		{"acoustid.window-backfill", []string{"fixed(4): ", "fixed(32): "}, []tasks.Parallelism{windowParallelism(4), windowPlanParallelism()}},
	} {
		require.Len(t, tc.got, len(tc.want), tc.kind)
		for i, p := range tc.got {
			require.True(t, strings.HasPrefix(p.String(), tc.want[i]), "%s pool %d is %q, want prefix %q", tc.kind, i, p.String(), tc.want[i])
		}
	}
}
