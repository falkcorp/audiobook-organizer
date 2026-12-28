// file: internal/plugins/deluge/head_shells_test.go
// guid: 5b7e1c94-2d38-4a6f-8e05-c9a3f1d6b27e

package deluge

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	delugeclient "github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headparams"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// HEAD's v2 op shells for this plugin, kept as test fixtures only. The tasks
// flip (F5-18) runs these ops as native kinds (kinds.go); step 4b deleted the
// production defs, run functions and registry wiring, and moved them here so
// the parity tests keep comparing each native kind with the HEAD shell it
// came from. Step 4c (engine removal) deletes HEAD's registry and converts
// these tests off it.

// headPlugin is HEAD's Plugin: the deps its v2 run functions read.
type headPlugin struct {
	Plugin
	client *delugeclient.Client
	cache  *delugeclient.ProtectedPathCache
	store  pluginStore
	// linkHash is deluge.link-backfill's torrent-file digest; nil is
	// filehash.BookFileHash.
	linkHash func(path string) (string, error)
	// linkRoundFiles is deluge.link-backfill's per-round hash allowance; 0
	// is linkRoundHashFiles. linkNow is its clock; nil is time.Now.
	linkRoundFiles int
	linkNow        func() time.Time
}

// newHeadPlugin is HEAD's New.
func newHeadPlugin(client *delugeclient.Client, cache *delugeclient.ProtectedPathCache, store pluginStore) *headPlugin {
	return &headPlugin{client: client, cache: cache, store: store}
}

// OperationDefs returns every OperationDef this plugin registers, independent
// of whether its dependencies are wired. Register gates on those dependencies;
// this does not, so the op-ID ledger guard (internal/server
// TestOpIDs_NoRenameWithoutAlias) can enumerate the plugin's IDs and FormerIDs
// from a zero-value Plugin. Keep Register's list and this one the same list.
func (p *headPlugin) OperationDefs() []sdk.OperationDef {
	return []sdk.OperationDef{
		p.protectedPathsSyncDef(),
		p.centralizationDef(),
		p.pathUpdateDef(),
		p.linkBackfillDef(),
	}
}

// pluginStore is what this plugin reads and writes: four methods of its own,
// delugeclient.Store (GetBookFileByPath and UpdateBookFile: what
// deluge.centralize hands to ImportToLibraryWith for its ownership check and
// repoint), and linkBackfillStore's five (deluge.link-backfill). It was the
// full database.Store -- 398 methods -- until 2026-08-19.
// MarkFileImportedFromDeluge left with the dead importToLibrary (10-PR2, D55).
type pluginStore interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookFileByID(bookID, fileID string) (*database.BookFile, error)
	GetBookFilesNeedingDelugeImportCore() ([]database.BookFileCore, error)
	GetBookVersionsByBookID(bookID string) ([]database.BookVersion, error)
	delugeclient.Store
	linkBackfillStore
}

func (p *headPlugin) centralizationDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "deluge.centralize",
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "deluge",
		DisplayName:     "Centralize Deluge books",
		Description:     centralizeHelp,
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityNormal,
		ConcurrencyKey:  "deluge.centralize",
		Cancellable:     true,
		Timeout:         24 * time.Hour,
		Run:             p.runCentralization,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
			sdk.CapFilesRead,
			sdk.CapFilesWrite,
		},
		MinCheckpointInterval: 30 * time.Second,
	}
}

// runCentralization is the v2 shell: HEAD's Run over centralizeCore.
func (p *headPlugin) runCentralization(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	env := centralizeEnv{
		kindEnv:  headEnv(reporter, true),
		Cfg:      &config.AppConfig,
		Root:     libroot.Dir(), // HEAD's shell reads the process's root
		Store:    p.headStore(),
		Writer:   p.headWriter(),
		Importer: p.headImporter(),
	}
	// An untyped nil unless the plugin has a cache, so only cfg's static
	// prefixes apply otherwise (HEAD's `if p.cache != nil { protected = p.cache }`).
	if p.cache != nil {
		env.Protected = p.cache
	}
	_, err := centralizeCore(ctx, env)
	return err
}

