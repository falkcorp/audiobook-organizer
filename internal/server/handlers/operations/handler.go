// file: internal/server/handlers/operations/handler.go
// guid: 1b7fbd86-cdda-4921-b2d0-786f5cadb438

// Package operations hosts the background-operation HTTP handlers extracted
// from the server package: the long-running scan / organize / optimize /
// transcode starters, generic operation status / cancel / listing / logs /
// result / changes / revert, and maintenance chores (optimize DB, sweep
// tombstones, audit file consistency, clear stale, set internal flag).
//
// The task-scheduler endpoints (list/run/configure tasks) and the
// maintenance-window endpoints (trigger/inspect/configure) used to live here
// too; they moved to handlers.SchedulerHandler (TODO.md scheduler-config
// item) so that retiring the v1 operations-record surface below does not read
// as "delete task scheduling" — those routes are scheduler
// configuration/control, not operation records. The getScheduler dependency
// and Scheduler interface below are unused by any handler method as of that
// move; left as-is (not touched here — see the PR that made this comment
// change for why) since removing them would mean changing New's signature and
// every call site, which is out of scope for a purely mechanical extraction.
//
// Dependencies that lived on the *Server receiver are reached through narrow
// interfaces (OperationsStore, OperationsRegistry, Scheduler, ScanCanceler,
// AIScanLister) and three injected funcs (collectStale, preflightUndo, revert)
// that wrap server-private helpers, so package operations never imports package
// server. preflightUndo wraps undo.PreflightUndoConflictsFromChanges and revert wraps
// audiobooks.NewRevertService(...).RevertOperation; both consume a full
// database.Store opaquely, so the controller closes over s.Ops() rather than
// the handler enumerating "methods used".

package operations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/util"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/falkcorp/audiobook-organizer/internal/sweep"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/gin-gonic/gin"

	"github.com/falkcorp/mediacore/tasks"
)

// Handler hosts the operations-domain HTTP endpoints.
type Handler struct {
	store    OperationsStore
	registry OperationsRegistry
	// getScheduler resolves the scheduler lazily, at request time. The
	// *Server.scheduler field is assigned in Start() — AFTER NewServer →
	// setupRoutes → wireHandlers runs — so snapshotting it at wire time would
	// always capture nil (the old s.listTasks/s.runTask methods read s.scheduler
	// at call time, which this preserves). The provider closure performs the
	// typed-nil guard so a nil *scheduler.TaskScheduler is never boxed into a
	// non-nil interface (which would defeat the in-method nil checks).
	//
	// Unread since the six task/maintenance-window methods moved to
	// handlers.SchedulerHandler (TODO.md scheduler-config item, 2026-08-22),
	// and its reader resolveScheduler was deleted on 2026-10-09 (01-P3). The
	// field stays because removing it means narrowing New's getScheduler param,
	// which cascades to every operations.New call site (wire_handlers.go,
	// handlers_integration_test.go). Drop getScheduler and Scheduler together
	// when the v1-operations-record retirement touches New's signature anyway.
	getScheduler func() Scheduler
	pipeline     ScanCanceler
	scanStore    AIScanLister

	// collectStale wraps the server-private *Server.collectStaleOperations,
	// which also stays in package server (called from server_lifecycle.go). The
	// controller passes s.collectStaleOperations.
	collectStale func(timeout time.Duration) ([]database.Operation, error)

	// repairPhantomLive stamps completed_at on v2 operation rows that hold a
	// terminal status with completed_at null. Injected for the same reason
	// collectStale is: this package's store handle is the v1 OperationsStore and
	// must not widen to reach the v2 keyspace, so the controller closes over
	// s.Ops() and passes RepairOpsV2MissingCompletedAt.
	repairPhantomLive func() (int, error)

	// hiddenBooks names the books a request's caller may not see. nil: nothing
	// is withheld by book. See WithHiddenBooks.
	hiddenBooks func(context.Context) (*audiobooks.HiddenNames, error)

	// preflightUndo wraps undo.PreflightUndoConflictsFromChanges(s.Ops(),
	// changes): the report over an operation's journal rows, which the
	// handler has already read for its access check, so the journal is
	// scanned once per request. The undo report type is an importable alias,
	// but the preflight consumes a full database.Store opaquely, so the
	// controller closes over s.Ops().
	preflightUndo func(changes []*database.OperationChange) (*undo.UndoConflictReport, error)

	// revert wraps audiobooks.NewRevertService(s.Ops()).WithActor(actor).
	// RevertOperation(id). Same opaque-store rationale as preflightUndo. actor
	// is the signed-in user the request is for (zero when there is none), which
	// the revert's decision records name. The result carries the restored /
	// failed / not-restorable counts the response reports.
	revert func(id string, actor audiobooks.RevertActor) (*audiobooks.RevertResult, error)

	// repairsAccess decides who may read a Repairs operation's result, change
	// journal and undo report. Unset (nil) refuses every repairs op: see
	// WithRepairsOpAccess.
	repairsAccess *opaccess.Repairs

	// revertGate holds the write-set of the operation being reverted, so the
	// revert runs under the same exclusion the dispatcher gives the operation
	// itself (see WithRevertWriteGate). Nil means a revert is not gated.
	revertGate RevertWriteGate

	// revertRunner runs a revert as a core task run under the tasks flip (see
	// WithRevertRunner). When set it replaces revertGate and revert: the run
	// declares its writes, so core's executor keeps writers off it.
	revertRunner RevertRunner

	// tombstoneGuard resolves, at request time, the guard that lets
	// SweepTombstones unlink a file (see WithTombstoneSweepGuard). Nil, or a
	// resolver that returns nil, means every file removal is refused.
	tombstoneGuard func() sweep.FileGuard

	// core reads core's task runs under the tasks flip (WithCoreRuns): an
	// operation id the v2 store does not hold may be a core run id.
	core CoreRuns
}

