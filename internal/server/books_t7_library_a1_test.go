// file: internal/server/books_t7_library_a1_test.go
// version: 1.0.5
// guid: 7e2a9c41-5d03-4b86-a1f7-3c8e0d62b5a9
// last-edited: 2026-11-28

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/aiscan"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m4"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/openlibrary"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/reconcile"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// a1Retired maps each store method that writes a family the tasks flip retires
// (storage.ClaimRetired refuses a Set there, and the refusal is an error only,
// which a caller that drops it never logs) to that family's prefix. Delete is
// allowed under a retired claim, so the Delete methods are not here.
var a1Retired = map[string]string{
	"SaveOperationState":        "opstate:",
	"CreateOperation":           "operation:",
	"UpdateOperationStatus":     "operation:",
	"UpdateOperationError":      "operation:",
	"UpdateOperationResultData": "operation:",
	"AddOperationLog":           "operationlog:",
	"SaveOperationSummaryLog":   "opsummary:",
	"CreateOperationResult":     "op_result:",
}

// a1GuardStore is the flip-on cell's store: a run of a built kind against it
// fails when any retired-family write is reached, even where the caller drops
// the error (which the refusal's own log line, one nobody emits, would miss).
// Every book read answers "not found", so a loop counts each book failed
// without reaching file work; the reconcile reads answer with an error naming
// the method.
type a1GuardStore struct {
	booksT7MissingBooksStore
	retired []string
}

func (s *a1GuardStore) hit(method string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired = append(s.retired, method)
	s.calls = append(s.calls, method)
}

func (s *a1GuardStore) retiredCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.retired)
}

func (s *a1GuardStore) SaveOperationState(string, []byte) error {
	s.hit("SaveOperationState")
	return nil
}
func (s *a1GuardStore) CreateOperation(string, string, *string) (*database.Operation, error) {
	s.hit("CreateOperation")
	return nil, nil
}
func (s *a1GuardStore) UpdateOperationStatus(string, string, int, int, string) error {
	s.hit("UpdateOperationStatus")
	return nil
}
func (s *a1GuardStore) UpdateOperationError(string, string) error {
	s.hit("UpdateOperationError")
	return nil
}
func (s *a1GuardStore) UpdateOperationResultData(string, string) error {
	s.hit("UpdateOperationResultData")
	return nil
}
func (s *a1GuardStore) AddOperationLog(string, string, string, *string) error {
	s.hit("AddOperationLog")
	return nil
}
func (s *a1GuardStore) SaveOperationSummaryLog(*database.OperationSummaryLog) error {
	s.hit("SaveOperationSummaryLog")
	return nil
}
func (s *a1GuardStore) CreateOperationResult(*database.OperationResult) error {
	s.hit("CreateOperationResult")
	return nil
}

func (s *a1GuardStore) GetAllBooksCore(int, int) ([]database.BookCore, error) {
	s.rec("GetAllBooksCore", nil)
	return nil, errors.New("GetAllBooksCore")
}

// a1Server is a Server over the guard store with the services the cluster's
// kinds need, and the door's defs built over its adapter.
func a1Server(g database.Store) *Server {
	return &Server{
		store: g, metadataFetchService: metafetch.NewService(g), olService: &metafetch.OpenLibraryService{},
		// The door refuses a server missing a service any built kind needs, so the
		// services of every cluster built so far are here.
		audiobookService:   audiobooks.NewAudiobookService(g),
		diagnosticsService: diagnostics.NewService(g, nil, ""),
		organizeService:    audiobooks.NewOrganizeService(g),
		scanService:        scanner.NewScanService(g),
		dedupCache:         cache.New[gin.H]("t7-a-dedup", time.Hour),
		seriesCache:        cache.New[*audiobooks.SeriesWithCountsResponse]("t7-a-series", time.Hour),
		authorsCache:       cache.New[*audiobooks.AuthorWithCountListResponse]("t7-a-authors", time.Hour),
		// The door only checks the AI scan store and the pipeline manager for being
		// set; the cells that use them (a8) replace both with real ones.
		aiScanStore:     &database.AIScanStore{},
		pipelineManager: &aiscan.PipelineManager{},
	}
}

func a1Defs(s *Server) map[tasks.Kind]tasks.Definition {
	out := map[tasks.Kind]tasks.Definition{}
	for _, d := range t7KindList(s, s.booksT7Deps("books.library.scan"), nil) {
		out[d.Kind()] = d
	}
	return out
}

