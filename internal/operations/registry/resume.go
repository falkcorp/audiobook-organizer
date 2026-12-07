// file: internal/operations/registry/resume.go
// version: 1.20.0
// guid: 3c4d5e6f-7a8b-9012-cdef-012345678901
// last-edited: 2026-12-07

package registry

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/state"
	"github.com/falkcorp/audiobook-organizer/internal/opsmetrics"
	"github.com/oklog/ulid/v2"
)

// resumeAfterStartup is called from Start() before the dispatcher begins.
// It walks operations_v2 rows with status='queued', 'running' or
// 'interrupted_quiesced'. A queued row never started, so it stays queued
// untouched; the others get the def's ResumePolicy:
//
//   - ResumeRestart: increment resume_count, dispatch with saved state.
//   - ResumeRequeue: clear state, re-insert as a fresh queued op.
//   - ResumeDrop: set status=interrupted_dropped.
//   - ResumeAsk: set status=interrupted_ask.
//   - ResumeUnspecified / unknown def: treat as ResumeDrop (logged).
//
// CANDIDATES COME FROM ListResumableOperationsV2, NOT ListActiveOperationsV2.
// The active index drops a row the moment its status stops being queued/running,
// so every interrupted_quiesced op was invisible here and never came back. See
// isResumableV2Status in pebble_store_ops_v2.go for the full incident history.
func (r *Registry) resumeAfterStartup(ctx context.Context) {
	rows, err := r.store.ListResumableOperationsV2()
	if err != nil {
		r.logger.Warn("registry: resumeAfterStartup: failed to list resumable ops", "error", err)
		return
	}
	if len(rows) == 0 {
		r.logger.Info("registry: resumeAfterStartup: no resumable ops")
		return
	}

	// Scan stand-down boot-consult (BLOCKING reboot-safety): if a stand-down
	// marker survived a restart, a maintenance op held the scan gate when the
	// process died. Its filesystem work is half-applied and the op goroutine is
	// gone — resuming the scan now would run it over that half-applied state, the
	// exact concurrency the gate prevents. Do NOT resume that scan this boot;
	// clear the marker and warn. The row stays interrupted_quiesced and a
	// subsequent marker-free boot resumes it (fail-safe: scan stopped is safe).
	deferredScanOpID := ""
	if marker, ok := r.readScanStandDownMarker(); ok {
		deferredScanOpID = marker.ScanOpID
		r.logger.Warn("registry: scan stand-down marker present at boot; deferring scan resume for reconcile",
			"holder_op_id", marker.HolderOpID, "scan_op_id", marker.ScanOpID,
			"hint", "an apply op holding the scan gate did not release before restart; "+
				"reconcile its partial writes before the next deploy resumes the scan")
		r.clearScanStandDown()
	}

	rows = r.bootSweepV3(rows)

	rows, superseded := supersedeStaleQuiesced(rows, r.defDeclaresMergeQueuedParams, r.canonicalDefID)
	for _, sup := range superseded {
		r.resumeDrop(sup, "superseded: a newer run of this op exists")
	}
	if len(superseded) > 0 {
		r.logger.Info("registry: resumeAfterStartup: dropped superseded quiesced ops",
			"count", len(superseded))
	}
	r.logger.Info("registry: resumeAfterStartup: processing resumable ops", "count", len(rows))

	for _, row := range rows {

		// Scan stand-down deferral (see boot-consult above): leave this exact scan
		// row interrupted_quiesced this boot rather than resuming it. Not dropped —
		// a later marker-free boot resumes it from its checkpoint.
		if deferredScanOpID != "" && row.ID == deferredScanOpID {
			r.logger.Info("registry: leaving quiesced scan un-resumed this boot (stand-down reconcile)",
				"op_id", row.ID)
			continue
		}

		def, defOK := r.lookupDef(row.DefID)
		if defOK {
			r.noteAliasUse(row.DefID, aliasEntryStoredRow)
		}

		if !defOK {
			// Unknown def — treat as drop.
			r.logger.Warn("registry: resumeAfterStartup: unknown def, dropping",
				"op_id", row.ID, "def_id", row.DefID)
			r.resumeDrop(row, "unknown def at startup")
			continue
		}

		// A row still QUEUED at boot never started in the process that just
		// stopped: the restart interrupted nothing, so the def's ResumePolicy
		// (which decides what happens to INTERRUPTED work) does not apply, and
		// the restart must not count toward the infinite-restart guard. Leave it
		// queued; the dispatcher picks it up from ListQueuedOperationsV2 like any
		// other queued row. Before 2026-12-07 every queued row went through the
		// policy: a ResumeDrop op that was only waiting its turn was dropped at
		// the next restart, a ResumeRequeue one was re-inserted under a new ID,
		// and a ResumeRestart one had resume_count bumped, so three restarts
		// while it waited tripped checkInfiniteRestart (resume_count=3,
		// high_water_progress=0) and force-dropped a run that never began
		// (prod, dedupe-book-file-rows, 2026-12-06 21:40 EST).
		if row.Status == "queued" {
			r.logger.Info("registry: resumeAfterStartup: queued op never started; left queued",
				"op_id", row.ID, "def_id", def.ID)
			continue
		}

		switch def.ResumePolicy {
		case ResumeRestart:
			r.resumeRestart(ctx, row, def)
		case ResumeRequeue:
			r.resumeRequeue(ctx, row, def)
		case ResumeDrop:
			r.resumeDrop(row, "ResumePolicy=drop")
		case ResumeAsk:
			r.resumeAsk(row.ID)
		default:
			// ResumeUnspecified was rejected at registration but may appear in
			// the DB if a def was deregistered. Treat as drop.
			r.logger.Warn("registry: resumeAfterStartup: unspecified resume policy, dropping",
				"op_id", row.ID, "def_id", row.DefID)
			r.resumeDrop(row, "ResumePolicy=unspecified")
		}
	}
}

