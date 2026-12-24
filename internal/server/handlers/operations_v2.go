// file: internal/server/handlers/operations_v2.go
// guid: a1b2c3d4-e5f6-7a8b-9c0d-1e2f3a4b5c6d

// UOS-06: SSE event hub, /operations/timeline, single-op introspection,
// cancel, trigger-op, and /op-defs endpoints.

package handlers

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/server/authbridge"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
)

// opsV2Log routes the log lines of the finish decision through internal/logger,
// which strips control characters from values; the slog guard forbids new
// direct calls in this file.
var opsV2Log = logger.New("handlers.operations_v2")

// OperationsDecisions is the part of OperationsRegistry that decides what
// becomes of an interrupted run: Retry and Finish without resuming. (Discard,
// the third decision, is on OperationsRegistry beside Cancel.) Split out so
// OperationsRegistry stays within the interface-width limit.
type OperationsDecisions interface {
	// RetryInterrupted re-queues an interrupted run in place (same id). opts
	// are the retrying request's, judged by the definition's start
	// precondition. Errors: opsregistry.ErrOpNotFound (404),
	// opsregistry.ErrOpActive and opsregistry.ErrOpNotRetryable (409), and an
	// opsregistry.StartRefusedError (409 with its reason).
	RetryInterrupted(ctx context.Context, opID, actor string, opts ...opsregistry.EnqueueOption) error
	// FinishWithoutResuming is the third decision on an interrupted_ask run,
	// next to RetryInterrupted and Discard: run the def's Finish over the rows
	// already applied, without leasing any more work. Errors:
	// opsregistry.ErrOpNotFound (404), opsregistry.ErrOpActive and
	// opsregistry.ErrOpNotFinishable (409).
	FinishWithoutResuming(ctx context.Context, opID, actor string) error
	// CanFinishWithoutResuming reports whether a run of defID can take that
	// decision (a native Batch or Fixer); the timeline offers the button from it.
	CanFinishWithoutResuming(defID string) bool
}

// OperationsRegistry is the narrow interface OperationsV2Handler requires from
// the operations registry. It lists only the methods the handlers call.
type OperationsRegistry interface {
	OperationsDecisions
	GetCurrentItem(opID string) string
	Cancel(opID string) error
	// Discard deletes a persisted, no-longer-executing run. Errors:
	// opsregistry.ErrOpNotFound (404), opsregistry.ErrOpActive (409).
	Discard(opID string) error
	EnqueueOp(ctx context.Context, defID string, params any, opts ...opsregistry.EnqueueOption) (string, error)
	ActiveDefs() []opsregistry.OperationDef
	// Def looks up a single registered def. Used by TriggerOperationV2 to read
	// the def's declared Permissions before enqueueing.
	Def(id string) (opsregistry.OperationDef, bool)
}

// OperationsEventHub is the narrow interface OperationsV2Handler requires from
// the operations SSE event bus. Only Subscribe is used.
type OperationsEventHub interface {
	Subscribe() (<-chan opsregistry.Event, func())
}

// OperationsV2Handler handles the UOS-06 operations v2 endpoints: timeline,
// single-op introspection, cancel, trigger, op-def listing, and the SSE stream.
type OperationsV2Handler struct {
	opsStore database.OpsV2Store
	registry OperationsRegistry
	hub      OperationsEventHub

	// AI-scan cancellation, optional. See WithAIScanCancellation.
	scanCanceler ScanCanceler
	scanLister   AIScanLister

	// enforcePerms gates the per-def permission check in TriggerOperationV2. Set
	// from config.AppConfig.EnableAuth at the wiring site and passed positionally
	// to NewOperationsV2Handler — NOT read from global config here, matching
	// NewAuthHandler's injected-flag convention.
	//
	// false must mean "do not enforce": auth.Can returns false for a caller with
	// no permission set, so enforcing when auth is disabled would 403 every
	// trigger in that deployment.
	enforcePerms bool

	// repairsAccess decides who may read a Repairs operation's data (result,
	// logs, listing). Unset (nil) refuses every repairs op: see
	// WithRepairsOpAccess.
	repairsAccess *opaccess.Repairs
}

// WithRepairsOpAccess installs the check that keeps a Repairs operation's data
// (GET /operations/v2/:id, its logs and log download, the system log reader's
// operation_id branch, /operations/timeline and /operations/events) to callers
// who hold the op's fixer's permissions. It is an option rather than a
// positional parameter only because NewOperationsV2Handler has dozens of test
// call sites; omitting it fails closed (every repairs op is refused and left
// out of the listings), and TestWireHandlers_RepairsOpAccessIsInstalled pins
// the server's wiring.
func WithRepairsOpAccess(a *opaccess.Repairs) OperationsV2Option {
	return func(h *OperationsV2Handler) { h.repairsAccess = a }
}

// ScanCanceler is the narrow *aiscan.PipelineManager subset needed to cancel an
// in-flight AI scan by scan id.
//
// Declared here rather than imported from handlers/operations: that package
// imports THIS one, so the dependency cannot run the other way. Go's structural
// typing means the same concrete type satisfies both declarations.
type ScanCanceler interface {
	CancelScan(scanID int) error
}

// AIScanLister is the narrow *database.AIScanStore subset needed to find the AI
// scan whose OperationID matches the operation being canceled.
type AIScanLister interface {
	ListScans() ([]database.Scan, error)
}

// OperationsV2Option configures an OperationsV2Handler at construction.
//
// Options rather than more constructor parameters: NewOperationsV2Handler has 22
// call sites, 21 of them tests that model the store and registry and have no
// opinion about AI scans. Widening the signature would edit all of them for a
// concern none of them has.
//
// That trade is right for an OPTIONAL collaborator and wrong for a security
// gate. enforcePerms is therefore positional, not an option: the cost of the
// churn is paid once, and in exchange omitting it cannot compile. See
// NewOperationsV2Handler.
type OperationsV2Option func(*OperationsV2Handler)

// WithAIScanCancellation supplies the collaborators CancelOperationV2 needs to
// cancel an operation that is really an AI scan.
//
// Without it, cancelling such an operation asks the registry to cancel an id it
// does not own and the scan keeps running. That was the state v2 shipped in;
// only the legacy DELETE /operations/:id knew about AI scans, so retiring it
// without this would have silently broken cancellation.
//
// Omitting the option fails silently in the worst direction — cancel returns
// 204 and the scan runs on — so it is covered at two levels. The handler
// behaviour: TestCancelOperationV2_CancelsAnAIScanThroughThePipeline. The
// wiring: TestWireHandlers_CancelOperationV2ReachesAIScanPipeline
// (internal/server/wire_handlers_test.go), which builds the server through
// setupRoutes with a real *aiscan.PipelineManager and *database.AIScanStore,
// cancels a running scan through the real router, and fails if
// wire_handlers.go stops passing this option.
func WithAIScanCancellation(canceler ScanCanceler, lister AIScanLister) OperationsV2Option {
	return func(h *OperationsV2Handler) {
		h.scanCanceler = canceler
		h.scanLister = lister
	}
}

