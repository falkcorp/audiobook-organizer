// file: internal/books/tasklists_test.go
// guid: 5b1e8c34-d902-47a6-8f13-6e0a2c9d7b45

package books

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/books/metaupgrade"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	svcmetafetch "github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/acoustid"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/server"
	"github.com/falkcorp/audiobook-organizer/internal/versions"
	"github.com/falkcorp/audiobook-organizer/internal/walkresume"
)

// A real store under every list's inputs, and recording-free fakes for the
// host-side services (the server's boot passes, its configuration reads and the
// auxiliary stores): the lists are built, never run, so the fakes only have to
// exist.

type fakeWalkRun = walkresume.Run

type listsG2Host struct{}

func (listsG2Host) BackfillExternalIDs(context.Context, bool, func(int, int, string), fakeWalkRun) (bool, error) {
	return false, nil
}

func (listsG2Host) StripMovementAtoms(context.Context, fakeWalkRun) (bool, error) { return false, nil }
func (listsG2Host) RemuxMalformedM4BFiles(context.Context, func(int, int, string), fakeWalkRun) (bool, error) {
	return false, nil
}

func (listsG2Host) TranscodeMalformedM4BFiles(context.Context, func(int, int, string), fakeWalkRun) (bool, error) {
	return false, nil
}

func (listsG2Host) QuarantineKnownBadFiles(context.Context) (int, bool, error) { return 0, false, nil }

type listsG3Host struct{ root string }

func (h listsG3Host) RootDir() string                                     { return h.root }
func (listsG3Host) BackupRetentionDays() int                              { return 7 }
func (listsG3Host) ActivityLogNightlyCompactionEnabled() bool             { return false }
func (listsG3Host) ActivityLogCompactionDays() int                        { return 30 }
func (listsG3Host) ActivityLogRetentionChangeDays() int                   { return 90 }
func (listsG3Host) ActivityLogRetentionDebugDays() int                    { return 7 }
func (listsG3Host) OperationQueueStore() maintenance.OpQueueReader        { return nil }
func (listsG3Host) RunAutoPurgeSoftDeleted(context.Context, string) error { return nil }
func (listsG3Host) CleanupOrphanedTempFiles(string, string) int           { return 0 }
func (listsG3Host) CleanupTrashedVersions(context.Context) (versions.CleanupResult, error) {
	return versions.CleanupResult{}, nil
}
func (listsG3Host) ActivityFlushOp(string) {}
func (listsG3Host) MaintainActivityLog(context.Context, int, int) (int, int, int64, error) {
	return 0, 0, 0, nil
}

func (listsG3Host) CompactActivityEntries(context.Context, time.Time, database.CompactProgress) (database.CompactResult, error) {
	return database.CompactResult{}, nil
}
func (listsG3Host) InvalidateAuthorsCache() {}

type listsG4Host struct{ root string }

func (h listsG4Host) RootDir() string                                 { return h.root }
func (listsG4Host) OperationQueueStore() maintenance.OpQueueReader    { return nil }
func (listsG4Host) HasDedupEngine() bool                              { return false }
func (listsG4Host) HasAIParsing() bool                                { return false }
func (listsG4Host) FileProvenanceStore() database.FileProvenanceStore { return nil }
func (listsG4Host) AIBatchSubmitter() maintenance.AIBatchSubmitter    { return nil }
func (listsG4Host) DedupTriageExactPending(context.Context, bool) (*maintenance.TriageReport, error) {
	return &maintenance.TriageReport{}, nil
}

// listsG5Host is group 5's host: the fixture's store serves every accessor.
type listsG5Host struct {
	s    *database.PebbleStore
	root string
}

func (h listsG5Host) RootDir() string { return h.root }
func (listsG5Host) RunMetadataRefreshScan(context.Context, operations.ProgressReporter) error {
	return nil
}
func (h listsG5Host) OperationQueueStore() maintenance.OpQueueReader { return h.s }
func (listsG5Host) PlanLibraryClone(*database.Book, []database.BookFile) ([]string, error) {
	return nil, nil
}
func (listsG5Host) LibraryITunesPath(p string) string                      { return p }
func (h listsG5Host) BookTagReader() maintenance.BookTagReader             { return h.s }
func (h listsG5Host) VersionPrimaryStore() maintenance.VersionPrimaryStore { return h.s }
func (listsG5Host) MergeBooks(string, []string, string) (int, error)       { return 0, nil }
func (listsG5Host) CloneBookIntoLibrary(*database.Book, []organizer.CloneFile, string) (string, error) {
	return "", nil
}
func (h listsG5Host) MergeUserStateStore() merge.UserStateRepairStore { return h.s }
func (h listsG5Host) MetadataCacheStore() database.MetadataCacheStore { return h.s }
func (listsG5Host) InvalidateAuthorsCache()                           {}

type listsAux struct{}

func (listsAux) OptimizeAIScanStore(context.Context) error { return nil }
func (listsAux) OptimizeOLStore(context.Context) error     { return nil }
func (listsAux) AIScanStoreCompactionStats() (database.CompactionStats, bool) {
	return database.CompactionStats{}, false
}

func (listsAux) OLStoreCompactionStats() (database.CompactionStats, bool) {
	return database.CompactionStats{}, false
}

// listsRuns is the run store the books module holds: it lists and has no Get,
// which is the shape of core's own-kinds view of the run store (module.TaskRows).
// recs is what it lists; bookTaskLists only builds the definitions, so the zero
// value is enough there.
type listsRuns struct{ recs []tasks.RunRecord }

func (l listsRuns) List(_ context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunRecord, error] {
	return func(yield func(tasks.RunRecord, error) bool) {
		for _, r := range l.recs {
			if q.After != "" && r.ID <= q.After {
				continue
			}
			if len(q.Kinds) > 0 && !slices.Contains(q.Kinds, r.Kind) {
				continue
			}
			if !yield(r, nil) {
				return
			}
		}
	}
}