// supersedeStaleQuiesced splits the sweep's candidates into the ones to act on
// and the interrupted_quiesced ones that a newer run has made obsolete.
//
// WHY: including interrupted_quiesced rows means a def accumulates one candidate
// per interrupted run, forever — prod held 21 quiesced library.scan rows built up
// over a month of deploys. Handing all of them to ResumeRestart would launch 21
// concurrent full library scans on a single boot, which is far worse than the
// stall this fix exists to cure. The enqueue-time ConcurrencyKey dedupe does not
// help: resumeRestart flips the row straight to "queued" and never goes through
// Enqueue.
//
// The rule, per def_id:
//
//   - A queued/running row always wins. It is the live request; every
//     interrupted_quiesced row for that def is stale by construction.
//   - Otherwise the newest interrupted_quiesced row wins and the rest are
//     superseded. Ops carry ULID ids, which sort lexicographically by creation
//     time, so max(ID) is the most recently created run.
//
// Rows that are queued or running are NEVER superseded — this function only ever
// removes interrupted_quiesced rows, so the pre-existing sweep behaviour for the
// in-flight set is unchanged.
//
// EXCEPTION, via defMerges: the rule above assumes a def is one-run-per-def, so
// that any other run of it is doing the same work and the newest is a superset.
// That holds for library.scan, which this heuristic was written for. It is FALSE
// for a set-parameterized def — one whose runs each carry their own list of items
// (metadata.batch-apply-cached and friends). There, a queued row is a DIFFERENT
// batch of books, not a newer take on this one, and dropping the interrupted run
// discards its checkpoint and abandons every book it still owed. That is an
// ordinary deploy with a second batch queued, not an edge case.
//
// defMerges reports whether a def declares MergeQueuedParams, which is exactly
// the "runs carry their own item set and are unioned rather than replaced"
// property. Using the declaration rather than a def-id list means a new
// set-parameterized op is covered the day it is written. library.scan does not
// declare it, so the case this heuristic exists for is unchanged. A nil
// defMerges treats every def as one-run-per-def (the old behaviour).
func supersedeStaleQuiesced(
	rows []database.OperationV2Row,
	defMerges func(defID string) bool,
	canonical func(defID string) string,
) (keep, superseded []database.OperationV2Row) {
	// Rows are grouped by CANONICAL def ID: a quiesced row persisted under a
	// former (renamed) ID and a live row under the new ID are runs of the same
	// op and must compete for the same slot. A nil canonical is the identity.
	defKey := func(id string) string {
		if canonical == nil {
			return id
		}
		return canonical(id)
	}
	// Winner per def among the quiesced rows, and whether the def has a live row.
	hasLive := make(map[string]bool, len(rows))
	newestQuiesced := make(map[string]string, len(rows))
	for _, row := range rows {
		k := defKey(row.DefID)
		if row.Status == "interrupted_quiesced" {
			if row.ID > newestQuiesced[k] {
				newestQuiesced[k] = row.ID
			}
			continue
		}
		hasLive[k] = true
	}

	for _, row := range rows {
		if row.Status != "interrupted_quiesced" {
			keep = append(keep, row)
			continue
		}
		// A set-parameterized def's runs are not interchangeable, so a live row
		// never makes this one redundant. Its own newest-wins dedupe still
		// applies: two interrupted runs of the same def are still stale relative
		// to each other in the same way, and letting them all restart is the
		// pile-up this function exists to prevent.
		k := defKey(row.DefID)
		setParameterized := defMerges != nil && defMerges(k)
		if (hasLive[k] && !setParameterized) || row.ID != newestQuiesced[k] {
			superseded = append(superseded, row)
			continue
		}
		keep = append(keep, row)
	}
	return keep, superseded
}