// NewOperationsV2Handler constructs an OperationsV2Handler. The opsStore may be
// nil (the store does not implement OpsV2Store); the handlers guard for it.
//
// enforcePerms is a REQUIRED positional parameter, deliberately not an
// OperationsV2Option. Pass config.AppConfig.EnableAuth at the production wiring
// site; tests that do not exercise authorization pass false.
//
// Why not an option: an option that is forgotten defaults to false and the
// permission gate is silently inert — it would still return 202 on a request it
// was added to reject. WithAIScanCancellation above shows the cost of that
// shape: a dropped option makes cancel answer 204 while the scan runs on, and
// catching it needs a dedicated server-level wiring test
// (TestWireHandlers_CancelOperationV2ReachesAIScanPipeline). A positional
// parameter makes omission a compile error instead, so the type checker
// verifies this wiring with no test at all.
func NewOperationsV2Handler(opsStore database.OpsV2Store, registry OperationsRegistry, hub OperationsEventHub, enforcePerms bool, opts ...OperationsV2Option) *OperationsV2Handler {
	h := &OperationsV2Handler{opsStore: opsStore, registry: registry, hub: hub, enforcePerms: enforcePerms}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// Timeline query bounds.
//
// timelineScanBound is deliberately much larger than timelineMaxLimit: def_id is
// filtered HERE, and ListOperationsV2Since sorts then truncates before this
// handler ever sees a row. Asking the store for `limit` rows and filtering the
// result would answer "the rows for this def that happen to fall in the newest N
// overall" — a plausible wrong answer, which is the defect this endpoint is being
// fixed for. Same reasoning, same shape as recentReconcileScans in
// internal/server/reconcile_ops_index.go, whose comment notes that a small limit
// pushed down to the store drops QUEUED rows first (they have no StartedAt and
// sort last), so a just-enqueued op is the first thing to vanish from a view whose
// job is to show it.
const (
	timelineDefaultLimit = 200
	timelineMaxLimit     = 1000
	timelineScanBound    = 5000
)

// GetOperationTimeline implements
// GET /api/v1/operations/timeline?since=15m[&def_id=X][&status=S][&limit=N].
//
// It reads operations from the v2 store that were queued within the given window,
// optionally restricted to a single operation def and/or a single status.
//
// Both filters are applied AFTER the store scan, which is complete for the window
// unless it hit timelineScanBound — so a filtered `matched` is a census exactly
// when `scan_capped` is false, and a floor when it is true. This is safe only
// because the store sorts the whole in-window set newest-first before trimming
// (pebble_store_ops_v2.go), not because 5000 is a large number: a store that
// stopped scanning early would make every filtered count silently partial.
//
// The response describes its own scope — since, window_start, def_id, limit,
// matched, truncated — because the failure mode this endpoint actually produced
// was not an error but a confident undercount. Until 2026-08-24 `def_id` and
// `limit` were not parameters at all: Gin drops unknown query keys silently, so
// `?def_id=X&limit=200` read as "200 rows of op X" and asked for the last quarter
// hour of everything. On a quiet system that returns one unrelated row, which
// looks exactly like "this op has never run" — a reading that produced three wrong
// conclusions in two days, including a maintenance.window failure count recorded
// as 3 nights when it was 7 for 7. An answer that states what it looked at cannot
// be misread as a census.
func (h *OperationsV2Handler) GetOperationTimeline(c *gin.Context) {
	sinceStr := c.DefaultQuery("since", "15m")
	dur, err := parseSinceDuration(sinceStr)
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid since parameter: "+sinceStr)
		return
	}
	// A negative duration puts the window boundary in the FUTURE, which silently
	// yields a near-empty list plus whatever is still running. Rejecting beats
	// answering something no caller could mean.
	if dur < 0 {
		httputil.RespondWithBadRequest(c, "since must not be negative: "+sinceStr)
		return
	}

	// An unparseable or non-positive limit is rejected rather than ignored. Falling
	// back to the default would repeat the exact bug being fixed: the caller asked
	// for something specific, got the default, and had no way to tell.
	limit := timelineDefaultLimit
	if raw := c.Query("limit"); raw != "" {
		n, convErr := strconv.Atoi(raw)
		if convErr != nil || n <= 0 {
			httputil.RespondWithBadRequest(c, "limit must be a positive integer: "+raw)
			return
		}
		// Clamped with an explicit switch rather than the min builtin. Both bound
		// limit to timelineMaxLimit identically, but CodeQL's Go dataflow does not
		// model the Go 1.21 builtin, so it traced strconv.Atoi(c.Query("limit"))
		// straight into the make below and raised go/uncontrolled-allocation-size
		// on an allocation that was already capped at 1000 (#2837). It is a
		// switch, not an if-clamp, because `go fix`'s minmax modernizer rewrites
		// `if limit > x { limit = x }` back into min() and re-opened the alert
		// on #3043; the switch form is one the modernizer leaves alone.
		switch {
		case n > timelineMaxLimit:
			limit = timelineMaxLimit
		default:
			limit = n
		}
	}

	// A def_id filter matches the op, not the spelling: a former (renamed) ID
	// and its canonical ID select the same rows, so a bookmark or script using
	// the old ID keeps working and history written before a rename (whose rows
	// keep the old def_id) is still found by the new one. scope echoes the
	// canonical ID the filter actually used.
	defID := h.canonicalDefID(c.Query("def_id"))
	if asked := c.Query("def_id"); asked != "" && asked != defID && h.registry != nil {
		if nr, ok := h.registry.(deprecatedDefIDNoter); ok {
			nr.NoteDeprecatedDefIDUse(asked, opsregistry.AliasEntryTimelineFilter)
		}
	}

	// status was accepted-and-dropped until 2026-09-09, the same way def_id and
	// limit were until 2026-08-24 and by the same mechanism: Gin ignores query
	// keys nobody reads. `?status=canceled` answered with the unfiltered rows, so
	// it looked supported and read as "these are the canceled ones". A
	// DELETE /operations/history?status=canceled was sized against that view as
	// one row and removed 70.
	//
	// Deliberately NOT validated against a list of known statuses. The store
	// bounds its window on CompletedAt rather than a status set for a documented
	// reason (pebble_store_ops_v2.go: "a status list has to be updated every time
	// a new terminal state is added, and silently under-reports until someone
	// remembers"), and a whitelist here would import that same rot — a newly added
	// status would become unqueryable with a 400 until someone updated this file.
	// An unknown value is instead answered as-is: scope echoes the status that
	// was asked for, and matched is 0.
	status := c.Query("status")

	since := time.Now().UTC().Add(-dur)
	scope := gin.H{
		"since":        sinceStr,
		"window_start": since.Format(time.RFC3339),
		"def_id":       defID,
		"status":       status,
		"limit":        limit,
	}

	if h.opsStore == nil {
		scope["operations"] = []OperationV2Response{}
		scope["matched"] = 0
		scope["in_flight_before_window"] = 0
		scope["truncated"] = false
		scope["scan_capped"] = false
		httputil.RespondWithOK(c, scope)
		return
	}

	rows, err := h.opsStore.ListOperationsV2Since(since, timelineScanBound)
	if err != nil {
		httputil.InternalError(c, "failed to list operations", err)
		return
	}

	// matched counts every row in the window that satisfies def_id, BEFORE the
	// limit is applied, so `truncated` is a fact rather than the usual
	// len(rows)==limit guess — which cannot tell "exactly limit existed" from
	// "there were more".
	matched := 0
	// Operations still in flight are returned NO MATTER how old they are, so for
	// those rows `window_start` does not describe why they are here.
	//
	// The store admits every row with a nil CompletedAt unconditionally
	// (pebble_store_ops_v2.go, `row.CompletedAt == nil || !row.QueuedAt.Before(since)`),
	// deliberately: an operation that has not finished is current however long ago
	// it was queued, and filtering on QueuedAt alone meant an op simply had to RUN
	// longer than the window to vanish from its own timeline. A library.scan
	// running 1h50m returned an empty timeline in production while it was logging
	// once a second.
	//
	// That is right, and it makes a bare `matched` misleading in exactly the way
	// this endpoint is being fixed for. A scan queued three weeks ago and never
	// completed answers `?since=1h` with matched=1, which reads as "it ran once in
	// the last hour". Counting those separately is what keeps the stated scope
	// true: an answer that describes itself has to describe the rows that escape
	// its own window too.
	inFlightBeforeWindow := 0
	// Same reason (and same switch-not-if form) as the clamp above: the ceiling
	// on this allocation (timelineMaxLimit, 1000) must stay reachable by CodeQL's
	// dataflow analysis, and the modernizer must not fold it back into min().
	var capHint int
	switch {
	case len(rows) < limit:
		capHint = len(rows)
	default:
		capHint = limit
	}
	resp := make([]OperationV2Response, 0, capHint)
	// Distinct statuses seen in the scanned window, reported only when a status
	// filter matched nothing. A bare matched=0 cannot distinguish "no canceled
	// ops in this window" from "this store spells it cancelled" or from a
	// vocabulary that has moved on, and those need opposite next actions. The
	// rows are already in hand, so saying which statuses ARE present costs a map.
	statusesPresent := make(map[string]struct{})
	repairsReader := h.repairsAccess.For(c)
	// scanned is the store's own count: scan_capped is a fact about the scan, not
	// about what this caller may read.
	scanned := len(rows)
	// A Repairs op the caller may not read is not in their timeline at all, and
	// is not counted in matched either: the id, status and counts of the op name
	// the plan whose rows they may not read.
	rows = repairsReader.ReadableOps(rows)
	for _, r := range rows {
		if defID != "" && h.canonicalDefID(r.DefID) != defID {
			continue
		}
		if status != "" && r.Status != status {
			statusesPresent[r.Status] = struct{}{}
			continue
		}
		matched++
		if r.CompletedAt == nil && r.QueuedAt.Before(since) {
			inFlightBeforeWindow++
		}
		if len(resp) >= limit {
			continue
		}
		item := rowToResponse(r, h.displayNameFor(r.DefID), h.notifyLevelFor(r.DefID), repairsReader.UserText)
		item.CanFinish = h.canFinishWithoutResuming(r.Status, r.DefID)
		if r.Status == "running" && h.registry != nil {
			if ci := h.registry.GetCurrentItem(r.ID); ci != "" {
				ci = repairsReader.UserText(ci)
				item.CurrentItem = &ci
			}
		}
		resp = append(resp, item)
	}

	scope["operations"] = resp
	scope["matched"] = matched
	scope["in_flight_before_window"] = inFlightBeforeWindow
	scope["truncated"] = matched > len(resp)
	// The store itself trims to timelineScanBound after sorting, so a full scan
	// means `matched` is a FLOOR, not a total, and no "it never happened before X"
	// claim can rest on it. Saying so is the difference between a bounded answer
	// and a wrong one.
	//
	// Always present, never omitted-when-false. This object exists to be read by
	// someone who might misread it, and two booleans with two different presence
	// conventions is an invitation to treat a missing `scan_capped` as unknown
	// rather than false.
	scope["scan_capped"] = scanned >= timelineScanBound
	// Only when the caller filtered by status AND got nothing — otherwise this is
	// noise on every ordinary response. Sorted so the field is stable to diff.
	if status != "" && matched == 0 && len(statusesPresent) > 0 {
		present := make([]string, 0, len(statusesPresent))
		for s := range statusesPresent {
			present = append(present, s)
		}
		sort.Strings(present)
		scope["statuses_present"] = present
	}
	httputil.RespondWithOK(c, scope)
}