func (listsRuns) ReplaceRows(context.Context, tasks.RunID, string, int, func(int) (tasks.Row, error)) error {
	return nil
}

func (listsRuns) Rows(context.Context, tasks.RunID) iter.Seq2[tasks.Row, error] {
	return func(func(tasks.Row, error) bool) {}
}

// The module's run-store handle has no Get, so the authority-build apply reads
// its plan through an adapter over List. This fixture is the handle's shape: if it
// grew a Get the adapter would be unneeded, and if the adapter stopped accepting a
// List-only store this stops compiling.
var (
	_ maintenance.AuthorityRunLister = listsRuns{}
	_ maintenance.AuthorityRunReader = maintenance.NewAuthorityRunReader(listsRuns{})
)

// The reader made over the module's List-only handle finds a plan run among the
// listed runs and answers ErrRunNotFound for one that is not there.
func TestF5_AuthorityRunReaderOverTheModuleHandle(t *testing.T) {
	const kind = tasks.Kind("books.maintenance.authority-build")
	recs := []tasks.RunRecord{{ID: "run-1", Kind: kind}, {ID: "run-2", Kind: kind}}
	r := maintenance.NewAuthorityRunReader(listsRuns{recs: recs})
	got, err := r.Get(context.Background(), "run-2")
	require.NoError(t, err)
	require.Equal(t, tasks.RunID("run-2"), got.ID)
	_, err = r.Get(context.Background(), "run-3")
	require.ErrorIs(t, err, tasks.ErrRunNotFound)
}

type listsUpgrader struct{}

func (listsUpgrader) RunUpgrade(context.Context, int, operations.ProgressReporter) (*metabatch.UpgradeResult, error) {
	return &metabatch.UpgradeResult{}, nil
}

type listsCandidates struct{}

func (listsCandidates) GetCachedCandidates(string) (*database.MetadataCandidateCache, bool, error) {
	return nil, false, nil
}

type listsProtectedCache struct{}

func (listsProtectedCache) Refresh() error          { return nil }
func (listsProtectedCache) IsProtected(string) bool { return false }

