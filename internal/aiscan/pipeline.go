// file: internal/aiscan/pipeline.go
// guid: b8c4d0e2-5f6a-7b8c-9d0e-1f2a3b4c5d6e

package aiscan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/lifecycle"
)

var plog = logger.New("aiscan")

// Store is the narrow slice of database.Store this service uses.
// Store is what this package actually calls, measured by emptying the
// interface and reading the compiler's enumeration: 4 methods. It was a
// pure pass-through of database.* embeds — 43 methods, none declared here.
//
// It was 7 until 2026-08-22. CreateOperation, UpdateOperationStatus and
// UpdateOperationError went with the v1 operations row; they are NOT replaced
// one-for-one. The registry now owns the row's existence, ProgressSink carries
// progress, and RunScan's return value carries terminal status — so the
// subsystem no longer co-authors its own operation record at all. That
// co-authorship is why six scattered writes could drift into being write-only
// without anyone noticing.
type Store interface {
	GetAllAuthors() ([]database.Author, error)
	GetAuthorByID(id int) (*database.Author, error)
	GetAllAuthorBookCounts() (map[int]int, error)
	GetBooksByAuthorIDWithRoleCore(authorID int) ([]database.BookCore, error)
}

// RealtimeLLM is the synchronous half of the the provider client the pipeline uses.
type RealtimeLLM interface {
	ReviewAuthorDuplicates(ctx context.Context, groups []aitypes.AuthorDedupInput) ([]aitypes.AuthorDedupSuggestion, error)
	DiscoverAuthorDuplicates(ctx context.Context, inputs []aitypes.AuthorDiscoveryInput) ([]aitypes.AuthorDiscoverySuggestion, error)
}

// BatchLLM is the batch half of books' AI layer the pipeline uses
// (*aicall.Layer). A scan phase's batch is a router job whose payload names
// the phase (aicall.ScanBatchOwner); its results reach the phase through
// ApplyGroupsBatch / ApplyFullBatch, which books' apply tasks call.
type BatchLLM interface {
	SubmitScanGroupsReview(ctx context.Context, owner aicall.ScanBatchOwner, groups []aitypes.AuthorDedupInput) (string, error)
	SubmitScanDiscovery(ctx context.Context, owner aicall.ScanBatchOwner, inputs []aitypes.AuthorDiscoveryInput) (string, error)
	// BatchStatus is "completed", "failed", "cancelled" or "in_progress".
	BatchStatus(ctx context.Context, jobID string) (string, error)
	CancelBatch(ctx context.Context, jobID string) error
	// FindScanBatch finds the unsettled job a phase submitted, by its owner:
	// what lets a phase whose submit outcome was lost re-attach instead of
	// paying for a second batch. found=false is a confirmed absence among
	// the open jobs.
	FindScanBatch(ctx context.Context, owner aicall.ScanBatchOwner) (jobID string, found bool, err error)
}

// LLM is everything the pipeline calls on books' AI layer. *aicall.Layer
// satisfies it; tests substitute a fake so LLM calls can be counted across a
// simulated restart.
type LLM interface {
	RealtimeLLM
	BatchLLM
}

// ProgressSink is the narrow slice of registry.Reporter the pipeline publishes
// progress through. Declared here rather than importing the registry so this
// package stays free of the operations layer: the server wires the real
// Reporter in when it runs the op.
type ProgressSink interface {
	UpdateProgress(current, total int, message string) error
}

// PipelineManager coordinates the multi-pass AI author dedup pipeline.
type PipelineManager struct {
	scanStore *database.AIScanStore
	mainStore Store
	parser    LLM
	mu        sync.Mutex
	// cancels tracks cancel functions for active scans, keyed by scan ID.
	cancels map[int]context.CancelFunc
	// sinks tracks the progress sink of the operation currently running each
	// scan, keyed by scan ID. Absent when no op is attached.
	sinks map[int]ProgressSink
	// dones carries each attached scan's terminal outcome to the RunScan call
	// waiting on it, keyed by scan ID. Buffered (size 1) so finishScan never
	// blocks on a caller that has already given up.
	dones map[int]chan error
	// running holds the phases a goroutine in THIS process is executing, keyed
	// "scanID:phaseType". See beginPhase.
	running map[string]bool
	// now is the clock; tests replace it to step past submitGrace.
	now func() time.Time
	// scanCtxs is the per-scan context every phase of a scan runs under,
	// whoever started it (RunScan, or the batch poller collecting a batch).
	// CancelScan cancels it through cancels. Guarded by mu.
	scanCtxs map[int]context.Context
	// polling marks scans whose heartbeat poll is running (pollAsync).
	polling map[int]bool
	// heartbeat overrides heartbeatInterval when non-zero (tests).
	heartbeat time.Duration
	// retryDelays overrides storeRetryDelays when non-nil (tests). A field, not
	// a package var a test reassigns: a RunScan another test left running
	// would read that var while it is being written.
	retryDelays []time.Duration
}

// clock returns the current time from pm.now (time.Now when unset).
func (pm *PipelineManager) clock() time.Time {
	if pm.now != nil {
		return pm.now()
	}
	return time.Now()
}

// scanContext returns the context a scan's phases must run under. Work the
// batch poller starts arrives on the poller's context; running it there would
// make it deaf to CancelScan, and a canceled scan could later be overwritten
// "complete" by enrichment that kept going. So it runs under the scan's own
// context: RunScan's when one is attached, else one derived here from parent
// and registered so CancelScan reaches it.
func (pm *PipelineManager) scanContext(parent context.Context, scanID int) context.Context {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if c, ok := pm.scanCtxs[scanID]; ok && c.Err() == nil {
		return c
	}
	c, cancel := context.WithCancel(parent)
	if pm.scanCtxs == nil {
		pm.scanCtxs = make(map[int]context.Context)
	}
	pm.scanCtxs[scanID] = c
	pm.addCancelLocked(scanID, cancel)
	return c
}

// addCancelLocked chains cancel onto the scan's registered cancel func, so a
// CancelScan stops every context the scan's work runs under. Caller holds mu.
func (pm *PipelineManager) addCancelLocked(scanID int, cancel context.CancelFunc) {
	if prev, ok := pm.cancels[scanID]; ok {
		pm.cancels[scanID] = func() { prev(); cancel() }
		return
	}
	pm.cancels[scanID] = cancel
}

// NewPipelineManager creates a new pipeline manager.
func NewPipelineManager(scanStore *database.AIScanStore, mainStore Store, parser LLM) *PipelineManager {
	return &PipelineManager{
		scanStore: scanStore,
		mainStore: mainStore,
		parser:    parser,
		cancels:   make(map[int]context.CancelFunc),
		sinks:     make(map[int]ProgressSink),
		dones:     make(map[int]chan error),
		running:   make(map[string]bool),
	}
}

// sinkFor returns the progress sink attached to a scan, or nil when no
// operation is running it (a scan advanced by PollBatchPhases across a restart
// has no sink until its op resumes).
func (pm *PipelineManager) sinkFor(scanID int) ProgressSink {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.sinks[scanID]
}

// report publishes progress if an operation is attached, and is a no-op if not.
// Progress is advisory: a failure to publish must never fail the scan.
func (pm *PipelineManager) report(scanID, current, total int, message string) {
	if sink := pm.sinkFor(scanID); sink != nil {
		if err := sink.UpdateProgress(current, total, message); err != nil {
			slog.Warn("[AI Pipeline] progress report failed", "scanID", scanID, "err", err)
		}
	}
}

// finishScan delivers a scan's terminal outcome to the RunScan call waiting on
// it and drops all per-scan state.
//
// Exactly one caller wins: the done channel is removed under the same lock that
// found it, so the loser returns without sending. That guard is load-bearing —
// groups_scan and full_scan run concurrently and failPhase has 18 call sites,
// so a double finish is the normal case, not an edge case, and closing a
// channel twice would panic the process.
func (pm *PipelineManager) finishScan(scanID int, err error) {
	pm.mu.Lock()
	if c, ok := pm.cancels[scanID]; ok {
		c() // stop any poller-started work still running for the scan
	}
	delete(pm.cancels, scanID)
	delete(pm.scanCtxs, scanID)
	delete(pm.sinks, scanID)
	done, attached := pm.dones[scanID]
	if attached {
		delete(pm.dones, scanID)
	}
	pm.mu.Unlock()

	if !attached {
		return
	}
	done <- err
	close(done)
}

// detachScan drops a scan's in-process state without delivering an outcome or
// touching its persisted state — for a scan left to resume after a restart.
func (pm *PipelineManager) detachScan(scanID int) {
	pm.mu.Lock()
	delete(pm.cancels, scanID)
	delete(pm.scanCtxs, scanID)
	delete(pm.sinks, scanID)
	delete(pm.dones, scanID)
	pm.mu.Unlock()
}

// CancelScan cancels a running scan by its ID, including any in-flight batch jobs.
func (pm *PipelineManager) CancelScan(scanID int) error {
	pm.mu.Lock()
	cancel, exists := pm.cancels[scanID]
	pm.mu.Unlock()

	if !exists {
		// No op attached in this process (e.g. between a restart and the
		// op's resume). The scan row is the truth: a scan still running
		// there still owns paid batches and must be cancelable.
		scan, err := pm.scanStore.GetScan(scanID)
		if err != nil || scan == nil || isTerminalScan(scan.Status) {
			return fmt.Errorf("scan %d not found or already completed", scanID)
		}
	} else {
		// Stop in-flight realtime calls and any poller-started work.
		cancel()
	}

	// Mark phases and scan canceled FIRST, then cancel the batches: a
	// SubmitBatch returning after this point finds its phase no longer
	// "submitting" and cancels its own batch (recordBatch).
	phases, _ := pm.scanStore.GetPhases(scanID)
	pm.cleanupScan(scanID, "canceled")
	pm.cancelPhaseBatches(scanID, phases)
	return nil
}

// cleanupScan marks a scan and its in-progress phases as the given status, and removes the cancel func.
func (pm *PipelineManager) cleanupScan(scanID int, status string) {
	// Mark any in-progress phases as canceled/failed
	phases, _ := pm.scanStore.GetPhases(scanID)
	for _, p := range phases {
		if p.Status == "pending" || p.Status == "processing" || p.Status == "submitting" || p.Status == "submitted" {
			_ = pm.scanStore.UpdatePhaseStatus(scanID, p.PhaseType, status, "")
		}
	}
	_ = pm.scanStore.UpdateScanStatus(scanID, status)

	// Releases the waiting RunScan and drops the cancel func. ErrScanCanceled
	// rather than nil deliberately: CancelScan is reachable straight from
	// POST /ai-scans/:id/cancel without the registry involved, and a nil return
	// there would record the op as having COMPLETED a scan the operator stopped.
	pm.finishScan(scanID, ErrScanCanceled)
}

