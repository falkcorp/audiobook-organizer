// file: internal/server/task_inputs.go
// version: 0.6.1
// guid: 1153bb7f-1c57-4218-941a-2c5541fd7d83
// last-edited: 2026-12-06

package server

import (
	"context"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/applygate"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	maintenanceplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/scheduler"
	"github.com/falkcorp/audiobook-organizer/internal/serviceregistry"

	acoustidplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/acoustid"
	dedupplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/dedup"
	delugeplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/deluge"
	metafetchplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/metafetch"
)

// TaskInputs is what the books module builds its task definitions from
// (books.bookTaskLists) that only the server holds: each plugin's own narrow
// BooksTaskInputs over the services NewServer built. The fields the server does
// not own (the run store, the plan-row reader, the schedule hook and the
// scan stand-down key) are left for the books module to set.
//
// Every value is the same service HEAD's operation bodies read, passed as the
// narrow interface its package declares, never database.Store. A service HEAD
// tolerated being absent (the metadata fetch service) becomes an input whose
// every use refuses with HEAD's own message, not a nil that fails the
// whole registration at boot.
type TaskInputs struct {
	Maintenance maintenanceplugin.BooksTaskInputs
	// Held is the group-6 kinds' inputs (maintenance.BooksHeldTaskLists).
	Held      maintenanceplugin.HeldTaskInputs
	Metafetch metafetchplugin.BooksTaskInputs
	Deluge    delugeplugin.BooksTaskInputs
	Acoustid  acoustidplugin.BooksTaskInputs
	// DedupEnabled is HEAD's condition for the dedup plugin existing at all
	// (the dedup engine and the embedding store both built; dedup/register.go,
	// ScheduleHooks.HasDedupPlugin). False leaves Dedup zero, and the books
	// module builds no dedup kinds.
	DedupEnabled bool
	Dedup        dedupplugin.BooksTaskInputs
	Scheduler    scheduler.BooksTaskInputs
	Repairs      repairs.BooksTaskInputs
	// T7 is the server's own kinds (t7KindList) over this server; the books
	// module sets StandDownKey and Schedules.
	T7 T7TaskInputs
}

