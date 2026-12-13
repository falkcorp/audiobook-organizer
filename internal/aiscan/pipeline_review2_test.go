// file: internal/aiscan/pipeline_review2_test.go
// guid: a536e5a3-ceaa-46f0-a713-da92ab243ef1

package aiscan

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

// fakeClock is a settable clock for pm.now.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func pollN(pm *PipelineManager, n int) {
	for range n {
		pm.PollBatchPhases(context.Background())
		time.Sleep(5 * time.Millisecond)
	}
}

// --- F1: no resubmit inside the grace window ----------------------------------

// TestAmbiguousCreateWaitsGraceBeforeResubmit: SubmitBatch errored. Inside
// submitGrace an empty listing is not proof the batch does not exist, so
// polls must not resubmit; once the grace has passed they do, once.
func TestAmbiguousCreateWaitsGraceBeforeResubmit(t *testing.T) {
	main := newFakeMainStore(3)
	store := newScanStore(t)
	acct := newFakeAccount()
	llm := newFakeLLM(acct)
	llm.createErr = true
	clock := &fakeClock{t: time.Now()}
	pm := newTestPM(store, main, finderLLM{fakeLLM: llm})
	pm.now = clock.now
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	run := runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitting")
	require.Eventually(t, func() bool { return !pm.phaseClaimed(scan.ID, "full_scan") }, 5*time.Second, 5*time.Millisecond)

	pollN(pm, 5)
	_, creates, _ := llm.counts()
	require.Equal(t, 1, creates, "no resubmit inside the grace window")

	clock.advance(submitGrace + time.Minute)
	require.Eventually(t, func() bool {
		pm.PollBatchPhases(context.Background())
		return phaseStatus(t, pm, scan.ID, "full_scan") == "submitted"
	}, 5*time.Second, 10*time.Millisecond)
	_, creates, _ = llm.counts()
	require.Equal(t, 2, creates)
	acct.setAllStatus("completed")
	require.NoError(t, pollUntilDone(t, pm, run))
}

// TestUnconfirmedSubmitRecordsItsJob: the provider accepted the batch but the
// submit's response was lost. The router hands back the job it stored before
// the remote call (ErrSubmitUnconfirmed), so the phase records that job at
// once, even while an owner lookup could not see it. One batch, never two.
func TestUnconfirmedSubmitRecordsItsJob(t *testing.T) {
	main := newFakeMainStore(3)
	store := newScanStore(t)
	acct := newFakeAccount()
	llm := newFakeLLM(acct)
	llm.createErr, llm.createErrAfterAccept = true, true
	hide := &atomic.Bool{}
	hide.Store(true)
	pm := newTestPM(store, main, finderLLM{fakeLLM: llm, hide: hide})
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	run := runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	pollN(pm, 5)
	require.Equal(t, 1, acct.count())

	acct.setAllStatus("completed")
	require.NoError(t, pollUntilDone(t, pm, run))
	_, creates, _ := llm.counts()
	require.Equal(t, 1, creates)
	require.Equal(t, 1, acct.count())
}

// --- F2: two resolvers, one with a stale view ----------------------------------

// TestConcurrentResolversSubmitOnce: resolver A reads an empty (stale)
// listing and stalls; resolver B runs meanwhile. Whatever B does, A must not
// submit a second batch on its stale view.
func TestConcurrentResolversSubmitOnce(t *testing.T) {
	main := newFakeMainStore(3)
	store := newScanStore(t)
	acct := newFakeAccount()
	llm := newFakeLLM(acct)
	gate := make(chan struct{})
	pm := newTestPM(store, main, finderLLM{fakeLLM: llm, staleFirst: gate, lookups: &atomic.Int32{}})
	pm.now = func() time.Time { return time.Now().Add(2 * submitGrace) }
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	require.NoError(t, store.UpdateScanStatus(scan.ID, "scanning"))
	_, err = store.CreatePhase(scan.ID, "full_scan", "m")
	require.NoError(t, err)
	require.NoError(t, store.UpdatePhaseStatus(scan.ID, "full_scan", "submitting", ""))

	done := make(chan struct{})
	go func() { pm.PollBatchPhases(context.Background()); close(done) }() // A
	<-llm.entered                                                         // A holds its stale view
	pm.PollBatchPhases(context.Background())                              // B
	// Let B's work (if it did any) finish entirely before A acts on its view.
	time.Sleep(100 * time.Millisecond)
	require.Eventually(t, func() bool {
		return !pm.phaseClaimed(scan.ID, "full_scan") || phaseStatus(t, pm, scan.ID, "full_scan") == "submitting"
	}, 5*time.Second, 5*time.Millisecond)
	close(gate)
	<-done
	require.Eventually(t, func() bool {
		return phaseStatus(t, pm, scan.ID, "full_scan") == "submitted" && !pm.phaseClaimed(scan.ID, "full_scan")
	}, 5*time.Second, 5*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	_, creates, _ := llm.counts()
	require.Equal(t, 1, creates, "two resolvers, one batch")
	require.Equal(t, 1, acct.count())
}

// --- F4: a pre-PR scan's pending phase with a nonce-less batch ----------------

// --- F7: work the poller starts obeys a scan cancel ---------------------------

// TestCanceledScanNotCompletedByPollerStartedWork: the poller collects a batch
// and starts enrichment on its own context. An operator cancels the scan while
// that enrichment runs. The enrichment must stop, and nothing may later
// overwrite the canceled scan as "complete".
func TestCanceledScanNotCompletedByPollerStartedWork(t *testing.T) {
	main := newFakeMainStore(3)
	store := newScanStore(t)
	acct := newFakeAccount()
	llm := newFakeLLM(acct)
	llm.uncertainFirst = true
	llm.enrichGate = make(chan struct{})
	pm := newTestPM(store, main, llm)
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	run := runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	acct.setAllStatus("completed")

	// Collect as the batch poller does (its own context), until full_enrich
	// is in flight.
	func() {
		for {
			select {
			case <-llm.entered:
				return
			case <-time.After(5 * time.Millisecond):
				pm.PollBatchPhases(context.Background())
			}
		}
	}()
	require.NoError(t, pm.CancelScan(scan.ID))
	close(llm.enrichGate)
	require.ErrorIs(t, awaitRun(t, run), ErrScanCanceled)

	time.Sleep(100 * time.Millisecond)
	got, err := store.GetScan(scan.ID)
	require.NoError(t, err)
	require.Equal(t, "canceled", got.Status)
	cv, err := store.GetPhase(scan.ID, "cross_validate")
	require.NoError(t, err)
	if cv != nil {
		require.NotEqual(t, "complete", cv.Status)
	}
	var _ database.Scan
}
