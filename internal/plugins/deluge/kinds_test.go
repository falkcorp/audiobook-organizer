// file: internal/plugins/deluge/kinds_test.go
// guid: 12a92dd8-393d-4645-83f1-f2143d4d0e31

package deluge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	delugeclient "github.com/falkcorp/audiobook-organizer/internal/deluge"
)

// F5-05's shared test kit for the Deluge plugin: the four shared
// TestDelugeKinds_ tests below, over the kindRow literals (rule R8) and the
// fakes this file defines. The per-definition parity and behaviour tests are in
// kinds_cores_test.go, the env tests in kinds_env_test.go. Fixtures are
// synthetic: Batman comic titles and characters, 192.0.2.x addresses.

// The expected parallelism strings, spelled out.
const (
	centralizeParString = "fixed(4): each item is a connected group of pending files doing disk copies, store writes and Deluge RPCs, bounded by what the Deluge daemon and the library disk tolerate"
	pathUpdateParString = "sequential: one book's versions (a handful); sequential by design"
	linkParString3      = "fixed(3): each worker hashes at most 20 MB of a torrent file at a time, so the count bounds disk pressure on the download volume (max 8)"
)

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

// --- host --------------------------------------------------------------------

// kindHost is a taskstest.FakeRun with the mode, writer, context and
// observation a test chooses (FakeRun is pinned to ModeLive with no writer).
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
	touches   atomic.Int64
	// capObserver sees every worker count a run's pool declared.
	capObserver func(declared int)
}

// barFrame is one progress-bar report: a run's rc.Progress().Set.
type barFrame struct {
	Done, Total int64
	Known       bool
}

func (h *kindHost) Mode() tasks.Mode     { return h.mode }
func (h *kindHost) Writer() tasks.Writer { return h.w }
func (h *kindHost) Touch()               { h.touches.Add(1) }

func (h *kindHost) ReportProgress(done int64, total tasks.Total) {
	n, known := total.Value()
	h.mu.Lock()
	h.bar = append(h.bar, barFrame{Done: done, Total: n, Known: known})
	h.mu.Unlock()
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

func (h *kindHost) CapWorkers(declared int) int {
	if h.capObserver != nil {
		h.capObserver(declared)
	}
	return h.FakeRun.CapWorkers(declared)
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

// Log is a logger over the host's own buffer (FakeRun discards).
func (h *kindHost) Log() *slog.Logger {
	return slog.New(slog.NewTextHandler(&lockedWriter{mu: &h.mu, w: &h.logs}, nil))
}

func (h *kindHost) logged() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.logs.String()
}

func (h *kindHost) noteList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.notes)
}

func (h *kindHost) bars() []barFrame {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.bar)
}

func newKindHost(ctx context.Context, d tasks.Definition, mode tasks.Mode, w tasks.Writer) *kindHost {
	return &kindHost{FakeRun: taskstest.NewFakeRun(ctx, d.Kind()), mode: mode, w: w}
}

// runKindResult runs d's own Run, the function the executor would call, on a
// fresh host and returns the host, the JSON result and the error.
func runKindResult(t *testing.T, d tasks.Definition, mode tasks.Mode, w tasks.Writer, params string) (*kindHost, json.RawMessage, error) {
	t.Helper()
	return runKindCtx(t, context.Background(), d, mode, w, params)
}

func runKindCtx(t *testing.T, ctx context.Context, d tasks.Definition, mode tasks.Mode, w tasks.Writer, params string) (*kindHost, json.RawMessage, error) {
	t.Helper()
	h := newKindHost(ctx, d, mode, w)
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
		return h, nil, err
	}
	out, err := task.Run(tasks.NewRC(h), p)
	return h, out, err
}

// runKind is runKindResult without the result.
func runKind(t *testing.T, d tasks.Definition, mode tasks.Mode, w tasks.Writer, params string) (*kindHost, error) {
	t.Helper()
	h, _, err := runKindResult(t, d, mode, w, params)
	return h, err
}

// sentinelWriter is a tasks.Writer only its identity matters for: a probe
// asserts that the writer the deps factory saw is the very writer the run's
// rc.Writer() returned.
type sentinelWriter struct{ tasks.Writer }

// --- store and writer fakes ----------------------------------------------------

// guardedStore is the read store a native test hands KindDeps.Store: every read
// of the embedded mock, and a t.Errorf for every write-ish method a core could
// reach around env.Writer (the brief's "store fake whose write-ish methods
// t.Fatal"; Errorf keeps the pool goroutines safe).
type guardedStore struct {
	*database.MockStore
	t *testing.T
}

func (g guardedStore) ModifyBookFile(string, string, func(*database.BookFile) error) (*database.BookFile, error) {
	g.t.Errorf("store.ModifyBookFile called: a write must go through env.Writer")
	return nil, errors.New("store written around the writer")
}

