// file: internal/dedup/lifecycle.go
// guid: 3e4f5a6b-7c8d-9e0f-a1b2-c3d4e5f60718

// Lifecycle methods on *dedup.Engine that the serviceregistry container
// picks up via interface satisfaction. PostInit subscribes to lifecycle
// events on the plugin event bus so the engine reacts to book imports
// from any source (filesystem watcher, iTunes importer, manual upload)
// without a server-bound closure callback.
//
// Replaces server.fireDedupOnImport, which was wired via a closure in
// itunesservice.Deps.OnBookCreated (removed in PLUGIN-DECOUPLE).

package dedup

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/plugin"
	"github.com/falkcorp/audiobook-organizer/internal/serviceregistry"
)

// lifecycleLog logs the engine's lifecycle hooks.
var lifecycleLog = logger.New("dedup")

// defaultHydrationStopTimeout is the default maximum time Stop waits for
// the chromem hydration goroutine to finish after its context is canceled.
// Five seconds is generous — the goroutine's inner iteration is bounded by
// bgCtx, so it should drain within a Pebble-read round-trip.
const defaultHydrationStopTimeout = 5 * time.Second

// dedupChromemLazy reports whether the eager HydrateChromem at startup
// should be skipped. Controlled by env var DEDUP_CHROMEM_LAZY (default
// false / eager). When true, the chromem store stays empty and
// FindSimilar in engine.go falls back to the SQLite linear-scan path
// (EmbeddingStore.FindSimilar at internal/books/store/embedding_store.go).
//
// Tradeoff: skipping hydrate saves ~6GB heap on the full-library / 42K-
// embedding production library, but each dedup FindSimilar goes from
// chromem ANN (<10ms) to SQLite full-scan + cosine (~50-200ms). Dedup
// queries are rare (operator-triggered scans, dedup-on-import), so the
// memory savings dominate for memory-constrained deployments.
func dedupChromemLazy() bool {
	return config.AppConfig.Dedup.ChromemLazy
}

// stopTimeout returns the effective join-timeout for Stop().  Tests can
// override Engine.stopTimeout_ to shrink this; production always gets
// defaultHydrationStopTimeout.
func (de *Engine) stopTimeout() time.Duration {
	if de.stopTimeout_ > 0 {
		return de.stopTimeout_
	}
	return defaultHydrationStopTimeout
}