func (p *headPlugin) pathUpdateDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "deluge.path-update",
		Preview:         sdk.PreviewSpec{Params: pathUpdateParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "deluge",
		DisplayName:     "Update Deluge torrent path",
		Description:     pathUpdateHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityNormal,
		ConcurrencyKey:  "deluge.path-update",
		Cancellable:     false,
		Timeout:         1 * time.Minute,
		Run:             p.runPathUpdate,
		// CapFilesWrite: core.move_storage relocates the torrent's files on
		// disk. CapNetworkGeneric: the call goes to the Deluge Web UI.
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapFilesWrite,
			sdk.CapNetworkGeneric,
		},
		// Event-triggered: fires on book.relocated events.
		Triggers: []sdk.EventSubscription{
			{
				EventName: "book.relocated",
				Handler:   p.handleBookRelocated,
			},
		},
	}
}

// pathUpdateParams is the payload for path-update operations.
type pathUpdateParams struct {
	BookID string `json:"book_id"`
	// DryRun (dry_run) and DryRunCamel (dryRun) are one switch, resolved by
	// opmode.ResolveDryRun: omitted means preview, false moves torrents, and
	// the two spellings disagreeing is an error. A preview never calls
	// MoveStorage.
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
}

func (p *headPlugin) handleBookRelocated(ctx context.Context, payload any) error {
	// payload is expected to be a string (book ID) from the event bus.
	bookID, ok := payload.(string)
	if !ok {
		return fmt.Errorf("book.relocated payload is not a string")
	}

	// Placeholder; nothing enqueues this today. The params below are built
	// and discarded (see the end of this function), and nothing in the repo
	// publishes book.relocated. DryRun is set live so that whoever wires this
	// up does not inherit the op's preview default by accident: a relocation
	// event wants the move made, and an omitted dry_run would queue a run that
	// moves nothing.
	params := pathUpdateParams{BookID: bookID, DryRun: headparams.Live()}
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("marshal params: %w", err)
	}

	// The event handler doesn't have access to the registry for re-enqueueing,
	// so this is a placeholder. In practice, the event bus will call RunOperation
	// directly with these params.
	_ = paramsBytes
	return nil
}

// runPathUpdate is the v2 shell: HEAD's Run (params, the dry_run/dryRun
// switch) over pathUpdateCore.
func (p *headPlugin) runPathUpdate(ctx context.Context, params json.RawMessage, reporter sdk.Reporter) error {
	var args pathUpdateParams
	if err := json.Unmarshal(params, &args); err != nil {
		return fmt.Errorf("unmarshal params: %w", err)
	}

	dryRun, err := opmode.ResolveDryRun("deluge.path-update", args.DryRun, args.DryRunCamel)
	if err != nil {
		return err
	}

	env := pathUpdateEnv{
		kindEnv: headEnv(reporter, !dryRun),
		Cfg:     &config.AppConfig,
		Store:   p.headStore(),
	}
	if c := p.headClient(); c != nil {
		env.Mover = c
	}
	_, err = pathUpdateCore(ctx, pathUpdateCoreParams{BookID: args.BookID}, env)
	return err
}

func (p *headPlugin) linkBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              linkBackfillOpID,
		Preview:         sdk.PreviewSpec{Params: linkBackfillParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "deluge",
		DisplayName:     "Link Deluge torrents to library files",
		Description:     linkBackfillHelp,
		ResumePolicy:    sdk.ResumeRestart, // idempotent: a linked row is skipped as already_linked
		DefaultPriority: sdk.PriorityNormal,
		ConcurrencyKey:  linkBackfillOpID,
		Writes:          []sdk.Resource{sdk.ResBookFiles},
		Permissions:     []auth.Permission{auth.PermIntegrationsManage},
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		Run:             p.runLinkBackfill,
		// Manual only: no Schedule, no Triggers.
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
			sdk.CapFilesRead,
		},
	}
}