// CoreRuns is what the operation routes read of a core task run under the
// tasks flip (F5-18), where every new run is a core run and its id names no v2
// row. Both calls read as the request's caller, so core's own view rule for the
// run's kind decides: tasks.ErrNotPermitted when the caller may not view it,
// tasks.ErrRunNotFound when no such run exists.
type CoreRuns interface {
	// Visible checks the caller may view run id.
	Visible(ctx context.Context, id string) error
	// Result is the run's stored result, as the v2 row's result_data was
	// (nil when it stored none), and the HEAD definition ID its kind maps to
	// (rule R3; repairs.apply for a Repairs apply run), so the route serves it
	// under the same per-definition rules (opaccess ResultUserDataDefs,
	// ServedResult) a v2 row's result was.
	Result(ctx context.Context, id string) (json.RawMessage, string, error)
}

// WithCoreRuns serves the operation routes from core's runs when an id names
// no v2 row. nil keeps the v2 store alone.
func (h *Handler) WithCoreRuns(core CoreRuns) *Handler {
	h.core = core
	return h
}

// coreRunRefused answers a core run the caller may not read (403) or that does
// not exist (404), and reports whether it answered. Any other error is a 500.
func coreRunRefused(c *gin.Context, id string, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, tasks.ErrNotPermitted):
		httputil.RespondWithForbidden(c, "permission denied: you may not view this run")
	case errors.Is(err, tasks.ErrRunNotFound):
		httputil.RespondWithNotFound(c, "operation", id)
	default:
		httputil.InternalError(c, "failed to read the run", err)
	}
	return true
}

// RevertWriteGate is the slice of the operations registry a revert needs to
// run under the write-set gate. *opsregistry.Registry satisfies it.
type RevertWriteGate interface {
	// WriteSetOfDef is the write-set the operation definition declares (none
	// for an unregistered def or one that declares no Writes).
	WriteSetOfDef(defID string) []opsregistry.Resource
	// HoldWriteSet claims writes for holderID until release is called, refusing
	// with a *opsregistry.WriteSetConflict while a running operation or another
	// hold declares an overlapping write.
	HoldWriteSet(holderID, reason string, writes []opsregistry.Resource) (release func(), err error)
}

// WithRevertWriteGate installs the write-set gate a revert runs under. A revert
// is an HTTP request, not a dispatched operation, so the dispatcher's write-set
// gate (Gate 3b) never saw it: a revert of a series-denumber run could rewrite
// books and series beside dedup.series-prune, a series merge or a rename, and
// the dispatcher would start those beside it. With the gate installed, the
// revert claims the write-set its operation's definition declares: it is refused
// with 409 while a running operation (or another revert) declares an
// overlapping write, and while it runs the dispatcher defers every operation
// whose Writes overlap. An operation whose definition declares no Writes is not
// gated, exactly as the dispatcher treats it.
//
// A setter rather than a New parameter, like WithRepairsOpAccess, because New
// already has nine and a dozen call sites. Unlike that one, omitting it does not
// refuse: reverts of every operation would stop in every test that builds the
// handler by hand. The server's wiring is pinned by
// TestWireHandlers_RevertWriteGateIsInstalled, which fails if the gate is
// missing. The scan stand-down is deliberately not taken here: HTTP requests
// coordinate with the scanner per book, not by standing the scan down
// (registry/scan_standdown_hold.go).
func (h *Handler) WithRevertWriteGate(g RevertWriteGate) *Handler {
	h.revertGate = g
	return h
}

// RevertRunner runs the revert of an operation as a core task run
// (books.operations.revert) under the tasks flip, where HEAD's registry and
// its write-set gate no longer run anything. The run declares the writes, so
// core's executor defers every writer while it runs and defers the run while
// a writer runs.
type RevertRunner interface {
	// RevertOperation starts the revert of operation id as the request's
	// caller and waits for it within a bound.
	RevertOperation(ctx context.Context, id string) (RevertRun, error)
}

// RevertRun is how a revert run ended, or why it did not run.
type RevertRun struct {
	// RunID is the revert run's ID ("" when no run was started).
	RunID string
	// Blocked names the writer the run was deferred behind (a run of a kind
	// that writes the same tables, or another revert); the runner canceled the
	// run, and nothing was changed.
	Blocked string
	// Pending is true when the run had not finished within the wait: it goes on,
	// and its result is the run's (GET /operations/:id/result on RunID).
	Pending bool
	// Result is the revert's report; nil when the run ended without one.
	Result *audiobooks.RevertResult
	// Refusal is the refusal the revert answered before changing anything
	// (RevertRefusalNotRestorable or RevertRefusalRetireBlocked), with Message.
	Refusal string
	// Message is the refusal's text, or the run's error when it failed.
	Message string
	// Failed is true when the run failed or was stopped.
	Failed bool
}

// The refusals a revert run reports in RevertRun.Refusal, answered 409.
const (
	RevertRefusalNotRestorable = "not_restorable"
	RevertRefusalRetireBlocked = "retire_blocked"
)

// WithRevertRunner runs each revert as a core task run (the tasks flip). The
// pre-checks (the caller's read and undo permissions) stay in the handler, so
// their answers do not change.
func (h *Handler) WithRevertRunner(r RevertRunner) *Handler {
	h.revertRunner = r
	return h
}