// TaskInputs builds the server's share of the task-list inputs. It reads no
// request state and starts nothing; it can be called once NewServer has
// returned.
func (s *Server) TaskInputs() (TaskInputs, error) {
	store := s.storeForWiring()
	// The two inputs the wide interface does not carry are capabilities of the
	// store behind it (the server's store is a decorator that hides them from a
	// bare assertion, database.AsCapability looks through it). A store without
	// them is a build that cannot run those kinds at all, so it is an error here
	// and not a kind that fails at its first run.
	delugeSrc, ok := database.AsCapability[delugeplugin.KindSource](store)
	if !ok {
		return TaskInputs{}, fmt.Errorf("server: the store %T cannot serve the Deluge kinds", store)
	}
	userState, ok := database.AsCapability[repairs.UserStateStore](store)
	if !ok {
		return TaskInputs{}, fmt.Errorf("server: the store %T cannot serve the Repairs user-state writer", store)
	}
	mfs := s.metadataFetchService

	var candidates metafetchplugin.CandidateReads = unavailableCandidates{}
	var buildChain func()
	var upgrader scheduler.MetadataUpgrader = unavailableUpgrader{}
	if mfs != nil {
		candidates = mfs
		buildChain = func() { mfs.BuildSourceChain() }
		upgrader = metabatch.NewMetadataUpgradeService(store, mfs)
	}

	// The registered AcoustID plugin shares its worker hub, scan probe and tool
	// resolver with the window kind; a build without one (embedding off, the
	// service not registered) gets a plugin with no engine, whose kinds no-op
	// as they did.
	acoustid, ok := serviceregistry.TryGet[*acoustidplugin.Plugin](s.container, "acoustidplugin")
	if !ok || acoustid == nil {
		acoustid = acoustidplugin.New(nil, store, nil)
	}

	// The dedup engine behind each run's gated writer (F5-18,
	// TODO-F5-18-GATED-ENGINE): every store write the engine makes in a native
	// run goes through that run's gate. Built only when HEAD would have a dedup
	// plugin; the live engine itself is never handed to a native kind.
	var dedupIn dedupplugin.BooksTaskInputs
	var acoustidEngine func(tasks.Writer) acoustidplugin.ScanEngine
	var acoustidCands acoustidplugin.CandidateStore
	dedupEnabled := s.dedupEngine != nil && s.embeddingStore != nil
	if dedupEnabled {
		gated, err := dedupplugin.NewGatedEngine(s.dedupEngine)
		if err != nil {
			return TaskInputs{}, fmt.Errorf("server: %w", err)
		}
		idx, ok := database.AsCapability[dedupplugin.IndexSource](store)
		if !ok {
			return TaskInputs{}, fmt.Errorf("server: the store %T cannot serve the dedup index kinds", store)
		}
		dedupIn = dedupplugin.BooksTaskInputs{
			Source:     store,
			Indexes:    idx,
			Embeddings: s.embeddingStore,
			NewEngine:  func(w tasks.Writer) dedupplugin.WriteEngine { return gated(w) },
			Engine:     s.dedupEngine,
			Config:     config.Get,
		}
		acoustidEngine = func(w tasks.Writer) acoustidplugin.ScanEngine { return gated(w) }
		acoustidCands = s.embeddingStore
	}

	return TaskInputs{
		DedupEnabled: dedupEnabled,
		Dedup:        dedupIn,
		Maintenance: maintenanceplugin.BooksTaskInputs{
			Jobs:     store,
			G2Source: store,
			G2Host:   s,
			RootDir:  s.RootDir,
			G3Source: store,
			G3Host:   s,
			// The tag reader the credits backfill's franchise guard reads. The
			// store, as HEAD's repairsGuardTags passes it.
			GuardTags: s.BookTagReader(),
			Ops:       store,
			G4Host:    s,
			// Scan nil is HEAD's degraded caller (no scanner to stand down): a
			// native kind stands the scan down through rc.StandDown over the key
			// the books module passes, not through the server's registry.
			AuxStores: s,
			G1: maintenanceplugin.G1Inputs{
				Activity:               s.ActivityFilterIndexBackfiller(),
				ManualOnly:             applygate.ManualOnlyReaders{Files: store, Series: store, Authors: store, Tags: s.BookTagReader()},
				AIJournalRetentionDays: s.AIJournalRetentionDays,
				InvalidateAuthorsCache: s.InvalidateAuthorsCache,
				InvalidateDedupCache:   s.InvalidateDedupCache,
				// The fetch service per run (F5-18, TODO-F5-18-GATED-FETCH): the
				// process service's wiring over the run's gated store
				// (metafetch.Service.ForRunStore says what it copies and what it
				// leaves out). Unset when the server has no fetch service, as
				// at HEAD: the two fetching kinds then refuse by name.
				FetchStore:              g1FetchStore(mfs, store),
				NewFetchService:         g1NewFetchService(mfs),
				NewTranscriptionRunners: s.g1TranscriptionRunners(mfs),
			},
			G5Host: g5Host{s},
			G7: maintenanceplugin.G7Inputs{
				Reads:                 store,
				Writes:                store,
				UserMerge:             s.UserMerge(),
				BulkWriteBack:         s.RunBulkWriteBack,
				InvalidateSeriesCache: s.InvalidateSeriesCache,
				SupportedExtensions:   func() []string { return config.SupportedExtensionSet().Sorted() },
			},
		},
		Held: maintenanceplugin.HeldTaskInputs{
			Ops:                    store,
			Host:                   s,
			ActivityFullDetailDays: s.ActivityLogFullDetailDays,
			RootDir:                s.RootDir,
			ITunesRoots:            maintenanceplugin.ITunesProtectedRoots,
		},
		Metafetch: metafetchplugin.BooksTaskInputs{
			Source:           store,
			Candidates:       candidates,
			Scoring:          func() config.MetadataScoringConfig { return config.Snapshot().MetadataScoring },
			NewAudible:       func() metafetchplugin.AudibleSearcher { return metadata.NewAudibleClient() },
			BuildSourceChain: buildChain,
		},
		Deluge: delugeplugin.BooksTaskInputs{
			Source: delugeSrc,
			// nil when Deluge is not configured, as at HEAD (centralize then imports
			// without moving torrent storage). The client is the one NewServer's
			// protected-path cache was built over.
			Client: deluge.GetClient(),
			Cache:  s.protectedPathCache,
			Config: &config.AppConfig,
		},
		Acoustid: acoustidplugin.BooksTaskInputs{
			Plugin: acoustid,
			Source: store,
			// Both nil when there is no dedup plugin (embedding off): acoustid.scan
			// then refuses and the scan summary and reset pass skip their
			// candidate step, as HEAD's did. Otherwise the scan runs the gated
			// engine, never s.dedupEngine itself, whose writes would go around the
			// run's gate.
			Candidates: acoustidCands,
			NewEngine:  acoustidEngine,
		},
		Scheduler: scheduler.BooksTaskInputs{Upgrader: upgrader},
		Repairs: repairs.BooksTaskInputs{
			Fixers:    maintenanceplugin.New(s).Repairs().List(),
			Guard:     store,
			Tags:      s.BookTagReader(),
			Series:    seriesNamerOver(store),
			Stores:    store,
			TagWriter: store,
			UserState: userState,
			BindStores: func(ctx context.Context) context.Context {
				return repairs.WithStores[maintenanceplugin.FixerStores](ctx, s)
			},
		},
		T7: T7TaskInputs{Server: s},
	}, nil
}