// GetOperationV2 implements GET /api/v1/operations/v2/:id.
// Returns the operation plus its last 50 log lines.
func (h *OperationsV2Handler) GetOperationV2(c *gin.Context) {
	id := c.Param("id")
	if h.opsStore == nil {
		httputil.RespondWithNotFound(c, "operation", id)
		return
	}

	row, err := h.opsStore.GetOperationV2(id)
	if err != nil || row == nil {
		httputil.RespondWithNotFound(c, "operation", id)
		return
	}
	if !h.repairsAccess.For(c).Require(row) {
		return
	}

	// ?limit= makes this a superset of the retired GET /operations/:id/logs?tail=,
	// which is what let that route be deleted rather than kept alongside. The 50
	// default preserves the previous behaviour for callers that pass nothing.
	//
	// Capped: the log window is unbounded per op (the running scan had emitted
	// tens of thousands of lines by the time this was written), so an
	// unvalidated limit is an easy way to ask the server to marshal all of them.
	logLimit := 50
	if raw := c.Query("limit"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 {
			logLimit = min(n, 5000)
		}
	}

	logs, err := h.opsStore.GetOpLogsV2(id, logLimit)
	if err != nil {
		// Non-fatal: return the op without logs.
		logs = nil
	}
	logs = h.readableLogs(c, logs)

	logResp := make([]OpLogV2Response, 0, len(logs))
	for _, l := range logs {
		logResp = append(logResp, logRowToResponse(l))
	}

	opResp := rowToResponse(*row, h.displayNameFor(row.DefID), h.notifyLevelFor(row.DefID), h.repairsAccess.For(c).UserText)
	opResp.CanFinish = h.canFinishWithoutResuming(row.Status, row.DefID)
	if row.Status == "running" && h.registry != nil {
		if ci := h.registry.GetCurrentItem(id); ci != "" {
			ci = h.repairsAccess.For(c).UserText(ci)
			opResp.CurrentItem = &ci
		}
	}
	httputil.RespondWithOK(c, gin.H{
		"operation": opResp,
		"logs":      logResp,
	})
}

// DownloadOperationLogs streams the complete raw operation transcript as a
// gzip attachment. The browser's download manager consumes the response; the
// operations dialog never has to deserialize or render the full transcript.
func (h *OperationsV2Handler) DownloadOperationLogs(c *gin.Context) {
	id := c.Param("id")
	if h.opsStore == nil {
		httputil.RespondWithNotFound(c, "operation", id)
		return
	}

	if !h.mayReadLogsOf(c, id) {
		return
	}

	logs, err := h.opsStore.GetOpLogsV2(id, 0)
	if err != nil {
		httputil.InternalError(c, "failed to fetch operation logs", err)
		return
	}
	logs = h.readableLogs(c, logs)

	filename := "operation-" + id + ".log.gz"
	c.Header("Content-Type", "application/gzip")
	c.Header("Content-Disposition", "attachment; filename="+strconv.Quote(filename))
	c.Status(http.StatusOK)

	gz := gzip.NewWriter(c.Writer)
	defer gz.Close()
	for _, log := range logs {
		if _, err := fmt.Fprintf(gz, "%s %s %s\n", log.CreatedAt.UTC().Format(time.RFC3339Nano), strings.ToUpper(log.Level), log.Message); err != nil {
			slog.Debug("operation log download interrupted", "op_id", logger.SanitizeLogValue(id), "error", err)
			return
		}
		if log.Attrs != "" && log.Attrs != "{}" {
			if _, err := fmt.Fprintln(gz, log.Attrs); err != nil {
				slog.Debug("operation log download interrupted", "op_id", logger.SanitizeLogValue(id), "error", err)
				return
			}
		}
	}
}