// PostInit wires the dedup engine into the rest of the container. Called
// by Container.PostInit after Build completes. Three steps:
//
//  1. Subscribe to plugin.EventBookImported via the eventbus so any source
//     (iTunes import, filesystem watcher, manual upload) triggers a dedup
//     check on the new book.
//  2. Pull chromem-go ANN store (optional, soft) and wire it via
//     SetChromemStore. Launch the chromem hydration goroutine on the
//     engine's bg-context.
//  3. (Retired with HEAD's aijobs: books' dedup review apply task calls
//     ApplyVerdicts on this engine.)
//
// Safe to call when the engine is nil (Build returns nil when API key
// isn't configured — typed-nil receiver allowed by Go method dispatch on
// pointer types only when method has a nil-check, which we do).
func (de *Engine) PostInit(ctx context.Context, c *serviceregistry.Container) error {
	if de == nil {
		return nil
	}
	// Initialise the engine's own bg-context for subscriber goroutines.
	// The event bus's Publish runs each handler in its own goroutine with
	// the publisher's ctx; we ignore that ctx in favor of our own so a
	// canceled publisher (e.g. test-only request ctx) doesn't kill our
	// dedup check mid-flight.
	de.bgMu.Lock()
	if de.bgCtx == nil {
		de.bgCtx, de.bgCancel = context.WithCancel(context.Background())
	}
	bgCtx := de.bgCtx
	de.bgMu.Unlock()

	// Step 1 — event bus subscription
	if bus, ok := serviceregistry.TryGet[*plugin.EventBus](c, "eventbus"); ok && bus != nil {
		bus.Subscribe(plugin.EventBookImported, de.onBookImported)
		slog.Info("[dedup] PostInit subscribed to EventBookImported")
	} else {
		slog.Info("[dedup] PostInit eventbus not available, skipping dedup-on-import subscription")
	}

	// Step 2 — vector ANN store (chromem or hnsw, per config) + hydrate.
	// Retrieved as the VectorANNStore interface so either backend works; the
	// service Build returns an untyped nil when disabled, so ok=false here.
	if chromemStore, ok := serviceregistry.TryGet[database.VectorANNStore](c, "chromemstore"); ok && chromemStore != nil {
		de.SetChromemStore(chromemStore)
		slog.Info("[INFO] vector ANN store active for dedup Layer 2")
		if de.ann.deferLoad {
			// The snapshot import runs at the kernel's Run step (3a), in
			// books' derived hnsw index's Load (F7-09 ruling R27), once the
			// integration instances are loaded and the embedding model the
			// marker is checked against resolves. SettleANNLoad then makes
			// the decision below. Until then the store is empty and is not
			// a complete projection, so no export can write it.
			if completeness, ok := chromemStore.(database.SnapshotCompleteness); ok {
				completeness.SetComplete(false)
			}
			lifecycleLog.Info("vector ANN store: the snapshot import waits for the derived hnsw index's Load at Run step (3a)")
		} else {
			de.settleANNLoad(ctx, bgCtx, chromemStore)
		}
	}

	// Step 3 (the aijobs store and the verdict applier) is gone with HEAD's
	// aijobs: the review batch is the router's job, and books' dedup review
	// apply task hands its verdicts to this engine (books' BatchTasks).

	// Step 4 — ISBN/ASIN secondary index store.
	// *database.PebbleStore implements ISBNIndexStore (IsISBNIndexBuilt +
	// GetBookIDsByISBNASIN). When the index has been built, checkExactISBN
	// switches to the O(matches) path; otherwise it falls back to GetAllBooks.
	// AsPebbleStore, not a bare assertion. de.bookStore is the registry's
	// KeyStore, which from 2026-09-13 until 07-S3 was the server's indexedStore
	// decorator (NewServer wrapped before Container.Build), and a decorator can
	// sit there again, so a bare assertion WOULD fail here. (Traced 2026-08-19, when KeyStore was still the bare store, this
	// was written as hardening.) It matters because the fallback is
	// silent: checkExactISBN would just keep using the O(n) GetAllBooks path
	// forever instead of the O(matches) indexed one, with nothing logged.
	if ps := resolveISBNIndexStore(de.bookStore); ps != nil {
		de.SetISBNIndexStore(ps)
		slog.Info("[dedup] PostInit wired ISBNIndexStore (checkExactISBN will use indexed path when flag is set)")
	}

	return nil
}

// runHydrate builds the ANN index from the Pebble embedding rows
// (HydrateChromem) and marks the store complete when the run produced a
// complete projection. The caller has already marked the store incomplete:
// PostInit before it starts the goroutine, DiscardForRebuild on the reconcile
// fallback.
func (de *Engine) runHydrate(bgCtx context.Context, completeness database.SnapshotCompleteness) {
	_ = de.hydrate(bgCtx, completeness)
}

