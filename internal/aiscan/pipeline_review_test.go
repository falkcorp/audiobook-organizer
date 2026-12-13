// file: internal/aiscan/pipeline_review_test.go
// guid: 8a6674cc-107e-46c1-bf79-9bd8302491e2

package aiscan

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/lifecycle"
	"github.com/stretchr/testify/require"
)

// runWithCtx starts RunScan under ctx.
func runWithCtx(ctx context.Context, pm *PipelineManager, scanID int) <-chan error {
	out := make(chan error, 1)
	go func() { out <- pm.RunScan(ctx, scanID, nil) }()
	return out
}

func phaseStatus(t *testing.T, pm *PipelineManager, scanID int, phase string) string {
	t.Helper()
	p, err := pm.scanStore.GetPhase(scanID, phase)
	require.NoError(t, err)
	require.NotNil(t, p)
	return p.Status
}

// --- finding 1: a restart is not a cancel ------------------------------------

// TestShutdownLeavesBatchRunningForResume: the registry cancels every running
// op on a graceful restart. For a batch scan that must NOT cancel the paid
// OpenAI batch or mark the scan canceled — the resumed op re-attaches to it.
func TestShutdownLeavesBatchRunningForResume(t *testing.T) {
	main := newFakeMainStore(4)
	store := newScanStore(t)
	acct := newFakeAccount()
	llm1 := newFakeLLM(acct)
	pm1 := newTestPM(store, main, llm1)
	scan, err := pm1.CreateScan("batch")
	require.NoError(t, err)

	ctx, cancel := context.WithCancelCause(context.Background())
	run := runWithCtx(ctx, pm1, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	// Let pm1 finish its groups side before the "restart". A real restart
	// kills the old process; here pm1 lives on in the same process, and the
	// phase claims that keep a phase from running twice are per manager. A
	// groups_enrich still running in pm1 when pm2 resumes was run a second
	// time by pm2, both managers went on to cross-validate, and the two
	// concurrent result writes left every result twice (8 instead of 4).
	awaitGroupsSettled(t, pm1, store, scan.ID)
	cancel(lifecycle.ErrShutdown)
	require.ErrorIs(t, awaitRun(t, run), context.Canceled)

	llm1.mu.Lock()
	cancels := llm1.cancels
	llm1.mu.Unlock()
	require.Zero(t, cancels, "a restart must not cancel the batch OpenAI is running")
	require.Equal(t, "submitted", phaseStatus(t, pm1, scan.ID, "full_scan"))
	got, err := store.GetScan(scan.ID)
	require.NoError(t, err)
	require.Equal(t, "scanning", got.Status)

	llm2 := newFakeLLM(acct)
	pm2 := newTestPM(store, main, llm2)
	run2 := runAsync(pm2, scan.ID)
	acct.setAllStatus("completed")
	require.NoError(t, pollUntilDone(t, pm2, run2))
	require.Len(t, resultKeys(t, store, scan.ID), 4)
}

// TestShutdownLeavesRealtimeScanResumable: the in-flight chunk's request dies
// with the shutdown. The phase must stay "processing" (not failed) so the
// resumed run continues from the persisted chunks.
func TestShutdownLeavesRealtimeScanResumable(t *testing.T) {
	withChunkSize(t, 2)
	main := newFakeMainStore(5)
	store := newScanStore(t)
	llm1 := newFakeLLM(newFakeAccount())
	llm1.blockDiscoverUntilCtx = 1
	pm1 := newTestPM(store, main, llm1)
	scan, err := pm1.CreateScan("realtime")
	require.NoError(t, err)

	ctx, cancel := context.WithCancelCause(context.Background())
	run := runWithCtx(ctx, pm1, scan.ID)
	<-llm1.entered
	waitPhase(t, store, scan.ID, "groups_enrich", "complete")
	cancel(lifecycle.ErrShutdown)
	require.ErrorIs(t, awaitRun(t, run), context.Canceled)
	// Let the dying chunk goroutine observe the cancel and return.
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, "processing", phaseStatus(t, pm1, scan.ID, "full_scan"))

	llm2 := newFakeLLM(newFakeAccount())
	pm2 := newTestPM(store, main, llm2)
	require.NoError(t, awaitRun(t, runAsync(pm2, scan.ID)))
	llm2.mu.Lock()
	calls := llm2.discoverCalls
	llm2.mu.Unlock()
	require.Equal(t, [][]int{{3, 4}, {5}}, calls, "chunk 0 was persisted before the restart")
	require.Len(t, resultKeys(t, store, scan.ID), 5)
}