// abortScan ends a scan whose run could not start or could not be driven: its
// in-progress phases and the scan are marked failed, its paid batches are canceled,
// and the waiting operation (if one is attached) is released with cause.
//
// Without it the scan stays "pending" or "scanning" for good: nothing drives a
// scan whose operation has returned, and the start guard
// (database.AIScanStore.CreateScanIfNoneActive) counts any scan that is not
// terminal as running, so one failed start blocks every later one. It goes the way
// CancelScan does: the rows are marked FIRST and the batches canceled after, from
// the phases as they were before the mark, so a phase that was "submitting" (its
// SubmitBatch may be in flight) still has its batch looked up and canceled, and a
// SubmitBatch that returns later finds its phase no longer "submitting" and
// cancels its own (recordBatch).
//
// A server shutdown is not a failure: the op is ResumeRestart, so the scan is left
// for the resumed run, exactly as waitForScan leaves it.
func (pm *PipelineManager) abortScan(ctx context.Context, scanID int, cause error) {
	if lifecycle.IsShutdown(ctx) {
		pm.detachScan(scanID)
		return
	}
	phases, err := pm.scanStore.GetPhases(scanID)
	if err != nil {
		plog.Warn("scan %d: cannot read its phases to abort it; its batches are not canceled: %v", scanID, err)
	}
	for _, p := range phases {
		if !isTerminalPhase(p.Status) {
			if uerr := pm.scanStore.UpdatePhaseStatus(scanID, p.PhaseType, "failed", ""); uerr != nil {
				plog.Warn("scan %d: cannot mark phase %s failed: %v", scanID, p.PhaseType, uerr)
			}
		}
	}
	if uerr := pm.scanStore.UpdateScanStatus(scanID, "failed"); uerr != nil {
		plog.Warn("scan %d: cannot mark it failed; it still blocks a new scan until it is canceled: %v", scanID, uerr)
	}
	pm.finishScan(scanID, cause)
	pm.cancelPhaseBatches(scanID, phases)
}

// nextPhases determines which phases should start based on current state.
func (pm *PipelineManager) nextPhases(completedPhase, status string, phaseStates map[string]string) []string {
	if status != "complete" {
		return nil
	}

	var next []string

	switch completedPhase {
	case "groups_scan":
		next = append(next, "groups_enrich")
	case "full_scan":
		next = append(next, "full_enrich")
	case "groups_enrich", "full_enrich":
		// Cross-validate only when BOTH enrichment phases exist and are
		// complete. This used to also count an enrichment as done when its row
		// was absent and its source was complete — but runEnrichment is
		// launched with `go` and creates its row a moment later, so whichever
		// enrichment finished first saw the other as "done", ran
		// cross-validation on the UN-enriched suggestions, and the second
		// finish ran it again. Every scan wrote two sets of results.
		groupsDone := phaseStates["groups_enrich"] == "complete" || completedPhase == "groups_enrich"
		fullDone := phaseStates["full_enrich"] == "complete" || completedPhase == "full_enrich"
		if groupsDone && fullDone {
			next = append(next, "cross_validate")
		}
	}

	return next
}

// ErrScanCanceled is the terminal outcome of a scan stopped by an operator.
var ErrScanCanceled = errors.New("ai scan canceled")

// errBatchLookup marks a batch lookup that failed or could not see the whole
// window: not a verdict. The phase stays "submitting" and is looked up again.
var errBatchLookup = errors.New("batch lookup inconclusive")

// errPhaseBusy is applyBatch's answer while the phase is claimed by work in this
// process (the scan's own run, or another apply): the job stays applying and
// the executor retries it.
var errPhaseBusy = errors.New("busy in this process; the apply retries")

// submitGrace is how long after a SubmitBatch attempt an owner lookup that does
// not find its job is still not taken as proof of absence. The AI router stores
// a job row before its remote call, so a missing row already means no batch
// reached the provider; the grace is kept as a conservative margin against a
// submit still running in another goroutine. A var so tests can shorten it.
var submitGrace = time.Hour

// maxSubmitAttempts bounds how many times a phase whose SubmitBatch failed
// (confirmed: no batch exists) is submitted again before it fails.
const maxSubmitAttempts = 3

// fullScanChunkSize is how many authors one realtime full_scan LLM call
// carries. A var only so tests can make a small library span several chunks.
var fullScanChunkSize = 500

// heartbeatInterval is how often an attached scan republishes progress while
// waiting, and how often it polls its own submitted batches. The registry
// watchdog cancels an op that reports nothing for ProgressTimeout (default
// 5m); a submitted batch phase can legitimately sit silent for hours, so the
// wait loop must keep reporting on its behalf.
const heartbeatInterval = 60 * time.Second

// sourcePhases are the two phases a scan starts with, each paired with the
// enrichment phase that follows it.
var sourcePhases = [...]struct{ scan, enrich string }{
	{"groups_scan", "groups_enrich"},
	{"full_scan", "full_enrich"},
}

// isTerminalScan reports whether a scan has reached a state no phase may
// move it out of.
func isTerminalScan(status string) bool {
	return status == "complete" || status == "failed" || status == "canceled" || status == "superseded"
}

// isTerminalPhase reports whether a phase row has reached a state nothing will
// move it out of.
func isTerminalPhase(status string) bool {
	return status == "complete" || status == "failed" || status == "canceled"
}

// CreateScan creates a scan and its phase records WITHOUT starting any work.
//
// Split out from the old StartScan so the HTTP handler can return the scan id
// synchronously — DedupAIReviewTab.tsx:47-48 calls startAIScan() and then
// immediately getAIScan(newScan.id), so the id cannot wait on an async op.
// The caller enqueues an ai.author-scan operation whose Run calls RunScan.
//
// It returns an error wrapping *database.ScanAlreadyRunningError when another
// scan has not finished; errors.As finds it.
func (pm *PipelineManager) CreateScan(mode string) (*database.Scan, error) {
	models := map[string]string{"groups": "gpt-5-mini", "full": "o4-mini"}

	authors, err := pm.mainStore.GetAllAuthors()
	if err != nil {
		return nil, fmt.Errorf("get authors: %w", err)
	}

	// Refuses (*database.ScanAlreadyRunningError) when a scan is still running.
	// The check and the create are one step in the store, because the nightly
	// ai-dedup-batch creates scans too and two concurrent starts must not both
	// pass a separate "is one running?" read.
	scan, err := pm.scanStore.CreateScanIfNoneActive(mode, models, len(authors))
	if err != nil {
		return nil, fmt.Errorf("create scan: %w", err)
	}

	// A scan whose phases cannot be created is never run, and left pending it would
	// refuse every later start: it is ended here.
	if _, err := pm.scanStore.CreatePhase(scan.ID, "groups_scan", models["groups"]); err != nil {
		err = fmt.Errorf("create groups phase: %w", err)
		pm.abortScan(context.Background(), scan.ID, err)
		return nil, err
	}
	if _, err := pm.scanStore.CreatePhase(scan.ID, "full_scan", models["full"]); err != nil {
		err = fmt.Errorf("create full phase: %w", err)
		pm.abortScan(context.Background(), scan.ID, err)
		return nil, err
	}
	for _, sp := range sourcePhases {
		// Not fatal: an unledgered phase is only resumed the slower, older
		// way (looked up before any submit), never submitted twice.
		if err := pm.scanStore.SavePhaseArtifact(scan.ID, sp.scan, submitLedgerArtifact, json.RawMessage("true")); err != nil {
			plog.Warn("scan %d: could not mark %s submit ledger; a resume will look its batch up first: %v", scan.ID, sp.scan, err)
		}
	}

	return scan, nil
}

// submitLedgerArtifact marks a batch source phase created by a build whose
// submitBatch persists lastSubmitAtArtifact BEFORE every SubmitBatch call. On
// such a phase, a missing lastSubmitAtArtifact PROVES no batch was ever
// requested, so a resume can simply submit it. Without the marker (a phase
// from an older build, which left a phase "pending" until its batch id was
// recorded) a pending phase may own a batch nobody recorded, and must be
// looked up first.
const submitLedgerArtifact = "submit_ledger"

// neverSubmitted reports whether a pending batch source phase provably never
// reached SubmitBatch: it carries submitLedgerArtifact and no
// lastSubmitAtArtifact. Any doubt — including a failed artifact read — is
// false, which sends the phase down the lookup path that cannot pay twice.
//
// It answers for THIS process only. Launching the phase instead of looking it
// up is safe because one server runs a scan at a time: the operation
// registry's ConcurrencyKey is in-process state, so two servers sharing this
// store would not exclude each other — as the restart tests, which run two
// managers over one store, show directly.
//
// Rollback caveat: a phase ledgered by this build, then submitted by a build
// older than b120dc1de (which did not record lastSubmitAtArtifact before
// SubmitBatch), would look unattempted here. Rolling forward again after such
// a rollback can submit a second batch for that phase.
func (pm *PipelineManager) neverSubmitted(scanID int, phaseType string) bool {
	arts, err := pm.scanStore.GetPhaseArtifacts(scanID, phaseType)
	if err != nil {
		plog.Warn("scan %d: cannot read %s artifacts; looking its batch up before any submit: %v", scanID, phaseType, err)
		return false
	}
	_, ledgered := arts[submitLedgerArtifact]
	_, attempted := arts[lastSubmitAtArtifact]
	return ledgered && !attempted
}

// submitAttempted reports whether a phase ever reached submitBatch's
// pre-SubmitBatch record. A failed read answers true: the caller must then
// treat the phase as possibly holding a batch.
func (pm *PipelineManager) submitAttempted(scanID int, phaseType string) bool {
	arts, err := pm.scanStore.GetPhaseArtifacts(scanID, phaseType)
	if err != nil {
		plog.Warn("scan %d: cannot read %s artifacts; treating it as already submitted: %v", scanID, phaseType, err)
		return true
	}
	_, attempted := arts[lastSubmitAtArtifact]
	return attempted
}

// LinkOperation records which operation is running a scan.
//
// This field is the ONLY link between the two records, and CancelOperationV2
// (handlers/operations_v2.go:289) matches an incoming operation id against it to
// route a cancel through the pipeline. Before 2026-08-22 it held a v1 ULID that
// was registered with nothing and appeared in no timeline, so that branch could
// never match and the cancel silently did nothing. Storing the v2 op id here is
// what makes it reachable.
func (pm *PipelineManager) LinkOperation(scanID int, opID string) error {
	return pm.scanStore.UpdateScanOperationID(scanID, opID)
}

