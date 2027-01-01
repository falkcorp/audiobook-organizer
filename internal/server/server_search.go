// file: internal/server/server_search.go
// guid: 12815699-f9ea-4788-9af3-2e854d710315

package server

import (
	"fmt"
	"log/slog"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

// SearchIndex is books' full-text index, nil when none was handed over
// (WithBookIndex). Handlers take it as an accessor and check Searchable.
func (s *Server) SearchIndex() *searchindex.Searcher {
	return s.searchIndex
}

// safeWriteDeps builds a tagger.SafeWriteDeps from the server's wired
// dependencies. Used by movement_atom_cleanup and any other server-package
// code that calls tag-writing functions directly (outside the metadata
// package path that has its own package-level deps).
//
// It carries no Importer, so a protected path is refused
// (tagger.ErrProtectedPathWrite), never imported: an import copied a
// Deluge-seeding file to RootDir/<basename> and repointed its row there.
func (s *Server) safeWriteDeps() tagger.SafeWriteDeps {
	if s.protectedPathCache == nil {
		return tagger.SafeWriteDeps{}
	}
	return tagger.SafeWriteDeps{ProtectedCache: s.protectedPathCache}
}

// protectedChecker returns the server's protected-path predicate, or a nil
// interface when none is wired. Returning s.protectedPathCache directly would
// hand callers a non-nil interface holding a nil pointer, which passes their
// nil check and then panics in IsProtected.
func (s *Server) protectedChecker() tagger.PathChecker {
	if s.protectedPathCache == nil {
		return nil
	}
	return s.protectedPathCache
}

func (h *serverScanHooks) OnBookScanned(bookID, title string) {
	if h.activityService != nil {
		_ = h.activityService.Record(database.ActivityEntry{
			Tier:    "change",
			Type:    "scan",
			Level:   "info",
			Source:  "background",
			BookID:  bookID,
			Summary: fmt.Sprintf("Scan found: %s", title),
		})
	}
}

func (h *serverScanHooks) OnImportDedup(bookID string) {
	if h.dedupFn != nil {
		h.dedupFn(bookID)
	}
}

func (h *serverOrganizeHooks) OnCollision(currentBookID, occupantPath string) {
	if h.server.embeddingStore == nil || h.server.store == nil {
		return
	}
	h.server.bgWG.Go("organize-collision-hook", func() {
		occupant, err := h.server.store.GetBookByFilePath(occupantPath)
		if err != nil {
			slog.Warn("organize-collision hook lookup failed", "occupantPath", occupantPath, "err", err)
			return
		}
		if occupant == nil || occupant.ID == currentBookID {
			return
		}
		// Two versions of one book are not a duplicate pair. The dedup
		// engine drops same-version-group pairs everywhere (PairEligibility's
		// version_group_same, the file-hash check in CheckBook); this hook
		// writes candidates directly, so it checks for itself. The organizer
		// no longer fires the hook for a book's own library copy, but a
		// caller outside it could, and a pending candidate pairing a book
		// with its own copy is what the 2026-09-30 organize failure left in
		// the dedup queue.
		current, curErr := h.server.store.GetBookByID(currentBookID)
		if curErr != nil {
			logger.New("organize-collision").Warn("organize-collision hook: could not read book %s to check its version group; filing the candidate anyway: %v",
				logger.SanitizeLogValue(currentBookID), curErr)
		} else if organizer.SameVersionGroup(current, occupant) {
			logger.New("organize-collision").Info("organize-collision hook: %s and occupant %s are versions of one book; no dedup candidate",
				logger.SanitizeLogValue(currentBookID), logger.SanitizeLogValue(occupant.ID))
			return
		}
		sim := 1.0
		if err := h.server.embeddingStore.UpsertCandidate(database.DedupCandidate{
			EntityType: "book",
			EntityAID:  currentBookID,
			EntityBID:  occupant.ID,
			Layer:      "exact",
			Similarity: &sim,
			Status:     "pending",
			// Record why the pair exists, like every other exact emitter.
			ScoreBreakdown: dedup.ExactRuleBreakdown(currentBookID, occupant.ID, dedup.ExactRuleOrganizeCollision,
				fmt.Sprintf("Organizing this book collided with a file another book already owns at its destination: %s", occupantPath), 1),
		}); err != nil {
			slog.Warn("organize-collision hook upsert candidate / failed", "currentBookID", currentBookID, "occupant", occupant.ID, "err", err)
			return
		}
		slog.Info("organize-collision created dedup candidate between and (occupant of )", "currentBookID", currentBookID, "occupant", occupant.ID, "occupantPath", occupantPath)
		h.server.markDuplicatesFlaggedDirty("upsert_candidate")
	})
}

// fireDedupOnImport queues the dedup engine's Layer 1 + Layer 2 checks for
// a freshly created book. The check runs later on startDedupCheckQueue's
// workers, so it doesn't block the caller, and it survives a restart.
//
// This is the single entry point used by every CreateBook path —
// scanner imports (via ScanHooks.OnImportDedup), iTunes sync, manual
// book creation, etc. Having every create path fire the hook means new
// books get exact-match hash/ISBN/title checks against the whole
// library immediately, instead of waiting for a user-triggered Re-scan.
//
// In particular this catches the "iTunes sync creates a parallel row
// for a book we already have under audiobook-organizer/" bug — the
// Layer 1 file-hash check fires inside CheckBook, sees the match, and
// records a pending dedup candidate that surfaces in the UI.
//
// Safe to call even when the dedup engine is disabled — it's a no-op.
//
// With dedup.on_import_via_scheduler on, the check is started as the
// debounced books.dedup.check-book kind instead of being queued.
func (s *Server) fireDedupOnImport(bookID string) {
	if s.dedupEngine == nil || bookID == "" {
		return
	}
	if config.AppConfig.Dedup.OnImportViaScheduler {
		if err := dedup.EnqueueCheckBook(s.bgCtx, s.starter(), bookID); err != nil {
			logger.WarnCtx(s.bgCtx, "dedup-on-import: enqueue failed", "bookID", bookID, "err", err)
		}
		return
	}
	s.dedupEngine.QueueCheck(bookID)
}

// startDedupCheckQueue works the engine's queue of owed duplicate checks
// (dedup.Engine.RunQueuedChecks) until bgCtx ends. It is one bgWG goroutine
// that joins its own workers, so a stop cancels a running check and waits for
// it before the database closes; what is left is taken up at the next boot. It
// waits for the memdb warmup first: a check reads the whole library.
func (s *Server) startDedupCheckQueue() {
	if s.dedupEngine == nil {
		return
	}
	s.bgWG.Go("dedup-check-queue", func() {
		if w, ok := resolveWarmupWaiter(s.Ops()); ok {
			warm := make(chan struct{})
			go func() { w.WaitForWarmup(); close(warm) }()
			select {
			case <-warm:
			case <-s.bgCtx.Done():
				return
			}
		}
		s.dedupEngine.RunQueuedChecks(s.bgCtx)
	})
}