// holdRevertWriteSet claims the write-set of operation id's definition for the
// length of the revert. It answers false, having written the response, when the
// revert must not run: 409 while another writer holds an overlapping write-set
// (naming it), 500 when the gate cannot say. The returned release is never nil.
func (h *Handler) holdRevertWriteSet(c *gin.Context, id string) (release func(), ok bool) {
	noop := func() {}
	if h.revertGate == nil {
		return noop, true
	}
	row, err := h.store.GetOperationV2(id)
	if err != nil {
		httputil.InternalError(c, "failed to get operation", err)
		return noop, false
	}
	if row == nil {
		return noop, true
	}
	writes := h.revertGate.WriteSetOfDef(row.DefID)
	if len(writes) == 0 {
		return noop, true
	}
	release, err = h.revertGate.HoldWriteSet("revert:"+id, "the revert of operation "+id, writes)
	if err != nil {
		if conflict, ok := errors.AsType[*opsregistry.WriteSetConflict](err); ok {
			httputil.RespondWithConflict(c, "this operation cannot be reverted right now: "+conflict.Error()+
				", which it also writes. Try again when that finishes.")
			return noop, false
		}
		httputil.InternalError(c, "failed to reserve the operation's write-set for the revert", err)
		return noop, false
	}
	return release, true
}

// WithTombstoneSweepGuard installs the resolver for the guard the tombstone
// sweep asks before it unlinks a file: the book purge's own checks, which live
// in package audiobooks. A setter rather than a New parameter, like
// WithRepairsOpAccess, and lazy for the same reason getScheduler is (the
// service behind it is resolved after wiring). Omitting it fails closed: the
// sweep still cleans tombstones, but removes no file. The server's wiring is
// pinned by TestWireHandlers_TombstoneSweepGuardIsInstalled.
func (h *Handler) WithTombstoneSweepGuard(resolve func() sweep.FileGuard) *Handler {
	h.tombstoneGuard = resolve
	return h
}

// WithRepairsOpAccess installs the check that keeps a Repairs operation's data
// (GET /operations/:id/result, /changes and /undo/preflight) to callers who
// hold the op's fixer's permissions. A setter rather than a New parameter
// because New already has nine and a dozen call sites; omitting it fails
// closed (every repairs op is refused), and the server's wiring is pinned by
// TestWireHandlers_RepairsOpAccessIsInstalled.
func (h *Handler) WithRepairsOpAccess(a *opaccess.Repairs) *Handler {
	h.repairsAccess = a
	return h
}

// WithHiddenBooks leaves out of an operation's result, class lists, change
// journal and undo report what names a book the caller may not see
// (internal/audience). When names fails the route answers 500. The server's
// wiring is pinned by TestWireHandlers_OperationsHideBooks.
func (h *Handler) WithHiddenBooks(names func(context.Context) (*audiobooks.HiddenNames, error)) *Handler {
	h.hiddenBooks = names
	return h
}

// hiddenFor is the books c's caller may not see, nil when they see all. False
// means that could not be read and the 500 is written.
func (h *Handler) hiddenFor(c *gin.Context) (*audiobooks.HiddenNames, bool) {
	if h.hiddenBooks == nil {
		return nil, true
	}
	n, err := h.hiddenBooks(c.Request.Context())
	if err != nil {
		httputil.InternalError(c, "failed to apply book visibility", err)
		return nil, false
	}
	return n, true
}

// mayReadOp is the repairs-op read check on the operation row, for a route
// that has an op id and has not loaded its row: false means the response is
// written (403, or 500 when the row cannot be read, which fails closed). An id
// with no v2 row passes this check, and that is not enough on its own for a
// route that serves the change journal: registry.Discard deletes the op row
// and keeps the journal, so those routes also check every journal row
// (opaccess.Reader.MayReadChange), which needs no op row.
func (h *Handler) mayReadOp(c *gin.Context, r *opaccess.Reader, id string) bool {
	row, err := h.store.GetOperationV2(id)
	if err != nil {
		httputil.InternalError(c, "failed to get operation", err)
		return false
	}
	// Under the flip an id with no v2 row may be a core run: core's view rule
	// for its kind decides. A journal with no run at all (a discarded run, or a
	// v2 op whose row is gone) is judged by its rows, as before.
	if row == nil && h.core != nil {
		if err := h.core.Visible(c.Request.Context(), id); err != nil && !errors.Is(err, tasks.ErrRunNotFound) {
			return !coreRunRefused(c, id, err)
		}
	}
	return r.Require(row)
}

// revertResponse is the POST /operations/:id/revert success body. Partial is
// true when any change row was left un-reverted (failed or not restorable).
type revertResponse struct {
	Message string `json:"message"`
	Partial bool   `json:"partial"`
	*audiobooks.RevertResult
}

// New constructs an operations Handler from its dependencies. getScheduler is a
// lazy provider (see the field doc) rather than a plain Scheduler value because
// *Server.scheduler is populated after wire time.
func New(
	store OperationsStore,
	registry OperationsRegistry,
	getScheduler func() Scheduler,
	pipeline ScanCanceler,
	scanStore AIScanLister,
	collectStale func(timeout time.Duration) ([]database.Operation, error),
	repairPhantomLive func() (int, error),
	preflightUndo func(changes []*database.OperationChange) (*undo.UndoConflictReport, error),
	revert func(id string, actor audiobooks.RevertActor) (*audiobooks.RevertResult, error),
) *Handler {
	return &Handler{
		store:             store,
		registry:          registry,
		getScheduler:      getScheduler,
		pipeline:          pipeline,
		scanStore:         scanStore,
		collectStale:      collectStale,
		repairPhantomLive: repairPhantomLive,
		preflightUndo:     preflightUndo,
		revert:            revert,
	}
}

// --- Operation starters ---

// --- Operation status / cancel ---