// linkBackfillParams is the op's request body. DryRun is a *bool pair resolved
// by opmode.ResolveDryRun, so an omitted mode is a preview.
type linkBackfillParams struct {
	DryRun      *bool  `json:"dry_run,omitempty"`
	DryRunCamel *bool  `json:"dryRun,omitempty"`
	Label       string `json:"label,omitempty"`
	Limit       int    `json:"limit,omitempty"`
	Workers     int    `json:"workers,omitempty"`
	// MaxHashedFiles bounds the torrent files one run hashes (linkHashBudget).
	MaxHashedFiles int `json:"max_hashed_files,omitempty"`
	// StartAfter is a torrent hash: the window order begins after it
	// (linkOrder). A run that leaves torrents unexamined reports the hash to
	// pass next as next_start_after.
	StartAfter string `json:"start_after,omitempty"`
	// IncludeUnsettledRelink writes the rows the relink hold-back would hold
	// (held_for_relink). Opt-in: the default holds them.
	IncludeUnsettledRelink bool `json:"include_unsettled_relink,omitempty"`
}

// runLinkBackfill is the v2 shell: HEAD's Run (params, the dry_run/dryRun
// switch) over linkBackfillCore.
func (p *headPlugin) runLinkBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params linkBackfillParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("%s: decode params: %w", linkBackfillOpID, err)
		}
	}
	dry, modeErr := opmode.ResolveDryRun(linkBackfillOpID, params.DryRun, params.DryRunCamel)
	if modeErr != nil {
		// ResolveDryRun pairs the error with true: the run previews, and the
		// result's notes carry the error so the caller sees why.
		reporter.Logger().Error("dry_run and dryRun disagree; previewing", "error", modeErr)
	}
	env := linkBackfillEnv{
		kindEnv:      headEnvBase(reporter, !dry),
		Store:        p.headStore(),
		Writer:       p.headWriter(),
		DefaultLabel: config.AppConfig.DelugeDiscoveryLabel,
		Root:         libroot.Dir(),
		Hash:         p.linkHash,
		Now:          p.linkNow,
		RoundFiles:   p.linkRoundFiles,
		ModeErr:      modeErr,
	}
	if c := p.headClient(); c != nil {
		env.Client = c
	}
	if p.store != nil {
		if prov, ok := database.AsCapability[database.FileProvenanceStore](p.store); ok {
			env.Prov = prov
		}
	}
	_, err := linkBackfillCore(ctx, linkBackfillCoreParams{
		Label:                  params.Label,
		Limit:                  params.Limit,
		Workers:                params.Workers,
		MaxHashedFiles:         params.MaxHashedFiles,
		StartAfter:             params.StartAfter,
		IncludeUnsettledRelink: params.IncludeUnsettledRelink,
	}, env)
	return err
}

func (p *headPlugin) protectedPathsSyncDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "deluge.protected-paths-sync",
		Liveness:        sdk.LivenessManual,
		Plugin:          "deluge",
		DisplayName:     "Sync protected paths from Deluge",
		Description:     protectedPathsSyncHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "deluge.protected-paths-sync",
		Cancellable:     false,
		Timeout:         5 * time.Minute,
		Run:             p.runProtectedPathsSync,
		// Scheduled to run every 30 minutes (matches the TTL of the cache).
		Schedule: new("*/30 * * * *"),
	}
}

// runProtectedPathsSync is the v2 shell: HEAD's Run over protectedPathsSyncCore.
func (p *headPlugin) runProtectedPathsSync(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	env := protectedPathsSyncEnv{kindEnv: headEnv(reporter, true)}
	// An untyped nil when the plugin has no cache: a typed nil would pass the
	// core's check and fail inside Refresh.
	if p.cache != nil {
		env.Cache = p.cache
	}
	_, err := protectedPathsSyncCore(ctx, env)
	return err
}