// a1Host is t7Host with the scan stand-down a live bulk run takes: FakeRun does
// not model it, and a kind that cannot stand the scan down never reaches the
// store.
type a1Host struct{ t7Host }

type a1Hold struct{}

func (a1Hold) Release() {}

func (*a1Host) StandDown(tasks.Key) (tasks.Hold, error) { return a1Hold{}, nil }

// a1RunKind is t7RunKind over a1Host.
func a1RunKind(t *testing.T, d tasks.Definition, w tasks.Writer, params string) error {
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
	require.NoError(t, err)
	h := &a1Host{t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), d.Kind()), mode: tasks.ModeLive, w: w}}
	_, err = task.Run(tasks.NewRC(h), p)
	return err
}

func a1Fence(def tasks.Definition, mode tasks.Mode) *writertest.Writer {
	return writertest.ForSet(def.Kind(), tasks.CommonOf(def).Effects.WriteSet(), mode)
}

// a1Kinds are the five kinds this cluster builds.
var a1Kinds = []tasks.Kind{
	"books.openlibrary.download", "books.openlibrary.import", "books.reconcile.scan",
	"books.reconcile.apply", "books.library.ai-parse",
}

// Cell: the door builds the cluster's five kinds once their methods are built,
// enters no stub body for them, and refuses an OL kind by field name when the
// server has no OpenLibrary service.
// Mutants, each killed by the named FAIL: leave "ParseBooks" out of booksT7Built
// (TestBooksT7A1_DoorBuildsTheCluster: "the door leaves out"); drop olService from
// DownloadOLDump's Needs entry (".../an OL kind without its service: needs
// Server.olService").
func TestBooksT7A1_DoorBuildsTheCluster(t *testing.T) {
	g := &a1GuardStore{}
	s := a1Server(g)
	before := booksT7StubEntries.Load()
	res, err := s.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	got := booksT7KindsOf(res.Defs)
	for _, k := range a1Kinds {
		require.Contains(t, got, k, "the door leaves out %s", k)
	}
	t.Run("an OL kind without its service", func(t *testing.T) {
		_, err := (&Server{store: g}).BooksT7Kinds("books.library.scan", nil)
		require.ErrorContains(t, err, "needs Server.olService")
	})
}

// Cell: the rows of the cluster's gated methods are pinned, and each kind
// declares exactly the row of its one gated call. HEAD declared reconcile.apply
// as books, book_files, files and operations: files is an over-declaration (the
// apply stats a file and moves none), indexes and metadata_cache are
// under-declarations (ModifyBook stamps both). HEAD declared library.ai-parse as
// books alone: the parse also writes authors, series, the file row's scan
// stamp, and the AI result journal.
// Mutants, each killed by the named FAIL: restore HEAD's reconcile.apply Effects
// (TestBooksT7A1_EffectsAreTheRows/books.reconcile.apply: "declares the row");
// drop ai_journal from booksT7ParseBooksRow (".../books.library.ai-parse:
// "declares the row" and the pinned set").
func TestBooksT7A1_EffectsAreTheRows(t *testing.T) {
	defs := a1Defs(a1Server(&a1GuardStore{}))
	pin := func(rs []ops.Resource) []string {
		var out []string
		for _, r := range rs {
			out = append(out, string(r))
		}
		slices.Sort(out)
		return out
	}
	require.Equal(t, []string{"book_files", "books", "indexes", "metadata_cache", "operations"}, pin(booksT7ExecuteReconcileRow()), "the pinned set")
	require.Equal(t, []string{"ai_journal", "authors", "book_files", "books", "indexes", "metadata_cache", "series"}, pin(booksT7ParseBooksRow()), "the pinned set")
	for kind, want := range map[tasks.Kind][]ops.Resource{
		"books.reconcile.apply":      booksT7ExecuteReconcileRow(),
		"books.library.ai-parse":     booksT7ParseBooksRow(),
		"books.openlibrary.download": booksT7OLRow(),
		"books.openlibrary.import":   booksT7OLRow(),
		"books.reconcile.scan":       nil,
	} {
		t.Run(string(kind), func(t *testing.T) {
			require.ElementsMatch(t, t7Res(want...), tasks.CommonOf(defs[kind]).Effects.WriteSet(), "declares the row")
		})
	}
	rows := booksT7WriterRows()
	for m, want := range booksT7LibraryRows() {
		require.Equal(t, want, rows[m], "%s: the writer's row", m)
	}
}