// hydrate is runHydrate's body, with why the run did not leave a complete
// projection as its error (nil when it did): BuildANN fails the build with it.
func (de *Engine) hydrate(bgCtx context.Context, completeness database.SnapshotCompleteness) error {
	hCtx, cancel := context.WithTimeout(bgCtx, 30*time.Minute)
	defer cancel()
	stats, err := de.HydrateChromem(hCtx)
	if err != nil {
		slog.Warn("chromem hydrate finished with error", "err", err,
			"books", stats.BooksHydrated, "authors", stats.AuthorsHydrated,
			"book_rows", stats.BookRows, "author_rows", stats.AuthorRows)
		return fmt.Errorf("dedup: hydrate the vector ANN store: %w", err)
	}
	// book_rows/author_rows are the numbers to diff against the ANN store's
	// own "truth_count" import log, and HydrateChromem's accounting line
	// breaks the gap down by named bucket. Two caveats live on that line, not
	// here: truth_count counts raw keys while book_rows counts rows that
	// DECODED (book_rows_undecodable names the difference), and books_skipped
	// equals book_rows - books_hydrated only on a run that was not cut short
	// (incomplete=false). Before 2026-08-29 this line reported only the
	// hydrated counts, so a 21,952-row gap between the two logs had no
	// explanation anywhere.
	slog.Info("chromem hydrate complete",
		"books", stats.BooksHydrated, "authors", stats.AuthorsHydrated,
		"book_rows", stats.BookRows, "books_skipped", stats.BooksSkipped(),
		"author_rows", stats.AuthorRows, "authors_skipped", stats.AuthorsSkipped())
	if reason := hydrateIncompleteReason(de, stats); reason != "" {
		if completeness != nil {
			lifecycleLog.Warn("vector ANN store stays marked incomplete; no snapshot will be exported until it is rebuilt: %s", reason)
		}
		return fmt.Errorf("dedup: the vector ANN store is incomplete after the hydrate: %s", reason)
	}
	if completeness != nil {
		completeness.SetComplete(true)
	}
	de.ann.ready.Store(true)
	return nil
}

// hydrateIncompleteReason returns why a HydrateChromem run that returned a nil
// error still did not produce a complete projection of the Pebble rows, or ""
// when it did. A snapshot of an incomplete graph would be reused at the next
// boot with the missing vectors silently gone, so every way a row can fail to
// reach the graph counts: a cut-short run (Incomplete), a row whose book lookup
// faulted or whose mirror into the graph failed (these rows are not skipped by
// design, they are lost), and a run that had no stores to read from.
func hydrateIncompleteReason(de *Engine, stats HydrateStats) string {
	switch {
	case de.embedStore == nil || de.chromemStore == nil:
		return "hydrate had no embedding store to read from"
	case stats.Incomplete:
		return "hydrate run was cut short"
	case stats.BooksLookupError > 0:
		return "book lookup errors dropped rows"
	case stats.BooksMirrorError > 0 || stats.AuthorsMirrorError > 0:
		return "mirror errors dropped rows"
	}
	return ""
}

// onBookImported is the EventHandler bound to EventBookImported. It runs
// in a goroutine spawned by EventBus.Publish; we ignore the publisher's
// ctx in favor of the engine's bg-context so external cancellation
// (e.g. an HTTP request that just finished) doesn't cut the dedup check
// off mid-stream.
func (de *Engine) onBookImported(_ context.Context, evt plugin.Event) error {
	if evt.BookID == "" {
		return nil
	}
	de.bgMu.RLock()
	bgCtx := de.bgCtx
	de.bgMu.RUnlock()
	if bgCtx == nil {
		bgCtx = context.Background()
	}
	if _, err := de.CheckBook(bgCtx, evt.BookID); err != nil {
		slog.Warn("dedup-on-import CheckBook()", "evt", evt.BookID, "err", err)
	}
	return nil
}

// Stop releases the engine's background-context resources. Called by
// Container.Stop. Safe to call multiple times.
//
// After canceling the context it waits up to hydrationStopTimeout for the
// hydration goroutine to drain its current Pebble read, then warns and
// returns so the overall server shutdown is never hung indefinitely.
func (de *Engine) Stop(ctx context.Context) error {
	if de == nil {
		return nil
	}
	de.bgMu.Lock()
	if de.bgCancel != nil {
		de.bgCancel()
		de.bgCancel = nil
		de.bgCtx = nil
	}
	de.bgMu.Unlock()

	// Join the hydration goroutine with a bounded timeout so that the store
	// can safely close after Stop returns.  We do this OUTSIDE bgMu to avoid
	// holding the mutex across the entire wait duration.
	timeout := de.stopTimeout()
	done := make(chan struct{})
	go func() {
		de.bgWg.Wait()
		close(done)
	}()
	select {
	case <-done:
		// goroutine exited cleanly
	case <-time.After(timeout):
		slog.Warn("[dedup] hydration goroutine did not stop within timeout — proceeding with shutdown",
			"timeout", timeout)
	}
	return nil
}