// defDeclaresMergeQueuedParams reports whether a registered def unions new
// requests into an existing queued run rather than replacing it. See
// supersedeStaleQuiesced for why that distinction decides supersession.
func (r *Registry) defDeclaresMergeQueuedParams(defID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	def, ok := r.lookupDefLocked(defID)
	return ok && def.MergeQueuedParams != nil
}

// resumeRestart increments resume_count, merges any saved checkpoint state
// into the re-queued row's params, resets status to queued, and signals the
// dispatcher. The dispatcher picks it up via ListQueuedOperationsV2 on its
// next cycle — same path as a fresh enqueue.
//
// Checkpoint state (schema_version=2, JSON) is merged into params so that
// the op's Run function receives it via json.Unmarshal(params, &state) on
// the resumed run. Schema_version=1 (gob) blobs are ignored — the op
// restarts from scratch once, which is safe for all idempotent ops.
//
// Returns false when the row could not be flipped back to "queued". In that
// case nothing is announced (no op.created, no dispatcher nudge) and the row is
// left in the resumable status it already had; see the reset block for why.
func (r *Registry) resumeRestart(ctx context.Context, row database.OperationV2Row, def OperationDef) bool {
	_ = ctx // context used only for cancel guard; dispatcher started after us

	// Before anything is merged, counted or announced: a run whose stored params
	// the server will not let an automatic resume replay is failed instead.
	if r.refuseAutomaticResume(row, def) {
		return false
	}
	if err := r.store.IncrementResumeCountV2(row.ID); err != nil {
		r.logger.Warn("registry: resumeAfterStartup: failed to increment resume_count",
			"op_id", row.ID, "error", err)
	}
	if !r.requeueInPlace(row, def, "automatic resume") {
		return false
	}
	r.logger.Info("registry: resumeAfterStartup: re-queued restart op",
		"op_id", row.ID, "def_id", def.ID, "resume_count_new", row.ResumeCount+1)
	return true
}