// RunScan drives a scan created by CreateScan to a terminal state and blocks
// until it gets there. It is the body of the ai.author-scan operation.
//
// It decides what to run from the scan's PERSISTED phase state — never from
// pm's in-process maps — because the op declares ResumePolicy=ResumeRestart:
// on a restart Run is re-entered with the same params and nothing in memory.
// drive does the per-phase decision; a fresh scan is just the case where every
// phase is pending.
func (pm *PipelineManager) RunScan(ctx context.Context, scanID int, sink ProgressSink) error {
	scan, err := pm.scanStore.GetScan(scanID)
	if err != nil {
		return fmt.Errorf("get scan %d: %w", scanID, err)
	}
	if scan == nil {
		return fmt.Errorf("scan %d not found", scanID)
	}
	// A scan already finished must not be waited on: nothing would ever
	// deliver its outcome and the op would sit until its 24h timeout.
	switch scan.Status {
	case "complete":
		return nil
	case "failed":
		return fmt.Errorf("scan %d already failed", scanID)
	case "canceled":
		return ErrScanCanceled
	}

	var phases []database.ScanPhase
	if err := pm.retryStore(ctx, scanID, "reading its phases", func() (gerr error) {
		phases, gerr = pm.scanStore.GetPhases(scanID)
		return gerr
	}); err != nil {
		if ctx.Err() != nil {
			// Canceled or shut down during the retries: that is not a failed
			// scan. Nothing is attached yet, so end it the way waitForScan
			// ends an attached one.
			if !lifecycle.IsShutdown(ctx) {
				if cerr := pm.CancelScan(scanID); cerr != nil {
					plog.Warn("scan %d: cancel on context done failed: %v", scanID, cerr)
				}
			}
			return ctx.Err()
		}
		err = fmt.Errorf("get phases for scan %d: %w", scanID, err)
		pm.abortScan(ctx, scanID, err)
		return err
	}
	fresh := true
	for _, p := range phases {
		if p.Status != "pending" {
			fresh = false
			break
		}
	}

	done := make(chan error, 1)
	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	pm.mu.Lock()
	if _, running := pm.dones[scanID]; running {
		pm.mu.Unlock()
		return fmt.Errorf("scan %d is already attached to a running operation", scanID)
	}
	pm.dones[scanID] = done
	pm.addCancelLocked(scanID, cancel)
	if pm.scanCtxs == nil {
		pm.scanCtxs = make(map[int]context.Context)
	}
	pm.scanCtxs[scanID] = scanCtx
	pm.sinks[scanID] = sink
	pm.mu.Unlock()

	if fresh {
		if err := pm.retryStore(scanCtx, scanID, "marking it scanning", func() error {
			return pm.scanStore.UpdateScanStatus(scanID, "scanning")
		}); err != nil {
			if scanCtx.Err() != nil {
				return pm.waitForScan(ctx, scanID, scan.Mode, done) // canceled: as for drive below
			}
			err = fmt.Errorf("update scan status: %w", err)
			pm.abortScan(ctx, scanID, err)
			return err
		}
		pm.report(scanID, 0, 100, "Starting AI scan pipeline...")
	} else {
		plog.Info("scan %d: resuming from persisted phase state", scanID)
		pm.report(scanID, 0, 100, "Resuming AI scan from its last persisted state")
	}

	// resumed: the scan ran before (its status left "pending"). A pending
	// batch phase of a resumed scan may already own a batch — before this
	// build a phase stayed "pending" until its batch id was recorded — so drive
	// looks it up before submitting — unless the phase carries
	// submitLedgerArtifact and so proves it never reached SubmitBatch.
	resumed := scan.Status != "pending"
	if err := pm.retryStore(scanCtx, scanID, "starting its phases", func() error {
		return pm.drive(scanCtx, scanID, scan.Mode, resumed)
	}); err != nil {
		if scanCtx.Err() != nil {
			// The scan was canceled (CancelScan, which marks it canceled and
			// delivers the outcome) or its op's context ended while the start
			// was being retried. Aborting would race CancelScan and could mark
			// a canceled scan failed; waitForScan settles both cases the way a
			// running scan's are settled.
			return pm.waitForScan(ctx, scanID, scan.Mode, done)
		}
		pm.abortScan(ctx, scanID, err)
		return err
	}
	return pm.waitForScan(ctx, scanID, scan.Mode, done)
}

// drive launches whatever each phase of a scan still needs, judged from its
// persisted row alone. It is the resume, and a fresh start is the case where
// every phase is pending:
//
//   - pending / processing source phase: (re)run it. A realtime full_scan
//     continues from the chunks it already persisted; nothing is re-requested.
//   - submitting: the process died inside SubmitBatch. Re-attach by metadata,
//     or fail visibly — never blindly re-submit a batch that may exist.
//   - submitted: the provider holds it; the collector (heartbeat or poller) finishes it.
//   - complete: make sure its enrichment ran, and cross-validation after both.
//
// Every phase function claims its phase and re-checks the row before doing
// work (beginPhase), so drive racing OnPhaseComplete cannot run a phase twice.
//
// drive returns an error only BEFORE it launches anything: every read and write
// that can fail (the phase rows, the author list, the "submitting" marks of a
// resumed batch scan) happens first, and the launches after cannot fail. So a
// failed drive left nothing running and can simply be run again (RunScan does,
// through retryStore), with no phase launched twice. A resumed batch scan that
// failed between two "submitting" marks re-reads the marked phase as
// submitting, which settles it the same way (resolveSubmitting).
func (pm *PipelineManager) drive(ctx context.Context, scanID int, mode string, resumed bool) error {
	phases, err := pm.scanStore.GetPhases(scanID)
	if err != nil {
		return fmt.Errorf("get phases for scan %d: %w", scanID, err)
	}
	byType := make(map[string]database.ScanPhase, len(phases))
	for _, p := range phases {
		byType[p.PhaseType] = p
	}

	// What each source phase needs, decided from its row.
	type sourceStep int
	const (
		stepNone sourceStep = iota
		stepLaunch
		stepLookup // a resumed batch phase that may own a batch: mark, then look it up
		stepResolve
		stepEnrich
		stepEnriched
	)
	steps := make(map[string]sourceStep, len(sourcePhases))
	needAuthors := false
	for _, sp := range sourcePhases {
		p, ok := byType[sp.scan]
		if !ok {
			continue
		}
		switch p.Status {
		case "pending", "processing":
			if mode == "batch" && resumed && !pm.neverSubmitted(scanID, sp.scan) {
				// Possibly a pre-nonce batch whose id was never recorded
				// (F4). Settle it like any ambiguous submit: look it up,
				// submit only on a confirmed absence past the grace.
				//
				// A phase that provably never reached SubmitBatch skips
				// this and is launched below. Treating it as ambiguous
				// cost a lookup and up to submitGrace of waiting — for a
				// phase that may have had nothing to submit at all.
				steps[sp.scan] = stepLookup
				continue
			}
			steps[sp.scan] = stepLaunch
			needAuthors = true
		case "submitting":
			steps[sp.scan] = stepResolve
		case "complete":
			e, ok := byType[sp.enrich]
			switch {
			case ok && e.Status == "complete":
				steps[sp.scan] = stepEnriched
			case !ok || !isTerminalPhase(e.Status):
				steps[sp.scan] = stepEnrich
			}
		}
	}

	// Everything that can fail, before anything is launched.
	var authors []database.Author
	if needAuthors {
		if authors, err = pm.mainStore.GetAllAuthors(); err != nil {
			return fmt.Errorf("get authors: %w", err)
		}
	}
	for _, sp := range sourcePhases {
		if steps[sp.scan] == stepLookup {
			if err := pm.scanStore.UpdatePhaseStatus(scanID, sp.scan, "submitting", ""); err != nil {
				return fmt.Errorf("mark %s submitting for lookup: %w", sp.scan, err)
			}
		}
	}

	// The launches. Nothing below returns an error.
	enrichDone := 0
	for _, sp := range sourcePhases {
		switch steps[sp.scan] {
		case stepLaunch:
			pm.launchSource(ctx, scanID, mode, sp.scan, authors)
		case stepLookup, stepResolve:
			pm.resolveSubmitting(ctx, scanID, sp.scan)
		case stepEnrich:
			go pm.runEnrichment(ctx, scanID, sp.scan, sp.enrich)
		case stepEnriched:
			enrichDone++
		}
	}

	if enrichDone == len(sourcePhases) {
		if cv, ok := byType["cross_validate"]; ok && cv.Status == "complete" {
			// Died between finishing cross-validation and marking the scan.
			pm.completeScan(scanID)
		} else {
			go pm.runCrossValidation(ctx, scanID)
		}
	}
	return nil
}

// storeRetryDelays are the waits between the attempts retryStore makes: four
// attempts over about twenty seconds (PipelineManager.retryDelays overrides it).
var storeRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second}

// retryStore runs fn, and again after each of storeRetryDelays while it fails,
// returning its last error. It stops waiting when ctx ends.
//
// RunScan's own store steps go through it before giving up on a scan: giving up
// is abortScan, which fails the scan and CANCELS ITS PAID BATCHES, so one
// transient local store error used to throw away batches the provider was already
// billing for. A retry is safe because each step is idempotent (a read, a status
// write, and drive, which fails only before it launches anything).
func (pm *PipelineManager) retryStore(ctx context.Context, scanID int, what string, fn func() error) error {
	delays := storeRetryDelays
	if pm.retryDelays != nil {
		delays = pm.retryDelays
	}
	err := fn()
	for _, wait := range delays {
		if err == nil {
			return nil
		}
		plog.Warn("scan %d: %s failed; trying again in %s before giving the scan up: %v", scanID, what, wait, err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
		err = fn()
	}
	return err
}

// launchSource starts one source phase in the scan's mode.
func (pm *PipelineManager) launchSource(ctx context.Context, scanID int, mode, phaseType string, authors []database.Author) {
	switch {
	case mode == "batch" && phaseType == "groups_scan":
		go pm.runGroupsScanBatch(ctx, scanID, authors)
	case mode == "batch":
		go pm.runFullScanBatch(ctx, scanID, authors)
	case phaseType == "groups_scan":
		go pm.runGroupsScanRealtime(ctx, scanID, authors)
	default:
		go pm.runFullScanRealtime(ctx, scanID, authors)
	}
}

// resolveSubmitting settles a batch phase left "submitting": its row was
// written before SubmitBatch, and SubmitBatch either never returned (the
// process died) or returned an error that does not prove the provider rejected it.
//
//   - found by owner: record its id; the collector finishes it.
//   - confirmed absent: no batch reached the provider, so submitting now is the only
//     submission (bounded by maxSubmitAttempts).
//   - inconclusive lookup: leave it "submitting"; the next heartbeat or poll
//     looks again. Failing here would orphan a batch the provider may be billing.
func (pm *PipelineManager) resolveSubmitting(ctx context.Context, scanID int, phaseType string) {
	// Hold the phase claim across the lookup AND the resubmit. Two resolvers
	// (the heartbeat and the batch apply task) otherwise both read
	// "absent" — one from a stale listing — and both pay for a batch.
	if !pm.beginPhase(scanID, phaseType) {
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			pm.endPhase(scanID, phaseType)
		}
	}()
	if p, err := pm.scanStore.GetPhase(scanID, phaseType); err != nil || p == nil || p.Status != "submitting" {
		return // settled meanwhile
	}

	batchID, found, err := pm.findScanBatch(ctx, scanID, phaseType)
	switch {
	case err != nil:
		plog.Warn("scan %d: %s is mid-submit and its batch lookup was inconclusive; will look again: %v", scanID, phaseType, err)
	case found:
		plog.Info("scan %d: re-attaching %s to batch %s found by owner", scanID, phaseType, batchID)
		pm.recordBatch(scanID, phaseType, batchID)
	default:
		// "Not in the listing" proves absence only once submitGrace has
		// passed since the last SubmitBatch attempt: an accepted batch whose
		// response was lost may not be listed yet.
		if since := pm.clock().Sub(pm.lastSubmitAt(scanID, phaseType)); since < submitGrace {
			plog.Info("scan %d: %s batch not listed %s after the last submit; waiting out the %s grace", scanID, phaseType, since.Round(time.Second), submitGrace)
			return
		}
		if n := pm.attempts(scanID, phaseType, "submit_attempts"); n >= maxSubmitAttempts {
			pm.failPhase(scanID, phaseType, fmt.Errorf("batch create failed %d times with no batch reaching the provider", n))
			return
		}
		authors, err := pm.mainStore.GetAllAuthors()
		if err != nil {
			plog.Warn("scan %d: cannot resubmit %s yet: %v", scanID, phaseType, err)
			return
		}
		plog.Info("scan %d: confirmed no batch exists for %s; submitting it now", scanID, phaseType)
		handedOff = true // the submit goroutine now owns the claim
		go func() {
			defer pm.endPhase(scanID, phaseType)
			pm.submitSourceClaimed(ctx, scanID, phaseType, authors, false)
		}()
	}
}