// OperationLogsByID serves operation id's log lines on their own, satisfying
// system.OperationLogsProvider. The id is an argument rather than a route
// param so GET /system/logs?operation_id= can call it: the old
// GetOperationLogs(c) read c.Param("id"), which is empty on that route, and the
// branch answered nothing for every caller. The visibility gate
// (mayReadLogsOf, readableLogs) lives here so every caller is gated alike.
//
// It exists because the legacy operations handler used to provide this and the
// system/diagnostics routes consumed it from there. That implementation fell back
// to the legacy `operations` table, which never moves rows out of `pending`; this
// one reads v2 only. Same interface, truthful source.
func (h *OperationsV2Handler) OperationLogsByID(c *gin.Context, id string) {
	if h.opsStore == nil {
		httputil.RespondWithOK(c, gin.H{"items": []OpLogV2Response{}})
		return
	}

	if !h.mayReadLogsOf(c, id) {
		return
	}

	// ?tail= is accepted as an alias for ?limit=: the retired route spelled it
	// that way and diagnostics callers may still send it.
	limit := 50
	for _, key := range []string{"limit", "tail"} {
		if raw := c.Query(key); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				limit = min(n, 5000)
				break
			}
		}
	}

	logs, err := h.opsStore.GetOpLogsV2(id, limit)
	if err != nil {
		httputil.InternalError(c, "failed to fetch operation logs", err)
		return
	}
	logs = h.readableLogs(c, logs)
	resp := make([]OpLogV2Response, 0, len(logs))
	for _, l := range logs {
		resp = append(resp, logRowToResponse(l))
	}
	// Both keys: the retired route answered `items`, the v2 single-op route
	// answers `logs`, and callers of this provider read one or the other.
	httputil.RespondWithOK(c, gin.H{"items": resp, "logs": resp})
}

// mayReadLogsOf is the repairs-op read check for a route that serves an op's
// logs and has not loaded its row: false means the response is written (403, or
// 500 when the row cannot be read, which fails closed). An id with no row is not
// a Repairs op the caller could be refused, so it passes and the route answers
// as it did.
func (h *OperationsV2Handler) mayReadLogsOf(c *gin.Context, id string) bool {
	row, err := h.opsStore.GetOperationV2(id)
	if err != nil {
		httputil.InternalError(c, "failed to fetch operation", err)
		return false
	}
	return h.repairsAccess.For(c).Require(row)
}

// readableLogs is logs without the lines that carry other users' own data
// (activity.NamesOthersUserLog), or that name a book hidden from the caller, when
// the caller may not read them (users.manage).
// It applies to the log of every operation, not only a Repairs one: the engine
// writes "owner apply by user <id>" to its own run's log, and any other op may
// log an account the same way. A line the caller may not read is dropped, not
// blanked, so a withheld line leaves no row to count; a line that is kept is
// served without the attributes that name a user (activity.WithoutUserAttrs).
func (h *OperationsV2Handler) readableLogs(c *gin.Context, logs []database.OpLogV2Row) []database.OpLogV2Row {
	reader := h.repairsAccess.For(c)
	if len(logs) == 0 || reader.MayReadUserData() {
		return logs
	}
	out := make([]database.OpLogV2Row, 0, len(logs))
	for _, l := range logs {
		if activity.NamesOthersUserLog("", l.Message) || reader.NamesHiddenBook(l.Message, l.Attrs) {
			continue
		}
		// A clean message can carry user_id, username or email as attributes.
		l.Attrs = activity.WithoutUserAttrs(l.Attrs)
		out = append(out, l)
	}
	return out
}

// CancelOperationV2 implements DELETE /api/v1/operations/v2/:id.
// Cancels the operation via the registry (if running) or marks it canceled (if queued).
func (h *OperationsV2Handler) CancelOperationV2(c *gin.Context) {
	id := c.Param("id")

	// An AI scan is driven by the pipeline manager, not the ops registry, and
	// asking the registry to cancel it does nothing. This branch is ported from
	// the legacy DELETE /operations/:id, which was the only route that knew:
	// retiring that route without carrying this over would have left the cancel
	// button returning 204 while the scan carried on.
	//
	// The scan is found by matching the operation id against each scan's
	// OperationID, which is the only link between the two records.
	if h.scanCanceler != nil && h.scanLister != nil {
		scans, err := h.scanLister.ListScans()
		if err != nil {
			slog.Warn("cancel: could not list AI scans; falling through to the registry",
				"op_id", logger.SanitizeLogValue(id), "error", err)
		}
		for _, scan := range scans {
			if scan.OperationID != id {
				continue
			}
			// A cancel error is logged, not returned: the scan has been asked to
			// stop and the caller's request is answered either way. This matches
			// the legacy behaviour exactly.
			if cerr := h.scanCanceler.CancelScan(scan.ID); cerr != nil {
				slog.Info("cancel: AI scan cancel warning", "scan", scan.ID, "error", cerr)
			}
			httputil.RespondWithNoContent(c)
			return
		}
	}

	if h.registry == nil {
		httputil.RespondWithInternalError(c, "operations registry not initialized")
		return
	}
	if err := h.registry.Cancel(id); err != nil {
		if errors.Is(err, opsregistry.ErrOpNotFound) {
			httputil.RespondWithNotFound(c, "operation", id)
			return
		}
		httputil.InternalError(c, "cancel failed", err)
		return
	}
	httputil.RespondWithNoContent(c)
}

// DiscardOperationV2 implements DELETE /api/v1/operations/v2/:id/record.
//
// Deletes the run's persisted record — row, indexes, checkpoint, logs,
// errors — so it leaves the Activity page and the startup resume sweep for
// good. This is what the page's Discard button calls. It used to call cancel,
// which is the wrong verb for a row that has already finished: the registry
// answers 404 for a terminal row (nothing to cancel), the page swallowed the
// 404, and the twelve interrupted_dropped rows a restart had left behind on
// 2026-09-10 could not be removed by any button.
//
// 204 on success; 404 unknown id; 409 while the row is still queued, running,
// waiting on dependencies or held by a live worker (cancel it first, then
// discard). Same permission as cancel.
func (h *OperationsV2Handler) DiscardOperationV2(c *gin.Context) {
	id := c.Param("id")
	if h.registry == nil {
		httputil.RespondWithInternalError(c, "operations registry not initialized")
		return
	}
	if err := h.registry.Discard(id); err != nil {
		switch {
		case errors.Is(err, opsregistry.ErrOpNotFound):
			httputil.RespondWithNotFound(c, "operation", id)
		case errors.Is(err, opsregistry.ErrOpActive):
			// The registry's message names the status ("op X is queued; cancel
			// it before discarding"); the page shows it verbatim.
			httputil.RespondWithConflict(c, strings.TrimPrefix(err.Error(), "registry: "))
		default:
			httputil.InternalError(c, "discard failed", err)
		}
		return
	}
	httputil.RespondWithNoContent(c)
}

// TriggerOperationV2 implements POST /api/v1/operations/v2.
// Body: { "def_id": "...", "params": {...} }
func (h *OperationsV2Handler) TriggerOperationV2(c *gin.Context) {
	if h.registry == nil {
		httputil.RespondWithInternalError(c, "operations registry not initialized")
		return
	}

	var body struct {
		DefID  string `json:"def_id"`
		Params any    `json:"params"`
	}
	// The body is read once as bytes so the params can be checked as the caller
	// sent them: decoding into body.Params below keeps one value per key, which
	// is what hides two keys that differ only in case.
	rawBody, rerr := io.ReadAll(c.Request.Body)
	if rerr != nil || binding.JSON.BindBody(rawBody, &body) != nil || body.DefID == "" {
		httputil.RespondWithBadRequest(c, "body must include def_id")
		return
	}
	if err := opsregistry.CheckKeyCollisions(rawBody); err != nil {
		httputil.RespondWithBadRequest(c, "invalid body: "+err.Error())
		return
	}

	raw, merr := json.Marshal(body.Params)
	if merr != nil {
		httputil.RespondWithBadRequest(c, "params must be JSON")
		return
	}
	// An apply carries the caller's rename decision from here on, so the run
	// cannot rename for a caller who may not, whatever the library's
	// auto_rename_on_apply says when it gets to the files.
	stamped, renameSkipped := h.stampApplyRename(c, body.DefID, raw)
	if !bytes.Equal(stamped, raw) {
		raw = stamped
		body.Params = json.RawMessage(stamped)
	}
	if !h.defPermissionsHeld(c, body.DefID, raw) {
		return
	}
	if err := opaccess.RowPinnedBulkRefusal(body.DefID, raw); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if opaccess.IsRepairsOp(body.DefID) {
		if !h.repairsStartAllowed(c, body.DefID, raw) {
			return
		}
	}

	opID, err := h.registry.EnqueueOp(c.Request.Context(), body.DefID, body.Params, servermiddleware.ActorOptions(c)...)
	if err != nil {
		servermiddleware.RespondEnqueueError(c, "enqueue failed", err)
		return
	}

	c.JSON(http.StatusAccepted, withRenameSkipped(gin.H{"op_id": opID}, renameSkipped))
}