// resolveISBNIndexStore walks the decorator chain for ISBNIndexStore, the
// interface this package already declares for checkExactISBN's indexed path.
//
// No new interface is needed here -- ISBNIndexStore predates this change; what
// changes is that PostInit no longer names *database.PebbleStore to obtain one.
//
// This one is a MIXED-reachability composite, and it is the only one in this
// sweep. Compile-probed 2026-08-19 against database.Store with
// `var _ interface{...} = (database.Store)(nil)` under -gcflags=-e:
// GetBookIDsByISBNASIN IS declared on database.Store, IsISBNIndexBuilt is NOT.
// A composite takes the WORSE reachability of its members, so the pair fails
// through any decorator that embeds the database.Store interface even though
// half of it would resolve -- and nothing in the syntax says which half is the
// weak one. That is why this must go through AsCapability rather than a bare
// assertion. Same shape as dedup's lshCandidateStore (#2598).
// See docs/plans/2026-08-19-split-the-pebblestore-surface.md.
func resolveISBNIndexStore(s any) ISBNIndexStore {
	if c, ok := database.AsCapability[ISBNIndexStore](s); ok {
		return c
	}
	return nil
}

// DeferANNLoad hands the vector ANN store's snapshot import to the caller,
// which runs it later and then calls SettleANNLoad (F7-09 ruling R27: books'
// derived hnsw index imports the snapshot at the kernel's Run step (3a), once
// the integration instances are loaded and the embedding model resolves).
// PostInit then wires the store and leaves it empty and incomplete. Call it
// between the container's Build and PostInit. Safe on a nil engine.
func (de *Engine) DeferANNLoad() {
	if de == nil {
		return
	}
	de.ann.deferLoad = true
}

// SettleANNLoad is PostInit's decision over the vector ANN store for an import
// DeferANNLoad deferred, run once that import has ended: a stale snapshot is
// reconciled in the background, a populated one is ready, and an empty one is
// left to the derived build (or hydrated, without DeferHydrateToBuild). It
// does nothing without a store, when PostInit did not defer, or once Stop ran.
//
// It reports whether the import alone left the store a complete projection
// (a snapshot trusted as current): false for a stale snapshot, whose
// reconcile may still be running when it returns, and for an empty store.
func (de *Engine) SettleANNLoad(ctx context.Context) (trusted bool) {
	if de == nil || de.chromemStore == nil || !de.ann.deferLoad {
		return false
	}
	de.bgMu.Lock()
	bgCtx := de.bgCtx
	de.bgMu.Unlock()
	if bgCtx == nil {
		// PostInit did not run, or Stop already ran: nothing may start.
		return false
	}
	return de.settleANNLoad(ctx, bgCtx, de.chromemStore)
}