// lastSubmitAtArtifact records when a phase last called SubmitBatch.
const lastSubmitAtArtifact = "last_submit_at"

// lastSubmitAt is when the phase last attempted SubmitBatch: the persisted
// artifact, else the phase's start, else the scan's creation (a pre-PR phase
// that never recorded either).
func (pm *PipelineManager) lastSubmitAt(scanID int, phaseType string) time.Time {
	if arts, err := pm.scanStore.GetPhaseArtifacts(scanID, phaseType); err == nil {
		var t time.Time
		if raw, ok := arts[lastSubmitAtArtifact]; ok && json.Unmarshal(raw, &t) == nil && !t.IsZero() {
			return t
		}
	}
	if p, err := pm.scanStore.GetPhase(scanID, phaseType); err == nil && p != nil && p.StartedAt != nil {
		return *p.StartedAt
	}
	if scan, err := pm.scanStore.GetScan(scanID); err == nil && scan != nil {
		return scan.CreatedAt
	}
	return pm.clock() // unknown: assume just now, i.e. wait the grace
}

// scanBatchOwner names the scan phase that owns a batch. The phase row learns
// its job ID only after the submit returns; if the process dies in between,
// the owner in the job's payload is the only link from the paid batch back to
// its phase (FindScanBatch, and the apply, which completes the phase from the
// payload). The nonce (the scan's creation time) keeps a reused scan ID from
// matching.
func scanBatchOwner(scan *database.Scan, phaseType string) aicall.ScanBatchOwner {
	return aicall.ScanBatchOwner{ScanID: scan.ID, Phase: phaseType, Nonce: strconv.FormatInt(scan.CreatedAt.UnixNano(), 10)}
}

// findScanBatch looks up a phase's unsettled batch job by its owner.
// errBatchLookup: inconclusive.
func (pm *PipelineManager) findScanBatch(ctx context.Context, scanID int, phaseType string) (string, bool, error) {
	scan, err := pm.scanStore.GetScan(scanID)
	if err != nil || scan == nil {
		return "", false, fmt.Errorf("%w: read scan %d: %v", errBatchLookup, scanID, err)
	}
	batchID, found, err := pm.parser.FindScanBatch(ctx, scanBatchOwner(scan, phaseType))
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", errBatchLookup, err)
	}
	return batchID, found, nil
}

// attempts reads a phase's persisted attempt counter.
func (pm *PipelineManager) attempts(scanID int, phaseType, name string) int {
	arts, err := pm.scanStore.GetPhaseArtifacts(scanID, phaseType)
	if err != nil {
		return 0
	}
	var n int
	_ = json.Unmarshal(arts[name], &n)
	return n
}

// bumpAttempts increments and persists a phase's attempt counter.
func (pm *PipelineManager) bumpAttempts(scanID int, phaseType, name string) int {
	n := pm.attempts(scanID, phaseType, name) + 1
	raw, _ := json.Marshal(n)
	if err := pm.scanStore.SavePhaseArtifact(scanID, phaseType, name, raw); err != nil {
		plog.Warn("scan %d: persist %s for %s: %v", scanID, name, phaseType, err)
	}
	return n
}

// abandonedForShutdown reports whether ctx ended because the server is
// shutting down. A phase that sees it must return WITHOUT writing a terminal
// state: the op resumes after the restart and drive continues the phase from
// what is persisted. Failing it would throw that work away.
func abandonedForShutdown(ctx context.Context, scanID int, phaseType string) bool {
	if !lifecycle.IsShutdown(ctx) {
		return false
	}
	plog.Info("scan %d: %s interrupted by server shutdown; it resumes after the restart", scanID, phaseType)
	return true
}

// beginPhase claims a phase for this process and reports whether the caller
// should run it. It returns false when another goroutine here already holds
// the phase, or when the persisted row is already terminal — the second is what
// makes a repeated trigger (both enrichments finishing at once, a completed
// batch dispatched by two pollers, drive racing OnPhaseComplete) a no-op
// instead of a second paid call and a second set of results. A true return
// must be paired with endPhase.
func (pm *PipelineManager) beginPhase(scanID int, phaseType string) bool {
	key := fmt.Sprintf("%d:%s", scanID, phaseType)
	pm.mu.Lock()
	if pm.running == nil {
		pm.running = make(map[string]bool)
	}
	if pm.running[key] {
		pm.mu.Unlock()
		return false
	}
	pm.running[key] = true
	pm.mu.Unlock()

	if p, err := pm.scanStore.GetPhase(scanID, phaseType); err == nil && p != nil && isTerminalPhase(p.Status) {
		pm.endPhase(scanID, phaseType)
		return false
	}
	// A scan an operator canceled (or that failed or finished) takes no more
	// phase work, from any caller — including work the batch poller starts.
	if scan, err := pm.scanStore.GetScan(scanID); err == nil && scan != nil && isTerminalScan(scan.Status) {
		pm.endPhase(scanID, phaseType)
		return false
	}
	return true
}

// endPhase releases a claim taken by beginPhase.
func (pm *PipelineManager) endPhase(scanID int, phaseType string) {
	pm.mu.Lock()
	delete(pm.running, fmt.Sprintf("%d:%s", scanID, phaseType))
	pm.mu.Unlock()
}

// phaseClaimed reports whether a goroutine in this process holds a phase.
func (pm *PipelineManager) phaseClaimed(scanID int, phaseType string) bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.running[fmt.Sprintf("%d:%s", scanID, phaseType)]
}

// waitForScan blocks until the scan reaches a terminal state, the operation's
// context is canceled, and heartbeats progress in the meantime so the registry
// watchdog does not mistake a legitimately quiet batch wait for a stuck op.
//
// For a batch scan each heartbeat also polls the scan's own batches. The
// batch poller's author_review / author_dedup handlers collect them too, but
// only for a batch that is "completed" AND in the first page of the project's
// batch listing; a failed or expired batch, or one pushed off that page by
// other traffic, is only ever seen here.
func (pm *PipelineManager) waitForScan(ctx context.Context, scanID int, mode string, done <-chan error) error {
	interval := heartbeatInterval
	if pm.heartbeat > 0 {
		interval = pm.heartbeat
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case err := <-done:
			return err

		case <-ctx.Done():
			// A server restart is not a cancel. The registry cancels every
			// running op on shutdown with lifecycle.ErrShutdown as the cause;
			// this op is ResumeRestart, so leave the batches running and the
			// phases where they are for the resumed run to pick up.
			if lifecycle.IsShutdown(ctx) {
				plog.Info("scan %d: server shutting down; leaving the scan to resume after the restart", scanID)
				pm.detachScan(scanID)
				return ctx.Err()
			}
			// Operator cancel or timeout: route through CancelScan, not a bare
			// context cancel. A submitted batch is held by the provider and keeps
			// costing money until the batch job itself is canceled, which only
			// CancelScan does.
			if cerr := pm.CancelScan(scanID); cerr != nil {
				slog.Warn("[AI Pipeline] cancel on context done failed", "scanID", scanID, "err", cerr)
			}
			return ctx.Err()

		case <-ticker.C:
			// The poll runs OFF this loop: it can take minutes (a long batch
			// listing, a download and its whole apply), and this loop must keep
			// reporting progress — the registry watchdog cancels an op silent
			// past ProgressTimeout, and that cancel would cancel the paid
			// batches — and keep servicing ctx.Done and done. Single-flight:
			// a tick that finds the previous poll still running skips it.
			if mode == "batch" {
				pm.pollAsync(ctx, scanID)
			}
			phases, err := pm.scanStore.GetPhases(scanID)
			if err != nil {
				continue
			}
			complete := 0
			for _, p := range phases {
				if p.Status == "complete" {
					complete++
				}
			}
			pm.report(scanID, phaseProgressPct(complete), 100, "AI scan in progress")
		}
	}
}

// pollAsync runs pollScanBatches for one scan in the background, at most one
// at a time per scan.
func (pm *PipelineManager) pollAsync(ctx context.Context, scanID int) {
	pm.mu.Lock()
	if pm.polling == nil {
		pm.polling = make(map[int]bool)
	}
	if pm.polling[scanID] {
		pm.mu.Unlock()
		return
	}
	pm.polling[scanID] = true
	pm.mu.Unlock()
	go func() {
		defer func() {
			pm.mu.Lock()
			delete(pm.polling, scanID)
			pm.mu.Unlock()
		}()
		pm.pollScanBatches(ctx, scanID)
	}()
}

// phaseProgressPct maps completed phase count to a percentage, capped below 100
// so the bar never claims completion before the scan actually finishes.
func phaseProgressPct(completed int) int {
	pct := min(completed*20, 90)
	return pct
}

// OnPhaseComplete is called when a phase finishes. Updates operation progress and triggers next phases.
func (pm *PipelineManager) OnPhaseComplete(ctx context.Context, scanID int, completedPhase string) {
	phases, err := pm.scanStore.GetPhases(scanID)
	if err != nil {
		slog.Error("[AI Pipeline] Error getting phases for scan", "scanID", scanID, "err", err)
		return
	}
	phaseStates := map[string]string{}
	completedCount := 0
	for _, p := range phases {
		phaseStates[p.PhaseType] = p.Status
		if p.Status == "complete" {
			completedCount++
		}
	}

	// Report progress (rough: each phase ~20% of total pipeline). A no-op when
	// no operation is attached.
	pm.report(scanID, phaseProgressPct(completedCount), 100,
		fmt.Sprintf("Phase %s complete", completedPhase))

	next := pm.nextPhases(completedPhase, "complete", phaseStates)
	for _, phaseType := range next {
		switch phaseType {
		case "groups_enrich":
			go pm.runEnrichment(ctx, scanID, "groups_scan", "groups_enrich")
		case "full_enrich":
			go pm.runEnrichment(ctx, scanID, "full_scan", "full_enrich")
		case "cross_validate":
			go pm.runCrossValidation(ctx, scanID)
		}
	}
}

// failPhase marks a phase and the overall scan as failed, and updates the operation record.
func (pm *PipelineManager) failPhase(scanID int, phaseType string, err error) {
	slog.Info("[AI Pipeline] Scan failed", "scanID", scanID, "phaseType", phaseType, "err", err)
	if updateErr := pm.scanStore.UpdatePhaseStatus(scanID, phaseType, "failed", ""); updateErr != nil {
		slog.Error("[AI Pipeline] Scan error updating status", "scanID", scanID, "phaseType", phaseType, "updateErr", updateErr)
	}
	if updateErr := pm.scanStore.UpdateScanStatus(scanID, "failed"); updateErr != nil {
		slog.Error("[AI Pipeline] Scan error updating scan status", "scanID", scanID, "updateErr", updateErr)
	}

	// Close out the sibling phases too. A sibling left "submitted" would keep
	// a paid batch running for a scan that can never use it, and the batch apply task
	// would report that batch "not yet collected" on every poller tick.
	if phases, err := pm.scanStore.GetPhases(scanID); err == nil {
		for _, p := range phases {
			if p.PhaseType != phaseType && !isTerminalPhase(p.Status) {
				_ = pm.scanStore.UpdatePhaseStatus(scanID, p.PhaseType, "failed", "")
			}
		}
		go pm.cancelPhaseBatches(scanID, phases)
	}

	// Carry the failure to the waiting operation. finishScan drops the cancel
	// func, and its delete-under-mutex guard means only the FIRST failing phase
	// decides the op's outcome — groups_scan and full_scan run concurrently, so
	// a second failure arriving here is normal and must not double-send.
	pm.finishScan(scanID, fmt.Errorf("phase %s: %w", phaseType, err))
}