// Cell: each gated method of the cluster is one gated write of its row, and the
// kind's own Effects admit it: inside Effects it runs HEAD's call; a kind that
// declares less is refused with nothing run; a Preview run runs nothing.
// Mutants, each killed by the named FAIL: call the HEAD implementation without
// the gate in ExecuteReconcile (TestBooksT7A1_GatedMethods/ExecuteReconcile/
// outside_effects: "the apply never ran"); stamp the wrong row in ParseBooks
// (".../ParseBooks/live: the kind's Effects refuse the stamp"); ignore Preview in
// DownloadOLDump (".../DownloadOLDump/preview: ErrPreview").
func TestBooksT7A1_GatedMethods(t *testing.T) {
	match := []reconcile.ReconcileApplyItem{{BookID: "book-year-one", NewPath: "/library/gotham/year-one.m4b"}}
	cand := []scanner.AIParseCandidate{{ID: "book-killing-joke", FilePath: "/library/gotham/killing-joke.m4b"}}
	prev := config.AppConfig.EnableAIParsing
	config.AppConfig.EnableAIParsing = false
	t.Cleanup(func() { config.AppConfig.EnableAIParsing = prev })

	for _, tc := range []struct {
		method string
		kind   tasks.Kind
		// call runs the method; ran reports whether HEAD's implementation was reached.
		call func(w t7Writer) error
		ran  func(g *a1GuardStore, err error) bool
	}{
		{"ExecuteReconcile", "books.reconcile.apply", func(w t7Writer) error {
			return w.ExecuteReconcile(t.Context(), "op-reconcile", func(any) error { return nil }, match, logger.New("test"))
		}, func(g *a1GuardStore, _ error) bool { return slices.Contains(g.called(), "GetBookByID") }},
		{"ParseBooks", "books.library.ai-parse", func(w t7Writer) error {
			sum, err := w.ParseBooks(t.Context(), cand, logger.New("test"))
			if err == nil {
				require.True(t, sum.Disabled, "HEAD's RunAIParseForBooks answered")
				require.Equal(t, 1, sum.BooksNominated, "HEAD's RunAIParseForBooks answered")
			}
			return err
		}, func(_ *a1GuardStore, err error) bool { return err == nil }},
	} {
		t.Run(tc.method, func(t *testing.T) {
			run := func(def tasks.Definition, mode tasks.Mode, effects tasks.Definition) (*a1GuardStore, *writertest.Writer, error) {
				g := &a1GuardStore{}
				s := a1Server(g)
				fence := writertest.ForSet(def.Kind(), tasks.CommonOf(effects).Effects.WriteSet(), mode)
				return g, fence, tc.call(s.booksT7Deps("").NewWriter(fence))
			}
			defs := a1Defs(a1Server(&a1GuardStore{}))
			t.Run("live", func(t *testing.T) {
				g, fence, err := run(defs[tc.kind], tasks.ModeLive, defs[tc.kind])
				require.True(t, tc.ran(g, err), "HEAD's implementation was reached: %v", err)
				require.NoError(t, fence.RequireClean(), "the kind's Effects refuse the stamp")
				require.Len(t, fence.Writes(), 1, "one gated write for the call")
			})
			t.Run("outside effects", func(t *testing.T) {
				g, _, err := run(defs[tc.kind], tasks.ModeLive, defs["books.reconcile.scan"])
				require.ErrorIs(t, err, tasks.ErrOutsideEffects)
				require.Empty(t, g.called(), "the apply never ran")
			})
			t.Run("preview", func(t *testing.T) {
				g, _, err := run(defs[tc.kind], tasks.ModePreview, defs[tc.kind])
				require.ErrorIs(t, err, tasks.ErrPreview)
				require.Empty(t, g.called(), "nothing ran")
			})
		})
	}
	t.Run("OL methods", func(t *testing.T) {
		defs := a1Defs(a1Server(&a1GuardStore{}))
		// The download's sources are the process's own list. Point them at a local
		// server that counts requests, so an ungated DownloadOLDump (the mutant)
		// fails on the count instead of reaching a public host and hanging.
		var downloads atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			downloads.Add(1)
			http.NotFound(w, nil)
		}))
		t.Cleanup(srv.Close)
		prevSources := openlibrary.DumpSources
		openlibrary.DumpSources = []string{srv.URL}
		t.Cleanup(func() { openlibrary.DumpSources = prevSources })
		for _, tc := range []struct {
			name string
			kind tasks.Kind
			call func(w t7Writer) error
		}{
			{"DownloadOLDump", "books.openlibrary.download", func(w t7Writer) error { return w.DownloadOLDump("editions", t.TempDir()) }},
			{"EnsureOLStore", "books.openlibrary.import", func(w t7Writer) error { return w.EnsureOLStore(t.TempDir()) }},
			{"ImportOLDumps", "books.openlibrary.import", func(w t7Writer) error {
				return w.ImportOLDumps(t.Context(), nil, t.TempDir(), []string{"editions"})
			}},
		} {
			t.Run(tc.name+"/outside effects", func(t *testing.T) {
				fence := writertest.ForSet(tc.kind, tasks.CommonOf(defs["books.reconcile.scan"]).Effects.WriteSet(), tasks.ModeLive)
				downloads.Store(0)
				err := tc.call(a1Server(&a1GuardStore{}).booksT7Deps("").NewWriter(fence))
				require.ErrorIs(t, err, tasks.ErrOutsideEffects)
				require.Zero(t, downloads.Load(), "no download was attempted")
			})
			t.Run(tc.name+"/preview", func(t *testing.T) {
				fence := writertest.ForSet(tc.kind, tasks.CommonOf(defs[tc.kind]).Effects.WriteSet(), tasks.ModePreview)
				downloads.Store(0)
				err := tc.call(a1Server(&a1GuardStore{}).booksT7Deps("").NewWriter(fence))
				require.ErrorIs(t, err, tasks.ErrPreview)
				require.Zero(t, downloads.Load(), "no download was attempted")
			})
			t.Run(tc.name+"/no service", func(t *testing.T) {
				fence := writertest.ForSet(tc.kind, tasks.CommonOf(defs[tc.kind]).Effects.WriteSet(), tasks.ModeLive)
				err := tc.call((&Server{}).booksT7Deps("").NewWriter(fence))
				require.ErrorContains(t, err, tc.name)
				require.ErrorContains(t, err, "Server.olService")
			})
		}
	})
}