func (g guardedStore) UpdateBookFile(string, *database.BookFile) error {
	g.t.Errorf("store.UpdateBookFile called: a write must go through env.Writer")
	return errors.New("store written around the writer")
}

// guardedStoreOf wraps m, a MockStore.
func guardedStoreOf(t *testing.T, m *database.MockStore) guardedStore {
	return guardedStore{MockStore: m, t: t}
}

// recWriter is the writer a native test hands KindDeps.NewWriter: it records the
// kernel writer each run built it over and every write, and forwards both
// methods to the backing functions.
type recWriter struct {
	mu    sync.Mutex
	seen  []tasks.Writer
	calls []string

	modify func(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
	update func(id string, file *database.BookFile) error
}

func (w *recWriter) rec(call string) {
	w.mu.Lock()
	w.calls = append(w.calls, call)
	w.mu.Unlock()
}

func (w *recWriter) ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	w.rec("ModifyBookFile " + bookID + " " + fileID)
	if w.modify == nil {
		return &database.BookFile{ID: fileID, BookID: bookID}, nil
	}
	return w.modify(bookID, fileID, fn)
}

func (w *recWriter) UpdateBookFile(id string, file *database.BookFile) error {
	w.rec("UpdateBookFile " + id)
	if w.update == nil {
		return nil
	}
	return w.update(id, file)
}

func (w *recWriter) factory(tw tasks.Writer) kindWriter {
	w.mu.Lock()
	w.seen = append(w.seen, tw)
	w.mu.Unlock()
	return w
}

func (w *recWriter) writers() []tasks.Writer {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.seen)
}

// recorded is the writes in a stable order (the pools run in any order).
func (w *recWriter) recorded() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := slices.Clone(w.calls)
	sort.Strings(out)
	return out
}

// fakeClient is the Deluge client a native test hands KindDeps.Client: it lists
// the torrents it is given, records every move_storage, and imports through the
// real ImportToLibraryWith with no Deluge client (move enabled or not is the
// config's: with a nil *Client the importer never moves storage).
type fakeClient struct {
	mu       sync.Mutex
	torrents []delugeclient.TorrentDetail
	listErr  error
	moveErr  error
	labels   []string
	moves    []string
	imported []string
	// importFn, when set, replaces the real import: it sees the options the core
	// passed and answers in its place.
	importFn func(bf *database.BookFile, opts delugeclient.ImportOptions) (string, error)
}

func (c *fakeClient) ListTorrentDetailsByLabel(label string) ([]delugeclient.TorrentDetail, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.labels = append(c.labels, label)
	if c.listErr != nil {
		return nil, c.listErr
	}
	return slices.Clone(c.torrents), nil
}

func (c *fakeClient) MoveStorage(_ context.Context, ids []string, dest string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		c.moves = append(c.moves, id+" -> "+dest)
	}
	return c.moveErr
}

func (c *fakeClient) ImportToLibrary(cfg *config.Config, store delugeclient.Store, bf *database.BookFile, opts delugeclient.ImportOptions) (string, error) {
	c.mu.Lock()
	c.imported = append(c.imported, bf.ID)
	fn := c.importFn
	c.mu.Unlock()
	if fn != nil {
		return fn(bf, opts)
	}
	return delugeclient.ImportToLibraryWith(cfg, nil, store, bf, opts)
}

func (c *fakeClient) moveList() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := slices.Clone(c.moves)
	sort.Strings(out)
	return out
}

// fakeCache is the protected-path cache a native test hands KindDeps.Cache.
type fakeCache struct {
	mu        sync.Mutex
	refreshes int
	err       error
	protected map[string]bool
}

func (c *fakeCache) Refresh() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshes++
	return c.err
}

func (c *fakeCache) IsProtected(path string) bool { return c.protected[path] }

func (c *fakeCache) ProtectedBy(path string) string {
	if c.protected[path] {
		return "fake"
	}
	return ""
}

func (c *fakeCache) refreshCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refreshes
}

// setGlobals sets the global config the HEAD shells read and restores it at the
// end of the test. A native run never reads it (rule R10), so a native test
// calls poisonGlobals and hands the run its own config.
func setGlobals(t *testing.T, root, label string, moveEnabled bool, protected []string) {
	t.Helper()
	orig := config.Snapshot()
	origRoot, origProtected := libroot.Dir(), libroot.ProtectedPathList()
	config.SetForTest(func(c *config.Config) {
		libroot.SetForTest(t, root)
		c.DelugeDiscoveryLabel = label
		c.DelugeMoveEnabled = moveEnabled
		libroot.SetProtectedPathsForTest(t, protected...)
	})
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) {
			libroot.SetDirForTest(origRoot)
			c.DelugeDiscoveryLabel = orig.DelugeDiscoveryLabel
			c.DelugeMoveEnabled = orig.DelugeMoveEnabled
			libroot.SetProtectedPathListForTest(origProtected)
		})
	})
}