// buildGroupsInput builds AuthorDedupInput from heuristic groups, replicating the logic from server.go.
func (pm *PipelineManager) buildGroupsInput(authors []database.Author) ([]aitypes.AuthorDedupInput, []dedup.AuthorDedupGroup, error) {
	bookCounts, err := pm.mainStore.GetAllAuthorBookCounts()
	if err != nil {
		return nil, nil, fmt.Errorf("get book counts: %w", err)
	}
	bookCountFn := func(authorID int) int { return bookCounts[authorID] }

	groups := dedup.FindDuplicateAuthors(authors, 0.9, bookCountFn)

	var inputs []aitypes.AuthorDedupInput
	for i, group := range groups {
		var variantNames []string
		for _, v := range group.Variants {
			variantNames = append(variantNames, v.Name)
		}
		var sampleTitles []string
		if group.Canonical.ID > 0 {
			books, bErr := pm.mainStore.GetBooksByAuthorIDWithRoleCore(group.Canonical.ID)
			if bErr == nil {
				for j, b := range books {
					if j >= 3 {
						break
					}
					sampleTitles = append(sampleTitles, b.Title)
				}
			}
		}
		inputs = append(inputs, aitypes.AuthorDedupInput{
			Index:         i,
			CanonicalName: group.Canonical.Name,
			VariantNames:  variantNames,
			BookCount:     group.BookCount,
			SampleTitles:  sampleTitles,
		})
	}

	return inputs, groups, nil
}

// buildFullInput builds AuthorDiscoveryInput from all authors, replicating the logic from server.go.
func (pm *PipelineManager) buildFullInput(authors []database.Author) []aitypes.AuthorDiscoveryInput {
	var inputs []aitypes.AuthorDiscoveryInput
	for _, author := range authors {
		var sampleTitles []string
		books, err := pm.mainStore.GetBooksByAuthorIDWithRoleCore(author.ID)
		if err == nil {
			for j, b := range books {
				if j >= 3 {
					break
				}
				sampleTitles = append(sampleTitles, b.Title)
			}
		}
		inputs = append(inputs, aitypes.AuthorDiscoveryInput{
			ID:           author.ID,
			Name:         author.Name,
			BookCount:    len(books),
			SampleTitles: sampleTitles,
		})
	}
	return inputs
}

// rolesWithFlags is the stored Roles of a suggestion: the structured roles the
// model returned, with the deprecated is_narrator / is_publisher id lists folded
// in when the roles do not carry ids themselves.
//
// The batch prompts (ai/openai_batch.go) ask ONLY for is_narrator and
// is_publisher, so for every batch and nightly scan those lists are the whole
// of the model's "this one is a narrator" answer. The converters used to drop
// them, and a flagged narrator was then merged into the keep author as if it
// were a name variant. In a full scan the ids are author ids; in a groups scan
// they are positions in the group, which the apply refuses (planScanMerge).
func rolesWithFlags(roles *aitypes.SuggestionRoles, narrators, publishers []int) json.RawMessage {
	if roles == nil && len(narrators) == 0 && len(publishers) == 0 {
		return nil
	}
	var out aitypes.SuggestionRoles
	if roles != nil {
		out = *roles
	}
	fold := func(role **aitypes.SuggestionRole, ids []int) {
		if len(ids) == 0 || (*role != nil && len((*role).IDs) > 0) {
			return
		}
		var r aitypes.SuggestionRole
		if *role != nil {
			r = **role
		}
		r.IDs = append([]int(nil), ids...)
		*role = &r
	}
	fold(&out.Narrator, narrators)
	fold(&out.Publisher, publishers)
	raw, _ := json.Marshal(out)
	return raw
}

// groupsSuggestionsToScanSuggestions converts AI groups suggestions to normalized ScanSuggestions.
func groupsSuggestionsToScanSuggestions(suggestions []aitypes.AuthorDedupSuggestion, groupIDs [][]int) []database.ScanSuggestion {
	var result []database.ScanSuggestion
	for _, s := range suggestions {
		// Normalize initials formatting
		canonicalName := dedup.NormalizeAuthorName(s.CanonicalName)

		// Author IDs of the group the model was asked about
		var authorIDs []int
		if s.GroupIndex >= 0 && s.GroupIndex < len(groupIDs) {
			authorIDs = append(authorIDs, groupIDs[s.GroupIndex]...)
		}

		rolesJSON := rolesWithFlags(s.Roles, s.IsNarrator, s.IsPublisher)

		sug := database.ScanSuggestion{
			Action:        s.Action,
			CanonicalName: canonicalName,
			Reason:        s.Reason,
			Confidence:    s.Confidence,
			AuthorIDs:     authorIDs,
			GroupIndex:    s.GroupIndex,
			Roles:         rolesJSON,
			Source:        "groups_scan",
		}
		// The group's first id is the heuristic canonical (groupAuthorIDs).
		if s.Action == "merge" {
			sug.KeepID = groupsKeepID(sug)
		}
		result = append(result, sug)
	}
	return result
}

// fullSuggestionsToScanSuggestions converts AI full/discovery suggestions to normalized ScanSuggestions.
func fullSuggestionsToScanSuggestions(suggestions []aitypes.AuthorDiscoverySuggestion) []database.ScanSuggestion {
	var result []database.ScanSuggestion
	for _, s := range suggestions {
		canonicalName := dedup.NormalizeAuthorName(s.CanonicalName)

		rolesJSON := rolesWithFlags(s.Roles, s.IsNarrator, s.IsPublisher)

		result = append(result, database.ScanSuggestion{
			Action:        s.Action,
			CanonicalName: canonicalName,
			Reason:        s.Reason,
			Confidence:    s.Confidence,
			AuthorIDs:     s.AuthorIDs,
			Roles:         rolesJSON,
			Source:        "full_scan",
		})
	}
	return result
}

// fullSuggestionsWithKeep converts a full scan's answers and fills in each merge
// row's KeepID. A failed author read is not fatal: the rows keep KeepID 0 and the
// read path (EnsureKeepIDs) fills them in later, with the same function.
func (pm *PipelineManager) fullSuggestionsWithKeep(scanID int, discoveries []aitypes.AuthorDiscoverySuggestion) []database.ScanSuggestion {
	sugs := fullSuggestionsToScanSuggestions(discoveries)
	if err := AssignKeepIDs(pm.mainStore, sugs); err != nil {
		plog.Warn("scan %d: could not choose a keep author for every full-scan merge; they are filled in when the results are read: %v", scanID, err)
	}
	return sugs
}

// Phase implementations

// groupAuthorIDsArtifact names the persisted group -> author-id map a groups
// phase was built from. The model answers with a group_index, so the answer
// can only be mapped back to authors through the grouping it was ASKED about;
// a batch that completes hours later must not be decoded against a grouping
// rebuilt from whatever the author table holds by then.
const groupAuthorIDsArtifact = "group_author_ids"

// chunkArtifact names one finished realtime full_scan chunk.
func chunkArtifact(i int) string { return fmt.Sprintf("chunk:%06d", i) }

// groupAuthorIDs flattens heuristic groups to the author ids of each, in order.
func groupAuthorIDs(groups []dedup.AuthorDedupGroup) [][]int {
	out := make([][]int, len(groups))
	for i, g := range groups {
		ids := []int{g.Canonical.ID}
		for _, v := range g.Variants {
			ids = append(ids, v.ID)
		}
		out[i] = ids
	}
	return out
}

// saveGroupAuthorIDs persists the grouping a groups phase is about to ask about.
func (pm *PipelineManager) saveGroupAuthorIDs(scanID int, groups []dedup.AuthorDedupGroup) error {
	raw, err := json.Marshal(groupAuthorIDs(groups))
	if err != nil {
		return fmt.Errorf("marshal group author ids: %w", err)
	}
	return pm.scanStore.SavePhaseArtifact(scanID, "groups_scan", groupAuthorIDsArtifact, raw)
}

// completeEmptySource finishes a source phase that has nothing to send.
func (pm *PipelineManager) completeEmptySource(ctx context.Context, scanID int, phaseType string) {
	emptySuggestions, _ := json.Marshal([]database.ScanSuggestion{})
	if err := pm.scanStore.SavePhaseData(scanID, phaseType, nil, nil, emptySuggestions); err != nil {
		pm.failPhase(scanID, phaseType, fmt.Errorf("save phase data: %w", err))
		return
	}
	if err := pm.scanStore.UpdatePhaseStatus(scanID, phaseType, "complete", ""); err != nil {
		pm.failPhase(scanID, phaseType, fmt.Errorf("mark %s complete: %w", phaseType, err))
		return
	}
	pm.OnPhaseComplete(ctx, scanID, phaseType)
}

// finishSource persists a source phase's results, marks it complete and
// triggers what follows.
func (pm *PipelineManager) finishSource(ctx context.Context, scanID int, phaseType string, input json.RawMessage, output any, suggestions []database.ScanSuggestion) {
	outputJSON, _ := json.Marshal(output)
	suggestionsJSON, _ := json.Marshal(suggestions)
	if err := pm.scanStore.SavePhaseData(scanID, phaseType, input, outputJSON, suggestionsJSON); err != nil {
		pm.failPhase(scanID, phaseType, fmt.Errorf("save phase data: %w", err))
		return
	}
	plog.Info("scan %d: %s complete with %d suggestions", scanID, phaseType, len(suggestions))
	if err := pm.scanStore.UpdatePhaseStatus(scanID, phaseType, "complete", ""); err != nil {
		pm.failPhase(scanID, phaseType, fmt.Errorf("mark %s complete: %w", phaseType, err))
		return
	}
	pm.OnPhaseComplete(ctx, scanID, phaseType)
}

func (pm *PipelineManager) runGroupsScanRealtime(ctx context.Context, scanID int, authors []database.Author) {
	if !pm.beginPhase(scanID, "groups_scan") {
		return
	}
	defer pm.endPhase(scanID, "groups_scan")
	plog.Info("scan %d: starting groups scan (realtime)", scanID)
	if err := pm.scanStore.UpdatePhaseStatus(scanID, "groups_scan", "processing", ""); err != nil {
		pm.failPhase(scanID, "groups_scan", fmt.Errorf("mark processing: %w", err))
		return
	}

	inputs, groups, err := pm.buildGroupsInput(authors)
	if err != nil {
		pm.failPhase(scanID, "groups_scan", err)
		return
	}
	if len(inputs) == 0 {
		plog.Info("scan %d: no duplicate groups found, skipping groups scan", scanID)
		pm.completeEmptySource(ctx, scanID, "groups_scan")
		return
	}

	inputJSON, _ := json.Marshal(inputs)
	if err := pm.scanStore.SavePhaseData(scanID, "groups_scan", inputJSON, nil, nil); err != nil {
		pm.failPhase(scanID, "groups_scan", fmt.Errorf("save phase input: %w", err))
		return
	}

	// One LLM call: a restart during it re-runs it. There is no partial result
	// to keep.
	suggestions, err := pm.parser.ReviewAuthorDuplicates(ctx, inputs)
	if err != nil {
		if abandonedForShutdown(ctx, scanID, "groups_scan") {
			return
		}
		pm.failPhase(scanID, "groups_scan", fmt.Errorf("AI review failed: %w", err))
		return
	}
	pm.finishSource(ctx, scanID, "groups_scan", inputJSON, suggestions,
		groupsSuggestionsToScanSuggestions(suggestions, groupAuthorIDs(groups)))
}