// requeueInPlace is the shared tail of every same-row re-queue: the automatic
// resumes (resumeRestart, from the boot sweep and the scan stand-down release)
// and the operator's Retry (RetryInterrupted). It merges any schema_version=2
// checkpoint into the row's params and consumes it, flips the row back to
// "queued" with CompletedAt and the error cleared, restates the queued summary,
// announces op.created and nudges the dispatcher. It does NOT touch
// resume_count — whether this re-queue counts toward the restart-strike guard
// is the caller's decision. trigger only labels the log line.
//
// Returns false when the row could not be flipped back to "queued"; nothing
// is announced in that case (see the reset block).
func (r *Registry) requeueInPlace(row database.OperationV2Row, def OperationDef, trigger string) bool {
	// Restore checkpoint state into params so Run can read it on resume.
	if stateRow, err := r.store.GetOpStateV2(row.ID); err == nil &&
		stateRow != nil && stateRow.SchemaVersion == 2 {
		if merged, mergeErr := mergeJSONParams([]byte(row.Params), stateRow.StateBlob); mergeErr == nil {
			if updateErr := r.store.UpdateOperationV2Params(row.ID, merged); updateErr != nil {
				r.logger.Warn("registry: resumeAfterStartup: failed to merge checkpoint into params",
					"op_id", row.ID, "error", updateErr)
			} else {
				row.Params = string(merged)
				r.logger.Info("registry: resumeAfterStartup: merged checkpoint state into params",
					"op_id", row.ID, "state_bytes", len(stateRow.StateBlob))

				// CONSUME the blob now that params carry it. Leaving it behind
				// makes it a stale authority that outlives the data it described:
				// the row is now "queued", so a def with MergeQueuedParams can
				// union newly requested work into these params, and a SECOND
				// restart before dispatch would overlay this same old blob back
				// on top and silently discard everything merged in between. That
				// is the 2026-08-21 incident shape (new items dropped while the
				// run reports success), reached by a different route.
				//
				// Safe to delete unconditionally: params were persisted first, so
				// the resume position is already durable, and an op that keeps
				// running simply writes a fresh checkpoint. Deleting after the
				// params write (never before) is what makes the ordering safe.
				if delErr := r.store.DeleteOpStateV2(row.ID); delErr != nil {
					r.logger.Warn("registry: resumeAfterStartup: failed to delete consumed checkpoint state",
						"op_id", row.ID, "error", delErr)
				}
			}
		}
	}

	// Reset status to queued so the dispatcher picks it up normally, and CLEAR
	// the interrupt-time CompletedAt back to nil. UpdateOperationV2Status cannot
	// un-set CompletedAt (nil = leave unchanged), so a plain status flip left the
	// stale stamp in place and the resumed op stayed out of the Active-Operations
	// timeline — a genuinely running resumed scan was invisible in the UI.
	//
	// If that write FAILS, stop here (OPS-01). The dispatcher only ever runs
	// what ListQueuedOperationsV2 returns from the store, so a row whose status
	// never became "queued" can never dispatch; publishing op.created for it
	// would tell every connected client about an op that is structurally unable
	// to start, and nothing would ever correct that. The row is deliberately
	// left in the status it already has (queued/running/interrupted_quiesced —
	// all of which ListResumableOperationsV2 returns), so the NEXT boot's sweep
	// retries it from the same position: the checkpoint has already been merged
	// into params above, and that write succeeded, so no position is lost. It
	// is NOT flipped to interrupted_ask/dropped: that is a second write to a
	// store that just refused one, and if it did land it would remove the row
	// from the automatic retry set and hand the user a decision the system can
	// make on its own once the store is healthy again. The failure is surfaced
	// twice — the process log at Error, and an op_errors_v2 row (best effort,
	// same store) so it shows in the op's own error list rather than only in
	// journalctl.
	if err := r.store.ResetOperationV2ForResume(row.ID); err != nil {
		r.logger.Error("registry: resume: failed to reset op for resume; leaving row un-announced for the next sweep",
			"op_id", row.ID, "def_id", def.ID, "status", row.Status, "error", err)
		r.recordResumeResetFailure(row, err)
		return false
	}

	// The row is queued again, and its params have just been rewritten to the
	// unfinished tail, so the size it advertises is from before the interrupt.
	// Restate it here rather than waiting for Run: for an op like
	// metadata.batch-apply-cached this is the COMMON path — every restart takes
	// it — and the row can then sit queued for a long time behind its own
	// ConcurrencyKey while displaying a count that predates the resume.
	//
	// Copy the summary back onto the local row as well. The op.created event
	// below is built from THIS struct, not from a re-read, so a row patched only
	// in the store would announce itself to every connected client as holding no
	// work and would not correct itself until the next poll.
	if done, total, message, written := r.persistQueuedSummary(
		def, row.ID, json.RawMessage(row.Params),
	); written {
		row.ProgressCurrent = done
		row.ProgressTotal = total
		row.ProgressMessage = message
	}

	r.logger.Info("registry: re-queued op in place",
		"op_id", row.ID, "def_id", def.ID, "previous_status", row.Status, "trigger", trigger)

	// Emit op.created so the UI can pick the op back up — without this,
	// connected clients only ever see op.updated for a row they don't know
	// exists locally.
	row.Status = "queued"
	r.publishOpCreated(row, true)

	r.pingDispatch()
	return true
}