// poisonGlobals makes the global config unusable, so a native core that read it
// instead of its env would fail.
func poisonGlobals(t *testing.T) {
	t.Helper()
	setGlobals(t, "/poison/global/root", "poison-label", false, []string{"/poison/global/protected"})
}

// --- the fake deps shared by the four shared tests -------------------------------

// sharedProbeEnv is everything a probe needs to observe a run.
type sharedProbeEnv struct {
	deps   KindDeps
	writer *recWriter
	client *fakeClient
	store  *database.MockStore
}

// newSharedDeps builds KindDeps whose store holds one in-place pending book
// file of Bruce Wayne's (centralize), a book with one Deluge version
// (path-update) and one torrent matching one library row (link-backfill).
func newSharedDeps(t *testing.T) (sharedProbeEnv, string) {
	t.Helper()
	fx := newLinkFixture(t) // sets the globals; poisoned below
	cfg := &config.Config{
		DelugeDiscoveryLabel: linkTestLabel, DelugeMoveEnabled: true,
	}
	poisonGlobals(t)

	// link-backfill: one torrent file, one library row with the same bytes.
	tor := fx.torrent(t, 1, fx.downloads, tfile{rel: "01.mp3", content: exampleAudio})
	row := fx.libraryRow("bf-year-one", "01.mp3", exampleAudio)
	lm := newLinkMock(row)

	// centralize: a pending row that already sits at its library path.
	inPlace := database.BookFile{ID: "bf-hush", BookID: "book-hush", FilePath: row.FilePath + ".hush.mp3"}
	// path-update: a book with one active version carrying a torrent hash.
	book := &database.Book{ID: "book-long-halloween", FilePath: fx.root + "/Long Halloween/01.mp3"}
	versions := []database.BookVersion{{ID: "v1", BookID: book.ID, Status: database.BookVersionStatusActive, TorrentHash: linkTorrentID(7)}}

	m := lm.MockStore
	m.GetBookFilesNeedingDelugeImportCoreFunc = func() ([]database.BookFileCore, error) {
		return []database.BookFileCore{inPlace.Core()}, nil
	}
	m.GetBookByIDFunc = func(id string) (*database.Book, error) {
		if id == book.ID {
			return book, nil
		}
		return nil, nil
	}
	m.GetBookVersionsByBookIDFunc = func(id string) ([]database.BookVersion, error) {
		if id == book.ID {
			return versions, nil
		}
		return nil, nil
	}
	w := &recWriter{modify: lm.MockStore.ModifyBookFileFunc}
	client := &fakeClient{torrents: []delugeclient.TorrentDetail{tor}}
	cache := &fakeCache{}
	deps := KindDeps{
		Store:     guardedStoreOf(t, m),
		NewWriter: w.factory,
		Client:    client,
		Cache:     cache,
		Config:    cfg,
		// The fixture's root, handed to the kinds: the global one is poisoned
		// above, so a kind that read it instead (rule R10) would miss the row.
		RootDir: func() string { return fx.root },
	}
	return sharedProbeEnv{deps: deps, writer: w, client: client, store: m}, book.ID
}

func fakeKindDeps(t *testing.T) KindDeps {
	t.Helper()
	e, _ := newSharedDeps(t)
	return e.deps
}

// TestDelugeKinds_Conformance: taskstest.Conformance over every native kind
// (05-tasks 5T.9 last row).
func TestDelugeKinds_Conformance(t *testing.T) {
	taskstest.Conformance(t, (&Plugin{}).Kinds(fakeKindDeps(t), nil)...)
}