// repairsStartAllowed is the fixer check a start of a Repairs definition
// (repairs.plan, repairs.apply) adds to defPermissionsHeld: the caller must hold
// every permission of the fixer the params name, as the Repairs routes require
// (opaccess.Reader.CheckStart). It writes the refusal and returns false when not.
// Trigger and retry both ask it, with the params the run will carry.
func (h *OperationsV2Handler) repairsStartAllowed(c *gin.Context, defID string, params []byte) bool {
	if ref := h.repairsAccess.For(c).CheckStart(defID, params); ref != nil {
		ref.Respond(c)
		return false
	}
	return true
}

// defPermissionsHeld enforces the def's declared Permissions for the caller,
// writing a 403 and returning false when one is missing. Shared by every
// handler that enqueues a run on the caller's behalf (TriggerOperationV2,
// RetryOperationV2) so the two cannot drift.
//
// The route-level guard on POST /operations/v2 is a single blanket
// scan.trigger for EVERY op (wire_operations_routes.go), which the seeded
// editor role holds. A def that declares no Permissions would therefore be
// startable by an editor, destructive ones included. So a def that declares
// nothing is treated as requiring settings.manage (admin only); a def opts
// into something narrower by declaring its own Permissions. Ops v3 native
// defs must declare one (05 R19: ValidateCatalog rejects an empty Permission
// on native v3 defs only).
//
// This lives in the handler and NOT in registry.EnqueueOp on purpose:
// EnqueueOp has ~20 non-HTTP callers (internal/scheduler/tasks.go alone
// enqueues 15 op types from context.Background(), plus internal/importer and
// the dedup/maintenance plugins). Those carry no user and no permission set,
// so a check down there would fail closed on every scheduled run.
//
// Semantics are AND: every permission the def declares must be held, so the
// first two-permission def is not a coin flip.
//
// params is the JSON the run will carry (the trigger's params, or the old run's
// for a retry or finish). It adds what the params themselves ask for beyond the
// def's permissions: opaccess.FileMoveStartPermissions, library.organize for a
// batch save with organize or a bulk write-back with rename, both of which
// declare only library.edit_metadata and so would otherwise let an editor move
// files.
//
// An unknown def_id deliberately skips the check and falls through to
// EnqueueOp, preserving today's error response. Nothing runs either way.
func (h *OperationsV2Handler) defPermissionsHeld(c *gin.Context, defID string, params []byte) bool {
	// Under core identity (F4-08 B7) auth off is the auth-disabled principal,
	// not the wiring flag, and each permission is judged through the principal
	// stage 12 bound; enforcePerms (books' EnableAuth at wiring) is not read.
	if !h.permissionsEnforced(c) {
		return true
	}
	def, ok := h.registry.Def(defID)
	if !ok {
		return true
	}
	required := def.Permissions
	if len(required) == 0 {
		required = []auth.Permission{auth.PermSettingsManage}
	}
	// def.ID, not defID: defID may be a former id the registry resolved.
	ruleID := def.ID
	if ruleID == "" {
		ruleID = defID
	}
	required = slices.Concat(required, opaccess.FileMoveStartPermissions(ruleID, params))
	for _, p := range required {
		if !h.callerHolds(c, p) {
			httputil.RespondWithForbidden(c, "permission denied: "+string(p))
			return false
		}
	}
	return true
}

// permissionsEnforced reports whether a start is judged against the caller's
// permissions at all: under core identity (a bridged principal) always, and
// otherwise only when the legacy wiring enforces them.
func (h *OperationsV2Handler) permissionsEnforced(c *gin.Context) bool {
	_, bridged := authbridge.BridgeFrom(c.Request.Context())
	return bridged || h.enforcePerms
}

// callerHolds reports whether the caller holds p, judged as defPermissionsHeld
// judges each permission: through the principal stage 12 bound under core
// identity, by the legacy permission set otherwise, and as held when neither
// enforces (auth off).
func (h *OperationsV2Handler) callerHolds(c *gin.Context, p auth.Permission) bool {
	_, bridged := authbridge.BridgeFrom(c.Request.Context())
	if !bridged && !h.enforcePerms {
		return true
	}
	if bridged {
		held, _ := authbridge.HeldOrAuthOff(c.Request.Context(), string(p))
		return held
	}
	return auth.Can(c.Request.Context(), p)
}

// stampApplyRename returns params with the caller's rename decision recorded in
// them (opaccess.StampApplyRename): rename:true when the caller holds
// library.organize, rename:false when not. Trigger and retry call it before they
// judge and enqueue, so the run carries the decision it was started under. The
// second result is true when the stamp withheld a rename the library's setting
// would have done, which the 202 then says (rename_skipped).
func (h *OperationsV2Handler) stampApplyRename(c *gin.Context, defID string, params []byte) ([]byte, bool) {
	may := h.callerHolds(c, auth.PermLibraryOrganize)
	ruleID := defID
	if h.permissionsEnforced(c) {
		// A former id the registry still resolves (FormerIDs) must not walk
		// past the rule, which names the def by its canonical id. When nothing
		// is enforced every caller holds library.organize, the stamp is
		// rename:true, and that means the same as no decision (the library's
		// setting decides), so there is nothing for an unresolved id to skip.
		ruleID = h.canonicalDefID(defID)
	}
	stamped := opaccess.StampApplyRename(ruleID, params, may)
	return stamped, opaccess.RenameWithheld(params, stamped, may)
}

// withRenameSkipped adds the v1 routes' rename_skipped fields to a 202 body.
func withRenameSkipped(body gin.H, skipped bool) gin.H {
	if skipped {
		body["rename_skipped"] = true
		body["rename_skipped_reason"] = opaccess.RenameSkippedReason
	}
	return body
}

// isRetryableV2Status reports whether a v2 row is finished from the caller's
// point of view and may be re-run: completed, failed, canceled, or any of the
// interrupted family (opsregistry.IsInterruptedStatus — bare "interrupted" and
// every interrupted_*). Everything else — queued, running, waiting_deps — is
// still owned by the scheduler, and a "retry" of it would be a duplicate run
// rather than a new attempt. The web's isRetryable
// (web/src/utils/operationPolling.ts) offers Retry on a subset of this —
// failed, canceled and the interrupted family; completed is accepted here but
// deliberately not offered there.
func isRetryableV2Status(status string) bool {
	switch status {
	case "completed", "failed", "canceled":
		return true
	}
	return opsregistry.IsInterruptedStatus(status)
}

// Retry response modes: whether POST .../retry re-queued the same row or
// minted a new one. The web page words its toast from this.
const (
	retryModeResumedInPlace = "resumed_in_place"
	retryModeRequeuedNew    = "requeued_new"
)