// operationV2ToLegacy WAS HERE AND HAS BEEN DELETED (2026-08-19).
//
// It converted a v2 registry row into the legacy Operation shape at READ time.
// Nothing called it, and nothing should: internal/operations/registry/
// legacy_op_status.go keeps the legacy row in step by WRITING it as the v2 run
// progresses, so the legacy shape is materialised, not derived. A read-time
// converter alongside a write-time bridge is two sources of truth for the same
// row -- worth saying out loud while the kill-v1 migration is still in flight.

// ClearStaleOperations repairs operation rows that are stuck reading as
// in-flight. Implements POST /operations/clear-stale.
//
// What it does: stamps completed_at on v2 rows that already hold a TERMINAL
// status. It does not terminate anything — the operation is already over — it
// only fixes rows the UI cannot otherwise clear.
//
// v2 rows in a LIVE status (queued/running/waiting_deps/interrupted_quiesced)
// are NOT touched. Those belong to the scheduler and the startup resume sweep,
// which decide per-op whether to restart, requeue, or drop them; a button that
// force-failed them would silently discard work that was going to resume.
//
// HISTORY, because this handler has been wrong in both directions. Until
// 2026-09-07 it was v1-only, so pressing it against a stuck v2 row returned
// {"cleared":0} and did nothing at all; #3102 added the v2 half. The v1 half —
// which force-failed pending/running/queued rows in the `operation:` keyspace —
// was removed on 2026-09-07 with the rest of the v1 reads. Nothing has minted a
// v1 row since that minter was retired on 2026-08-23, so it could only ever act
// on pre-retirement rows, and the keyspace holding them is being deleted.
func (h *Handler) ClearStaleOperations(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}

	v2Repaired := 0
	if h.repairPhantomLive != nil {
		n, repairErr := h.repairPhantomLive()
		if repairErr != nil {
			httputil.InternalError(c, "failed to repair stuck operations", repairErr)
			return
		}
		v2Repaired = n
	}

	// "cleared" is the client-facing field — web/src/services/api.ts declares the
	// response as {cleared: number} and reads nothing else — so it keeps its name
	// even though only one half now contributes to it. "v1_failed" was dropped
	// with the v1 half; "v2_repaired" stays for anyone reading the raw response.
	httputil.RespondWithOK(c, gin.H{
		"cleared":     v2Repaired,
		"v2_repaired": v2Repaired,
	})
}

// --- Maintenance chores ---

// OptimizeDatabase splits &-delimited author/narrator strings and re-extracts
// empty media info. Implements POST /operations/optimize-database.
func (h *Handler) OptimizeDatabase(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}

	books, err := h.store.GetAllBooksCore(0, 0)
	if err != nil {
		httputil.InternalError(c, "failed to get audiobooks", err)
		return
	}

	authorsSplit := 0
	narratorsSplit := 0

	for _, book := range books {
		// Split compound author names into individual book_authors
		if book.AuthorID != nil {
			author, err := h.store.GetAuthorByID(*book.AuthorID)
			if err == nil && author != nil && util.IsCompoundCreditName(author.Name) {
				names := splitMultipleNames(author.Name)
				if len(names) > 1 {
					var bookAuthors []database.BookAuthor
					for _, name := range names {
						a, err := h.store.GetAuthorByName(name)
						if err != nil || a == nil {
							a, err = h.store.CreateAuthor(name)
							if err != nil {
								continue
							}
						}
						bookAuthors = append(bookAuthors, database.BookAuthor{
							// BookID is REQUIRED: memdb's book_authors primary
							// index is a non-AllowMissing compound on
							// {BookID, AuthorID}, so omitting it aborts the
							// memdb sync while the Pebble write still succeeds
							// and SetBookAuthors still returns nil. The split
							// authors then count 0 everywhere and get purged
							// while the book keeps unresolvable author_ids.
							// This was the only one of 13 non-test call sites
							// that left it empty.
							BookID:   book.ID,
							AuthorID: a.ID,
							Role:     "author",
						})
					}
					if len(bookAuthors) > 0 {
						if h.writeLive(book.ID, func() error { return h.store.SetBookAuthors(book.ID, bookAuthors) }) {
							authorsSplit++
						}
					}
				}
			}
		}

		// Split compound narrator names into individual book_narrators
		if book.Narrator != nil && util.IsCompoundCreditName(*book.Narrator) {
			names := splitMultipleNames(*book.Narrator)
			if len(names) > 1 {
				var bookNarrators []database.BookNarrator
				for _, name := range names {
					n, err := h.store.GetNarratorByName(name)
					if err != nil || n == nil {
						n, err = h.store.CreateNarrator(name)
						if err != nil {
							continue
						}
					}
					bookNarrators = append(bookNarrators, database.BookNarrator{
						// SetBookNarrators now stamps BookID itself; set it
						// here anyway so the literal says what it means. Its
						// omission stored book_id-less rows that stalled every
						// later memdb update of the book (migration 63).
						BookID:     book.ID,
						NarratorID: n.ID,
					})
				}
				if len(bookNarrators) > 0 {
					if h.writeLive(book.ID, func() error { return h.store.SetBookNarrators(book.ID, bookNarrators) }) {
						narratorsSplit++
					}
				}
			}
		}
	}

	httputil.RespondWithOK(c, gin.H{
		"books_processed": len(books),
		"authors_split":   authorsSplit,
		"narrators_split": narratorsSplit,
	})
}

// writeLive runs a credit write under the book's write lock and reports whether
// it was made. A book trashed or merged away since the list was read is left as
// it is.
func (h *Handler) writeLive(bookID string, write func() error) bool {
	wrote := false
	_, _, err := database.ModifyLiveBook(h.store, bookID, func(*database.Book) error {
		if err := write(); err != nil {
			return err
		}
		wrote = true
		return database.ErrSkipBookWrite
	})
	return err == nil && wrote
}