// fullScanInputs returns the inputs a full_scan run must use. A phase resumed
// after a restart reuses the input it persisted before its first LLM call, NOT
// a rebuild from the live author table: chunk k of a rebuilt list is a
// different set of authors once anything was added or merged, and the chunks
// already finished would then no longer line up with the ones still to run.
func (pm *PipelineManager) fullScanInputs(scanID int, authors []database.Author) ([]aitypes.AuthorDiscoveryInput, json.RawMessage, error) {
	if p, err := pm.scanStore.GetPhase(scanID, "full_scan"); err == nil && p != nil && len(p.InputData) > 0 {
		var inputs []aitypes.AuthorDiscoveryInput
		if err := json.Unmarshal(p.InputData, &inputs); err == nil && len(inputs) > 0 {
			return inputs, p.InputData, nil
		}
	}
	inputs := pm.buildFullInput(authors)
	if len(inputs) == 0 {
		return nil, nil, nil
	}
	inputJSON, _ := json.Marshal(inputs)
	if err := pm.scanStore.SavePhaseData(scanID, "full_scan", inputJSON, nil, nil); err != nil {
		return nil, nil, fmt.Errorf("save phase input: %w", err)
	}
	return inputs, inputJSON, nil
}

// runFullScanRealtime sends the author list in chunks and persists each
// chunk's answer the moment it returns. A run resumed after a restart skips
// every chunk already persisted, so a crash costs at most the one chunk that
// was in flight — before this, finished chunks lived only in memory until the
// whole phase ended and a restart discarded all of them.
func (pm *PipelineManager) runFullScanRealtime(ctx context.Context, scanID int, authors []database.Author) {
	if !pm.beginPhase(scanID, "full_scan") {
		return
	}
	defer pm.endPhase(scanID, "full_scan")
	plog.Info("scan %d: starting full scan (realtime)", scanID)
	if err := pm.scanStore.UpdatePhaseStatus(scanID, "full_scan", "processing", ""); err != nil {
		pm.failPhase(scanID, "full_scan", fmt.Errorf("mark processing: %w", err))
		return
	}

	inputs, inputJSON, err := pm.fullScanInputs(scanID, authors)
	if err != nil {
		pm.failPhase(scanID, "full_scan", err)
		return
	}
	if len(inputs) == 0 {
		plog.Info("scan %d: no authors found, skipping full scan", scanID)
		pm.completeEmptySource(ctx, scanID, "full_scan")
		return
	}

	finished, err := pm.scanStore.GetPhaseArtifacts(scanID, "full_scan")
	if err != nil {
		pm.failPhase(scanID, "full_scan", fmt.Errorf("load finished chunks: %w", err))
		return
	}

	chunkSize := fullScanChunkSize
	var allDiscoveries []aitypes.AuthorDiscoverySuggestion
	resumed := 0
	for i, start := 0, 0; start < len(inputs); i, start = i+1, start+chunkSize {
		end := min(start+chunkSize, len(inputs))
		name := chunkArtifact(i)

		if raw, ok := finished[name]; ok {
			var saved []aitypes.AuthorDiscoverySuggestion
			if err := json.Unmarshal(raw, &saved); err == nil {
				allDiscoveries = append(allDiscoveries, saved...)
				resumed++
				continue
			}
			plog.Warn("scan %d: persisted %s is unreadable; requesting it again", scanID, name)
		}

		discoveries, err := pm.parser.DiscoverAuthorDuplicates(ctx, inputs[start:end])
		if err != nil {
			if abandonedForShutdown(ctx, scanID, "full_scan") {
				return
			}
			pm.failPhase(scanID, "full_scan", fmt.Errorf("AI discovery failed (chunk %d-%d): %w", start, end, err))
			return
		}
		raw, _ := json.Marshal(discoveries)
		if err := pm.scanStore.SavePhaseArtifact(scanID, "full_scan", name, raw); err != nil {
			// The answer is still in hand, so this run loses nothing; only a
			// restart before the phase ends would have to ask for it again.
			plog.Warn("scan %d: could not persist %s, a restart would re-request it: %v", scanID, name, err)
		}
		allDiscoveries = append(allDiscoveries, discoveries...)
	}
	if resumed > 0 {
		plog.Info("scan %d: full scan reused %d persisted chunks", scanID, resumed)
	}

	pm.finishSource(ctx, scanID, "full_scan", inputJSON, allDiscoveries,
		pm.fullSuggestionsWithKeep(scanID, allDiscoveries))
}

// submitBatch records "submitting" BEFORE SubmitBatch, then the batch id
// after. The pre-submit write is what makes a crash inside SubmitBatch
// recoverable: without it the phase still reads "pending" after a restart and
// the resume launches — and pays for — a second batch. With it, the phase is
// settled by resolveSubmitting, which looks the batch up by its owner metadata.
//
// A SubmitBatch ERROR is handled the same way, not as a failure: a timeout or
// reset connection does not prove the provider rejected the request, and failing the
// phase there would orphan a batch it may already be billing.
func (pm *PipelineManager) submitBatch(scanID int, phaseType string, create func(owner aicall.ScanBatchOwner) (string, error)) {
	scan, err := pm.scanStore.GetScan(scanID)
	if err != nil || scan == nil {
		pm.failPhase(scanID, phaseType, fmt.Errorf("read scan for batch owner: %v", err))
		return
	}
	if err := pm.scanStore.UpdatePhaseStatus(scanID, phaseType, "submitting", ""); err != nil {
		// Never create a batch this process could not account for after a crash.
		pm.failPhase(scanID, phaseType, fmt.Errorf("mark submitting: %w", err))
		return
	}
	// When this attempt happened is what resolveSubmitting measures its grace
	// from. Without it a failed create is indistinguishable from an old one,
	// so no create is made unless it is recorded.
	stamp, _ := json.Marshal(pm.clock())
	if err := pm.scanStore.SavePhaseArtifact(scanID, phaseType, lastSubmitAtArtifact, stamp); err != nil {
		plog.Warn("scan %d: could not record the submit time for %s; not submitting yet: %v", scanID, phaseType, err)
		return
	}
	pm.bumpAttempts(scanID, phaseType, "submit_attempts")
	batchID, err := create(scanBatchOwner(scan, phaseType))
	switch {
	case err != nil && batchID != "" && errors.Is(err, coreai.ErrSubmitUnconfirmed):
		// The job is stored and the provider may hold the batch: the router's
		// poll settles it, so record it like any other.
		plog.Warn("scan %d: %s batch %s submit unconfirmed; the router's poll settles it: %v", scanID, phaseType, batchID, err)
	case err != nil:
		plog.Warn("scan %d: %s batch submit errored; left submitting for a lookup to settle: %v", scanID, phaseType, err)
		return
	}
	plog.Info("scan %d: %s batch submitted as %s", scanID, phaseType, batchID)
	pm.recordBatch(scanID, phaseType, batchID)
	// The collector (heartbeat or batch poller) finishes it.
}

// recordBatch attaches batchID to a phase that is still "submitting", by a
// compare-and-set in the store. If the phase or its scan was canceled or
// failed meanwhile (an operator cancel landing while SubmitBatch was in
// flight), the batch is NOT attached — a live paid batch on a dead scan would
// never be canceled or collected — and is canceled here instead. A store error
// leaves the row "submitting" for resolveSubmitting to settle by metadata.
func (pm *PipelineManager) recordBatch(scanID int, phaseType, batchID string) {
	ok, err := pm.scanStore.TransitionPhase(scanID, phaseType, []string{"submitting"}, "submitted", batchID)
	if err != nil {
		plog.Error("scan %d: could not record batch %s for %s (a lookup will re-attach it): %v", scanID, batchID, phaseType, err)
		return
	}
	if ok {
		return
	}
	plog.Warn("scan %d: %s is no longer submitting (canceled or failed); canceling its batch %s", scanID, phaseType, batchID)
	if err := pm.parser.CancelBatch(context.Background(), batchID); err != nil {
		plog.Error("scan %d: cancel orphaned batch %s: %v", scanID, batchID, err)
	}
}

// cancelPhaseBatches cancels every live the provider batch the given phase rows
// own: a recorded batch id on a "submitted" phase, or — for a "submitting"
// phase, whose id was never recorded — a batch found by owner metadata. A
// batch created after this runs is caught by recordBatch's compare-and-set,
// which sees the phase is no longer "submitting". Best effort: failures are
// logged, never returned.
func (pm *PipelineManager) cancelPhaseBatches(scanID int, phases []database.ScanPhase) {
	ctx := context.Background()
	for _, p := range phases {
		batchID := ""
		switch {
		case p.Status == "submitted" && p.BatchID != "":
			batchID = p.BatchID
		case p.Status == "submitting":
			id, found, err := pm.findScanBatch(ctx, scanID, p.PhaseType)
			if err != nil {
				plog.Warn("scan %d: cannot look up %s's batch to cancel it: %v", scanID, p.PhaseType, err)
				continue
			}
			if !found {
				continue
			}
			batchID = id
		default:
			continue
		}
		if err := pm.parser.CancelBatch(ctx, batchID); err != nil {
			plog.Warn("scan %d: cancel batch %s of %s: %v", scanID, batchID, p.PhaseType, err)
		} else {
			plog.Info("scan %d: canceled batch %s of %s", scanID, batchID, p.PhaseType)
		}
	}
}

func (pm *PipelineManager) runGroupsScanBatch(ctx context.Context, scanID int, authors []database.Author) {
	if !pm.beginPhase(scanID, "groups_scan") {
		return
	}
	defer pm.endPhase(scanID, "groups_scan")
	pm.submitSourceClaimed(ctx, scanID, "groups_scan", authors, true)
}

// submitSourceClaimed submits one batch source phase. The caller holds the
// phase claim. It submits only while the row is still unsubmitted — pending,
// or submitting with no batch id — because a claim alone does not stop a
// second submit: another resolver may have attached or submitted the batch
// between this caller deciding to submit and taking the claim.
//
// unattemptedOnly is set by the launch path (drive decided from a snapshot
// that the phase was pending and never submitted). Inside the claim that
// decision is re-checked: an earlier goroutine in this process may have marked
// the phase "submitting" and recorded a SubmitBatch attempt in between, and
// submitting again could pay for a batch the provider already accepted. Such a phase
// is left "submitting" for resolveSubmitting's lookup. resolveSubmitting
// itself passes false: it has already settled the ambiguity.
func (pm *PipelineManager) submitSourceClaimed(ctx context.Context, scanID int, phaseType string, authors []database.Author, unattemptedOnly bool) {
	p, err := pm.scanStore.GetPhase(scanID, phaseType)
	if err != nil || p == nil || p.BatchID != "" || (p.Status != "pending" && p.Status != "submitting") {
		return
	}
	// The recorded attempt is the whole test: a phase left "submitting" whose
	// lastSubmitAtArtifact write never landed made no SubmitBatch call either
	// (submitBatch returns when that write fails), so launching it is safe.
	// Status is deliberately NOT part of this — drive's launch case also
	// admits "processing", which a legacy batch phase can carry, and a status
	// test would turn that into a scan that silently runs nothing.
	if unattemptedOnly && pm.submitAttempted(scanID, phaseType) {
		plog.Info("scan %d: not launching %s: it is %s and has already attempted a submit", scanID, phaseType, p.Status)
		return
	}
	if phaseType == "groups_scan" {
		pm.submitGroupsBatch(ctx, scanID, authors)
	} else {
		pm.submitFullBatch(ctx, scanID, authors)
	}
}