// recordResumeResetFailure writes an op_errors_v2 row for a resume whose
// status reset was refused by the store, the same table dbReporter feeds for
// Error-level log lines during a run. Best effort: the store has just failed a
// write, so this one may fail too, and that is only warned about — the process
// log already carries the Error line.
func (r *Registry) recordResumeResetFailure(row database.OperationV2Row, resetErr error) {
	attrs, _ := json.Marshal(map[string]string{
		"error":      resetErr.Error(),
		"row_status": row.Status,
		"hint":       "row left in its resumable status; the next startup resume sweep retries it",
	})
	errRow := database.OpErrorV2Row{
		OperationID: row.ID,
		Plugin:      row.Plugin,
		DefID:       row.DefID,
		Message:     "resume: failed to reset op for resume; op not announced as queued",
		Attrs:       string(attrs),
		OccurredAt:  time.Now().UTC(),
	}
	if err := r.store.InsertOpErrorV2(errRow); err != nil {
		r.logger.Warn("registry: resume: failed to record reset failure in op_errors_v2",
			"op_id", row.ID, "error", err)
	}
}

// recordResumeRequeueFailure writes an op_errors_v2 row for a requeue whose
// retire write was refused by the store, the sibling of
// recordResumeResetFailure. Best effort for the same reason: the store has just
// failed a write, so this one may fail too, and the process log already carries
// the Error line.
func (r *Registry) recordResumeRequeueFailure(row database.OperationV2Row, retireErr error) {
	attrs, _ := json.Marshal(map[string]string{
		"error":      retireErr.Error(),
		"row_status": row.Status,
		"hint":       "no replacement op was inserted; the row keeps its resumable status and the next startup resume sweep retries the requeue",
	})
	errRow := database.OpErrorV2Row{
		OperationID: row.ID,
		Plugin:      row.Plugin,
		DefID:       row.DefID,
		Message:     "resume: failed to retire op for requeue; no replacement op inserted",
		Attrs:       string(attrs),
		OccurredAt:  time.Now().UTC(),
	}
	if err := r.store.InsertOpErrorV2(errRow); err != nil {
		r.logger.Warn("registry: resume: failed to record requeue failure in op_errors_v2",
			"op_id", row.ID, "error", err)
	}
}

// resumeQuiescedOp re-queues a single interrupted_quiesced op from its
// checkpoint at runtime, used by releaseScanStandDown when the last gate holder
// releases. It reuses resumeRestart — the same verified checkpoint-merge path the
// boot sweep uses — rather than hand-rolling param reconstruction, so an op
// resumed after a stand-down and one resumed after a reboot take an identical
// path. A no-op if the row is missing, no longer quiesced (already terminal or
// resumed by another path), or its def is unknown.
//
// Returns true only when the row was re-queued by this call; every no-op and
// failure returns false, so a caller that must tell the world what happened to a
// run it just paused (the in-place continue) can tell "re-queued" from "stays
// paused". The stand-down callers ignore the result.
func (r *Registry) resumeQuiescedOp(opID string) bool {
	// Serialized with RetryInterrupted: both read an interrupted row and flip
	// it to queued, and an operator may press Retry on the quiesced op at the
	// same moment the last stand-down holder releases.
	r.retryMu.Lock()
	defer r.retryMu.Unlock()

	row, err := r.store.GetOperationV2(opID)
	if err != nil || row == nil {
		r.logger.Warn("registry: resumeQuiescedOp: op row missing", "op_id", opID, "error", err)
		return false
	}
	if row.Status != "interrupted_quiesced" {
		r.logger.Info("registry: resumeQuiescedOp: op not quiesced, skipping",
			"op_id", opID, "status", row.Status)
		return false
	}
	def, ok := r.lookupDef(row.DefID)
	if ok {
		r.noteAliasUse(row.DefID, aliasEntryStoredRow)
	}
	if !ok {
		r.logger.Warn("registry: resumeQuiescedOp: unknown def, cannot resume",
			"op_id", opID, "def_id", row.DefID)
		return false
	}
	if !r.resumeRestart(context.Background(), *row, def) {
		// resumeRestart has already logged and recorded the failure. Name the
		// runtime consequence here: nothing retries at runtime, so this op
		// stays parked until the next startup sweep (or a fresh enqueue).
		r.logger.Error("registry: resumeQuiescedOp: op was not re-queued; unless it was refused (failed, logged above) it stays interrupted_quiesced until the next startup resume sweep",
			"op_id", opID, "def_id", row.DefID)
		return false
	}
	return true
}