// splitMultipleNames splits an "A & B & C" string into its trimmed parts. It
// mirrors the server-package helper of the same name (a trivial pure function
// that was only used by this domain).
// splitMultipleNames delegates to util.SplitCreditNames. It was a verbatim
// second copy of the audiobooks package's " & "-only splitter; package
// operations deliberately does not import package audiobooks, so the shared
// implementation lives in the leaf package internal/util.
func splitMultipleNames(name string) []string {
	return util.SplitCreditNames(name)
}

// SweepTombstones implements POST /operations/sweep-tombstones.
func (h *Handler) SweepTombstones(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}
	var guard sweep.FileGuard // nil refuses every file removal
	if h.tombstoneGuard != nil {
		guard = h.tombstoneGuard()
	}
	result, err := sweep.SweepTombstones(h.store, guard)
	if err != nil {
		httputil.InternalError(c, "failed to sweep tombstones", err)
		return
	}
	httputil.RespondWithOK(c, result)
}

// SetInternalFlag sets an arbitrary internal settings flag in PebbleDB. Useful
// for injecting skip/done flags without direct DB access. Implements POST
// /operations/set-internal-flag.
func (h *Handler) SetInternalFlag(c *gin.Context) {
	var req struct {
		Key   string `json:"key" binding:"required"`
		Value string `json:"value"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}
	if err := h.store.SetSetting(req.Key, req.Value, "string"); err != nil {
		httputil.InternalError(c, "failed to set flag", err)
		return
	}
	slog.Info("setInternalFlag", "key", logger.SanitizeLogValue(req.Key), "value", logger.SanitizeLogValue(req.Value))
	httputil.RespondWithOK(c, gin.H{"key": req.Key, "value": req.Value})
}

// AuditFileConsistency implements GET /operations/audit-files.
func (h *Handler) AuditFileConsistency(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}
	result, err := sweep.AuditFileConsistency(h.store)
	if err != nil {
		httputil.InternalError(c, "failed to audit file consistency", err)
		return
	}
	hidden, ok := h.hiddenFor(c)
	if !ok {
		return
	}
	result.MissingFiles = slices.DeleteFunc(result.MissingFiles, func(line string) bool { return hidden.Mentions(line) })
	result.Errors = slices.DeleteFunc(result.Errors, func(line string) bool { return hidden.Mentions(line) })
	httputil.RespondWithOK(c, result)
}

// --- Operation listing / logs / result / changes ---

// ListStaleOperations implements GET /operations/stale.
func (h *Handler) ListStaleOperations(c *gin.Context) {
	timeoutMinutes := config.AppConfig.OperationTimeoutMinutes
	if timeoutMinutes <= 0 {
		timeoutMinutes = 30
	}
	if raw := strings.TrimSpace(c.Query("timeout_minutes")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			timeoutMinutes = parsed
		}
	}

	stale, err := h.collectStale(time.Duration(timeoutMinutes) * time.Minute)
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to list stale operations")
		return
	}
	// A Repairs row the caller may not read is not listed or counted: its type,
	// status and message name the run (opaccess.Reader.ReadableLegacyOps).
	stale = h.repairsAccess.For(c).ReadableLegacyOps(stale)
	hidden, ok := h.hiddenFor(c)
	if !ok {
		return
	}
	if hidden != nil {
		// The run stays listed (it is stuck whatever it worked on); what it
		// says about a hidden book goes.
		stale = slices.Clone(stale)
		for i := range stale {
			op := &stale[i]
			if hidden.Mentions(op.Message) {
				op.Message = ""
			}
			for _, text := range []**string{&op.FolderPath, &op.ErrorMessage} {
				if *text != nil && hidden.Mentions(**text) {
					*text = nil
				}
			}
			if op.ResultData != nil {
				op.ResultData = new(string(hidden.RedactJSON([]byte(*op.ResultData))))
			}
		}
	}
	httputil.RespondWithOK(c, gin.H{
		"timeout_minutes": timeoutMinutes,
		"count":           len(stale),
		"operations":      stale,
	})
}

// GetOperationResult implements GET /operations/:id/result.
//
// This is the only route that serves a completed run's payload: rowToResponse
// (operations_v2_handlers.go) deliberately omits ResultData because the same
// function renders the op LIST, where result blobs would balloon every row. So
// an op whose result this cannot reach has no reader at all.
//
// THE V1 FALLBACK WAS REMOVED ON 2026-09-07, AND ITS OWN EXIT CONDITION IS WHY.
// The comment that stood here said: "Do not narrow this back to one keyspace
// until the last UpdateOperationResultData caller is gone — maintenance/
// dedup_ops.go, maintenance/reconcile.go, itunes/path_repair.go, batch_poller.go
// and diagnostics.go were all still writing v1 on 2026-08-23." #3103 moved every
// one of those to ReporterSetResult / SetOperationV2Result, and a policy test in
// internal/plugins/maintenance keeps them there. Re-verified before deleting:
// `git grep UpdateOperationResultData` on main returns the interface
// declarations, the PebbleStore implementation, and nothing else — zero
// production writers. batch_poller.go and diagnostics.go do not mention it at
// all, so that half of the claim had already expired unnoticed.
//
// Reading a result stored on a pre-2026-08-23 v1 row is the accepted cost, in
// line with the rest of the v1 purge.
func (h *Handler) GetOperationResult(c *gin.Context) {
	id := c.Param("id")

	row, err := h.store.GetOperationV2(id)
	if err != nil {
		httputil.InternalError(c, "failed to get operation", err)
		return
	}
	if row == nil && h.core != nil {
		res, defID, err := h.core.Result(c.Request.Context(), id)
		if coreRunRefused(c, id, err) {
			return
		}
		// Core's view rule decided who may see the run (a Repairs fixer's
		// included); what the result route adds is per definition, as for a v2
		// row: a result naming users only with users.manage, and the redactions
		// of ServedResult.
		reader := h.repairsAccess.For(c)
		if res == nil {
			httputil.RespondWithOK(c, gin.H{"result_data": nil})
			return
		}
		data := string(res)
		view := &database.OperationV2Row{ID: id, DefID: defID, ResultData: &data}
		if !reader.MayReadResult(view) {
			servermiddleware.RespondPermissionDenied(c, auth.PermUsersManage)
			return
		}
		h.respondWithResult(c, reader.ServedResult(view))
		return
	}
	if row == nil {
		httputil.RespondWithNotFound(c, "operation", id)
		return
	}
	// RequireResult adds the second scope to the Repairs read check: an op whose
	// result names users (opaccess.ResultUserDataDefs: the merged-user-state
	// repair's items[], the user merge's account ids and row counts) is
	// served only to a caller who holds users.manage.
	reader := h.repairsAccess.For(c)
	if !reader.RequireResult(row) {
		return
	}
	// A diagnostics export's result names the archive's path on the server's
	// disk; ServedResult leaves it out for a caller who cannot download it.
	h.respondWithResult(c, reader.ServedResult(row))
}

// Paging of GET /operations/:id/class-lists/:class.
const (
	// ClassListDefaultLimit is the page size when ?limit= is absent.
	ClassListDefaultLimit = 100
	// ClassListMaxLimit is the largest page ?limit= may ask for.
	ClassListMaxLimit = 1000
)

// ClassListPage is one page of a stored class's ids.
type ClassListPage struct {
	OperationID string   `json:"operation_id"`
	Class       string   `json:"class"`
	Total       int      `json:"total"`
	Offset      int      `json:"offset"`
	Limit       int      `json:"limit"`
	IDs         []string `json:"ids"`
}

// ClassListsNeedRerunCode is the error code of the 409 answered when an
// operation's stored class lists do not match its result summary (a partial
// write, a deleted row set): the only remedy is to run the operation again.
const ClassListsNeedRerunCode = "OPERATION_CLASS_LISTS_NEED_RERUN"

// GetOperationClassList implements
// GET /operations/:id/class-lists/:class?offset=&limit=.
//
// An operation whose result is class-based (maintenance.credits-backfill) keeps
// the summary and the counts in its result row and the id lists in op rows
// beside it (database.SaveClassLists: the lists are 5-12 MB at library scale,
// and every reader of an operation row used to decode them whole). The result
// names them under "class_lists"; this route pages one class's ids out of the
// rows, so every count in the result still clicks through. offset and limit
// page the class's sorted ids (default 100, at most 1000). The same read access
// as GET /operations/:id/result applies.
func (h *Handler) GetOperationClassList(c *gin.Context) {
	id, class := c.Param("id"), c.Param("class")
	offset, err := intQuery(c, "offset", 0)
	if err != nil || offset < 0 {
		httputil.RespondWithValidationError(c, "offset", "must be a non-negative integer")
		return
	}
	limit, err := intQuery(c, "limit", ClassListDefaultLimit)
	if err != nil || limit < 1 {
		httputil.RespondWithValidationError(c, "limit", "must be a positive integer")
		return
	}
	limit = min(limit, ClassListMaxLimit)

	row, err := h.store.GetOperationV2(id)
	if err != nil {
		httputil.InternalError(c, "failed to get operation", err)
		return
	}
	if row == nil {
		httputil.RespondWithNotFound(c, "operation", id)
		return
	}
	if !h.repairsAccess.For(c).Require(row) {
		return
	}
	var stored struct {
		ClassLists *database.ClassListSummary `json:"class_lists"`
	}
	if row.ResultData != nil {
		// A result that does not decode has no class lists to page.
		_ = json.Unmarshal([]byte(*row.ResultData), &stored)
	}
	if !stored.ClassLists.Valid() {
		httputil.RespondWithNotFound(c, "class lists of operation", id)
		return
	}
	rows, ok := database.AsCapability[database.OpRowStore](h.store)
	if !ok {
		httputil.RespondWithServiceUnavailable(c, "the operation store cannot keep class lists")
		return
	}
	ids, err := stored.ClassLists.Page(rows, id, class, offset, limit)
	switch {
	case err == nil:
	case errors.Is(err, database.ErrClassListUnknown):
		httputil.RespondWithNotFound(c, "class", class)
		return
	case errors.Is(err, database.ErrClassListIncomplete):
		httputil.RespondWithError(c, http.StatusConflict, err.Error(), ClassListsNeedRerunCode)
		return
	default:
		httputil.InternalError(c, "failed to read class list", err)
		return
	}
	hidden, ok := h.hiddenFor(c)
	if !ok {
		return
	}
	if hidden != nil {
		// The page keeps its window and the class its count.
		ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return hidden.Mentions(id) })
	}
	httputil.RespondWithOK(c, ClassListPage{
		OperationID: id, Class: class, Total: stored.ClassLists.Counts[class],
		Offset: offset, Limit: limit, IDs: ids,
	})
}

func intQuery(c *gin.Context, key string, def int) (int, error) {
	v := c.Query(key)
	if v == "" {
		return def, nil
	}
	return strconv.Atoi(v)
}

// respondWithResult renders a stored result payload, which is a *string of JSON
// in both keyspaces. Unparseable data is echoed as the raw string rather than
// erroring: the payload is whatever the op chose to store, and a caller that
// can read a mangled result is better off than one that gets a 500.
func (h *Handler) respondWithResult(c *gin.Context, stored *string) {
	if stored == nil {
		httputil.RespondWithOK(c, gin.H{"result_data": nil})
		return
	}
	hidden, ok := h.hiddenFor(c)
	if !ok {
		return
	}
	stored = new(string(hidden.RedactJSON([]byte(*stored))))
	var resultData json.RawMessage
	if err := json.Unmarshal([]byte(*stored), &resultData); err != nil {
		httputil.RespondWithOK(c, gin.H{"result_data": *stored})
		return
	}
	httputil.RespondWithOK(c, gin.H{"result_data": resultData})
}

// GetOperationChanges returns change tracking records for an operation.
// Implements GET /operations/:id/changes. A Repairs op the caller may not
// read is a 403; otherwise the rows the caller may not read
// (opaccess.Reader.MayReadChange) are left out, which is what keeps a
// discarded Repairs op's journal, whose op row is gone, from a viewer.
func (h *Handler) GetOperationChanges(c *gin.Context) {
	id := c.Param("id")
	r := h.repairsAccess.For(c)
	if !h.mayReadOp(c, r, id) {
		return
	}
	changes, err := h.store.GetOperationChanges(id)
	if err != nil {
		httputil.InternalError(c, "failed to get operation changes", err)
		return
	}
	hidden, ok := h.hiddenFor(c)
	if !ok {
		return
	}
	readable := r.ReadableChanges(changes)
	if hidden != nil {
		readable = slices.DeleteFunc(slices.Clone(readable), func(ch *database.OperationChange) bool {
			return hidden.Has(ch.BookID) || hidden.Mentions(ch.BookID, ch.OldValue, ch.NewValue)
		})
	}
	httputil.RespondWithOK(c, gin.H{"changes": readable})
}

// mayUndoChanges is the per-row undo check shared by the preflight and the
// revert: every journal row must be one the caller may undo
// (opaccess.Reader.MayUndoChange: the row's fixer's permissions, plus
// users.manage for a row that carries one user's own data). It needs no op row
// and so still refuses the rows of a discarded Repairs op. False means the
// response is written: 500 when a row was refused because its op row could not
// be read (a store failure, not the caller's permissions), 403 otherwise.
func (h *Handler) mayUndoChanges(c *gin.Context, r *opaccess.Reader, changes []*database.OperationChange) bool {
	for _, ch := range changes {
		if r.MayUndoChange(ch) {
			continue
		}
		if err := r.LookupError(); err != nil {
			httputil.InternalError(c, "failed to check operation changes", err)
			return false
		}
		httputil.RespondWithForbidden(c, "permission denied: this operation's changes belong to a Repairs fixer you may not use")
		return false
	}
	return true
}

// RequireRestoreAccess applies the same per-run and per-change checks as
// RevertOperation before an administrator can request a database restore.
func (h *Handler) RequireRestoreAccess(c *gin.Context) bool {
	id := c.Param("id")
	r := h.repairsAccess.For(c)
	if !h.mayReadOp(c, r, id) {
		return false
	}
	changes, err := h.store.GetOperationChanges(id)
	if err != nil {
		httputil.InternalError(c, "failed to get operation changes", err)
		return false
	}
	return h.mayUndoChanges(c, r, changes)
}

// UndoPreflightHandler checks for conflicts before executing an undo.
// Implements GET /operations/:id/undo/preflight. The report is built from
// every row of the operation's journal, so it is refused (403) when the caller
// may not read the op row or may not undo any one of those rows
// (opaccess.Reader.MayUndoChange): a discarded Repairs op has no op row left
// to refuse on, and a row that carries one user's own data needs users.manage,
// the same gate as the revert, so the report never offers an undo the revert
// would refuse. The rows read here are the ones the report is built from (one
// journal scan per request). When a row is refused because its op row could
// not be read, the answer is 500, still without the report.
func (h *Handler) UndoPreflightHandler(c *gin.Context) {
	id := c.Param("id")
	r := h.repairsAccess.For(c)
	if !h.mayReadOp(c, r, id) {
		return
	}
	changes, err := h.store.GetOperationChanges(id)
	if err != nil {
		httputil.InternalError(c, "failed to get operation changes", err)
		return
	}
	if !h.mayUndoChanges(c, r, changes) {
		return
	}
	report, err := h.preflightUndo(changes)
	if err != nil {
		httputil.InternalError(c, "failed to check conflicts", err)
		return
	}
	hidden, ok := h.hiddenFor(c)
	if !ok {
		return
	}
	httputil.RespondWithOK(c, hidden.Redacted(report))
}

// RevertOperation undoes the restorable changes of a given operation.
// Implements POST /operations/:id/revert.
//
//   - 200: every restorable row was reversed. The body reports restored /
//     failed / not_restorable counts and partial=true when some rows (e.g.
//     record-only author_delete rows) were left un-reverted.
//   - 409: the operation has no restorable row at all (a purge op's ledger is
//     a record only); nothing was changed.
//   - 403: the operation (or one of its journal rows) belongs to a Repairs
//     fixer the caller may not use, or a journal row carries one user's own
//     data and the caller does not hold users.manage; nothing was changed.
//   - 500: a restore failed, or the store failed. When restores were
//     attempted the message carries the counts, never the per-row errors
//     (those hold file paths).
func (h *Handler) RevertOperation(c *gin.Context) {
	id := c.Param("id")
	// The same gate as the preflight: the revert rewrites what the op wrote and
	// answers with a per-row report, so a caller who may not use the op's
	// fixer neither reverts it nor reads it.
	r := h.repairsAccess.For(c)
	if !h.mayReadOp(c, r, id) {
		return
	}
	changes, err := h.store.GetOperationChanges(id)
	if err != nil {
		httputil.InternalError(c, "failed to get operation changes", err)
		return
	}
	if !h.mayUndoChanges(c, r, changes) {
		return
	}
	// Read before anything is undone: a revert that ran must be able to answer.
	hidden, ok := h.hiddenFor(c)
	if !ok {
		return
	}
	// An operation with no journal rows has nothing to write back, so there is
	// nothing to gate against core's writers: it is answered in the request as
	// HEAD answered it (an empty report), not by a run that would wait behind
	// every writer to do nothing.
	if h.revertRunner != nil && len(changes) > 0 {
		h.revertAsRun(c, r, id, hidden)
		return
	}
	release, ok := h.holdRevertWriteSet(c, id)
	if !ok {
		return
	}
	defer release()
	result, err := h.revert(id, requestRevertActor(c))
	// The report's merge warnings name users and what they were listening to;
	// only a caller who may manage users reads them (the operation has already
	// run: this is what the response says about it).
	if !r.MayReadUserData() {
		result = result.WithoutUserData()
	}
	var notRestorable *audiobooks.NotRestorableError
	var retireBlocked *undo.RetireRevertBlockedError
	switch {
	case errors.As(err, &notRestorable):
		httputil.RespondWithConflict(c, notRestorable.Error())
		return
	case errors.As(err, &retireBlocked):
		httputil.RespondWithConflict(c, retireBlocked.Error())
		return
	case err != nil && result != nil:
		slog.Error("operation revert partially failed", "operation", logger.SanitizeLogValue(id),
			"summary", result.Summary(), "err", err)
		httputil.RespondWithError(c, http.StatusInternalServerError,
			"failed to revert operation: "+revertSummary(result, hidden), "REVERT_PARTIAL_FAILURE")
		return
	case err != nil:
		httputil.InternalError(c, "failed to revert operation", err)
		return
	case result == nil:
		// No error and no result would panic on result.Summary() below.
		httputil.InternalError(c, "failed to revert operation", errors.New("revert returned no result"))
		return
	}
	respondReverted(c, result, hidden)
}

// revertSummary is result's summary, or only its counts when the notes in it
// name a book the caller may not see.
func revertSummary(result *audiobooks.RevertResult, hidden *audiobooks.HiddenNames) string {
	if s := result.Summary(); !hidden.Mentions(s) {
		return s
	}
	return fmt.Sprintf("operation reverted: %d of %d changes restored; notes about books you cannot see are left out",
		result.Restored, result.Total)
}

func respondReverted(c *gin.Context, result *audiobooks.RevertResult, hidden *audiobooks.HiddenNames) {
	httputil.RespondWithOK(c, hidden.Redacted(revertResponse{
		Message: revertSummary(result, hidden), Partial: result.Partial(), RevertResult: result}))
}

// revertAsRun is RevertOperation's tail under the tasks flip: the revert runs
// as a core run and its end maps onto the same answers the in-process revert
// gives, plus 409 while a writer of the same tables runs and 202 when the run
// outlasts the wait.
func (h *Handler) revertAsRun(c *gin.Context, r *opaccess.Reader, id string, hidden *audiobooks.HiddenNames) {
	run, err := h.revertRunner.RevertOperation(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, tasks.ErrNotPermitted) {
			httputil.RespondWithForbidden(c, "permission denied: you may not revert this operation")
			return
		}
		httputil.InternalError(c, "failed to start the revert", err)
		return
	}
	result := run.Result
	if result != nil && !r.MayReadUserData() {
		result = result.WithoutUserData()
	}
	switch {
	case run.Blocked != "":
		httputil.RespondWithConflict(c, "this operation cannot be reverted right now: "+run.Blocked+
			" is running and writes what the revert writes. Try again when that finishes.")
	case run.Pending:
		c.JSON(http.StatusAccepted, gin.H{"message": "the revert is still running", "run_id": run.RunID})
	case run.Refusal != "":
		msg := run.Message
		if hidden.Mentions(msg) {
			msg = "this operation cannot be reverted"
		}
		httputil.RespondWithConflict(c, msg)
	case run.Failed && result != nil:
		revertLog.Error("operation revert partially failed: operation %s run %s: %s", logger.SanitizeLogValue(id),
			logger.SanitizeLogValue(run.RunID), logger.SanitizeLogValue(result.Summary()))
		httputil.RespondWithError(c, http.StatusInternalServerError,
			"failed to revert operation: "+revertSummary(result, hidden), "REVERT_PARTIAL_FAILURE")
	case run.Failed:
		httputil.InternalError(c, "failed to revert operation", errors.New(run.Message))
	case result == nil:
		httputil.InternalError(c, "failed to revert operation", errors.New("revert returned no result"))
	default:
		respondReverted(c, result, hidden)
	}
}

// requestRevertActor is the signed-in user of the request, from the verified
// session or token the auth middleware attached (never a forwarded header), for
// the decision records a revert writes. A request with no user, such as one
// served with auth off, is the zero actor, whose records read as automatic.
func requestRevertActor(c *gin.Context) audiobooks.RevertActor {
	if c == nil || c.Request == nil {
		return audiobooks.RevertActor{}
	}
	u, ok := auth.UserFromContext(c.Request.Context())
	if !ok {
		return audiobooks.RevertActor{}
	}
	return audiobooks.RevertActor{UserID: u.ID, Name: u.Username}
}

// revertLog logs a revert run that undid only part of its operation.
var revertLog = logger.New("operations.revert")