// settleANNLoad decides what the vector ANN store needs once the snapshot
// import (NewServer's, or the derived hnsw Load's) has ended: a reconcile of
// a stale snapshot, nothing for a populated one, or a hydrate of an empty one
// (by the derived build when byBuild is set). It reports whether the store was
// populated by a trusted snapshot (ready at once).
func (de *Engine) settleANNLoad(ctx, bgCtx context.Context, chromemStore database.VectorANNStore) (alreadyPopulated bool) {
	completeness, _ := chromemStore.(database.SnapshotCompleteness)
	// A stale snapshot imported in NewServer is installed pending a
	// reconcile (review B2). Check that BEFORE the populated check: the
	// stale graph is not empty, so the populated branch would skip it and
	// the store would stay incomplete for good (no reconcile, no export,
	// every later boot stale again).
	reconciler, _ := chromemStore.(database.SnapshotReconciler)
	pendingReconcile := reconciler != nil && reconciler.NeedsReconcile()
	// Check if the store is already populated (HNSW snapshot loaded before
	// PostInit in NewServer — HNSW-CRASH-2026-06-18). Re-inserting existing
	// keys into coder/hnsw v0.6.1 corrupts per-layer invariants and panics.
	if pendingReconcile {
		lifecycleLog.Info("vector ANN store holds a stale snapshot; reconciling it against Pebble in the background instead of rebuilding")
	} else if n, err := chromemStore.CountByType(ctx, "book"); err == nil && n > 0 {
		alreadyPopulated = true
		de.ann.ready.Store(true)
		slog.Info("[dedup] vector ANN store already populated from snapshot, skipping hydration", "books", n)
	}

	switch {
	case dedupChromemLazy():
		// Skip the eager hydrate. Chromem stays empty; FindSimilar in
		// engine.go falls back to the SQLite linear-scan path via
		// EmbeddingStore.FindSimilar (slower per-query but no upfront
		// ~6GB heap from mirroring 42K book vectors into memory).
		if pendingReconcile {
			// Lazy mode never hydrated a stale snapshot: it was
			// discarded at import and queries used the SQLite scan.
			// Keep that; a reconcile reads every embedding row into
			// memory, which is what lazy mode exists to avoid.
			reconciler.DiscardForRebuild()
		}
		slog.Info("chromem hydrate skipped (DEDUP_CHROMEM_LAZY=true) — dedup FindSimilar will use SQLite linear-scan fallback")
	case pendingReconcile:
		// Same bgWg discipline as the hydrate below. The store is
		// already incomplete (the stale import left it so), so no export
		// can slip in before the goroutine runs.
		de.bgMu.Lock()
		de.bgWg.Add(1)
		de.bgMu.Unlock()
		loaded := de.ann.begin()
		go func() {
			defer de.bgWg.Done()
			defer close(loaded)
			de.runANNReconcile(bgCtx, reconciler, completeness)
		}()
	case alreadyPopulated:
		// Snapshot was loaded — nothing to hydrate.
	case de.ann.byBuild:
		// Books' derived hnsw or chromem build hydrates the store
		// (BuildANN), started at the kernel's step (3a): the hydrate
		// this branch used to start would run beside it. The store is
		// marked incomplete now, as the hydrate below does before it
		// starts, so no export can write an empty graph meanwhile.
		if completeness != nil {
			completeness.SetComplete(false)
		}
		lifecycleLog.Info("vector ANN store is empty; the derived-index build hydrates it from Pebble")
	default:
		// Hydrate asynchronously on the engine's bg-context.
		// Add(1) under bgMu BEFORE launching so Stop can't race the
		// bgWg.Wait() call: if Stop runs first, bgCancel fires, and
		// the goroutine exits quickly; if the goroutine runs first,
		// bgWg.Done() will already be wired before Stop's Wait.
		de.bgMu.Lock()
		de.bgWg.Add(1)
		de.bgMu.Unlock()
		// The graph is about to be built from empty, so it is not a
		// complete projection of the Pebble rows until the run below
		// finishes. Mark it BEFORE the goroutine starts so no export can
		// slip in between; a snapshot of a half-built graph would record
		// the current Pebble row count beside it and the next boot would
		// load it as fresh, with the missing vectors silently gone.
		// Stays false if the run errors or is cut short (ctx cancelled
		// at shutdown), and in the ChromemLazy branch above (an empty
		// graph is never exported). The snapshot-loaded branch needs
		// nothing: Import already marked the store complete.
		if completeness != nil {
			completeness.SetComplete(false)
		}
		go func() {
			defer de.bgWg.Done()
			de.runHydrate(bgCtx, completeness)
		}()
	}
	return alreadyPopulated
}