func (pm *PipelineManager) submitGroupsBatch(ctx context.Context, scanID int, authors []database.Author) {
	plog.Info("scan %d: starting groups scan (batch)", scanID)

	inputs, groups, err := pm.buildGroupsInput(authors)
	if err != nil {
		pm.failPhase(scanID, "groups_scan", err)
		return
	}
	if len(inputs) == 0 {
		plog.Info("scan %d: no duplicate groups found, marking groups scan complete", scanID)
		pm.completeEmptySource(ctx, scanID, "groups_scan")
		return
	}

	inputJSON, _ := json.Marshal(inputs)
	if err := pm.scanStore.SavePhaseData(scanID, "groups_scan", inputJSON, nil, nil); err != nil {
		pm.failPhase(scanID, "groups_scan", fmt.Errorf("save phase input: %w", err))
		return
	}
	if err := pm.saveGroupAuthorIDs(scanID, groups); err != nil {
		pm.failPhase(scanID, "groups_scan", err)
		return
	}
	pm.submitBatch(scanID, "groups_scan", func(owner aicall.ScanBatchOwner) (string, error) {
		return pm.parser.SubmitScanGroupsReview(ctx, owner, inputs)
	})
}

func (pm *PipelineManager) runFullScanBatch(ctx context.Context, scanID int, authors []database.Author) {
	if !pm.beginPhase(scanID, "full_scan") {
		return
	}
	defer pm.endPhase(scanID, "full_scan")
	pm.submitSourceClaimed(ctx, scanID, "full_scan", authors, true)
}

func (pm *PipelineManager) submitFullBatch(ctx context.Context, scanID int, authors []database.Author) {
	plog.Info("scan %d: starting full scan (batch)", scanID)

	inputs, _, err := pm.fullScanInputs(scanID, authors)
	if err != nil {
		pm.failPhase(scanID, "full_scan", err)
		return
	}
	if len(inputs) == 0 {
		plog.Info("scan %d: no authors found, marking full scan complete", scanID)
		pm.completeEmptySource(ctx, scanID, "full_scan")
		return
	}
	pm.submitBatch(scanID, "full_scan", func(owner aicall.ScanBatchOwner) (string, error) {
		return pm.parser.SubmitScanDiscovery(ctx, owner, inputs)
	})
}

func (pm *PipelineManager) runEnrichment(ctx context.Context, scanID int, sourcePhase, enrichPhase string) {
	if !pm.beginPhase(scanID, enrichPhase) {
		return
	}
	defer pm.endPhase(scanID, enrichPhase)
	slog.Info("[AI Pipeline] Scan starting enrichment for", "scanID", scanID, "sourcePhase", sourcePhase)
	if _, err := pm.scanStore.CreatePhase(scanID, enrichPhase, ""); err != nil {
		slog.Error("[AI Pipeline] Scan error creating phase", "scanID", scanID, "enrichPhase", enrichPhase, "err", err)
		return
	}
	if err := pm.scanStore.UpdatePhaseStatus(scanID, enrichPhase, "processing", ""); err != nil {
		slog.Error("[AI Pipeline] Scan error updating status", "scanID", scanID, "enrichPhase", enrichPhase, "err", err)
		return
	}

	// Load suggestions from source phase
	sourcePhaseData, err := pm.scanStore.GetPhase(scanID, sourcePhase)
	if err != nil || sourcePhaseData == nil {
		pm.failPhase(scanID, enrichPhase, fmt.Errorf("get source phase %s: %w", sourcePhase, err))
		return
	}

	var suggestions []database.ScanSuggestion
	if len(sourcePhaseData.Suggestions) > 0 {
		if err := json.Unmarshal(sourcePhaseData.Suggestions, &suggestions); err != nil {
			pm.failPhase(scanID, enrichPhase, fmt.Errorf("parse suggestions from %s: %w", sourcePhase, err))
			return
		}
	}

	// Filter to medium/low confidence only — these are candidates for enrichment
	var uncertain []database.ScanSuggestion
	for _, s := range suggestions {
		if s.Confidence == "medium" || s.Confidence == "low" {
			uncertain = append(uncertain, s)
		}
	}

	if len(uncertain) == 0 {
		slog.Info("[AI Pipeline] Scan no uncertain suggestions in , skipping enrichment", "scanID", scanID, "sourcePhase", sourcePhase)
		// Save original suggestions as enriched (unchanged)
		suggestionsJSON, _ := json.Marshal(suggestions)
		_ = pm.scanStore.SavePhaseData(scanID, enrichPhase, nil, nil, suggestionsJSON)
		if err := pm.scanStore.UpdatePhaseStatus(scanID, enrichPhase, "complete", ""); err != nil {
			slog.Error("[AI Pipeline] Scan error updating status", "scanID", scanID, "enrichPhase", enrichPhase, "err", err)
			return
		}
		pm.OnPhaseComplete(ctx, scanID, enrichPhase)
		return
	}

	// For each uncertain suggestion, fetch book titles to enrich the context
	type enrichedInput struct {
		Suggestion  database.ScanSuggestion `json:"suggestion"`
		BookTitles  map[int][]string        `json:"book_titles"`
		OriginalIdx int                     `json:"original_idx"`
	}

	var enrichInputs []enrichedInput
	for _, s := range uncertain {
		bookTitles := make(map[int][]string)
		for _, authorID := range s.AuthorIDs {
			books, bErr := pm.mainStore.GetBooksByAuthorIDWithRoleCore(authorID)
			if bErr == nil {
				var titles []string
				for j, b := range books {
					if j >= 5 { // up to 5 titles for enrichment
						break
					}
					titles = append(titles, b.Title)
				}
				bookTitles[authorID] = titles
			}
		}
		enrichInputs = append(enrichInputs, enrichedInput{
			Suggestion: s,
			BookTitles: bookTitles,
		})
	}

	// Build enriched AuthorDiscoveryInput for re-submission
	var resubmitInputs []aitypes.AuthorDiscoveryInput
	for _, ei := range enrichInputs {
		for _, authorID := range ei.Suggestion.AuthorIDs {
			titles := ei.BookTitles[authorID]
			// Find the author name — look up from store
			author, aErr := pm.mainStore.GetAuthorByID(authorID)
			name := fmt.Sprintf("Author #%d", authorID)
			if aErr == nil && author != nil {
				name = author.Name
			}
			resubmitInputs = append(resubmitInputs, aitypes.AuthorDiscoveryInput{
				ID:           authorID,
				Name:         name,
				BookCount:    len(titles),
				SampleTitles: titles,
			})
		}
	}

	// Deduplicate by author ID
	seen := make(map[int]bool)
	var deduped []aitypes.AuthorDiscoveryInput
	for _, input := range resubmitInputs {
		if !seen[input.ID] {
			seen[input.ID] = true
			deduped = append(deduped, input)
		}
	}

	// Save enrichment input
	enrichInputJSON, _ := json.Marshal(deduped)

	if len(deduped) > 0 {
		// Re-submit to AI with enriched context
		discoveries, err := pm.parser.DiscoverAuthorDuplicates(ctx, deduped)
		if err != nil {
			// A shutdown or cancel is not an enrichment failure: completing
			// with the un-enriched suggestions would lose the enrichment for
			// good, and a canceled scan must not advance at all.
			if abandonedForShutdown(ctx, scanID, enrichPhase) || ctx.Err() != nil {
				return
			}
			// Enrichment failure is non-fatal — use original suggestions
			slog.Info("[AI Pipeline] Scan enrichment AI call failed for — using original suggestions", "scanID", scanID, "enrichPhase", enrichPhase, "err", err)
			suggestionsJSON, _ := json.Marshal(suggestions)
			_ = pm.scanStore.SavePhaseData(scanID, enrichPhase, enrichInputJSON, nil, suggestionsJSON)
			if err := pm.scanStore.UpdatePhaseStatus(scanID, enrichPhase, "complete", ""); err != nil {
				slog.Error("[AI Pipeline] Scan error updating status", "scanID", scanID, "enrichPhase", enrichPhase, "err", err)
				return
			}
			pm.OnPhaseComplete(ctx, scanID, enrichPhase)
			return
		}

		// Save raw enrichment output
		enrichOutputJSON, _ := json.Marshal(discoveries)

		// Merge: if enriched result upgrades confidence, replace in suggestions
		enrichedSuggestions := fullSuggestionsToScanSuggestions(discoveries)
		enrichedByIDs := make(map[string]database.ScanSuggestion)
		for _, es := range enrichedSuggestions {
			key := idsKey(es.AuthorIDs)
			enrichedByIDs[key] = es
		}

		// Build final merged suggestions list
		merged := make([]database.ScanSuggestion, len(suggestions))
		copy(merged, suggestions)
		for i, s := range merged {
			if s.Confidence != "medium" && s.Confidence != "low" {
				continue
			}
			key := idsKey(s.AuthorIDs)
			if enriched, ok := enrichedByIDs[key]; ok {
				// Only upgrade if enriched confidence is higher
				if confidenceRank(enriched.Confidence) > confidenceRank(s.Confidence) {
					merged[i].Confidence = enriched.Confidence
					merged[i].Reason = s.Reason + " [enriched: " + enriched.Reason + "]"
				}
			}
		}

		mergedJSON, _ := json.Marshal(merged)
		_ = pm.scanStore.SavePhaseData(scanID, enrichPhase, enrichInputJSON, enrichOutputJSON, mergedJSON)
	} else {
		// No inputs to enrich — pass through
		suggestionsJSON, _ := json.Marshal(suggestions)
		_ = pm.scanStore.SavePhaseData(scanID, enrichPhase, nil, nil, suggestionsJSON)
	}

	slog.Info("[AI Pipeline] Scan enrichment complete for", "scanID", scanID, "enrichPhase", enrichPhase)
	if err := pm.scanStore.UpdatePhaseStatus(scanID, enrichPhase, "complete", ""); err != nil {
		slog.Error("[AI Pipeline] Scan error updating status", "scanID", scanID, "enrichPhase", enrichPhase, "err", err)
		return
	}
	pm.OnPhaseComplete(ctx, scanID, enrichPhase)
}