// listsFixture is the inputs of bookTaskLists over a real Pebble store.
func listsFixture(t *testing.T) taskListInputs {
	t.Helper()
	root := filepath.Join(t.TempDir(), "library")
	store, err := database.NewPebbleStore(filepath.Join(t.TempDir(), "db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	// The lists are built, never run: a zero engine is never called.
	emb := database.NewEmbeddingStore(store.DB())
	eng := &dedupengine.Engine{}
	return taskListInputs{
		Schedules: NewSchedules(ScheduleDeps{}),
		Held: maintenance.HeldTaskInputs{
			Ops: store, Host: struct{ maintenance.G6BootHost }{},
			ActivityFullDetailDays: func() int { return 30 }, StandDownKey: "books.library.scan",
			RootDir: func() string { return root }, ITunesRoots: func() ([]string, error) { return nil, nil },
		},
		Maintenance: maintenance.BooksTaskInputs{
			Jobs:      store,
			G2Source:  store,
			G2Host:    listsG2Host{},
			RootDir:   func() string { return root },
			G3Source:  store,
			G3Host:    listsG3Host{root: root},
			Runs:      listsRuns{},
			Ops:       store,
			G4Host:    listsG4Host{root: root},
			G5Host:    listsG5Host{s: store, root: root},
			AuxStores: listsAux{},
			G1: maintenance.G1Inputs{
				FetchStore: store,
				NewFetchService: func(gated svcmetafetch.Store) *svcmetafetch.Service {
					return svcmetafetch.NewService(gated)
				},
				NewTranscriptionRunners: func(*svcmetafetch.Service) maintenance.TranscriptionRunners { return nil },
				ManualOnly:              applygate.ManualOnlyReaders{Files: store, Series: store, Authors: store, Tags: store},
				AIJournalRetentionDays:  func() int { return 0 },
				InvalidateAuthorsCache:  func() {},
				InvalidateDedupCache:    func() {},
			},
			G7: maintenance.G7Inputs{
				Reads: store, Writes: store,
				InvalidateSeriesCache: func() {},
				SupportedExtensions:   func() []string { return []string{".m4b"} },
			},
			StandDownKey: tasks.Key("books.library.scan"),
		},
		Metafetch: metafetch.BooksTaskInputs{
			Source:     store,
			Candidates: listsCandidates{},
			Scoring:    func() config.MetadataScoringConfig { return config.MetadataScoringConfig{} },
			NewAudible: func() metafetch.AudibleSearcher { return nil },
			RootDir:    func() string { return "" },
		},
		Deluge: deluge.BooksTaskInputs{
			Source:  store,
			Cache:   listsProtectedCache{},
			Config:  &config.Config{},
			RootDir: func() string { return "/gotham/library" },
		},
		Acoustid: acoustid.BooksTaskInputs{
			Plugin: &acoustid.Plugin{},
			Source: store,
		},
		DedupEnabled: true,
		Dedup: dedup.BooksTaskInputs{
			Source:     store,
			Indexes:    store,
			Embeddings: emb,
			NewEngine:  func(tasks.Writer) dedup.WriteEngine { return eng },
			Engine:     eng,
			Config:     config.Get,
		},
		MetaUpgrade: metaupgrade.Inputs{
			Upgrader:     listsUpgrader{},
			StandDownKey: tasks.Key("books.library.scan"),
		},
		Repairs: repairs.BooksTaskInputs{
			// The real fixers, so every one of their permission atoms must
			// resolve through books' own atom table.
			Fixers:   (&maintenance.Plugin{}).Repairs().List(),
			Guard:    store,
			Stores:   store,
			PlanRows: listsPlanRows{},
			Client:   func() tasks.Client { return nil },
			BindStores: func(ctx context.Context) context.Context {
				return repairs.WithStores[maintenance.FixerStores](ctx, listsFixerStores{})
			},
			StandDownKey: tasks.Key("books.library.scan"),
		},
		ServerT7: server.T7TaskInputs{
			// A zero server: bookTaskLists only builds the definitions, and no
			// definition reads the server until it runs.
			Server:       &server.Server{},
			StandDownKey: tasks.Key("books.library.scan"),
		},
	}
}

// listsPlanRows is the kernel's plan-row reader, which this fixture has no run
// for: bookTaskLists only builds the definitions.
type listsPlanRows struct{}

func (listsPlanRows) PlanOf(context.Context, tasks.RunID) (string, error) { return "", nil }
func (listsPlanRows) PlannedRow(context.Context, tasks.RunID, string) (json.RawMessage, bool, error) {
	return nil, false, nil
}

// notYetBuilt are the scheduled kinds bookTaskLists does not carry yet, each with
// the piece that will. An entry fails the test the moment its kind appears in the
// lists, so the table shrinks as the builders land and nothing is silently
// dropped.
var notYetBuilt = map[tasks.Kind]string{}

// scheduleSig is what a schedule reports through its accessors. tasks.CommonOf
// deep-copies the Schedule (a definition and its caller never share one), so
// pointer identity with the hook's schedule is not observable; the config key is
// unique per kind (TestF5_ScheduleKeysAreUniquePerKind), so it ties a definition
// to the hook's schedule for that kind, and the rest guards the copy.
type scheduleSig struct {
	key                                              string
	every                                            time.Duration
	onStart, startGate, intervalGate, paramsFn, live bool
	preview                                          bool
	missed                                           tasks.MissedPolicy
	params                                           string
	open, startOpen, intervalOn, windowOpen          bool
}

func sigOf(s *tasks.Schedule) scheduleSig {
	return scheduleSig{
		key: s.ConfigKey(), every: s.Interval(), onStart: s.RunsOnStart(),
		startGate: s.HasStartGate(), intervalGate: s.HasIntervalGate(), paramsFn: s.HasParamsFunc(),
		live: s.IsLive(), preview: s.IsPreview(), missed: s.OnMissed(), params: string(s.RunParams()),
		open: s.Open(), startOpen: s.StartOpen(), intervalOn: s.IntervalEnabled(), windowOpen: s.WindowOpen(),
	}
}

func TestF5_ScheduleKeysAreUniquePerKind(t *testing.T) {
	hook := NewSchedules(ScheduleDeps{})
	seen := map[string]tasks.Kind{}
	for _, k := range ScheduledKinds() {
		s := hook(k)
		require.NotNil(t, s, k)
		key := s.ConfigKey()
		if prev, dup := seen[key]; dup {
			t.Fatalf("kinds %s and %s share schedule key %q: a schedule comparison cannot tell them apart", prev, k, key)
		}
		seen[key] = k
	}
}

func TestF5_ScheduledKindsRegistered(t *testing.T) {
	// The real-module subtest runs this test again in a child process (a boot with
	// the predicate on needs the process's ops recorder untouched, and the lists
	// fixture below makes it). The child runs the subtest alone.
	if os.Getenv(freshProcessEnv) != "" {
		t.Run("real module", registeredByTheRealModule)
		return
	}
	in := listsFixture(t)
	defs, err := bookTaskLists(in)
	require.NoError(t, err)

	byKind := map[tasks.Kind]tasks.Definition{}
	for _, d := range defs {
		require.NotContains(t, byKind, d.Kind(), "kind %s is in the lists twice", d.Kind())
		byKind[d.Kind()] = d
		require.Empty(t, tasks.Problems(d), d.Kind())
	}

	scheduled := map[tasks.Kind]bool{}
	for _, k := range ScheduledKinds() {
		scheduled[k] = true
		if _, ok := byKind[k]; !ok {
			require.Contains(t, notYetBuilt, k, "scheduled kind %s is in no list and not in notYetBuilt", k)
		}
	}
	for k, owner := range notYetBuilt {
		require.NotContains(t, byKind, k, "%s is built now: drop it from notYetBuilt (was waiting on %s)", k, owner)
		_, withheld := withheldKinds()[k]
		require.True(t, scheduled[k] || withheld, "notYetBuilt names %s, which is neither a scheduled kind nor withheld by bookTaskLists", k)
	}
	for k, why := range withheldKinds() {
		require.Contains(t, notYetBuilt, k, "bookTaskLists withholds %s (%s) and notYetBuilt does not say so", k, why)
		require.NotContains(t, byKind, k, "%s is withheld and still in the lists", k)
	}

	// The hook the lists were built with is the one books ships.
	hook := in.Schedules
	for k, d := range byKind {
		got := tasks.CommonOf(d).Schedule
		if !scheduled[k] {
			require.Nil(t, got, "%s is outside ScheduledKinds but carries a schedule", k)
			continue
		}
		require.NotNil(t, got, "%s is scheduled but its definition has no schedule", k)
		require.Equal(t, sigOf(hook(k)), sigOf(got), "%s carries another kind's schedule", k)
	}

	// The same holds for what the real module registers: the lists reach
	// Registrar.Tasks from Register with the predicate on, every scheduled kind
	// the lists carry is registered with its schedule, and the schedule's live
	// gates answer from the booted server, not from absent hooks.
	t.Run("real module", registeredByTheRealModule)
}

// registeredByTheRealModule is TestF5_ScheduledKindsRegistered's real-module
// subtest: it boots the composition with the predicate on, in a child process.
func registeredByTheRealModule(t *testing.T) {
	if parent, _ := inFreshProcess(t); parent {
		return
	}
	var rec module.Registrations
	c := bootComposedWith(t, false, "", nil, nil, nil, func(m module.Module) module.Module {
		return registrationTap{Module: m, rec: &rec}
	})

	// Check the actual registrations, including builds and AI callbacks
	// that are not returned by bookTaskLists.
	checkNotice := func(d tasks.Definition) {
		common := tasks.CommonOf(d)
		if !common.Background {
			require.NotZero(t, common.Notify, "%s lacks a notification policy", d.Kind())
			t.Logf("| %s | %v | %s |", d.Kind(), d.Shape(), common.Notify)
		}
	}
	for _, index := range rec.Derived {
		if index.Build != nil {
			checkNotice(index.Build)
		}
	}
	reg := map[tasks.Kind]tasks.Definition{}
	for _, d := range rec.Tasks {
		checkNotice(d)
		require.NotContains(t, reg, d.Kind(), "kind %s registered twice", d.Kind())
		reg[d.Kind()] = d
		require.Empty(t, tasks.Problems(d), d.Kind())
	}
	require.NotEmpty(t, reg, "Register recorded no task definition with the predicate on")
	// The manifest ledger is the lists' kinds plus the AI batch apply kinds
	// (ai_flip.go), which Register registers when the kernel hands a router.
	ledger := append(append([]tasks.Kind(nil), taskLedger()...), aiTaskLedger()...)
	for k := range reg {
		require.Contains(t, ledger, k, "%s is registered but not in the manifest ledger", k)
	}
	// The dedup list registers only on a server with a dedup plugin (HEAD's
	// condition, server.TaskInputs.DedupEnabled), which this composition, with
	// embedding off, does not have. The ledger lists those kinds whatever the
	// server (a ledger kind need not register; a registered kind must be listed),
	// so they are the one allowed gap.
	dedupList := map[tasks.Kind]bool{}
	for _, d := range dedupKindsForPairCell(module.Deps{}) {
		dedupList[d.Kind()] = true
	}
	for _, k := range taskLedger() {
		if dedupList[k] {
			continue
		}
		require.Contains(t, reg, k, "%s is in the manifest ledger but Register did not register it", k)
	}

	// books.deluge.path-update by name (F6-03's boot check refuses a missing one),
	// against HEAD's deluge.path-update (internal/plugins/deluge/path_update.go:35):
	// event-driven with no schedule, the settings.manage atom by default, one run
	// per book, and a writer of files only.
	pu, ok := reg["books.deluge.path-update"]
	require.True(t, ok, "books.deluge.path-update is not registered with the predicate on")
	puc := tasks.CommonOf(pu)
	require.Nil(t, puc.Schedule, "path-update is event-driven at HEAD and carries no schedule")
	require.Equal(t, tasks.Key("books.deluge.path-update"), puc.ConcurrencyKey)
	require.NotNil(t, puc.Dedupe.Key, "path-update folds a queued start for the same book")
	require.Equal(t, []tasks.Resource{tasks.Res("books", "files")}, puc.Effects.WriteSet())
	var settings []rbac.Permission
	for _, a := range AtomTable() {
		if a.Name == "settings.manage" {
			settings = a.Scopes
		}
	}
	require.NotEmpty(t, settings)
	require.ElementsMatch(t, settings, puc.Perms.Start.Permissions(), "path-update starts under HEAD's settings.manage atom")

	// HEAD-parity row (path_update.go:33-63 and the deluge kinds table), except
	// Resume: a restart re-runs it from the start with the run's own params
	// (FromZero since 2026-12-07; the move is idempotent), normal priority, a one
	// minute attempt. Start is the whole settings.manage atom (every scope
	// required, which is how the atom spells "holds settings.manage"), and no
	// viewer reaches it: core:settings.manage is action-class, outside what the
	// kernel's SEC-9 check lets a viewer hold, and the kind carries no
	// StartableByViewers reason.
	require.Equal(t, tasks.ResumeFromZero, puc.Resume, "a restart re-runs the path update from the start with its own params")
	require.Equal(t, tasks.PriorityNormal, puc.Priority)
	require.Equal(t, time.Minute, puc.Timeout)
	require.Equal(t, rbac.KindAllOf, puc.Perms.Start.Kind(), "settings.manage is the atom, every scope of it")
	require.Empty(t, puc.Perms.StartableByViewers, "no viewer starts a torrent move")
	require.Empty(t, puc.Perms.OwnerRouteOnly, "the generic start route runs it (HEAD's op start route did)")

	// Permissions.SystemStart (core/tasks): path-update is started by the
	// relocation consumer's outbox dispatch as the books system actor, which
	// cannot hold the settings.manage expansion (core:system.manage is
	// AuthRequired), so it carries the reviewed reason exactly when the manifest
	// lists that consumer (relocationConsumerListed, the one predicate). The kernel
	// refuses a flag with no declaration at boot, so on a branch whose manifest
	// lists none the kind carries none. Its Start is untouched above: a person's
	// start keeps the whole atom either way.
	consumerListed := relocationConsumerListed()
	require.Equal(t, consumerListed, puc.Perms.SystemStart != "",
		"path-update carries SystemStart exactly when the relocation consumer is listed (listed=%v)", consumerListed)

	// The set of kinds that carry SystemStart is derived from the declarations,
	// not listed: every kind with a Schedule (the scheduler's tick starts it)
	// and every child such a kind declares in Enqueues, every Debounce kind (a flush is the executor's own start, core/tasks
	// refuses one without the flag), every AI batch apply kind (core's batch
	// poll starts it as books' system actor, ai.BatchApplyTask) and the kind a
	// ConsumeIntoTask consumer of books declares. A flag on any other kind is an
	// unused grant, and a scheduled kind without it could never be started by
	// the scheduler once its Start asks for core:system.manage.
	consumerTargets := map[tasks.Kind]bool{}
	if consumerListed {
		consumerTargets["books.deluge.path-update"] = true
	}
	batchApply := map[tasks.Kind]bool{}
	for _, k := range aiTaskLedger() {
		batchApply[k] = true
	}
	// A child a scheduled parent declares in Enqueues is started by that
	// parent's system-started run (taskkit.SetEnqueuedBy).
	childOfScheduled := map[tasks.Kind]bool{}
	for _, d := range reg {
		if c := tasks.CommonOf(d); c.Schedule != nil {
			for _, ck := range c.Enqueues {
				childOfScheduled[ck] = true
			}
		}
	}
	for k, d := range reg {
		c := tasks.CommonOf(d)
		scheduled, debounced := c.Schedule != nil, c.Debounce != nil
		require.Equal(t, scheduled || debounced || batchApply[k] || childOfScheduled[k] || consumerTargets[k], c.Perms.SystemStart != "",
			"%s: SystemStart is set exactly for a scheduled, debounced or batch apply kind, a scheduled parent's child or a declared consumer's target (scheduled=%v debounced=%v apply=%v child=%v target=%v)",
			k, scheduled, debounced, batchApply[k], childOfScheduled[k], consumerTargets[k])
	}

	hook := NewSchedules(ScheduleDeps{})
	for _, k := range ScheduledKinds() {
		d, ok := reg[k]
		if !ok && dedupList[k] {
			continue // the dedup list: this composition has no dedup plugin (above)
		}
		if !ok {
			require.Contains(t, notYetBuilt, k, "scheduled kind %s is neither registered nor in notYetBuilt", k)
			continue
		}
		got := tasks.CommonOf(d).Schedule
		require.NotNil(t, got, "%s is scheduled but registered without its schedule", k)
		want := hook(k)
		require.Equal(t, want.ConfigKey(), got.ConfigKey(), "%s registered with another kind's schedule", k)
		require.Equal(t, want.Interval(), got.Interval(), k)
		require.Equal(t, want.IsLive(), got.IsLive(), k)
	}
	for k := range notYetBuilt {
		require.NotContains(t, reg, k, "%s is registered: drop it from notYetBuilt", k)
	}

	// The presence gates read the server's services through ScheduleDeps. A
	// hook left nil reads as the service being absent and closes the
	// schedule for good, which is what these kinds would do if the wiring
	// dropped it.
	hooks := c.srv.ScheduleHooks()
	require.True(t, hooks.HasActivitySvc(), "the booted server has no activity service: the check below proves nothing")
	require.True(t, hooks.HasMetadataFetchSvc(), "the booted server has no metadata fetch service: the check below proves nothing")
	for k, present := range map[tasks.Kind]bool{
		"books.maintenance.cleanup-activity-log": hooks.HasActivitySvc(),
		"books.scheduler.metadata-upgrade":       hooks.HasMetadataFetchSvc(),
	} {
		got := tasks.CommonOf(reg[k]).Schedule
		require.NotNil(t, got, k)
		require.Equal(t, present, got.IntervalEnabled(), "%s: its schedule gate does not follow the server's service", k)
		require.Equal(t, present, got.WindowOpen(), "%s: its window gate does not follow the server's service", k)
	}
}

// registrationTap is a module whose Register also reads back what it recorded,
// through the idempotent Registrar.Close. A module that calls Close inside
// Register loses nothing (core/module/registrar.go).
type registrationTap struct {
	module.Module
	rec *module.Registrations
}

func (m registrationTap) Register(r *module.Registrar) error {
	err := m.Module.Register(r)
	*m.rec = r.Close()
	return err
}

// The hook reaches every list. A kind outside ScheduledKinds never shows a
// dropped hook (maintenance group 2 has none), so build the lists with a hook
// that schedules every kind and require every definition to carry it.
func TestF5_EveryKindTakesTheHook(t *testing.T) {
	probe := NewSchedules(ScheduleDeps{})("books.maintenance.trash-cleanup")
	require.NotNil(t, probe)
	in := listsFixture(t)
	in.Schedules = func(tasks.Kind) *tasks.Schedule { return probe }
	defs, err := bookTaskLists(in)
	require.NoError(t, err)
	var unscheduled []string
	for _, d := range defs {
		// The repairs kinds are operator-started fixers: repairs.KindDeps has no
		// schedule hook, so they carry none whatever books ships.
		if strings.HasPrefix(string(d.Kind()), "books.repairs.") {
			continue
		}
		// A kind only its owner route starts, with params naming what to act on
		// (books.operations.revert: the operation to revert;
		// books.dedup.candidate-merge: the pairs to merge;
		// books.dedup.narrator-merge, books.dedup.publisher-merge: the records
		// to fold), has nothing a
		// schedule could start.
		if tasks.CommonOf(d).Perms.OwnerRouteOnly != "" && (d.Kind() == "books.operations.revert" || d.Kind() == "books.dedup.candidate-merge" || d.Kind() == "books.dedup.narrator-merge" || d.Kind() == "books.dedup.publisher-merge") {
			require.Nil(t, tasks.CommonOf(d).Schedule, "%s is started only by its route", d.Kind())
			continue
		}
		// Batch children are started only by their parent, never on a schedule.
		switch d.Kind() {
		case "books.maintenance.extract-wav-clips.batch", "books.maintenance.transcribe-file-intros.batch", "books.maintenance.intro-migrate-single-file.batch":
			require.Nil(t, tasks.CommonOf(d).Schedule, "%s must remain parent-started", d.Kind())
			continue
		}
		// A Debounce kind is started by its triggers and may not be scheduled
		// (dedup.check-book), so it ignores the hook by design.
		if tasks.CommonOf(d).Debounce != nil {
			require.Nil(t, tasks.CommonOf(d).Schedule, "%s is a Debounce kind and must stay unscheduled", d.Kind())
			continue
		}
		if tasks.CommonOf(d).Schedule == nil {
			unscheduled = append(unscheduled, string(d.Kind()))
		}
	}
	require.Empty(t, unscheduled, "kinds that did not take the schedule hook")
}

// Every books kind states taskmanage.Requirement as its Perms.Manage (owner
// ruling 2026-11-22): the eight-scope AllOf of HEAD's settings.manage, which
// gates the v1 operations control routes. A kind added to a list without it is
// refused at registration (tasks.Problems), and one that names something
// narrower or wider shows here.
func TestF5_EveryBuiltKindStatesTheBooksManage(t *testing.T) {
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	require.NotEmpty(t, defs)
	want := taskmanage.Requirement()
	for _, d := range defs {
		got := tasks.CommonOf(d).Perms.Manage
		require.Equal(t, want.Kind(), got.Kind(), "%s: Perms.Manage kind", d.Kind())
		require.Equal(t, want.Permissions(), got.Permissions(), "%s: Perms.Manage scopes", d.Kind())
	}
}

// Every list bookTaskLists is meant to carry is in it. The schedule check cannot
// see a dropped list whose kinds are unscheduled (all of deluge), so
// each list is pinned by one kind it owns.
func TestF5_EveryBuiltListIsCarried(t *testing.T) {
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	have := map[tasks.Kind]bool{}
	for _, d := range defs {
		have[d.Kind()] = true
	}
	for list, sentinel := range map[string]tasks.Kind{
		"maintenance jobs":  "books.maintenance.fix-file-modes",
		"maintenance g2":    "books.maintenance.external-id-backfill",
		"maintenance g3":    "books.maintenance.purge-deleted",
		"maintenance g4":    "books.maintenance.dedupe-book-file-rows",
		"aux-store-compact": "books.maintenance.aux-store-compact",
		"metafetch":         "books.metafetch.asin-backfill",
		"deluge":            "books.deluge.centralize",
		"acoustid":          "books.acoustid.reset-all",
		"metaupgrade":       "books.scheduler.metadata-upgrade",
		"repairs":           "books.repairs.folder-books",
		"maintenance g7":    "books.maintenance.reports-prune",
	} {
		require.True(t, have[sentinel], "the %s list is not in bookTaskLists (no %s)", list, sentinel)
	}
}

// The Repairs list carries one kind per fixer the maintenance plugin offers, none
// dropped and none invented.
func TestF5_RepairsListCarriesEveryFixer(t *testing.T) {
	in := listsFixture(t)
	defs, err := bookTaskLists(in)
	require.NoError(t, err)
	have := map[tasks.Kind]bool{}
	for _, d := range defs {
		have[d.Kind()] = true
	}
	for _, f := range in.Repairs.Fixers {
		require.True(t, have[tasks.Kind(repairs.KindPrefix+f.ID())], "fixer %s has no kind", f.ID())
	}
	n := 0
	for k := range have {
		if strings.HasPrefix(string(k), repairs.KindPrefix) {
			n++
		}
	}
	require.Equal(t, len(in.Repairs.Fixers), n)
}

// kindsOf is the set of kinds bookTaskLists builds over in.
func kindsOf(t *testing.T, in taskListInputs) map[tasks.Kind]bool {
	t.Helper()
	defs, err := bookTaskLists(in)
	require.NoError(t, err)
	out := map[tasks.Kind]bool{}
	for _, d := range defs {
		out[d.Kind()] = true
	}
	return out
}

// A server with embedding disabled has no dedup engine and no embedding store, so
// HEAD builds no dedup plugin and registers none of its operations. The flip says
// so with DedupEnabled=false (never by leaving Dedup's fields nil): every
// non-dedup kind is built, the dedup kinds are exactly absent, and the zero Dedup
// inputs are not an error. Enabled with no NewEngine (until the gated engine) is
// the dedup list less its engine kinds; enabled with one is the whole list.
func TestF5_DedupListFollowsDedupEnabled(t *testing.T) {
	full := kindsOf(t, listsFixture(t))

	noEngine := listsFixture(t)
	noEngine.Dedup.NewEngine = nil
	withoutEngine := kindsOf(t, noEngine)

	off := listsFixture(t)
	off.DedupEnabled = false
	off.Dedup = dedup.BooksTaskInputs{} // embedding disabled: none of these exist
	disabled := kindsOf(t, off)

	var dedupKinds []tasks.Kind
	for k := range full {
		if !disabled[k] {
			dedupKinds = append(dedupKinds, k)
		}
	}
	require.Len(t, dedupKinds, 32, "the dedup list is the kinds only DedupEnabled adds")
	for k := range disabled {
		require.True(t, full[k], "%s is built only when dedup is off", k)
	}
	require.Len(t, full, len(disabled)+32)

	engine := map[tasks.Kind]bool{}
	for _, k := range dedup.EngineKinds() {
		engine[k] = true
	}
	for _, k := range dedupKinds {
		require.Equal(t, !engine[k], withoutEngine[k], "%s with no NewEngine", k)
	}
	require.Len(t, withoutEngine, len(disabled)+20)
}

func TestF5_BookTaskListsBuild(t *testing.T) {
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	t.Logf("%d definitions", len(defs))
}

// A dependency the maintenance lists need and the caller left nil refuses at
// build time, by name: the kind would otherwise register and fail at its first
// run with a refusal nobody reads at boot. The hook is copied into every
// package's inputs, so a nil hook refuses there too.
func TestF5_MissingMaintenanceInputRefusesByName(t *testing.T) {
	for name, mutate := range map[string]func(*taskListInputs){
		"Jobs":                      func(in *taskListInputs) { in.Maintenance.Jobs = nil },
		"G2Source":                  func(in *taskListInputs) { in.Maintenance.G2Source = nil },
		"G2Host":                    func(in *taskListInputs) { in.Maintenance.G2Host = nil },
		"RootDir":                   func(in *taskListInputs) { in.Maintenance.RootDir = nil },
		"G3Source":                  func(in *taskListInputs) { in.Maintenance.G3Source = nil },
		"G3Host":                    func(in *taskListInputs) { in.Maintenance.G3Host = nil },
		"Runs":                      func(in *taskListInputs) { in.Maintenance.Runs = nil },
		"Ops":                       func(in *taskListInputs) { in.Maintenance.Ops = nil },
		"G4Host":                    func(in *taskListInputs) { in.Maintenance.G4Host = nil },
		"AuxStores":                 func(in *taskListInputs) { in.Maintenance.AuxStores = nil },
		"StandDownKey":              func(in *taskListInputs) { in.Maintenance.StandDownKey = "" },
		"G5Host":                    func(in *taskListInputs) { in.Maintenance.G5Host = nil },
		"G1.ManualOnly.Files":       func(in *taskListInputs) { in.Maintenance.G1.ManualOnly.Files = nil },
		"G1.ManualOnly.Series":      func(in *taskListInputs) { in.Maintenance.G1.ManualOnly.Series = nil },
		"G1.ManualOnly.Authors":     func(in *taskListInputs) { in.Maintenance.G1.ManualOnly.Authors = nil },
		"G1.ManualOnly.Tags":        func(in *taskListInputs) { in.Maintenance.G1.ManualOnly.Tags = nil },
		"G1.AIJournalRetentionDays": func(in *taskListInputs) { in.Maintenance.G1.AIJournalRetentionDays = nil },
		"G1.InvalidateAuthorsCache": func(in *taskListInputs) { in.Maintenance.G1.InvalidateAuthorsCache = nil },
		"G1.InvalidateDedupCache":   func(in *taskListInputs) { in.Maintenance.G1.InvalidateDedupCache = nil },
		"G7.Reads":                  func(in *taskListInputs) { in.Maintenance.G7.Reads = nil },
		"G7.Writes":                 func(in *taskListInputs) { in.Maintenance.G7.Writes = nil },
		"G7.InvalidateSeriesCache":  func(in *taskListInputs) { in.Maintenance.G7.InvalidateSeriesCache = nil },
		"G7.SupportedExtensions":    func(in *taskListInputs) { in.Maintenance.G7.SupportedExtensions = nil },
		"Dedup.Source":              func(in *taskListInputs) { in.Dedup.Source = nil },
		"Dedup.Indexes":             func(in *taskListInputs) { in.Dedup.Indexes = nil },
		"Dedup.Embeddings":          func(in *taskListInputs) { in.Dedup.Embeddings = nil },
		"Dedup.Engine":              func(in *taskListInputs) { in.Dedup.Engine = nil },
		"Dedup.Config":              func(in *taskListInputs) { in.Dedup.Config = nil },
		"Schedules":                 func(in *taskListInputs) { in.Schedules = nil },
	} {
		t.Run(name, func(t *testing.T) {
			in := listsFixture(t)
			mutate(&in)
			_, err := bookTaskLists(in)
			require.Error(t, err)
			if field, ok := strings.CutPrefix(name, "Dedup."); ok {
				// the dedup package names its own inputs, in its own error
				require.Contains(t, err.Error(), "dedup: BooksTaskLists: missing input(s): ["+field+"]")
				return
			}
			require.Contains(t, err.Error(), name)
		})
	}
}

// A typed nil in an interface input (a nil *PebbleStore or *listsG2Host handed
// over as the interface) is != nil but is not a dependency: it is refused by name
// at build time, as a nil is, where it would otherwise register the kinds and
// dereference nothing at the first run. One cell per interface input.
func TestF5_TypedNilMaintenanceInputRefusesByName(t *testing.T) {
	var store *database.PebbleStore
	for name, mutate := range map[string]func(*taskListInputs){
		"Jobs":                  func(in *taskListInputs) { in.Maintenance.Jobs = store },
		"G2Source":              func(in *taskListInputs) { in.Maintenance.G2Source = store },
		"G2Host":                func(in *taskListInputs) { in.Maintenance.G2Host = (*listsG2Host)(nil) },
		"G3Source":              func(in *taskListInputs) { in.Maintenance.G3Source = store },
		"G3Host":                func(in *taskListInputs) { in.Maintenance.G3Host = (*listsG3Host)(nil) },
		"Runs":                  func(in *taskListInputs) { in.Maintenance.Runs = (*listsRuns)(nil) },
		"Ops":                   func(in *taskListInputs) { in.Maintenance.Ops = store },
		"G4Host":                func(in *taskListInputs) { in.Maintenance.G4Host = (*listsG4Host)(nil) },
		"AuxStores":             func(in *taskListInputs) { in.Maintenance.AuxStores = (*listsAux)(nil) },
		"G5Host":                func(in *taskListInputs) { in.Maintenance.G5Host = (*listsG5Host)(nil) },
		"G1.ManualOnly.Files":   func(in *taskListInputs) { in.Maintenance.G1.ManualOnly.Files = store },
		"G1.ManualOnly.Series":  func(in *taskListInputs) { in.Maintenance.G1.ManualOnly.Series = store },
		"G1.ManualOnly.Authors": func(in *taskListInputs) { in.Maintenance.G1.ManualOnly.Authors = store },
		"G1.ManualOnly.Tags":    func(in *taskListInputs) { in.Maintenance.G1.ManualOnly.Tags = store },
		"G7.Reads":              func(in *taskListInputs) { in.Maintenance.G7.Reads = store },
		"G7.Writes":             func(in *taskListInputs) { in.Maintenance.G7.Writes = store },
		"Dedup.Source":          func(in *taskListInputs) { in.Dedup.Source = store },
		"Dedup.Indexes":         func(in *taskListInputs) { in.Dedup.Indexes = store },
	} {
		t.Run(name, func(t *testing.T) {
			in := listsFixture(t)
			mutate(&in)
			_, err := bookTaskLists(in)
			require.Error(t, err)
			if field, ok := strings.CutPrefix(name, "Dedup."); ok {
				require.Contains(t, err.Error(), "dedup: BooksTaskLists: missing input(s): ["+field+"]")
				return
			}
			require.Contains(t, err.Error(), name)
		})
	}
}

// A server with no metadata fetch service sets none of the three fetch inputs and
// still boots: both fetch kinds are in the lists (their start refuses by name, as
// HEAD's do without the service; maintenance's
// TestBooksT6G1Deps_NoFetchServiceRefusesTheFetchKindsByName runs that start).
func TestF5_BootWithNoFetchServiceRegistersTheFetchKinds(t *testing.T) {
	in := listsFixture(t)
	in.Maintenance.G1.FetchStore = nil
	in.Maintenance.G1.NewFetchService = nil
	in.Maintenance.G1.NewTranscriptionRunners = nil
	got := kindsOf(t, in)
	want := kindsOf(t, listsFixture(t))
	require.Equal(t, want, got, "a server with no fetch service registers the same kinds")
	for _, k := range []tasks.Kind{"books.maintenance.resolve-production-authors", "books.maintenance.auto-match-transcribed"} {
		require.True(t, got[k], k)
	}
}

// listsFixerStores is a real (non-nil) fixer-stores value for the fixture's
// BindStores. No fixer runs here, so the embedded interface is never called.
type listsFixerStores struct{ maintenance.FixerStores }

// A BindStores that binds nothing is refused by name, not accepted because it is
// non-nil.
func TestF5_NoOpBindStoresRefusesByName(t *testing.T) {
	in := listsFixture(t)
	in.Repairs.BindStores = func(ctx context.Context) context.Context { return ctx }
	defs, err := bookTaskLists(in)
	require.ErrorContains(t, err, "Repairs.BindStores binds no maintenance.FixerStores")
	require.Nil(t, defs)
}

// TestF5_NoHEADScheduledKindIsNotYetBuilt is the flip's own gate on notYetBuilt:
// every kind in it is one HEAD runs today (a schedule, or an operation the UI
// starts) that the native lists do not carry yet, so the native registration
// cannot be the one production runs while any is left. Production runs the
// native registration, so the table must stay empty.
func TestF5_NoHEADScheduledKindIsNotYetBuilt(t *testing.T) {
	scheduled := map[tasks.Kind]bool{}
	for _, k := range ScheduledKinds() {
		scheduled[k] = true
	}
	var left []string
	for k, owner := range notYetBuilt {
		kind := "operation HEAD runs on request"
		if scheduled[k] {
			kind = "HEAD schedules it"
		}
		left = append(left, fmt.Sprintf("%s (%s; waits on %s)", k, kind, owner))
	}
	slices.Sort(left)
	require.Empty(t, left, "the tasks flip is on and %d kind(s) HEAD runs today are not registered", len(left))
}

func TestMemDBBootRunLogAndRelayRestart(t *testing.T) {
	if parent, output := inFreshProcess(t); parent {
		for line := range strings.SplitSeq(output, "\n") {
			if strings.Contains(line, ": registered ") {
				t.Log(line)
			}
		}
		return
	}
	r := runComposedWith(t, func(c *config.Config) { c.EnableAuth = true }, nil, nil, nil)
	admin := newCoreAdmin(t, r)
	request := func(method, path string) string {
		req := httptest.NewRequest(method, "/api/core/v1/tasks/"+path, nil)
		req.AddCookie(admin.cookie)
		w := httptest.NewRecorder()
		r.app.Handler().ServeHTTP(w, req)
		if w.Code != 200 {
			t.Errorf("task request %s returned %d", path, w.Code)
		}
		return w.Body.String()
	}
	var catalog struct {
		Definitions []struct{ Kind, Shape string }
	}
	require.NoError(t, json.Unmarshal([]byte(request("GET", "definitions")), &catalog))
	for _, d := range catalog.Definitions {
		t.Logf("registered %s %s", d.Kind, d.Shape)
	}
	var id string
	require.Eventually(t, func() bool {
		var page struct {
			Runs []struct{ ID, State, Notify string }
		}
		if json.Unmarshal([]byte(request("GET", "runs?kind=books.derived.memdb.build")), &page) != nil || len(page.Runs) == 0 {
			return false
		}
		run := page.Runs[0]
		id = run.ID
		return run.State == string(tasks.StateSucceeded) && run.Notify == "alert"
	}, 15*time.Second, 200*time.Millisecond)
	log := request("GET", "runs/"+id+"/log")
	require.Contains(t, log, "Started books.derived.memdb.build")
	require.Contains(t, log, "books.derived.memdb.build: "+string(tasks.StateSucceeded))
	activeRelay := func() string {
		var page struct{ Runs []struct{ ID, State string } }
		if err := json.Unmarshal([]byte(request("GET", "runs?kind=core.outbox.relay")), &page); err != nil {
			t.Error(err)
			return ""
		}
		for _, run := range page.Runs {
			if run.State == string(tasks.StateRunning) {
				return run.ID
			}
		}
		return ""
	}
	old := activeRelay()
	require.NotEmpty(t, old)
	request("POST", "runs/"+old+"/cancel")
	require.Eventually(t, func() bool {
		next := activeRelay()
		return next != "" && next != old
	}, 90*time.Second, 2*time.Second)
}