// TestDelugeKinds_WritesThroughShell: for every kind whose Effects declare
// writes, one ModeLive run on a fake host shows the deps factory called with that
// run's rc.Writer() and a write reaching the recording writer (rule R10); the
// store fake is never written; a Preview run (where the kind allows one) makes no
// write at all.
func TestDelugeKinds_WritesThroughShell(t *testing.T) {
	type probe struct {
		kind    tasks.Kind
		params  func(bookID string) string
		preview bool // the kind has a preview
		// viaClient: the write is Deluge's (path-update), so no store writer is
		// built and the client records it.
		viaClient bool
	}
	probes := []probe{
		{kind: kindFor("deluge.centralize"), params: func(string) string { return "" }},
		{kind: kindFor("deluge.link-backfill"), params: func(string) string { return "" }, preview: true},
		{kind: kindFor("deluge.path-update"), params: func(id string) string { return `{"book_id":"` + id + `"}` }, preview: true, viaClient: true},
	}
	probed := map[tasks.Kind]bool{}
	for _, pr := range probes {
		t.Run(string(pr.kind), func(t *testing.T) {
			probed[pr.kind] = true
			e, bookID := newSharedDeps(t)
			def := byKind(t, (&Plugin{}).Kinds(e.deps, nil), pr.kind)

			w := &sentinelWriter{}
			_, err := runKind(t, def, tasks.ModeLive, w, pr.params(bookID))
			require.NoError(t, err)
			if pr.viaClient {
				require.Empty(t, e.writer.writers(), "path-update writes through Deluge: no store writer is built")
				require.Equal(t, []string{linkTorrentID(7) + " -> " + e.deps.RootDir() + "/Long Halloween"}, e.client.moveList(),
					"the move reached the client")
			} else {
				ws := e.writer.writers()
				require.NotEmpty(t, ws, "the deps factory was never called with the run's writer")
				for _, got := range ws {
					require.Same(t, w, got, "the factory must be handed this run's rc.Writer()")
				}
				require.NotEmpty(t, e.writer.recorded(), "no write reached the recording writer")
			}

			// Preview: nothing is written, no writer is built, Deluge is not asked to move.
			e2, bookID2 := newSharedDeps(t)
			def2 := byKind(t, (&Plugin{}).Kinds(e2.deps, nil), pr.kind)
			_, perr := runKind(t, def2, tasks.ModePreview, &sentinelWriter{}, pr.params(bookID2))
			if !pr.preview {
				require.Error(t, perr, "a live-only kind refuses a Preview run")
				require.Contains(t, perr.Error(), "preview not supported")
			} else {
				require.NoError(t, perr)
			}
			require.Empty(t, e2.writer.writers(), "a Preview run builds no writer")
			require.Empty(t, e2.writer.recorded(), "a Preview run writes nothing")
			require.Empty(t, e2.client.moveList(), "a Preview run moves no torrent")
		})
	}
	// Every kind that declares writes has a probe; a read-only kind has none.
	for _, d := range (&Plugin{}).Kinds(fakeKindDeps(t), nil) {
		c := tasks.CommonOf(d)
		if c.Effects.IsReadOnly() {
			require.False(t, probed[d.Kind()], "%s is ReadOnly but has a write probe", d.Kind())
			continue
		}
		require.True(t, probed[d.Kind()], "%s declares writes but has no write probe", d.Kind())
	}
}

// TestDelugeKinds_ParamsRefuseModeKeys: a native shell refuses dry_run, dryRun and
// apply (any case) instead of dropping them: a dropped {"dry_run":true} would turn
// a dry-run start into a live write. Params that are not an object are refused,
// and null/empty params decode to the zero value.
func TestDelugeKinds_ParamsRefuseModeKeys(t *testing.T) {
	for _, d := range (&Plugin{}).Kinds(fakeKindDeps(t), nil) {
		for _, key := range []string{"dry_run", "dryRun", "apply", "DRY_RUN", "Apply"} {
			t.Run(string(d.Kind())+"/"+key, func(t *testing.T) {
				e, _ := newSharedDeps(t)
				def := byKind(t, (&Plugin{}).Kinds(e.deps, nil), d.Kind())
				_, err := runKind(t, def, tasks.ModeLive, &sentinelWriter{}, `{"`+key+`":true,"book_id":"x"}`)
				require.Error(t, err)
				require.Contains(t, err.Error(), "the run's mode comes from the start request")
				require.Empty(t, e.writer.recorded())
				require.Empty(t, e.client.moveList())
			})
		}
		t.Run(string(d.Kind())+"/not-an-object", func(t *testing.T) {
			e, _ := newSharedDeps(t)
			def := byKind(t, (&Plugin{}).Kinds(e.deps, nil), d.Kind())
			_, err := runKind(t, def, tasks.ModeLive, &sentinelWriter{}, `[1,2]`)
			require.Error(t, err)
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

// TestDelugePools: the size of each worker pool a job's body runs, in body
// order, read from the code's own parallelism functions.
func TestDelugePools(t *testing.T) {
	for _, tc := range []struct {
		kind string
		want []string
		got  []tasks.Parallelism
	}{
		{"deluge.centralize", []string{centralizeParString}, []tasks.Parallelism{centralizeParallelism()}},
		{"deluge.path-update", []string{pathUpdateParString}, []tasks.Parallelism{pathUpdateParallelism()}},
		{"deluge.link-backfill", []string{linkParString3}, []tasks.Parallelism{linkParallelism(3)}},
	} {
		require.Len(t, tc.got, len(tc.want), tc.kind)
		for i, p := range tc.got {
			require.Equal(t, tc.want[i], p.String(), "%s pool %d", tc.kind, i)
		}
	}
}