// Cell: the scan engine is reached on the read view with the server's store
// (HEAD's headReconcile): its first read lands on the store method of the same
// name, and the kind is read-only so it declares no write.
// Mutants, each killed by the named FAIL: return nil without calling the engine
// (TestBooksT7A1_ReconcileScanReadsTheStore: "the scan read the store"); declare
// a write on the kind (".../the kind is read-only").
func TestBooksT7A1_ReconcileScanReadsTheStore(t *testing.T) {
	g := &a1GuardStore{}
	s := a1Server(g)
	err := s.booksT7Deps("").Store.RunReconcileScan(t.Context(), func(any) error { return nil }, nil, reconcile.ScanHooks{})
	require.ErrorContains(t, err, "GetAllBooksCore")
	require.Contains(t, g.called(), "GetAllBooksCore", "the scan read the store")
	require.Empty(t, tasks.CommonOf(a1Defs(s)["books.reconcile.scan"]).Effects.WriteSet(), "the kind is read-only")
}

// Cell: the OpenLibrary kinds take their params as HEAD's native Start did, raw.
// The one narrowing is the import kind refusing a dump type outside the known set
// before the writer (HEAD failed it later, at OLStore.ImportDump after joining it
// onto the directory); the directory and the empty-types default are NOT narrowed
// in the kind (the integrations.manage validated route belongs to the routestart
// adapter). The download kind narrows nothing.
// Mutants, each killed by the named FAIL: drop olRefuseUnknownTypes from the import
// kind (TestBooksT7A1_OLParams/books.openlibrary.import/an out-of-set type:
// "refused before the writer"); add a directory check to either kind
// (".../params pass through raw: the caller's directory" , "the writer got the
// caller's directory"); default empty types in either kind (".../params pass
// through raw: no types", "no types stays no types").
func TestBooksT7A1_OLParams(t *testing.T) {
	dir := t.TempDir()
	prev := config.AppConfig.OpenLibraryDumpDir
	config.AppConfig.OpenLibraryDumpDir = dir
	t.Cleanup(func() { config.AppConfig.OpenLibraryDumpDir = prev })

	for _, kind := range []tasks.Kind{"books.openlibrary.download", "books.openlibrary.import"} {
		t.Run(string(kind), func(t *testing.T) {
			run := func(params string) (*a1OLRecorder, error) {
				rec := &a1OLRecorder{}
				s := a1Server(&a1GuardStore{})
				deps := s.booksT7Deps("")
				inner := deps.NewWriter
				deps.NewWriter = func(w tasks.Writer) t7Writer { rec.t7Writer = inner(w); return rec }
				var def tasks.Definition
				for _, d := range t7KindList(s, deps, nil) {
					if d.Kind() == kind {
						def = d
					}
				}
				_, err := t7RunKind(t, def, tasks.ModeLive, a1Fence(def, tasks.ModeLive), params)
				return rec, err
			}
			if kind == "books.openlibrary.import" {
				t.Run("an out-of-set type", func(t *testing.T) {
					rec, err := run(`{"types":["editions","../authors"]}`)
					require.ErrorContains(t, err, "invalid dump type")
					require.Empty(t, rec.calls, "refused before the writer")
				})
			}
			t.Run("params pass through raw", func(t *testing.T) {
				other := t.TempDir()
				rec, err := run(fmt.Sprintf(`{"types":["works","editions"],"target_dir":%q}`, other))
				require.NoError(t, err)
				require.Equal(t, []string{"works|" + other, "editions|" + other}, rec.typed(kind), "the writer got the caller's directory, types in order")
				rec, err = run(`{"target_dir":""}`)
				require.NoError(t, err)
				require.Empty(t, rec.typed(kind), "no types stays no types")
			})
		})
	}
}