// TestOperatorCancelStillCancelsBatch: only a real cancel stops the batch.
func TestOperatorCancelStillCancelsBatch(t *testing.T) {
	main := newFakeMainStore(4)
	store := newScanStore(t)
	llm := newFakeLLM(newFakeAccount())
	pm := newTestPM(store, main, llm)
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	run := runWithCtx(ctx, pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	cancel()
	require.Error(t, awaitRun(t, run))
	llm.mu.Lock()
	require.Equal(t, 1, llm.cancels)
	llm.mu.Unlock()
	got, err := store.GetScan(scan.ID)
	require.NoError(t, err)
	require.Equal(t, "canceled", got.Status)
}

// --- finding 5: an ambiguous create or a failed lookup must not orphan a batch

// TestCreateErrorAfterAcceptReattaches: SubmitBatch errored but OpenAI had
// accepted the batch. The phase stays "submitting" and the next poll finds and
// attaches the batch — one batch, not a failed phase plus an orphan.
func TestCreateErrorAfterAcceptReattaches(t *testing.T) {
	main := newFakeMainStore(4)
	store := newScanStore(t)
	acct := newFakeAccount()
	llm := newFakeLLM(acct)
	llm.createErr, llm.createErrAfterAccept = true, true
	pm := newTestPM(store, main, finderLLM{fakeLLM: llm})
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	run := runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	require.Equal(t, 1, acct.count())

	acct.setAllStatus("completed")
	require.NoError(t, pollUntilDone(t, pm, run))
	_, creates, _ := llm.counts()
	require.Equal(t, 1, creates)
	require.Equal(t, 1, acct.count())
	require.Len(t, resultKeys(t, store, scan.ID), 4)
}

// TestCreateErrorConfirmedAbsentResubmits: SubmitBatch errored and the lookup
// confirms no batch exists, so submitting again is the only submission.
func TestCreateErrorConfirmedAbsentResubmits(t *testing.T) {
	main := newFakeMainStore(4)
	store := newScanStore(t)
	acct := newFakeAccount()
	llm := newFakeLLM(acct)
	llm.createErr = true
	pm := newTestPM(store, main, finderLLM{fakeLLM: llm})
	clock := &fakeClock{t: time.Now()}
	pm.now = clock.now
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	run := runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitting")
	require.Eventually(t, func() bool { return !pm.phaseClaimed(scan.ID, "full_scan") }, 5*time.Second, 5*time.Millisecond)
	clock.advance(submitGrace + time.Minute) // past the grace: absence is now confirmed
	// Poll as the heartbeat does until the confirmed-absent resubmit lands. A
	// poll during the first (still running) submit is a no-op.
	require.Eventually(t, func() bool {
		pm.PollBatchPhases(context.Background())
		return phaseStatus(t, pm, scan.ID, "full_scan") == "submitted"
	}, 5*time.Second, 10*time.Millisecond)

	acct.setAllStatus("completed")
	require.NoError(t, pollUntilDone(t, pm, run))
	_, creates, _ := llm.counts()
	require.Equal(t, 2, creates)
	require.Equal(t, 1, acct.count(), "only the second create reached OpenAI")
}

// TestReattachLookupErrorKeepsSubmitting: a failed lookup at resume is not a
// verdict. The phase stays "submitting" and a later poll attaches it.
func TestReattachLookupErrorKeepsSubmitting(t *testing.T) {
	main := newFakeMainStore(4)
	store := newScanStore(t)
	acct := newFakeAccount()
	llm1 := newFakeLLM(acct)
	llm1.blockAfterCreate = true
	pm1 := newTestPM(store, main, llm1)
	scan, err := pm1.CreateScan("batch")
	require.NoError(t, err)
	_ = runAsync(pm1, scan.ID)
	<-llm1.entered
	waitPhase(t, store, scan.ID, "full_scan", "submitting")
	awaitGroupsSettled(t, pm1, store, scan.ID)

	lookupErr := errors.New("list batches: 503")
	var lookup atomic.Pointer[error]
	lookup.Store(&lookupErr)
	llm2 := newFakeLLM(acct)
	pm2 := newTestPM(store, main, finderLLM{fakeLLM: llm2, err: &lookup})
	run := runAsync(pm2, scan.ID)
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, "submitting", phaseStatus(t, pm2, scan.ID, "full_scan"))

	lookup.Store(nil)
	acct.setAllStatus("completed")
	require.NoError(t, pollUntilDone(t, pm2, run))
	_, creates, _ := llm2.counts()
	require.Zero(t, creates)
	require.Equal(t, 1, acct.count())
}

