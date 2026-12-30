// file: internal/server/handlers/operations/handler.go
// guid: 1b7fbd86-cdda-4921-b2d0-786f5cadb438

// Package operations hosts the HTTP handlers for what a finished background
// operation left behind: its result, its changes, its undo report and the
// revert, plus the maintenance chores (optimize DB, sweep tombstones, audit
// file consistency, set internal flag). Starting, listing,
// cancelling and pausing runs is core's (/api/core/v1/tasks/*).
//
// Dependencies that lived on the *Server receiver are reached through the
// narrow OperationsStore and injected funcs (collectStale, preflightUndo, revert) that wrap server-private helpers, so package
// operations never imports package server. preflightUndo wraps
// undo.PreflightUndoConflictsFromChanges and revert wraps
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
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/falkcorp/audiobook-organizer/internal/sweep"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/gin-gonic/gin"

	"github.com/falkcorp/mediacore/tasks"
)

// Handler hosts the operations-domain HTTP endpoints.
type Handler struct {
	store OperationsStore

	// collectStale wraps the server-private *Server.collectStaleOperations,
	// which also stays in package server (called from server_lifecycle.go). The
	// controller passes s.collectStaleOperations.
	collectStale func(timeout time.Duration) ([]database.Operation, error)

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

	// revertRunner runs a revert as a core task run under the tasks flip (see
	// WithRevertRunner). When set it replaces revert for an operation with
	// journal rows: the run declares its writes, so core's executor keeps
	// writers off it.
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
	// Rows is the stored state of each of the run's rows named by rowIDs,
	// aligned with it; the entry of an id that has no row is nil.
	Rows(ctx context.Context, id string, rowIDs []string) ([][]byte, error)
}

// coreRunRows is a core run's rows as the class lists' page reads them.
type coreRunRows struct {
	ctx  context.Context
	core CoreRuns
}

func (r coreRunRows) GetOpRows(id string, rowIDs []string) ([][]byte, error) {
	return r.core.Rows(r.ctx, id, rowIDs)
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

// RevertRunner runs the revert of an operation as a core task run
// (books.operations.revert). The run declares the writes, so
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

// mayReadOp is core's view rule for run id: false means the response is written.
// An id with no run (a discarded one, or one from before runs were core's)
// passes, and that is not enough on its own for a route that serves the change
// journal, which outlives its run: those routes also check every journal row
// (opaccess.Reader.MayReadChange).
func (h *Handler) mayReadOp(c *gin.Context, id string) bool {
	if h.core == nil {
		return true
	}
	err := h.core.Visible(c.Request.Context(), id)
	return errors.Is(err, tasks.ErrRunNotFound) || !coreRunRefused(c, id, err)
}

// revertResponse is the POST /operations/:id/revert success body. Partial is
// true when any change row was left un-reverted (failed or not restorable).
type revertResponse struct {
	Message string `json:"message"`
	Partial bool   `json:"partial"`
	*audiobooks.RevertResult
}

// New constructs an operations Handler from its dependencies.
func New(
	store OperationsStore,
	collectStale func(timeout time.Duration) ([]database.Operation, error),
	preflightUndo func(changes []*database.OperationChange) (*undo.UndoConflictReport, error),
	revert func(id string, actor audiobooks.RevertActor) (*audiobooks.RevertResult, error),
) *Handler {
	return &Handler{
		store:         store,
		collectStale:  collectStale,
		preflightUndo: preflightUndo,
		revert:        revert,
	}
}

// --- Operation starters ---

// --- Operation status / cancel ---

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

// SetInternalFlag sets an internal settings flag in PebbleDB. Useful for
// injecting skip/done flags without direct DB access. A key that holds
// configuration is refused (config.IsStoredKey). Implements POST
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
	if config.IsStoredKey(req.Key) {
		httputil.RespondWithBadRequest(c, "this key is a setting, not an internal flag; change it on the Settings page")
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
// The run lists never carry a result, so a run whose result this cannot reach
// has no reader at all.
func (h *Handler) GetOperationResult(c *gin.Context) {
	id := c.Param("id")

	if h.core == nil {
		httputil.RespondWithNotFound(c, "operation", id)
		return
	}
	res, defID, err := h.core.Result(c.Request.Context(), id)
	if coreRunRefused(c, id, err) {
		return
	}
	// Core's view rule decided who may see the run (a Repairs fixer's
	// included); what the result route adds is per definition: a result naming
	// users (opaccess.ResultUserDataDefs) only with users.manage, and the
	// redactions of ServedResult (a diagnostics export's result names the
	// archive's path on the server's disk).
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

	if h.core == nil {
		httputil.RespondWithNotFound(c, "operation", id)
		return
	}
	// Core's view rule for the run's kind decides who may read it.
	result, _, err := h.core.Result(c.Request.Context(), id)
	if coreRunRefused(c, id, err) {
		return
	}
	var stored struct {
		ClassLists *database.ClassListSummary `json:"class_lists"`
	}
	if len(result) > 0 {
		// A result that does not decode has no class lists to page.
		_ = json.Unmarshal(result, &stored)
	}
	if !stored.ClassLists.Valid() {
		httputil.RespondWithNotFound(c, "class lists of operation", id)
		return
	}
	ids, err := stored.ClassLists.Page(coreRunRows{ctx: c.Request.Context(), core: h.core}, id, class, offset, limit)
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
	if !h.mayReadOp(c, id) {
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
// 403 is written.
func (h *Handler) mayUndoChanges(c *gin.Context, r *opaccess.Reader, changes []*database.OperationChange) bool {
	for _, ch := range changes {
		if r.MayUndoChange(ch) {
			continue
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
	if !h.mayReadOp(c, id) {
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
	if !h.mayReadOp(c, id) {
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
	if !h.mayReadOp(c, id) {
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