// RetryOperationV2 implements POST /api/v1/operations/v2/:id/retry.
//
// An INTERRUPTED row (opsregistry.IsInterruptedStatus) is re-queued in place
// through registry.RetryInterrupted: the response carries the SAME id with
// mode "resumed_in_place", the row leaves the Interrupted list, its logs
// continue under that id, and it resumes from its checkpoint when one exists.
// 409 when a run of it (or another run of the same def) is still live.
//
// A completed, failed or canceled row keeps the old behavior: a NEW run with
// the same def_id and params through registry.EnqueueOp — the exact path POST
// /operations/v2 takes, so ConcurrencyKey dedupe, MergeQueuedParams and
// Batchable handling all apply unchanged — answered with mode "requeued_new".
// Those rows are not reused because resetting them would erase the error and
// completion time of a run that really ended. Its params are copied verbatim;
// it does not read the old row's checkpoint.
//
// 404 for an unknown id; 409 when the row is not in a finished status (see
// isRetryableV2Status).
//
// The status in the response is read back from the store rather than assumed:
// a def with a ConcurrencyKey and DedupeQueuedRuns (library.scan again) makes
// EnqueueOp return the id of an already-active run instead of minting one, and
// that run may be "running". A batchable def returns an empty id — the run is
// bucketed and gets its id at flush time — and is reported as queued.
func (h *OperationsV2Handler) RetryOperationV2(c *gin.Context) {
	id := c.Param("id")
	if h.registry == nil {
		httputil.RespondWithInternalError(c, "operations registry not initialized")
		return
	}
	if h.opsStore == nil {
		httputil.RespondWithNotFound(c, "operation", id)
		return
	}

	row, err := h.opsStore.GetOperationV2(id)
	if err != nil || row == nil || row.ID == "" {
		httputil.RespondWithNotFound(c, "operation", id)
		return
	}
	if !isRetryableV2Status(row.Status) {
		httputil.RespondWithConflict(c, fmt.Sprintf(
			"operation %s is %s; only a completed, failed, canceled or interrupted operation can be retried",
			id, row.Status))
		return
	}
	// A retry starts a run with the old run's params, so what those params ask
	// for (a Repairs fixer, a file move) is asked of the retrying caller. A new
	// run of an apply that carries no rename decision (it was started by the
	// scheduler, or before decisions were recorded) is stamped with this
	// caller's, so it cannot rename for a caller who may not; an interrupted run
	// is resumed in place with the params it already has, which are asked as
	// they stand.
	retryParams := []byte(row.Params)
	renameSkipped := false
	if !opsregistry.IsInterruptedStatus(row.Status) {
		// A new run is started from these params, so they get the refusal a
		// trigger's do: two keys that differ only in case read one way as
		// stored and another once the run's map round trips sort them. (A run
		// resumed in place keeps its row; the permission rule treats such
		// params as asking for the move instead, below.)
		if err := opsregistry.CheckKeyCollisions(retryParams); err != nil {
			httputil.RespondWithBadRequest(c, "operation "+id+" cannot be retried: its stored "+err.Error())
			return
		}
		retryParams, renameSkipped = h.stampApplyRename(c, row.DefID, retryParams)
	}
	if !h.defPermissionsHeld(c, row.DefID, retryParams) {
		return
	}
	// A Repairs run is retried only by a caller who may start its fixer.
	if !h.repairsStartAllowed(c, row.DefID, retryParams) {
		return
	}

	if opsregistry.IsInterruptedStatus(row.Status) {
		h.retryInterruptedInPlace(c, row)
		return
	}

	// Pass the stored JSON through as-is. EnqueueOp marshals whatever it is
	// given; a json.RawMessage marshals to its own bytes, so the new row carries
	// byte-identical params. An empty stored value is left nil, which EnqueueOp
	// normalizes to "{}" exactly as a fresh trigger with no params would.
	var params any
	if strings.TrimSpace(string(retryParams)) != "" {
		params = json.RawMessage(retryParams)
	}

	newID, err := h.registry.EnqueueOp(c.Request.Context(), row.DefID, params, servermiddleware.ActorOptions(c)...)
	if err != nil {
		servermiddleware.RespondEnqueueError(c, "enqueue failed", err)
		return
	}

	status := "queued"
	if newID != "" {
		if fresh, gerr := h.opsStore.GetOperationV2(newID); gerr == nil && fresh != nil && fresh.Status != "" {
			status = fresh.Status
		}
	}
	slog.Info("retry: enqueued new run of finished operation",
		"old_op_id", logger.SanitizeLogValue(id), "old_status", row.Status, "new_op_id", newID, "def_id", row.DefID)
	httputil.RespondWithSuccess(c, http.StatusAccepted, withRenameSkipped(gin.H{
		"id":     newID,
		"def_id": row.DefID,
		"status": status,
		"mode":   retryModeRequeuedNew,
	}, renameSkipped))
}

// retryInterruptedInPlace is RetryOperationV2's interrupted-row branch. The
// status in the response is "queued" — what the row was reset to; the
// dispatcher may already have moved it on by the time the client reads it.
func (h *OperationsV2Handler) retryInterruptedInPlace(c *gin.Context, row *database.OperationV2Row) {
	actor := "an unauthenticated request"
	if u, ok := auth.UserFromContext(c.Request.Context()); ok && u.Username != "" {
		actor = u.Username
	}
	err := h.registry.RetryInterrupted(c.Request.Context(), row.ID, actor, servermiddleware.ActorOptions(c)...)
	switch {
	case err == nil:
	case errors.Is(err, opsregistry.ErrOpNotFound):
		httputil.RespondWithNotFound(c, "operation", row.ID)
		return
	case errors.Is(err, opsregistry.ErrOpActive), errors.Is(err, opsregistry.ErrOpNotRetryable):
		httputil.RespondWithConflict(c, err.Error())
		return
	default:
		// A start the definition refuses is a 409 with its reason, as on every
		// start route; anything else is an internal error.
		servermiddleware.RespondEnqueueError(c, "retry failed", err)
		return
	}
	slog.Info("retry: re-queued interrupted operation in place",
		"op_id", row.ID, "old_status", row.Status, "def_id", row.DefID, "actor", actor)
	httputil.RespondWithSuccess(c, http.StatusAccepted, gin.H{
		"id":     row.ID,
		"def_id": row.DefID,
		"status": "queued",
		"mode":   retryModeResumedInPlace,
	})
}

// canFinishWithoutResuming reports whether the Activity page should offer
// "Finish without resuming" on a row: it is waiting for a decision
// (interrupted_ask) and its def is a native v3 Batch or Fixer, the only kinds
// with a ledger and a Finish to run over it. Computed here, not in the web, so
// the button and the POST .../finish refusal cannot disagree.
func (h *OperationsV2Handler) canFinishWithoutResuming(status, defID string) bool {
	return h.registry != nil && status == "interrupted_ask" && h.registry.CanFinishWithoutResuming(defID)
}

// finishModeFinishOnly is the mode POST .../finish answers with: the same row
// re-queued to run only its Finish (compare retryModeResumedInPlace).
const finishModeFinishOnly = "finish_only"