func (pm *PipelineManager) runCrossValidation(ctx context.Context, scanID int) {
	// Both enrichment phases trigger this, and they can finish at the same
	// moment; drive can trigger it again after a restart. beginPhase makes all
	// but one of those a no-op.
	if !pm.beginPhase(scanID, "cross_validate") {
		return
	}
	defer pm.endPhase(scanID, "cross_validate")
	plog.Info("scan %d: starting cross-validation", scanID)
	// Each of these bailouts used to `return` bare, which left the scan
	// sitting at "scanning" forever and leaked its cancel func — so CancelScan
	// still believed the scan was live. Routing them through failPhase marks the
	// scan failed AND releases the waiting operation; a bare return here would
	// now hang RunScan for the op's whole timeout.
	if _, err := pm.scanStore.CreatePhase(scanID, "cross_validate", "local"); err != nil {
		pm.failPhase(scanID, "cross_validate", fmt.Errorf("create cross_validate phase: %w", err))
		return
	}
	if err := pm.scanStore.UpdatePhaseStatus(scanID, "cross_validate", "processing", ""); err != nil {
		pm.failPhase(scanID, "cross_validate", fmt.Errorf("mark cross_validate processing: %w", err))
		return
	}

	// Load groups and full phase suggestions
	// Check for enriched versions first, fall back to original
	groupsSuggestions := pm.loadBestSuggestions(scanID, "groups_enrich", "groups_scan")
	fullSuggestions := pm.loadBestSuggestions(scanID, "full_enrich", "full_scan")

	results := CrossValidate(scanID, groupsSuggestions, fullSuggestions)

	// Replace, never append: a re-run (restart mid-phase, or a duplicate
	// trigger) must leave one set of results, not a second copy of each.
	if err := pm.scanStore.ReplaceScanResults(scanID, results); err != nil {
		pm.failPhase(scanID, "cross_validate", fmt.Errorf("save results: %w", err))
		return
	}

	plog.Info("scan %d: cross-validation complete with %d results", scanID, len(results))
	if err := pm.scanStore.UpdatePhaseStatus(scanID, "cross_validate", "complete", ""); err != nil {
		pm.failPhase(scanID, "cross_validate", fmt.Errorf("mark cross_validate complete: %w", err))
		return
	}
	pm.completeScan(scanID)
}

// completeScan marks a scan whose cross-validation finished as complete and
// releases the operation waiting on it — the scan's only success path. A nil
// outcome is what marks the operation completed.
func (pm *PipelineManager) completeScan(scanID int) {
	// Compare-and-set: never overwrite a scan an operator canceled (or that
	// failed) between the last check and this write.
	ok, err := pm.scanStore.CompleteScanIfActive(scanID)
	if err != nil {
		plog.Error("scan %d: could not mark scan complete: %v", scanID, err)
	} else if !ok {
		plog.Info("scan %d: finished cross-validation but the scan was canceled or failed; leaving it", scanID)
		pm.finishScan(scanID, ErrScanCanceled)
		return
	}
	pm.report(scanID, 100, 100, "AI scan complete")
	pm.finishScan(scanID, nil)
}

// loadBestSuggestions loads suggestions from the enriched phase if available, otherwise the original.
func (pm *PipelineManager) loadBestSuggestions(scanID int, enrichPhase, originalPhase string) []database.ScanSuggestion {
	// Try enriched first
	phase, err := pm.scanStore.GetPhase(scanID, enrichPhase)
	if err == nil && phase != nil && phase.Status == "complete" && len(phase.Suggestions) > 0 {
		var suggestions []database.ScanSuggestion
		if err := json.Unmarshal(phase.Suggestions, &suggestions); err == nil {
			return suggestions
		}
	}

	// Fall back to original
	phase, err = pm.scanStore.GetPhase(scanID, originalPhase)
	if err == nil && phase != nil && len(phase.Suggestions) > 0 {
		var suggestions []database.ScanSuggestion
		if err := json.Unmarshal(phase.Suggestions, &suggestions); err == nil {
			return suggestions
		}
	}

	return nil
}

// PollBatchPhases advances every batch scan that is still scanning: it
// re-attaches phases left "submitting" whose batch can be found by owner,
// and collects submitted batches that finished. The batch poller calls it from
// its author_review / author_dedup handlers, and each attached RunScan calls
// pollScanBatches for its own scan on every heartbeat. Running it more than
// once, or concurrently, is safe: collection claims the phase and re-checks
// the persisted row, so a batch is downloaded and applied once.
func (pm *PipelineManager) PollBatchPhases(ctx context.Context) {
	scans, err := pm.scanStore.ListScans()
	if err != nil {
		plog.Error("listing scans for batch polling: %v", err)
		return
	}
	for _, scan := range scans {
		if scan.Status != "scanning" || scan.Mode != "batch" {
			continue
		}
		pm.pollScanBatches(ctx, scan.ID)
	}
}

// pollScanBatches advances the batch phases of one scan. Everything it starts
// runs under the scan's own context (scanContext), not the caller's.
func (pm *PipelineManager) pollScanBatches(ctx context.Context, scanID int) {
	if ctx.Err() != nil {
		return
	}
	ctx = pm.scanContext(ctx, scanID)
	phases, err := pm.scanStore.GetPhases(scanID)
	if err != nil {
		plog.Error("scan %d: reading phases for batch polling: %v", scanID, err)
		return
	}
	for _, phase := range phases {
		switch {
		case phase.Status == "submitting" && !pm.phaseClaimed(scanID, phase.PhaseType):
			// Left by a process that died inside SubmitBatch, or by a
			// SubmitBatch that errored. Claimed means a submit is running in
			// this process right now, and its outcome is not known yet.
			pm.resolveSubmitting(ctx, scanID, phase.PhaseType)
		case phase.Status == "submitted" && phase.BatchID != "":
			// The results arrive through the job's apply (ApplyGroupsBatch,
			// ApplyFullBatch), which core runs when the batch finishes,
			// partial output included. What is left to the poll is a job
			// that ended without reaching the phase.
			status, err := pm.parser.BatchStatus(ctx, phase.BatchID)
			if err != nil {
				plog.Error("scan %d: polling batch %s: %v", scanID, phase.BatchID, err)
				continue
			}
			switch status {
			case "cancelled", "failed":
				pm.failPhase(scanID, phase.PhaseType, fmt.Errorf("batch %s: %s", phase.BatchID, status))
			case "completed":
				if p, err := pm.scanStore.GetPhase(scanID, phase.PhaseType); err == nil && p != nil && p.Status == "submitted" {
					pm.failPhase(scanID, phase.PhaseType, fmt.Errorf("batch %s completed but its results never reached the phase", phase.BatchID))
				}
			default:
				plog.Debug("scan %d: batch %s status %s", scanID, phase.BatchID, status)
			}
		}
	}
}

// batchGroupAuthorIDs returns the grouping a groups batch was submitted with.
// Scans submitted before that grouping was persisted fall back to rebuilding
// it from the current author table, which is what every scan did until then.
func (pm *PipelineManager) batchGroupAuthorIDs(scanID int) ([][]int, error) {
	arts, err := pm.scanStore.GetPhaseArtifacts(scanID, "groups_scan")
	if err != nil {
		return nil, fmt.Errorf("load group author ids: %w", err)
	}
	if raw, ok := arts[groupAuthorIDsArtifact]; ok {
		var ids [][]int
		if err := json.Unmarshal(raw, &ids); err != nil {
			return nil, fmt.Errorf("decode group author ids: %w", err)
		}
		return ids, nil
	}
	authors, err := pm.mainStore.GetAllAuthors()
	if err != nil {
		return nil, fmt.Errorf("get authors for mapping: %w", err)
	}
	_, groups, err := pm.buildGroupsInput(authors)
	if err != nil {
		return nil, fmt.Errorf("build groups for mapping: %w", err)
	}
	return groupAuthorIDs(groups), nil
}

// ApplyGroupsBatch applies a finished groups batch to the phase its owner
// names (aicall.ScanBatchSink; books' books.author_review apply task calls it).
func (pm *PipelineManager) ApplyGroupsBatch(ctx context.Context, owner aicall.ScanBatchOwner, jobID string, suggestions []aitypes.AuthorDedupSuggestion) error {
	return pm.applyBatch(ctx, owner, "groups_scan", jobID, func(ctx context.Context, phase *database.ScanPhase) {
		groupIDs, err := pm.batchGroupAuthorIDs(owner.ScanID)
		if err != nil {
			pm.failPhase(owner.ScanID, "groups_scan", err)
			return
		}
		pm.finishSource(ctx, owner.ScanID, "groups_scan", phase.InputData, suggestions,
			groupsSuggestionsToScanSuggestions(suggestions, groupIDs))
	})
}

// ApplyFullBatch applies a finished full-discovery batch to the phase its
// owner names (aicall.ScanBatchSink; books' books.author_dedup_batch apply
// task calls it for a scan's job).
func (pm *PipelineManager) ApplyFullBatch(ctx context.Context, owner aicall.ScanBatchOwner, jobID string, suggestions []aitypes.AuthorDiscoverySuggestion) error {
	return pm.applyBatch(ctx, owner, "full_scan", jobID, func(ctx context.Context, phase *database.ScanPhase) {
		pm.finishSource(ctx, owner.ScanID, "full_scan", phase.InputData, suggestions,
			pm.fullSuggestionsWithKeep(owner.ScanID, suggestions))
	})
}

var _ aicall.ScanBatchSink = (*PipelineManager)(nil)

// applyBatch applies a finished batch to its phase, exactly once: it claims
// the phase and proceeds only while the persisted row is still waiting for
// THIS job ("submitted" with this job ID, or "submitting" with none recorded:
// a process that died before recording it). Anything else, a scan that was
// recreated under the same ID (another nonce), a phase that moved on, or a
// replay of an apply that already finished, is a no-op and returns nil, so
// the job completes. An error leaves the job applying for a retry: the phase
// is claimed by work in this process right now.
func (pm *PipelineManager) applyBatch(ctx context.Context, owner aicall.ScanBatchOwner, phaseType, jobID string, apply func(context.Context, *database.ScanPhase)) error {
	if owner.Phase != phaseType {
		plog.Warn("scan %d: batch %s names phase %q, not %s; ignoring it", owner.ScanID, jobID, owner.Phase, phaseType)
		return nil
	}
	scan, err := pm.scanStore.GetScan(owner.ScanID)
	if err != nil {
		return fmt.Errorf("read scan %d: %w", owner.ScanID, err)
	}
	if scan == nil || scanBatchOwner(scan, phaseType) != owner || isTerminalScan(scan.Status) {
		plog.Info("scan %d: batch %s belongs to no live scan phase; ignoring it", owner.ScanID, jobID)
		return nil
	}
	if !pm.beginPhase(owner.ScanID, phaseType) {
		return fmt.Errorf("scan %d: %s is %w", owner.ScanID, phaseType, errPhaseBusy)
	}
	defer pm.endPhase(owner.ScanID, phaseType)
	phase, err := pm.scanStore.GetPhase(owner.ScanID, phaseType)
	if err != nil {
		return fmt.Errorf("read scan %d %s: %w", owner.ScanID, phaseType, err)
	}
	waiting := phase != nil && ((phase.Status == "submitted" && phase.BatchID == jobID) ||
		(phase.Status == "submitting" && phase.BatchID == ""))
	if !waiting {
		return nil
	}
	plog.Info("scan %d: batch %s finished, applying its results to %s", owner.ScanID, jobID, phaseType)
	// The apply task's context ends when it returns; the phases this one
	// starts run under the scan's own context, which CancelScan reaches.
	apply(pm.scanContext(context.WithoutCancel(ctx), owner.ScanID), phase)
	return nil
}

// idsKey creates a string key from a sorted list of IDs for map lookup.
func idsKey(ids []int) string {
	if len(ids) == 0 {
		return ""
	}
	b, _ := json.Marshal(ids)
	return string(b)
}

// confidenceRank returns a numeric rank for confidence levels.
func confidenceRank(c string) int {
	switch c {
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}