// mergeJSONParams overlays checkpoint keys onto base params. Keys present in
// overlay take precedence; keys present only in base are preserved. Both base
// and overlay must be valid JSON objects (or empty/nil). Returns the merged
// JSON. Pure function — no store calls.
func mergeJSONParams(base, overlay []byte) ([]byte, error) {
	merged := make(map[string]any)
	if len(base) > 0 {
		if err := json.Unmarshal(base, &merged); err != nil {
			return nil, err
		}
	}
	if len(overlay) == 0 {
		return json.Marshal(merged)
	}
	var over map[string]any
	if err := json.Unmarshal(overlay, &over); err != nil {
		return nil, err
	}
	// An overlay key replaces the base key it names however the two are
	// spelled: encoding/json matches a field name case-insensitively, so a base
	// {"RENAME":false} left beside an overlay {"rename":true} would be two
	// keys for one field, and the merged object would mean whichever the map's
	// sorted serialization happened to put last.
	for k := range merged {
		for ov := range over {
			if k != ov && strings.EqualFold(k, ov) {
				delete(merged, k)
				break
			}
		}
	}
	maps.Copy(merged, over)
	return json.Marshal(merged)
}

// bootSweepV3 applies the v3 boot sweep (05-PR4) to every candidate row that
// reads "running": nothing in this process owns it.
//
//   - A v3 "running" run, or a "stopping" one stopped for a quiesce or a
//     shutdown, takes the boot_sweep event to interrupted{crash}. Its mirrored
//     row then reads interrupted_quiesced, and the policy switch below handles
//     it exactly as it handled the "running" row (the local copy is not
//     changed, so supersedeStaleQuiesced and the logs still see what the
//     sweep listed).
//   - A "stopping" run stopped by a user cancel, a watchdog kill or its
//     timeout had its outcome decided before the process exited (the zombie's
//     goroutine was all that was left). It takes goroutine_returned to that
//     outcome (canceled / timed_out) and is NOT resumed: resuming it would
//     bring back the stuck -> cancel -> resume loop that
//     finalStatusForCanceledRun exists to prevent. It is dropped from rows,
//     and op.terminal and the dependency scheduler are told, as its exit
//     would have.
//
// When the native write fails the row goes to the policy switch as before,
// except a finished stop whose record is current (any error but
// ErrStaleTransition): its outcome is written the v2 way instead
// (finishStoppedRunV2).
//
// A row with no v3 record (a store without one, or a row written by a binary
// that predates migration 065) is left exactly as before.
func (r *Registry) bootSweepV3(rows []database.OperationV2Row) []database.OperationV2Row {
	out := rows[:0:0]
	for _, row := range rows {
		if row.Status != "running" {
			out = append(out, row)
			continue
		}
		rec, err := r.getRunV3(row.ID)
		if err != nil || rec == nil || (rec.State != state.V3Running && rec.State != state.V3Stopping) {
			out = append(out, row)
			continue
		}
		req := database.TransitionRequest{
			ID: rec.ID, ExpectState: rec.State, ExpectAttempt: rec.Attempt, ExpectFenceEpoch: rec.FenceEpoch,
			Event: state.EvBootSweep, InterruptedWhy: state.WhyCrash,
			Actor: &database.Actor{AuthMethod: "system"},
		}
		finished := false
		if rec.State == state.V3Stopping {
			if to, terr := state.StopTerminal(rec.StopReason); terr == nil && to != state.V3Interrupted {
				req.Event = state.EvGoroutineReturned
				req.StopReason = rec.StopReason
				req.InterruptedWhy = ""
				req.Error = "stopped (" + rec.StopReason + ") and the process exited before its goroutine returned; not resumed"
				finished = true
			}
		}
		final, _ := state.StopTerminal(rec.StopReason)
		if _, err := r.transitionRunV3(req); err != nil {
			// ErrStaleTransition: the record does not reflect this row (a
			// previous binary wrote it since, and the boot reconcile did not
			// repair it), so its stop reason says nothing about the run the
			// row describes now: the row decides, as before 05-PR4. Any other
			// error is the store's, and the record is current: a finished
			// stop keeps its outcome through the plain v2 write rather than
			// being resumed, which would bring back the run a user canceled
			// or a timeout stopped.
			if finished && !errors.Is(err, database.ErrStaleTransition) && r.finishStoppedRunV2(row, final, req.Error) {
				continue
			}
			r.logger.Warn("registry: resumeAfterStartup: v3 boot sweep failed; handling the row as v2 did",
				"op_id", row.ID, "v3_state", rec.State, "event", req.Event, "error", err)
			out = append(out, row)
			continue
		}
		if finished {
			r.logger.Info("registry: resumeAfterStartup: a run stopped before the restart keeps its stop outcome",
				"op_id", row.ID, "def_id", row.DefID, "stop_reason", rec.StopReason, "v3_state", final)
			r.endStoppedRunAtBoot(row, final)
			continue
		}
		out = append(out, row)
	}
	return out
}