// FinishOperationV2 implements POST /api/v1/operations/v2/:id/finish, the third
// decision on an interrupted_ask run next to Retry and Discard: "finish without
// resuming". The row is re-queued in place (same id) through
// registry.FinishWithoutResuming; the attempt that follows leases no work and
// runs only the def's Finish over the rows the stored ledger records as
// applied, so a fixer's AfterApply sees what it applied and the run ends
// succeeded. Discard would delete that record instead, and Retry would apply
// the rest.
//
// Gated like Retry: the def's declared permissions, and the Repairs start
// check (a Repairs run is finished only by a caller who may start its fixer).
// 404 for an unknown id; 409 when the row is not interrupted_ask, still has a
// live run handle, or its def cannot take the decision (a v2 def has no Finish
// to run, so "finish" would be a full Run: that is Retry).
func (h *OperationsV2Handler) FinishOperationV2(c *gin.Context) {
	id := c.Param("id")
	if h.registry == nil {
		httputil.RespondWithInternalError(c, "operations registry not initialized")
		return
	}
	if h.opsStore == nil {
		httputil.RespondWithNotFound(c, "operation", id)
		return
	}

	row, err := h.opsStore.GetOperationV2(id)
	if err != nil || row == nil || row.ID == "" {
		httputil.RespondWithNotFound(c, "operation", id)
		return
	}
	if row.Status != "interrupted_ask" {
		httputil.RespondWithConflict(c, fmt.Sprintf(
			"operation %s is %s; only an operation waiting for a decision (interrupted_ask) can be finished without resuming",
			id, row.Status))
		return
	}
	if !h.defPermissionsHeld(c, row.DefID, []byte(row.Params)) {
		return
	}
	if !h.repairsStartAllowed(c, row.DefID, []byte(row.Params)) {
		return
	}

	actor := "an unauthenticated request"
	if u, ok := auth.UserFromContext(c.Request.Context()); ok && u.Username != "" {
		actor = u.Username
	}
	err = h.registry.FinishWithoutResuming(c.Request.Context(), row.ID, actor)
	switch {
	case err == nil:
	case errors.Is(err, opsregistry.ErrOpNotFound):
		httputil.RespondWithNotFound(c, "operation", row.ID)
		return
	case errors.Is(err, opsregistry.ErrOpActive), errors.Is(err, opsregistry.ErrOpNotFinishable):
		httputil.RespondWithConflict(c, err.Error())
		return
	default:
		httputil.InternalError(c, "finish failed", err)
		return
	}
	opsV2Log.Info("finish: queued interrupted operation to finish without resuming: op_id=%s def_id=%s actor=%s",
		logger.SanitizeLogValue(row.ID), logger.SanitizeLogValue(row.DefID), logger.SanitizeLogValue(actor))
	httputil.RespondWithSuccess(c, http.StatusAccepted, gin.H{
		"id":     row.ID,
		"def_id": row.DefID,
		"status": "queued",
		"mode":   finishModeFinishOnly,
	})
}

// ListOpDefs implements GET /api/v1/op-defs.
// Returns the set of registered OperationDefs.
func (h *OperationsV2Handler) ListOpDefs(c *gin.Context) {
	if h.registry == nil {
		httputil.RespondWithOK(c, gin.H{"defs": []OpDefResponse{}})
		return
	}
	defs := h.registry.ActiveDefs()
	resp := make([]OpDefResponse, 0, len(defs))
	for _, d := range defs {
		resp = append(resp, defToResponse(d))
	}
	httputil.RespondWithOK(c, gin.H{"defs": resp})
}

// GetOpDef implements GET /api/v1/op-defs/:id.
func (h *OperationsV2Handler) GetOpDef(c *gin.Context) {
	id := c.Param("id")
	if h.registry == nil {
		httputil.RespondWithNotFound(c, "op-def", id)
		return
	}
	// Def resolves a former (renamed) ID, so a UI link or script naming the old
	// ID still gets the def; the response carries the canonical def.ID.
	if d, ok := h.registry.Def(id); ok {
		httputil.RespondWithOK(c, gin.H{"def": defToResponse(d)})
		return
	}
	httputil.RespondWithNotFound(c, "op-def", id)
}

// OperationsSSE implements GET /api/v1/operations/events.
// Streams SSE events from the opHub to the client until the client disconnects.
func (h *OperationsV2Handler) OperationsSSE(c *gin.Context) {
	if h.hub == nil {
		// Hub not initialised; return 503 rather than hanging.
		httputil.RespondWithServiceUnavailable(c, "operations event hub not initialized")
		return
	}

	ch, unsubscribe := h.hub.Subscribe()
	defer unsubscribe()

	// Required SSE headers.
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no") // disable nginx buffering

	// Send a heartbeat immediately so the client knows the connection is live.
	fmt.Fprintf(c.Writer, ": heartbeat\n\n")
	c.Writer.Flush()

	notify := c.Request.Context().Done()
	feed := &opEventFilter{h: h, reader: h.repairsAccess.ForStream(c), seen: map[string]opEventScope{}}
	for {
		select {
		case <-notify:
			// Client disconnected.
			return
		case ev, ok := <-ch:
			if !ok {
				// Hub closed the channel (server shutdown).
				return
			}
			// A stream whose credential no longer stands (its account was
			// disabled or removed, its API key revoked or expired) ends here,
			// whatever the event is, rather than at its next reconnect.
			if !feed.reader.StreamOpen() {
				return
			}
			if !feed.mayReceive(ev) {
				continue
			}
			ev = feed.withoutUserText(ev)
			b, err := json.Marshal(ev.Payload)
			if err != nil {
				continue
			}
			fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", ev.Name, b)
			c.Writer.Flush()
		}
	}
}

// opEventFilter keeps what the caller may not read off their /operations/events
// stream: the events of a Repairs op (op.created and op.terminal name the op
// and its def, op.log carries the engine's log lines) and any op.log line that
// names a user (activity.NamesOthersUserLog), for a caller without users.manage.
//
// The stream stays open for hours, so no verdict about the caller outlives the
// recheck bound: each decision refreshes the reader (opaccess.Reader.Refresh,
// which asks the store again only once per opaccess.Repairs.WithLiveRecheck) and
// asks the live permission check, so a caller whose role was lowered after the
// stream opened stops receiving them within that bound, and one whose account was
// disabled or whose key was revoked has the stream ended (Reader.StreamOpen).
// What is remembered per op (seen) is only what the op is -- not a Repairs op,
// or a Repairs op's definition and fixer -- never what the caller may do.
type opEventFilter struct {
	h      *OperationsV2Handler
	reader *opaccess.Reader
	seen   map[string]opEventScope // op id -> what the op is
}

// opEventScope is what an op's row says about it: not a Repairs op, or a
// Repairs op of a definition and a fixer ("" when it states none).
type opEventScope struct {
	repairs bool
	defID   string
	fixerID string
}

// mayReceive reports whether ev may go to this stream. An event that names no
// operation (op_id, else parent_id) is not an op's data and passes. One that
// names an op passes when the op is not a Repairs op or the caller may read it;
// an op whose row cannot be read is withheld (fail closed) and asked again on
// its next event.
func (f *opEventFilter) mayReceive(ev opsregistry.Event) bool {
	m, ok := ev.Payload.(map[string]any)
	if !ok {
		return true
	}
	// An op.log line that carries other users' own data goes to a stream whose
	// caller may read it. This is the line's verdict, not its op's, and it covers
	// the log of every operation.
	// One refresh serves every verdict of this event (the reader bounds how
	// often it actually asks the store: opaccess.Repairs.WithLiveRecheck).
	refreshed := false
	refresh := func() {
		if !refreshed {
			f.reader.Refresh()
			refreshed = true
		}
	}
	if ev.Name == "op.log" {
		if msg, _ := m["message"].(string); activity.NamesOthersUserLog("", msg) {
			refresh()
			if !f.reader.MayReadUserData() {
				return false
			}
		}
	}
	id, _ := m["op_id"].(string)
	if id == "" {
		id, _ = m["parent_id"].(string)
	}
	if id == "" {
		return true
	}
	sc, ok := f.seen[id]
	if !ok {
		if defID, _ := m["def_id"].(string); defID != "" && !opaccess.IsRepairsOp(defID) {
			f.seen[id] = opEventScope{}
			return true
		}
		if f.h.opsStore == nil {
			// No store, so no repairs op row exists to protect.
			return true
		}
		row, err := f.h.opsStore.GetOperationV2(id)
		if err != nil || row == nil {
			return false
		}
		sc = opEventScope{repairs: opaccess.IsRepairsOp(row.DefID), defID: row.DefID, fixerID: opaccess.RowFixerID(row)}
		// A Repairs op that names no fixer yet may name it once it has a result,
		// so only a settled scope is remembered.
		if !sc.repairs || sc.fixerID != "" {
			f.seen[id] = sc
		}
	}
	if !sc.repairs {
		return true
	}
	refresh()
	return f.reader.MayReadFixer(sc.defID, sc.fixerID)
}

