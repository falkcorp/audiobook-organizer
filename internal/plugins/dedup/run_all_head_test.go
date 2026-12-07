// file: internal/plugins/dedup/run_all_head_test.go
// version: 1.0.0
// guid: 9470a8ec-8584-4182-ba06-8c3f06741e6b
// last-edited: 2026-12-07

// dedup.run-all is the Review page's one-button "Find all duplicates" run: every
// duplicate check, in order, as ONE server-side operation. Until 2026-09-28 the
// browser chained the same steps itself (web/src/components/review/
// dedupPipeline.ts), which stopped the moment the tab closed or reloaded, never
// survived a deploy, and showed up in Operations as four unrelated ops.
//
// ORDER, AND WHY (unchanged from the browser chain it replaces)
//
//  1. embeddings      dedup.embed-scan  -- the similarity data step 3 compares.
//                                          Skipped when dedup.embeddings_enabled
//                                          is false: there it can only fail, and
//                                          a failed step stops every later one.
//  2. acoustic        acoustid.scan     -- audio-match pairs from the stored
//                                          fingerprints, so they exist when
//                                          step 3 scores.
//  3. find            dedup.full-scan   -- exact + similarity checks, then the
//                                          unified score for every book. This is
//                                          the step that fills the candidate
//                                          queue the Review page's Dupes tab
//                                          reads.
//  4. ai-review       dedup.llm-review  -- reads the ambiguous pairs step 3 just
//                                          scored, so it must follow it.
//  5. rescore-preview Engine.Rescore(apply=false) -- writes nothing; its counts
//                                          are the op's result.
//
// Each op step is enqueued as a CHILD op (WithParent) and followed to a
// terminal status before the next starts. Anything other than `completed`
// stops the run: a later step built on a failed earlier one reports results
// that are not real.
//
// RESUME. ResumeRestart, with the position checkpointed after every enqueue and
// every finished step: the frozen plan, the index of the current step and the
// child op id. On restart the registry merges that checkpoint into params and
// Run re-enters at the recorded step (resumeChild):
//
//   - child completed      -> the step is done; move on.
//   - child queued/running -> keep following it.
//   - child interrupted_*  -> enqueue the step again. embed-scan and full-scan
//     are ResumeRequeue, so a deploy retires their row and queues a replacement
//     under a NEW id; the enqueue collapses onto that replacement (same def,
//     same `{}` params) instead of starting a second run. acoustid.scan and
//     llm-review are ResumeDrop, so theirs is simply started again.
//   - child failed/canceled -> the run stops with that as its error.
//
// Every checkpoint field is written on every checkpoint (no omitempty): the
// registry merges the blob into params KEY BY KEY, so a key left out of a later
// checkpoint would keep the stale value an earlier resume merged in -- a
// cleared child_op_id would come back as the old child.
//
// SCAN RULES. This op never takes a scan stand-down hold: it would park
// library.scan for the hours the run takes. It only enqueues through the
// registry, which never refuses a write op because a library.scan runs; each
// child keeps whatever stand-down behaviour it already has.
//
// LIVENESS (the watchdog). The parent does no work of its own while a child
// runs, so it reports progress from what it OBSERVES of the child, never from a
// timer:
//
//   - child running: report only when the child's row changed (status,
//     progress, message or last_progress_at). A healthy child moves its row at
//     least every flush interval (30s default, 5m cap) and is itself guarded by
//     its own watchdog, so a wedged child is killed and the parent then sees it
//     fail. ProgressTimeout is 15m to cover the 5m flush cap plus the child's
//     own 5m watchdog window.
//   - operator pause (POST /operations/pause) while the child runs: report
//     "paused" on each poll, mirroring the pause gate, which keeps a parked
//     child alive the same way.
//   - child queued: report "waiting to start" on each poll. A queued child is
//     owned by the dispatcher and is not wedged work -- acoustid.scan shares
//     the acoustid.fingerprint key with fingerprint rescans and can wait hours
//     behind one. Striking the parent there would kill a healthy run. The run's
//     24h Timeout still bounds a dispatcher that never picks the child up.
//
// MODE (owner rule 2026-09-25: a writing op previews unless told otherwise).
// The run writes through its children (full-scan writes candidates and may
// auto-link identical copies; llm-review may auto-merge; embed-scan writes
// embeddings), so it declares library.write and has a preview mode, resolved
// with opmode.ResolveDryRun: `{}` is a PREVIEW, `{"dry_run":false}` is live.
//
//   - Preview enqueues NO child. None of the four child ops has a preview mode
//     of its own (each is `no-mode` in write_op_modes.golden), so none of them
//     can run without writing; each is listed in the result's preview_skipped
//     with that reason. The only step that runs is the rescore preview, which
//     is read-only, so its counts (waiting pairs, and how many would score
//     differently) are what a preview can honestly offer. The Review page shows
//     them in its confirmation prompt.
//   - Live passes dry_run=false to every child explicitly. The children ignore
//     the key today; passing it means a child that later gains a preview mode
//     (and with it the preview-by-default rule) is still run live by a live
//     run, instead of silently turning the whole chain into a no-op.
//
// DEDUPE. A second request while a run is active returns that run only when its
// params are byte-identical (the registry default). DedupeQueuedRuns would
// collapse a live press onto a running PREVIEW, so it is off. The cost: once a
// live run has resumed after a restart its params carry the merged checkpoint,
// so a second live press queues a second run behind it (serialized by the
// ConcurrencyKey). The Review page remembers the run it started and does not
// press again while following it.
//
// CANCEL. Canceling this op stops the chain; it does NOT cancel the child that
// is running at that moment (the registry has no parent->child cancel cascade).
// That step finishes on its own and no later step starts.

package dedup

import (
	"context"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// defaultRunAllPollInterval is how often a running step's child row is read.
const defaultRunAllPollInterval = 5 * time.Second

func (p *Plugin) operationsPaused() bool {
	if p.operationsPausedFn != nil {
		return p.operationsPausedFn()
	}
	return opsregistry.OperationsPaused()
}

func (p *Plugin) rescorePreview(ctx context.Context) (dedupengine.RescoreResult, error) {
	if p.rescorePreviewFn != nil {
		return p.rescorePreviewFn(ctx)
	}
	if p.engine == nil {
		return dedupengine.RescoreResult{}, fmt.Errorf("dedup engine not available")
	}
	// apply=false: counts only, writes nothing.
	return p.engine.Rescore(ctx, false)
}

// headChildEnd reads how a child's operation row ended.
func headChildEnd(row *database.OperationV2Row, interrupted bool) childEnd {
	why := ""
	if row.ErrorMessage != nil {
		why = *row.ErrorMessage
	}
	return childEnd{Status: row.Status, Why: why, Completed: row.Status == "completed", Interrupted: interrupted}
}