// finishStoppedRunV2 records a finished stop's outcome (final: canceled or
// timed_out) with a plain v2 compare-and-set from "running" when the native
// boot-sweep write failed, and reports whether it applied.
func (r *Registry) finishStoppedRunV2(row database.OperationV2Row, final state.V3, why string) bool {
	status, msg := state.ToV2(final, "", "", false, false, why)
	now := time.Now().UTC()
	applied, err := r.store.UpdateOperationV2StatusIf(row.ID, "running", status, nil, &now, &msg)
	if err != nil || !applied {
		r.logger.Warn("registry: resumeAfterStartup: could not record a stopped run's outcome; handling the row as v2 did",
			"op_id", row.ID, "status", status, "applied", applied, "error", err)
		return false
	}
	r.logger.Info("registry: resumeAfterStartup: recorded a stopped run's outcome with the v2 write",
		"op_id", row.ID, "def_id", row.DefID, "status", status)
	r.endStoppedRunAtBoot(row, final)
	return true
}

// endStoppedRunAtBoot announces a run the boot sweep finished (final is
// canceled or timed_out, both v2 "canceled"): op.terminal for the UI, the
// dependency scheduler, and the run-end counters, exactly as the run's exit
// would have. The previous process stopped the run but exited before its
// goroutine returned, so nothing counted its end; it is counted here, with no
// duration (no attempt of this process timed it).
func (r *Registry) endStoppedRunAtBoot(row database.OperationV2Row, final state.V3) {
	r.publishOpTerminal(row.ID, row.DefID, "canceled")
	r.notifyDepTerminal("canceled", &queuedRun{opID: row.ID, defID: row.DefID, params: json.RawMessage(row.Params)})
	outcome := opsmetrics.OutcomeCanceled
	if final == state.V3TimedOut {
		outcome = opsmetrics.OutcomeTimedOut
	}
	r.recordBootRunEnd(row.DefID, outcome)
}

// recordBootRunEnd counts a run end the boot sweep made (no attempt of this
// process timed it, and no handle exists, so it is counted unconditionally:
// the boot sweep sees each row once). A row whose def is registered is counted
// under the canonical id in both families. A row whose def is not (removed or
// never registered in this binary) is counted in ops.runs only, where it folds
// into def_id="other": the legacy counters label type with the raw id, and an
// arbitrary stored string must not mint a legacy series.
func (r *Registry) recordBootRunEnd(storedDefID, outcome string) {
	def, ok := r.lookupDef(storedDefID)
	if !ok {
		r.ops.Ended(storedDefID, outcome)
		return
	}
	r.recordRunEnd(nil, def.ID, outcome)
}

// retireForRequeue closes the original row of a requeue as dropped with its
// successor. A run whose v3 record can take decide_drop (interrupted, which
// is what the boot sweep leaves a running row, or awaiting_decision) is
// retired natively, so SuccessorID is recorded and the mirror writes the same
// v2 row the plain write below would (interrupted_dropped, "requeued:
// original op replaced"). Anything else -- no v3 record, a queued row -- takes
// the plain v2 write, as before 05-PR4.
func (r *Registry) retireForRequeue(row database.OperationV2Row, successorID string, now time.Time) error {
	msg := state.RequeuedMessage
	if rec, err := r.getRunV3(row.ID); err == nil && rec != nil &&
		(rec.State == state.V3Interrupted || rec.State == state.V3AwaitingDecision) {
		_, terr := r.transitionRunV3(database.TransitionRequest{
			ID: rec.ID, ExpectState: rec.State, ExpectAttempt: rec.Attempt, ExpectFenceEpoch: rec.FenceEpoch,
			Event: state.EvDecideDrop, SuccessorID: successorID, Error: msg, Now: now,
			Actor: &database.Actor{AuthMethod: "system"},
		})
		if terr == nil {
			return nil
		}
		if !errors.Is(terr, database.ErrStaleTransition) {
			return terr
		}
		// The record moved since it was read: fall back to the v2 write,
		// which is what decides the row today.
	}
	return r.store.UpdateOperationV2Status(row.ID, "interrupted_dropped", nil, &now, &msg)
}