// withoutUserText is ev with the label of an op.current_item event replaced by
// activity.WithheldUserText when it names a user and the caller may not read
// other users' data. The event's payload is shared with every other stream, so
// a redacted event carries a copy of it; any other event is returned as it is.
func (f *opEventFilter) withoutUserText(ev opsregistry.Event) opsregistry.Event {
	m, ok := ev.Payload.(map[string]any)
	if !ok {
		return ev
	}
	ev = f.withoutHiddenBooks(ev, m)
	if ev.Name != "op.current_item" {
		return ev
	}
	m, _ = ev.Payload.(map[string]any)
	label, _ := m["label"].(string)
	if !activity.NamesOthersUserLog("", label) {
		return ev
	}
	f.reader.Refresh()
	if f.reader.MayReadUserData() {
		return ev
	}
	cp := make(map[string]any, len(m))
	maps.Copy(cp, m)
	cp["label"] = activity.WithheldUserText
	return opsregistry.Event{Name: ev.Name, Payload: cp}
}

// withoutHiddenBooks is ev with each text that names a book hidden from the
// caller blank, in a copy of its payload m, which every stream shares.
func (f *opEventFilter) withoutHiddenBooks(ev opsregistry.Event, m map[string]any) opsregistry.Event {
	var cp map[string]any
	for k, v := range m {
		s, ok := v.(string)
		if !ok || !f.reader.NamesHiddenBook(s) {
			continue
		}
		if cp == nil {
			cp = maps.Clone(m)
		}
		cp[k] = ""
	}
	if cp == nil {
		return ev
	}
	return opsregistry.Event{Name: ev.Name, Payload: cp}
}

// --- helpers ---

// deprecatedDefIDNoter is implemented by *opsregistry.Registry. It is asserted
// rather than added to OperationsRegistry so the many test fakes of that
// interface need not grow a method only the deprecation metric uses.
type deprecatedDefIDNoter interface {
	NoteDeprecatedDefIDUse(given, entry string)
}

// The production wiring (wire_handlers.go) passes s.opRegistry, a
// *opsregistry.Registry. Pin that it satisfies the assertion above, so a
// rename of the method cannot silently turn the timeline_filter count off.
var _ deprecatedDefIDNoter = (*opsregistry.Registry)(nil)

// canonicalDefID maps a former (renamed) def ID to its canonical ID via the
// registry's alias table; any other ID, including an unregistered one, is
// returned unchanged. The file move rules (opaccess.FileMoveStartPermissions,
// StampApplyRename) name a def by its canonical id, so a start asks them with
// this, and a former id cannot walk past them.
func (h *OperationsV2Handler) canonicalDefID(defID string) string {
	if h.registry == nil || defID == "" {
		return defID
	}
	if d, ok := h.registry.Def(defID); ok && d.ID != "" {
		return d.ID
	}
	return defID
}

// displayNameFor looks up the human-readable display name for a def ID.
// Falls back to the ID itself if the def is not registered. A stored row whose
// def_id is a former (renamed) ID resolves through Def to the renamed op's
// display name, so history written before a rename still displays.
func (h *OperationsV2Handler) displayNameFor(defID string) string {
	if h.registry == nil {
		return defID
	}
	if d, ok := h.registry.Def(defID); ok {
		return d.DisplayName
	}
	return defID
}

// notifyLevelFor looks up the NotifyLevel for a registered def ID, resolving a
// former ID the same way displayNameFor does. Returns 0 (NotifyAlert) if the
// def is not found, preserving old behaviour.
func (h *OperationsV2Handler) notifyLevelFor(defID string) int {
	if h.registry == nil {
		return 0
	}
	if d, ok := h.registry.Def(defID); ok {
		return int(d.NotifyLevel)
	}
	return 0
}

// rowToResponse converts a database.OperationV2Row to the HTTP response shape.
// userText is applied to the row's free text, its error and its progress
// message, which can name a user (opaccess.Reader.UserText).
func rowToResponse(r database.OperationV2Row, displayName string, notifyLevel int, userText func(string) string) OperationV2Response {
	var errorMessage *string
	if r.ErrorMessage != nil {
		msg := userText(*r.ErrorMessage)
		errorMessage = &msg
	}
	resp := OperationV2Response{
		ID:           r.ID,
		DefID:        r.DefID,
		Plugin:       r.Plugin,
		DisplayName:  displayName,
		Status:       r.Status,
		Priority:     r.Priority,
		NotifyLevel:  notifyLevel,
		ActorUserID:  r.ActorUserID,
		ParentID:     r.ParentID,
		QueuedAt:     r.QueuedAt,
		StartedAt:    r.StartedAt,
		CompletedAt:  r.CompletedAt,
		ErrorMessage: errorMessage,
		ResumeCount:  r.ResumeCount,
		TraceID:      r.TraceID,
		SpanID:       r.SpanID,
		CurrentPhase: r.CurrentPhase,
	}
	// Convert scalar progress fields to nullable pointers for the JSON contract.
	cur := r.ProgressCurrent
	resp.ProgressCurrent = &cur
	tot := r.ProgressTotal
	resp.ProgressTotal = &tot
	if r.ProgressMessage != "" {
		msg := userText(r.ProgressMessage)
		resp.ProgressMessage = &msg
	}
	return resp
}

// logRowToResponse converts a database.OpLogV2Row to the HTTP response shape.
func logRowToResponse(l database.OpLogV2Row) OpLogV2Response {
	var attrsAny any
	if l.Attrs != "" && l.Attrs != "{}" {
		var m map[string]any
		if err := json.Unmarshal([]byte(l.Attrs), &m); err == nil {
			attrsAny = m
		} else {
			attrsAny = l.Attrs
		}
	} else {
		attrsAny = map[string]any{}
	}
	return OpLogV2Response{
		OperationID: l.OperationID,
		Level:       l.Level,
		Message:     l.Message,
		Attrs:       attrsAny,
		CreatedAt:   l.CreatedAt,
	}
}

// defToResponse converts a registry.OperationDef to the HTTP response shape.
func defToResponse(d opsregistry.OperationDef) OpDefResponse {
	triggers := make([]string, 0, len(d.Triggers))
	for _, t := range d.Triggers {
		triggers = append(triggers, t.EventName)
	}
	depends := make([]string, len(d.DependsOn))
	copy(depends, d.DependsOn)

	rp := "unspecified"
	switch d.ResumePolicy {
	case opsregistry.ResumeRestart:
		rp = "restart"
	case opsregistry.ResumeRequeue:
		rp = "requeue"
	case opsregistry.ResumeDrop:
		rp = "drop"
	case opsregistry.ResumeAsk:
		rp = "ask"
	}

	return OpDefResponse{
		ID:           d.ID,
		Plugin:       d.Plugin,
		DisplayName:  d.DisplayName,
		Description:  d.Description,
		Cancellable:  d.Cancellable,
		ResumePolicy: rp,
		Triggers:     triggers,
		DependsOn:    depends,
	}
}

// parseSinceDuration parses strings like "15m", "1h", "30s", "2h30m".
func parseSinceDuration(s string) (time.Duration, error) {
	return time.ParseDuration(s)
}