// headItems is HEAD's pool: registry.RunItems over the indexes with the worker
// count the parallelism names (RunItems clamps below 1 up to 1, so a Sequential
// parallelism is the plain loop it was).
func headItems(rep sdk.Reporter) kindItemsFunc {
	return func(ctx context.Context, par tasks.Parallelism, n int, o kindItemsOptions, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		mode := opsregistry.ErrModeFail
		if o.Collect {
			mode = opsregistry.ErrModeCollect
		}
		lbl := o.Label
		if lbl == nil {
			lbl = o.PureLabel
		}
		return opsregistry.RunItems(ctx, rep, idx, func(ctx context.Context, i int) error {
			return fn(ctx, i)
		}, opsregistry.RunItemsOptions{
			Concurrency:    par.Workers(),
			ErrMode:        mode,
			ProgressOffset: o.ProgressBase,
			ProgressTotal:  o.ProgressTotal,
			Label:          lbl,
		})
	}
}

// headEnv fills the env from HEAD's Reporter, Checkpoint included. Only a def
// whose core calls env.Checkpoint uses it.
func headEnv(rep opsregistry.Reporter, live bool) kindEnv {
	e := headEnvBase(rep, live)
	e.Checkpoint = rep.Checkpoint
	return e
}

// headEnvBase is headEnv without a Checkpoint: for a def whose core never
// checkpoints (link-backfill resumes through its start_after cursor). Leaving
// the hook unbound keeps that visible to TestResumeRestartDefsCheckpoint, which
// would otherwise read a shared binding as a checkpoint the run never writes.
func headEnvBase(rep opsregistry.Reporter, live bool) kindEnv {
	return kindEnv{
		Live: live,
		Progress: func(current, total int, msg string) {
			_ = rep.UpdateProgress(current, total, msg)
		},
		Log:       func(level slog.Level, msg string) { _ = rep.Log(level, msg) },
		Canceled:  rep.IsCanceled,
		Logger:    rep.Logger(),
		Items:     headItems(rep),
		SetResult: func(v any) error { return headops.ReporterSetResult(rep, v) },
		Touch:     func() { taskkit.TouchLiveness(rep) },
	}
}

// headKindStore is HEAD's store for the cores: the plugin's pluginStore, which
// the HEAD shells read through. Every method forwards to the store; nothing here
// writes. The retired-reader methods resolve database.RetiredBookFileReader
// through any decorator chain (AsCapability), and fail closed with
// database.ErrRetiredReaderUnavailable when no layer has it, exactly as
// database.BookFileByPathIncludingRetired did when ImportToLibraryWith handed it
// p.store.
type headKindStore struct{ s pluginStore }

var _ kindStore = headKindStore{}

func (h headKindStore) GetBookByID(id string) (*database.Book, error) { return h.s.GetBookByID(id) }

func (h headKindStore) GetBookFileByID(bookID, fileID string) (*database.BookFile, error) {
	return h.s.GetBookFileByID(bookID, fileID)
}

func (h headKindStore) GetBookFilesNeedingDelugeImportCore() ([]database.BookFileCore, error) {
	return h.s.GetBookFilesNeedingDelugeImportCore()
}

func (h headKindStore) GetBookVersionsByBookID(bookID string) ([]database.BookVersion, error) {
	return h.s.GetBookVersionsByBookID(bookID)
}

func (h headKindStore) GetBookFileByPath(filePath string) (*database.BookFile, error) {
	return h.s.GetBookFileByPath(filePath)
}

func (h headKindStore) GetAllBookFilesCoreComplete() ([]database.BookFileCore, error) {
	return h.s.GetAllBookFilesCoreComplete()
}

func (h headKindStore) BookFilesWithHash(hash string) ([]database.BookFile, error) {
	return h.s.BookFilesWithHash(hash)
}

func (h headKindStore) BookFilesAtPath(path string) ([]database.BookFile, error) {
	return h.s.BookFilesAtPath(path)
}

func (h headKindStore) GetBooksByIDs(ids []string) ([]database.Book, error) {
	return h.s.GetBooksByIDs(ids)
}

// retired resolves the capability, or a reader that refuses every call.
func (h headKindStore) retired() database.RetiredBookFileReader {
	if r, ok := database.AsCapability[database.RetiredBookFileReader](h.s); ok {
		return r
	}
	return retiredUnavailable{}
}

func (h headKindStore) GetBookFilesIncludingRetired(bookID string) ([]database.BookFile, error) {
	return h.retired().GetBookFilesIncludingRetired(bookID)
}