// resumeRequeue clears state and re-inserts as a brand-new queued op.
func (r *Registry) resumeRequeue(ctx context.Context, row database.OperationV2Row, def OperationDef) {
	_ = ctx

	// A requeue copies the stored params into a NEW row, so it is asked the same
	// question as a restart (refuseAutomaticResume), before the original is
	// retired and before anything is inserted.
	if r.refuseAutomaticResume(row, def) {
		return
	}

	// Retire the original FIRST, and only continue if that write landed. The
	// replacement is what makes the old row redundant, so inserting it while
	// the old row is still in a resumable status leaves two live rows for the
	// same work: the replacement runs now, and the next startup sweep resumes
	// the un-retired original too. Bail instead and let the next sweep retry
	// the whole requeue — the row is untouched, so that retry is safe.
	//
	// The replacement's id is minted first so the retire can name it as the
	// original's successor (05-PR4).
	now := time.Now().UTC()
	newID := ulid.Make().String()
	if err := r.retireForRequeue(row, newID, now); err != nil {
		r.logger.Error("registry: resumeAfterStartup: failed to retire op for requeue; no replacement inserted",
			"op_id", row.ID, "def_id", def.ID, "error", err)
		r.recordResumeRequeueFailure(row, err)
		return
	}

	// Clear any saved state. Deliberately after the retire write: a requeued op
	// restarts from scratch so the checkpoint is dead weight once the original
	// is dropped, but while the original is still resumable that checkpoint is
	// the only thing letting it pick up where it left off.
	_ = r.store.DeleteOpStateV2(row.ID)

	// Insert a fresh queued row under the id minted above.
	newRow := database.OperationV2Row{
		ID: newID,
		// The replacement is a NEW row, so it is written under the canonical
		// def: a row persisted under a former ID does not propagate the alias.
		DefID:    def.ID,
		Plugin:   def.Plugin,
		TraceID:  ulid.Make().String(),
		SpanID:   ulid.Make().String(),
		Status:   "queued",
		Priority: row.Priority,
		Params:   row.Params,
		QueuedAt: time.Now().UTC(),
	}
	stampQueuedSummary(def, &newRow)
	if err := r.store.InsertOperationV2(newRow); err != nil {
		r.logger.Warn("registry: resumeAfterStartup: failed to insert requeued op",
			"old_op_id", row.ID, "new_op_id", newID, "error", err)
		return
	}

	r.logger.Info("registry: resumeAfterStartup: requeued op",
		"old_op_id", row.ID, "new_op_id", newID, "def_id", def.ID)

	r.publishOpCreated(newRow, true)

	r.pingDispatch()
}

// resumeDrop sets status=interrupted_dropped and, once that write lands,
// counts the run as dropped (ops.runs{outcome="dropped"}; no duration, the run
// was not timed by this process). A failed write leaves the row resumable, so
// the next boot drops and counts it then.
func (r *Registry) resumeDrop(row database.OperationV2Row, reason string) {
	now := time.Now().UTC()
	if err := r.store.UpdateOperationV2Status(row.ID, "interrupted_dropped", nil, &now, &reason); err != nil {
		r.logger.Warn("registry: resumeAfterStartup: could not drop op; the next boot retries",
			"op_id", row.ID, "def_id", row.DefID, "reason", reason, "error", err)
		return
	}
	r.recordBootRunEnd(row.DefID, opsmetrics.OutcomeDropped)
	r.logger.Info("registry: resumeAfterStartup: dropped op", "op_id", row.ID, "reason", reason)
}

// resumeAsk sets status=interrupted_ask.
func (r *Registry) resumeAsk(opID string) {
	now := time.Now().UTC()
	reason := "awaiting user decision"
	_ = r.store.UpdateOperationV2Status(opID, "interrupted_ask", nil, &now, &reason)
	r.logger.Info("registry: resumeAfterStartup: op awaiting user decision", "op_id", opID)
}
