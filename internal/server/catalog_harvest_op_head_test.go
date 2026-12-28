// file: internal/server/catalog_harvest_op_head_test.go
// guid: ddfc2e27-6ea2-48ff-92c3-a3e8068c6f17

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterCatalogHarvestOp registers catalog.harvest-authors. It is
// registered whether or not catalog.enabled is set (the op-id ledger needs
// the def to exist); Run refuses while the flag is off.
func (s *Server) RegisterCatalogHarvestOp(reg *opsregistry.Registry) error {
	catalogHarvestLog.Info("startup: catalog.enabled=%v (author catalog op and /catalog routes are %s)",
		config.AppConfig.Catalog.Enabled, map[bool]string{true: "live", false: "refusing"}[config.AppConfig.Catalog.Enabled])
	return reg.RegisterOp(s.catalogHarvestDef())
}

// catalogHarvestMinCheckpointInterval arms the watchdog's uncheckpointed
// strike (ResumeRestart + nonzero interval). Sized from the worst case: the
// run checkpoints after an author finishes, and one author is at most 40
// listing pages plus owned-ASIN lookups at a per-worker share of the
// sub-limiter, plus up to 5 minutes of Retry-After backoff per throttled
// request. 30 minutes covers that without striking a healthy run.
const catalogHarvestMinCheckpointInterval = 30 * time.Minute

// catalogHarvestParams are the op's params. Every field is optional.
//
// dry_run defaults to TRUE (owner rule 2026-09-25): the census reports
// author counts, how many have an ASIN-tagged book, estimated requests and
// estimated entries/bytes from a small page-0 sample, and writes nothing.
type catalogHarvestParams struct {
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
	// Authors restricts the run to these author names (the manual
	// single-author trigger). Named authors are harvested regardless of the
	// re-harvest interval.
	Authors []string `json:"authors,omitempty"`
	// ReharvestIntervalDays: a complete author is refetched after this many
	// days (default 30). Partial and failed authors are always retried.
	ReharvestIntervalDays int `json:"reharvest_interval_days,omitempty"`
	// Concurrency is the worker count (default 4, max 16). Every worker
	// shares one sub-limiter, so more workers do not mean more requests/s.
	Concurrency int `json:"concurrency,omitempty"`
	// SampleAuthors is how many authors the dry run samples page 0 of
	// (default 5; 0 = no network at all).
	SampleAuthors *int `json:"sample_authors,omitempty"`
}

// catalogHarvestDef is HEAD's definition; its rationale is on catalogHarvestNative.
func (s *Server) catalogHarvestDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:          catalogHarvestOpID,
		Preview:     opsregistry.PreviewSpec{Params: catalogHarvestParams{}},
		Liveness:    opsregistry.LivenessRunItems,
		Plugin:      "catalog",
		DisplayName: "Harvest Author Catalogs",
		Description: "Lists every Audible title by each owned author into the author catalog (cat:* keys only; never touches books or files). Dry run by default: census and estimates only.",
		// Expected WARNs (not an outage): a legitimately empty first harvest
		// -- never-harvested authors whose Audible listing really is empty --
		// trips the zero-total breaker, or leaves the run too small to judge,
		// on every run until those authors' empty streak spans
		// catalog.ZeroTotalAcceptWindow (7 days). With a daily schedule that
		// is a breaker-trip WARN per day for up to 7 days. The message splits
		// the zero answers into first-time and repeat-zero: a run whose zeros
		// are mostly repeat-zero is those empty authors working through their
		// window; an outage shows up as first-time zeros from authors that
		// have entries on file.
		//
		// Cancellable: an author interrupted mid-listing is recorded partial
		// and retried next run.
		Cancellable:     true,
		DefaultPriority: opsregistry.PriorityLow,
		Timeout:         24 * time.Hour,
		// Resume skips by per-author state, not by slice position: the
		// author list is rebuilt from the library on every start, so an
		// index into it would point at a different author after any import.
		ResumePolicy:          opsregistry.ResumeRestart,
		MinCheckpointInterval: catalogHarvestMinCheckpointInterval,
		ConcurrencyKey:        "catalog.harvest",
		// The harvest, metadata.candidate-fetch, metafetch.asin-backfill
		// and identification.advance all spend Audible's token bucket;
		// NotWhile is one-directional ("must not be running for THIS op to
		// start"), so each of the others carries the reverse entry for
		// catalog.harvest-authors.
		//
		// catalog.coverage-report is listed too: it reads the author blocks
		// this op writes and itself depends on this op, so each refuses to
		// start while the other runs (the write-set gate does not consult
		// Reads, so NotWhile is the only way to hold the harvest back).
		DependsOn:    []string{"metadata.candidate-fetch", "metafetch.asin-backfill", identificationAdvanceOpID, catalogCoverageOpID},
		Writes:       []opsregistry.Resource{opsregistry.ResCatalog},
		Permissions:  []auth.Permission{auth.PermSettingsManage},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapNetworkAudible},
		Run:          s.runCatalogHarvestOp,
	}
}

func (s *Server) runCatalogHarvestOp(ctx context.Context, raw json.RawMessage, reporter opsregistry.Reporter) error {
	cfg := config.AppConfig.Catalog
	if err := catalogHarvestStart(cfg); err != nil {
		return err
	}
	var p catalogHarvestParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("%s: decode params: %w", catalogHarvestOpID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(catalogHarvestOpID, p.DryRun, p.DryRunCamel)
	if err != nil {
		return err
	}
	store := s.storeForWiring()
	cat := database.NewCatalogStoreFromStore(store)
	if cat == nil {
		return fmt.Errorf("%s: catalog store unavailable (store is not Pebble-backed)", catalogHarvestOpID)
	}
	return runCatalogHarvest(ctx, reporter, store, cat, metadata.AudibleLister(), metadata.AudibleHeld, p, dryRun, cfg)
}

// runCatalogHarvest is the op body with its dependencies injected, so the
// tests can drive it with a fixture lister, a real Pebble store and their own
// hold check. Production passes metadata.AudibleHeld, the Audible instance's
// gate hold (a hold stands the whole run down); the gate records a provider
// error's hold itself, so the harvest no longer writes one.
//
// It is HEAD's shell over catalogHarvestCore.
func runCatalogHarvest(ctx context.Context, reporter opsregistry.Reporter, store database.Store, cat *database.CatalogStore,
	lister metadata.AuthorLister, held func() bool, p catalogHarvestParams, dryRun bool, cfg config.CatalogConfig) error {
	h := headCatalogHarvest{store: store, cat: cat, lister: lister, held: held, reporter: reporter}
	env := catalogHarvestEnv{t7Env: t7HeadEnv(reporter, !dryRun), Store: h, Writer: h}
	// The checkpoint is HEAD's own params, exactly what HEAD saved; nothing
	// restores it (resume is by per-author state), it is the liveness save.
	env.Checkpoint = func(any) error { return reporter.Checkpoint(p) }
	return catalogHarvestCore(ctx, catalogHarvestNativeParams{
		Authors:               p.Authors,
		ReharvestIntervalDays: p.ReharvestIntervalDays,
		Concurrency:           p.Concurrency,
		SampleAuthors:         p.SampleAuthors,
	}, env, cfg)
}