func (h headKindStore) GetRetiredBookFiles(holderID string) ([]database.BookFile, error) {
	return h.retired().GetRetiredBookFiles(holderID)
}

func (h headKindStore) GetAllBookFilesCoreIncludingRetired() ([]database.BookFileCore, error) {
	return h.retired().GetAllBookFilesCoreIncludingRetired()
}

func (h headKindStore) GetRetiredVersionsFromBook(shellID string) ([]database.BookVersion, error) {
	return h.retired().GetRetiredVersionsFromBook(shellID)
}

func (h headKindStore) GetBookFileByPIDIncludingRetired(itunesPID string) (*database.BookFile, error) {
	return h.retired().GetBookFileByPIDIncludingRetired(itunesPID)
}

func (h headKindStore) GetBookFileByPathIncludingRetired(path string) (*database.BookFile, error) {
	return h.retired().GetBookFileByPathIncludingRetired(path)
}

// retiredUnavailable is the retired reader of a store with none: every call
// fails closed with the error database.BookFileByPathIncludingRetired gives.
type retiredUnavailable struct{}

func (retiredUnavailable) GetBookFilesIncludingRetired(bookID string) ([]database.BookFile, error) {
	return nil, fmt.Errorf("book_files of %q: %w", bookID, database.ErrRetiredReaderUnavailable)
}

func (retiredUnavailable) GetRetiredBookFiles(holderID string) ([]database.BookFile, error) {
	return nil, fmt.Errorf("retired book_files of %q: %w", holderID, database.ErrRetiredReaderUnavailable)
}

func (retiredUnavailable) GetAllBookFilesCoreIncludingRetired() ([]database.BookFileCore, error) {
	return nil, fmt.Errorf("all book_files: %w", database.ErrRetiredReaderUnavailable)
}

func (retiredUnavailable) GetRetiredVersionsFromBook(shellID string) ([]database.BookVersion, error) {
	return nil, fmt.Errorf("retired versions of %q: %w", shellID, database.ErrRetiredReaderUnavailable)
}

func (retiredUnavailable) GetBookFileByPIDIncludingRetired(itunesPID string) (*database.BookFile, error) {
	return nil, fmt.Errorf("book_file at pid %q: %w", itunesPID, database.ErrRetiredReaderUnavailable)
}

func (retiredUnavailable) GetBookFileByPathIncludingRetired(path string) (*database.BookFile, error) {
	// The text database.BookFileByPathIncludingRetired wraps its sentinel in.
	return nil, fmt.Errorf("book_file at %q: %w", path, database.ErrRetiredReaderUnavailable)
}

// headKindWriter is HEAD's writer for the cores: each method makes the very
// store call HEAD's body made, with the same arguments (the Deluge ops wrote
// through the plugin's store directly, never through a v3 writer).
type headKindWriter struct{ s pluginStore }

var _ kindWriter = headKindWriter{}

func (h headKindWriter) ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	return h.s.ModifyBookFile(bookID, fileID, fn)
}

func (h headKindWriter) UpdateBookFile(id string, file *database.BookFile) error {
	return h.s.UpdateBookFile(id, file)
}

// headClient is the env's client: nil (an untyped nil interface, so the cores'
// "is Deluge configured" checks stay true to HEAD's p.client == nil) when the
// plugin has none.
func (p *headPlugin) headClient() delugeClient {
	if p.client == nil {
		return nil
	}
	return headDelugeClient{c: p.client}
}

// headImporter is the importer centralize hands ImportToLibraryWith: HEAD passed
// a possibly-nil *Client (ImportToLibraryWith treats it as "never move
// storage"), so the adapter is always present.
func (p *headPlugin) headImporter() libraryImporter { return headDelugeClient{c: p.client} }

// headStore is the env's store: nil when the plugin has none (HEAD's
// p.store == nil check), else the forwarding adapter.
func (p *headPlugin) headStore() kindStore {
	if p.store == nil {
		return nil
	}
	return headKindStore{s: p.store}
}

// headWriter is the env's writer over the plugin's store.
func (p *headPlugin) headWriter() kindWriter { return headKindWriter{s: p.store} }