// a1OLRecorder records the OL writes a kind makes without doing them.
type a1OLRecorder struct {
	t7Writer
	calls []string
}

func (r *a1OLRecorder) DownloadOLDump(dumpType, dir string) error {
	r.calls = append(r.calls, "download:"+dumpType+"|"+dir)
	return nil
}

func (r *a1OLRecorder) EnsureOLStore(dir string) error {
	r.calls = append(r.calls, "ensure:"+dir)
	return nil
}

func (r *a1OLRecorder) ImportOLDumps(_ context.Context, _ operations.ProgressReporter, dir string, types []string) error {
	for _, ty := range types {
		r.calls = append(r.calls, "import:"+ty+"|"+dir)
	}
	return nil
}

// typed is the calls as "type|dir", for the kind's own write.
func (r *a1OLRecorder) typed(kind tasks.Kind) []string {
	var out []string
	for _, c := range r.calls {
		if rest, ok := strings.CutPrefix(c, map[tasks.Kind]string{"books.openlibrary.download": "download:", "books.openlibrary.import": "import:"}[kind]); ok {
			out = append(out, rest)
		}
	}
	return out
}

// Cell: reconcile.apply keeps HEAD's param check inside the native kind: an
// unknown match_type is refused before the engine, and a listed one starts and
// reaches the engine (the store read applyMatch makes first).
// Mutants, each killed by the named FAIL: drop reconcileApplyPrecheck from the
// native Run (TestBooksT7A1_ReconcileApplyParams/an unknown match_type: "the
// engine never ran"); run the precheck after the engine (same FAIL).
func TestBooksT7A1_ReconcileApplyParams(t *testing.T) {
	run := func(params string) (*a1GuardStore, error) {
		g := &a1GuardStore{}
		def := a1Defs(a1Server(g))["books.reconcile.apply"]
		_, err := t7RunKind(t, def, tasks.ModeLive, a1Fence(def, tasks.ModeLive), params)
		return g, err
	}
	t.Run("an unknown match_type", func(t *testing.T) {
		g, err := run(`{"matches":[{"book_id":"book-year-one","new_path":"/library/a.m4b","match_type":"vibes"}]}`)
		require.ErrorContains(t, err, "unknown match_type")
		require.Empty(t, g.called(), "the engine never ran")
	})
	t.Run("a listed match_type starts", func(t *testing.T) {
		g, _ := run(`{"matches":[{"book_id":"book-year-one","new_path":"/library/a.m4b","match_type":"hash"}]}`)
		require.Contains(t, g.called(), "GetBookByID", "the engine ran")
	})
}