// TestBatchCarriesScanNonce: the owner metadata names the scan by id, phase
// AND a per-scan nonce, so a reused scan id cannot attach another scan's batch.
func TestBatchCarriesScanNonce(t *testing.T) {
	main := newFakeMainStore(3)
	store := newScanStore(t)
	acct := newFakeAccount()
	pm := newTestPM(store, main, newFakeLLM(acct))
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	_ = runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	acct.mu.Lock()
	defer acct.mu.Unlock()
	for _, b := range acct.batches {
		require.Equal(t, scan.ID, b.owner.ScanID)
		require.Equal(t, strconv.FormatInt(scan.CreatedAt.UnixNano(), 10), b.owner.Nonce)
	}
}

// --- finding 9: partial output and transient download errors -----------------

// TestExpiredBatchWithOutputIsCollected: OpenAI expired the batch but it holds
// output for the requests that finished; that output is collected.
func TestExpiredBatchWithOutputIsCollected(t *testing.T) {
	main := newFakeMainStore(4)
	store := newScanStore(t)
	acct := newFakeAccount()
	pm := newTestPM(store, main, newFakeLLM(acct))
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	run := runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	acct.setAllStatus("expired")
	require.NoError(t, pollUntilDone(t, pm, run))
	require.Len(t, resultKeys(t, store, scan.ID), 4)
}

// TestExpiredBatchWithoutOutputFails: nothing to collect is a real failure.
func TestExpiredBatchWithoutOutputFails(t *testing.T) {
	main := newFakeMainStore(4)
	store := newScanStore(t)
	acct := newFakeAccount()
	pm := newTestPM(store, main, newFakeLLM(acct))
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	run := runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	acct.mu.Lock()
	for _, b := range acct.batches {
		b.status, b.noOutput = "expired", true
	}
	acct.mu.Unlock()
	require.Error(t, pollUntilDone(t, pm, run))
	require.Equal(t, "failed", phaseStatus(t, pm, scan.ID, "full_scan"))
}

// TestTransientApplyErrorRetries: a failed apply leaves the phase submitted
// (core keeps the job applying); the next attempt applies.
func TestTransientApplyErrorRetries(t *testing.T) {
	main := newFakeMainStore(4)
	store := newScanStore(t)
	acct := newFakeAccount()
	llm := newFakeLLM(acct)
	llm.applyFails = 2
	pm := newTestPM(store, main, llm)
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	run := runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	acct.setAllStatus("completed")
	pm.PollBatchPhases(context.Background())
	require.Equal(t, "submitted", phaseStatus(t, pm, scan.ID, "full_scan"), "one failed apply is not a failed phase")
	require.NoError(t, pollUntilDone(t, pm, run))
	require.Len(t, resultKeys(t, store, scan.ID), 4)
}

// --- finding 2: an apply for a job no live phase owns is a no-op ------------

// TestApplyIgnoresJobsNoPhaseOwns: the apply task for a job reaches the phase
// that submitted it, and one for an owner no live scan phase matches (another
// scan's nonce, a phase that moved on) returns nil so the job completes rather
// than retrying forever.
func TestApplyIgnoresJobsNoPhaseOwns(t *testing.T) {
	main := newFakeMainStore(4)
	store := newScanStore(t)
	acct := newFakeAccount()
	pm := newTestPM(store, main, newFakeLLM(acct))
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	run := runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	p, err := store.GetPhase(scan.ID, "full_scan")
	require.NoError(t, err)
	owner := scanBatchOwner(scan, "full_scan")

	stale := owner
	stale.Nonce = "another-scan"
	require.NoError(t, pm.ApplyFullBatch(context.Background(), stale, p.BatchID, nil))
	require.Equal(t, "submitted", phaseStatus(t, pm, scan.ID, "full_scan"), "a stale owner must not reach the phase")
	// The scan's own run may still hold the phase for a moment after it
	// records "submitted"; the apply then answers busy and the executor retries
	// it, so the test retries too.
	require.NoError(t, applyWhileBusy(t, func() error {
		return pm.ApplyFullBatch(context.Background(), owner, "batch_not_ours", nil)
	}))
	require.Equal(t, "submitted", phaseStatus(t, pm, scan.ID, "full_scan"), "another job id must not reach the phase")

	acct.setAllStatus("completed")
	require.NoError(t, pollUntilDone(t, pm, run))
	require.Len(t, resultKeys(t, store, scan.ID), 4)
}

// applyWhileBusy runs apply until it answers anything but errPhaseBusy, as the
// executor's retry of an applying job does, for at most 10 seconds.
func applyWhileBusy(t *testing.T, apply func() error) error {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := apply()
		if !errors.Is(err, errPhaseBusy) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}