// seriesNamerOver resolves a series id through the store on each call. HEAD
// built the namer once per run from the full series list; the inputs here are
// built once for the process, so a per-call read keeps a rename visible and
// costs one keyed read per guarded book.
func seriesNamerOver(st interface {
	GetSeriesByID(id int) (*database.Series, error)
}) repairs.SeriesNamer {
	return func(id int) string {
		if sr, err := st.GetSeriesByID(id); err == nil && sr != nil {
			return sr.Name
		}
		return ""
	}
}

// AIBatchSubmitter is maintenance.G4BootHost's submitter of the author dedup
// batch: HEAD built an OpenAI parser from the live configuration for each run
// (runAIDedupBatch). nil, the untyped nil the caller tests for, when AI parsing
// is not enabled.
func (s *Server) AIBatchSubmitter() maintenanceplugin.AIBatchSubmitter {
	parser, enabled := batchSubmitParser()
	if !enabled {
		// The untyped nil: a nil *OpenAIParser in the interface would pass the
		// caller's nil check and be called.
		return nil
	}
	return parser
}

// ScheduleHooks are the live checks books' schedule gates read (books.ScheduleDeps)
// that only the server can answer. They are HEAD's SchedulerDeps hooks of the
// same names: the schedules decide the same way over the same services.
type ScheduleHooks struct {
	HasDedupPlugin            func() bool
	HasActivitySvc            func() bool
	HasMetadataFetchSvc       func() bool
	IdentificationPending     func() (bool, error)
	CollectionsRefreshPending func() (bool, error)
	// BootStart answers, for one of HEAD's boot ops (BootOpDefIDs), whether
	// this boot starts it and with which params: the op's done-flag skip and
	// its per-boot params (enqueueBootOps' checks, less the interrupted_ask
	// lookup, which reads HEAD's retired op rows; the books schedule asks core
	// for an awaiting_decision run instead). Under the tasks flip the books
	// schedules fire them on start (F5-18 step 4a).
	BootStart func(defID string) (params map[string]any, start bool)
}

// ScheduleHooks returns the hooks over this server. Each reads the server's
// services when called, not now, so one built before the server's start still
// answers for the services that exist then.
func (s *Server) ScheduleHooks() ScheduleHooks {
	d := s.schedulerDeps()
	return ScheduleHooks{
		HasDedupPlugin:            d.HasDedupPlugin,
		HasActivitySvc:            d.HasActivitySvc,
		HasMetadataFetchSvc:       d.HasMetadataFetchSvc,
		IdentificationPending:     s.identificationPending,
		CollectionsRefreshPending: d.CollectionsRefreshPending,
		BootStart:                 s.bootStart,
	}
}

// identificationPending is whether the identification dirty set holds a book,
// for the books schedule: scheduler.IdentDirtySetNonEmpty over the server's
// store, the same reading HEAD's tick takes (a store without the set answers
// true, no store answers false).
func (s *Server) identificationPending() (bool, error) {
	return scheduler.IdentDirtySetNonEmpty(s.storeForWiring())
}

// unavailableCandidates stands for the absent metadata fetch service as
// calibrate-scoring's candidate read: the run refuses with HEAD's message.
type unavailableCandidates struct{}

func (unavailableCandidates) GetCachedCandidates(string) (*database.MetadataCandidateCache, bool, error) {
	return nil, false, errors.New("metafetch service not available")
}

// unavailableUpgrader stands for the absent metadata fetch service as the
// upgrade sweep: the run refuses with HEAD's message.
type unavailableUpgrader struct{}

func (unavailableUpgrader) RunUpgrade(context.Context, int, operations.ProgressReporter) (*metabatch.UpgradeResult, error) {
	return nil, errors.New("metadata fetch service not initialized")
}

// g1FetchStore is the store a run's fetch service wraps, or nil with no
// process fetch service.
func g1FetchStore(mfs *metafetch.Service, store metafetch.Store) metafetch.Store {
	if mfs == nil || store == nil {
		return nil
	}
	return store
}

// g1NewFetchService builds a run's fetch service over its gated store, or is
// nil with no process fetch service.
func g1NewFetchService(mfs *metafetch.Service) func(metafetch.Store) *metafetch.Service {
	if mfs == nil {
		return nil
	}
	return mfs.ForRunStore
}

// g1TranscriptionRunners builds the transcription auto-match over a run's fetch
// service, or is nil with no process fetch service. Its reads go to the server's
// store; its one write, the apply, goes through the run's service.
func (s *Server) g1TranscriptionRunners(mfs *metafetch.Service) func(*metafetch.Service) maintenanceplugin.TranscriptionRunners {
	if mfs == nil {
		return nil
	}
	return func(svc *metafetch.Service) maintenanceplugin.TranscriptionRunners {
		return s.transcriptionRunner(svc)
	}
}