// Cell (the flip-on cell): with the tasks flip on, no kind this group builds
// writes a family the flip retires. The flip's census counted 204 refusals of
// the form "... in a retired claim of books" by log line; a refusal is an error
// only and a dropped one logs nothing, so a log grep is blind to it. This runs
// each built kind that touches the store against a store that fails on any
// retired-family write, and it walks the bulk write-back loop with enough books
// to reach the old every-tenth-book checkpoint, which is where the one
// retired write of this group was.
// Mutant (the substitute for "restore one CreateOperationResult call": no
// built kind of this group has one in a reachable path, since the only two are
// in the when-scanned pair): restore the v1 SaveCheckpoint every tenth book in
// runBulkWriteBack, killed by FAIL TestBooksT7A1_FlipOn_NoRetiredFamilyWrite/
// books.library.bulk-write-back ("retired-family writes: [SaveOperationState").
func TestBooksT7A1_FlipOn_NoRetiredFamilyWrite(t *testing.T) {
	var ids []string
	for i := range 12 {
		ids = append(ids, fmt.Sprintf("book-%02d", i))
	}
	bulk, _ := json.Marshal(map[string]any{"book_ids": ids})
	apply := `{"matches":[{"book_id":"book-year-one","new_path":"/library/a.m4b"}]}`
	parse, _ := json.Marshal(map[string]any{"books": []scanner.AIParseCandidate{{ID: "book-killing-joke", FilePath: "/library/k.m4b"}}})
	prev := config.AppConfig.EnableAIParsing
	config.AppConfig.EnableAIParsing = false
	t.Cleanup(func() { config.AppConfig.EnableAIParsing = prev })

	for _, tc := range []struct {
		kind   tasks.Kind
		params string
		// reads is false for the parse: with AI parsing off it touches no store
		// at all, so its guard is a watch on a path that writes nothing today.
		reads bool
	}{
		{"books.library.bulk-write-back", string(bulk), true},
		{"books.reconcile.apply", apply, true},
		{"books.library.ai-parse", string(parse), false},
		{"books.reconcile.scan", ``, true},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			g := &a1GuardStore{}
			def := a1Defs(a1Server(g))[tc.kind]
			require.NotNil(t, def)
			err := a1RunKind(t, def, a1Fence(def, tasks.ModeLive), tc.params)
			t.Logf("%s ended with: %v", tc.kind, err)
			require.Empty(t, g.retiredCalls(), "retired-family writes")
			if tc.reads {
				require.NotEmpty(t, g.called(), "the kind reached the store, so the guard watched something")
			}
		})
	}
}

// Cell: the guard's family list is the flip's: every retired family the guard
// names lies under a prefix m4.SourcePrefixes retires (the claims the tasks flip
// turns to ClaimRetired, internal/books/cutover/steps.go), and the undo journal
// (opchange:), which stays, lies under none.
// Mutants, each killed by the named FAIL: map a method to a family that is not
// retired (TestBooksT7A1_GuardNamesRetiredFamilies: "is not a retired family");
// add opchange: to the map (".../opchange: stays").
func TestBooksT7A1_GuardNamesRetiredFamilies(t *testing.T) {
	retired := func(p string) bool {
		return slices.ContainsFunc(m4.SourcePrefixes(), func(s string) bool { return strings.HasPrefix(p, s) })
	}
	for method, family := range a1Retired {
		require.True(t, retired(family), "%s: %s is not a retired family", method, family)
	}
	require.False(t, retired("opchange:"), "opchange: stays")
	for _, f := range a1Retired {
		require.NotEqual(t, "opchange:", f)
	}
}

// requireDoorNeeds asserts the door refused kind, by name, for the missing field.
// The door joins one refusal per kind it cannot build, and a server missing a shared
// field (the pipeline manager, the series cache) fails every kind that reaches it, so
// a bare "needs Server.<field>" is satisfied by a neighbouring kind's refusal and
// cannot tell whether this kind's own Needs entry is there.
func requireDoorNeeds(t *testing.T, err error, kind tasks.Kind, field string) {
	t.Helper()
	require.Error(t, err)
	prefix := "books t7: kind " + string(kind) + " needs Server."
	for _, line := range strings.Split(err.Error(), "\n") {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		fields := strings.Split(strings.TrimPrefix(strings.SplitN(line, ", which is not set", 2)[0], prefix), ", Server.")
		require.Contains(t, fields, field, "the door's refusal of %s names the field", kind)
		return
	}
	require.Failf(t, "the door did not refuse the kind", "no refusal of %s in %q", kind, err.Error())
}
