// file: internal/aiscan/pipeline_durable_test.go
// guid: e3808e03-3f51-4f6d-83b8-9621db7b7f15

package aiscan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
	"github.com/stretchr/testify/require"
)

// These tests simulate a process restart by abandoning one PipelineManager
// mid-flight (its goroutines stay blocked forever, exactly as if the process
// had died) and running the same scan with a SECOND manager over the same
// on-disk scan store. Nothing in memory crosses the "restart"; only the store
// and the fake the provider account (which, like the real one, outlives us) do.

// --- fakes -------------------------------------------------------------------

// fakeMainStore serves a fixed author list with names far enough apart that
// the heuristic grouping finds no duplicate groups, so groups_scan completes
// without an LLM call and every LLM call in a test belongs to full_scan.
type fakeMainStore struct {
	mu      sync.Mutex
	authors []database.Author
}

func newNamedMainStore(names ...string) *fakeMainStore {
	s := &fakeMainStore{}
	for i, n := range names {
		s.authors = append(s.authors, database.Author{ID: i + 1, Name: n})
	}
	return s
}

func (s *fakeMainStore) setAuthors(a []database.Author) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authors = a
}

func newFakeMainStore(n int) *fakeMainStore {
	names := []string{
		"Aldous Huxley", "Brandon Sanderson", "Cormac McCarthy", "Donna Tartt",
		"Emily Bronte", "Fyodor Dostoevsky", "Gabriel Garcia Marquez", "Haruki Murakami",
		"Isaac Asimov", "Jorge Luis Borges",
	}
	s := &fakeMainStore{}
	for i := range n {
		s.authors = append(s.authors, database.Author{ID: i + 1, Name: names[i]})
	}
	return s
}

func (s *fakeMainStore) GetAllAuthors() ([]database.Author, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]database.Author(nil), s.authors...), nil
}
func (s *fakeMainStore) GetAuthorByID(id int) (*database.Author, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.authors {
		if s.authors[i].ID == id {
			return &s.authors[i], nil
		}
	}
	return nil, nil
}
func (s *fakeMainStore) GetAllAuthorBookCounts() (map[int]int, error) { return map[int]int{}, nil }
func (s *fakeMainStore) GetBooksByAuthorIDWithRoleCore(int) ([]database.BookCore, error) {
	return nil, nil
}

// fakeAccount is the provider side (the router's job table and the remote
// batches): jobs it holds survive a local restart.
type fakeAccount struct {
	mu      sync.Mutex
	nextID  int
	batches map[string]*fakeBatch
}

type fakeBatch struct {
	id, phase, status string
	owner             aicall.ScanBatchOwner
	noOutput          bool // an expired/cancelled/failed batch with no output
	applied           bool // core's apply task finished for this job
	applying          bool // an apply is running (core runs one at a time)
	inputs            []aitypes.AuthorDiscoveryInput
	groups            []aitypes.AuthorDedupInput
}

func newFakeAccount() *fakeAccount { return &fakeAccount{batches: map[string]*fakeBatch{}} }

func (a *fakeAccount) setAllStatus(status string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, b := range a.batches {
		b.status = status
	}
}

func (a *fakeAccount) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.batches)
}

// fakeLLM is one process's AI layer. Counters are per process. Its
// BatchStatus plays core's batch apply: a finished job with output is applied
// to sink (the process's PipelineManager, set by newTestPM) before it reads
// "completed"; a failed apply leaves it "in_progress" (core's applying state)
// for the next poll to retry.
type fakeLLM struct {
	acct *fakeAccount
	sink aicall.ScanBatchSink

	mu            sync.Mutex
	discoverCalls [][]int // author ids sent per realtime call
	createCalls   int
	applies       int

	// blockDiscoverAt, when >= 0, makes that realtime call (0-based) hang
	// forever — the process "dies" inside it.
	blockDiscoverAt int
	// blockAfterCreate makes SubmitScan* store the job and then hang — the
	// process "dies" before recording the job id.
	blockAfterCreate bool
	entered          chan struct{}
	// uncertainFirst makes author 1's first-pass answer "medium", and the
	// enrichment re-ask (a call carrying only author 1) answer "high", so
	// enriched and un-enriched results differ.
	uncertainFirst bool

	// blockDiscoverUntilCtx makes that realtime call (0-based) wait for its
	// context and return ctx.Err(), as the real client does on cancel.
	blockDiscoverUntilCtx int
	// createErr makes SubmitScan* return an error; createErrAfterAccept
	// first stores the job (an ambiguous failure: the request reached the
	// provider but the response was lost).
	createErr, createErrAfterAccept bool
	// applyFails makes that many applies fail before one succeeds.
	applyFails int
	cancels    int
	// enrichGate, when set, holds the enrichment re-ask (a call carrying only
	// author 1) until it is closed or the call's context ends.
	enrichGate chan struct{}
	// createGate, when set, holds SubmitScan* after the job was stored,
	// until the channel is closed.
	createGate chan struct{}
	// checkGate, when set, holds every BatchStatus (a slow job read) until it
	// is closed. It deliberately ignores the call's context: the test using
	// it proves the caller does not wait for the poll, so the poll must not
	// end early on cancel. checkEntered is signaled (non-blocking, buffered
	// 1) once a call is held at the gate.
	checkGate    chan struct{}
	checkEntered chan struct{}
	canceledIDs  []string
}

func newFakeLLM(acct *fakeAccount) *fakeLLM {
	return &fakeLLM{acct: acct, blockDiscoverAt: -1, blockDiscoverUntilCtx: -1, entered: make(chan struct{}, 1)}
}

// newTestPM builds a manager and makes it the sink its fake layer applies
// finished jobs to, as books' apply tasks do for the production manager.
func newTestPM(store *database.AIScanStore, main Store, llm LLM) *PipelineManager {
	pm := NewPipelineManager(store, main, llm)
	switch f := llm.(type) {
	case *fakeLLM:
		f.setSink(pm)
	case finderLLM:
		f.setSink(pm)
	}
	return pm
}

func (f *fakeLLM) setSink(s aicall.ScanBatchSink) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sink = s
}

// suggestionsFor is the deterministic "model output": one high-confidence
// suggestion per author, so enrichment never needs a second LLM call.
func suggestionsFor(inputs []aitypes.AuthorDiscoveryInput) []aitypes.AuthorDiscoverySuggestion {
	out := make([]aitypes.AuthorDiscoverySuggestion, 0, len(inputs))
	for _, in := range inputs {
		out = append(out, aitypes.AuthorDiscoverySuggestion{
			AuthorIDs: []int{in.ID}, Action: "rename", CanonicalName: in.Name,
			Reason: "fake", Confidence: "high",
		})
	}
	return out
}

func (f *fakeLLM) ReviewAuthorDuplicates(context.Context, []aitypes.AuthorDedupInput) ([]aitypes.AuthorDedupSuggestion, error) {
	return nil, fmt.Errorf("unexpected groups review: the fixture has no duplicate groups")
}

func (f *fakeLLM) DiscoverAuthorDuplicates(ctx context.Context, inputs []aitypes.AuthorDiscoveryInput) ([]aitypes.AuthorDiscoverySuggestion, error) {
	f.mu.Lock()
	call := len(f.discoverCalls)
	ids := make([]int, 0, len(inputs))
	for _, in := range inputs {
		ids = append(ids, in.ID)
	}
	f.discoverCalls = append(f.discoverCalls, ids)
	f.mu.Unlock()
	if call == f.blockDiscoverAt {
		f.entered <- struct{}{}
		select {} // the process dies here
	}
	if call == f.blockDiscoverUntilCtx {
		f.entered <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.enrichGate != nil && len(inputs) == 1 && inputs[0].ID == 1 {
		f.entered <- struct{}{}
		select {
		case <-f.enrichGate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	out := suggestionsFor(inputs)
	if f.uncertainFirst {
		enrichment := len(inputs) == 1 && inputs[0].ID == 1
		for i := range out {
			if out[i].AuthorIDs[0] == 1 && !enrichment {
				out[i].Confidence = "medium"
			}
		}
	}
	return out, nil
}

func (f *fakeLLM) createBatch(phase string, owner aicall.ScanBatchOwner, inputs []aitypes.AuthorDiscoveryInput, groups []aitypes.AuthorDedupInput) (string, error) {
	f.mu.Lock()
	f.createCalls++
	createErr, afterAccept := f.createErr, f.createErrAfterAccept
	f.createErr, f.createErrAfterAccept = false, false // one-shot
	f.mu.Unlock()
	if createErr && !afterAccept {
		return "", fmt.Errorf("create batch: connection refused")
	}
	f.acct.mu.Lock()
	f.acct.nextID++
	id := fmt.Sprintf("batch_%d", f.acct.nextID)
	f.acct.batches[id] = &fakeBatch{id: id, phase: phase, owner: owner, status: "in_progress", inputs: inputs, groups: groups}
	f.acct.mu.Unlock()
	if f.blockAfterCreate {
		f.entered <- struct{}{}
		select {} // the job exists; we die before recording its id
	}
	if f.createGate != nil {
		f.entered <- struct{}{}
		<-f.createGate
	}
	if createErr {
		// The router's shape for a lost response: the job id comes back
		// with ErrSubmitUnconfirmed.
		return id, fmt.Errorf("%w: read tcp: connection reset by peer", coreai.ErrSubmitUnconfirmed)
	}
	return id, nil
}

func (f *fakeLLM) SubmitScanGroupsReview(_ context.Context, owner aicall.ScanBatchOwner, groups []aitypes.AuthorDedupInput) (string, error) {
	return f.createBatch("groups_scan", owner, nil, groups)
}

func (f *fakeLLM) SubmitScanDiscovery(_ context.Context, owner aicall.ScanBatchOwner, inputs []aitypes.AuthorDiscoveryInput) (string, error) {
	return f.createBatch("full_scan", owner, inputs, nil)
}

// output is the job's "model output", in the shape its apply receives.
func (f *fakeLLM) output(b *fakeBatch) ([]aitypes.AuthorDedupSuggestion, []aitypes.AuthorDiscoverySuggestion) {
	if b.phase == "groups_scan" {
		// "merge" for every group it was asked about, naming the group only
		// by index — as the real model does.
		out := make([]aitypes.AuthorDedupSuggestion, 0, len(b.groups))
		for _, g := range b.groups {
			out = append(out, aitypes.AuthorDedupSuggestion{
				GroupIndex: g.Index, Action: "merge", CanonicalName: g.CanonicalName,
				Reason: "fake", Confidence: "high",
			})
		}
		return out, nil
	}
	out := suggestionsFor(b.inputs)
	if f.uncertainFirst {
		for i := range out {
			if out[i].AuthorIDs[0] == 1 {
				out[i].Confidence = "medium"
			}
		}
	}
	return nil, out
}

func (f *fakeLLM) BatchStatus(ctx context.Context, batchID string) (string, error) {
	f.mu.Lock()
	gate, entered, sink := f.checkGate, f.checkEntered, f.sink
	f.mu.Unlock()
	if gate != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
	}
	f.acct.mu.Lock()
	b, ok := f.acct.batches[batchID]
	if !ok {
		f.acct.mu.Unlock()
		return "failed", nil // the router reads an unknown job as failed
	}
	status, noOutput, applied, applying := b.status, b.noOutput, b.applied, b.applying
	if !applying && !applied && !noOutput && status != "in_progress" {
		b.applying = true
	}
	f.acct.mu.Unlock()
	switch {
	case status == "in_progress", applying:
		return "in_progress", nil
	case status == "cancelled" && noOutput:
		return "cancelled", nil
	case noOutput:
		return "failed", nil
	case applied:
		return "completed", nil
	}
	// A finished job with output (partial output of an expired one
	// included): core runs its apply before the job reads completed.
	err := f.apply(ctx, sink, b)
	f.acct.mu.Lock()
	b.applying = false
	f.acct.mu.Unlock()
	if err != nil {
		return "in_progress", nil
	}
	return "completed", nil
}

func (f *fakeLLM) apply(ctx context.Context, sink aicall.ScanBatchSink, b *fakeBatch) error {
	f.mu.Lock()
	f.applies++
	if f.applyFails > 0 {
		f.applyFails--
		f.mu.Unlock()
		return fmt.Errorf("apply: injected failure")
	}
	f.mu.Unlock()
	if sink == nil {
		return fmt.Errorf("no sink")
	}
	groups, full := f.output(b)
	var err error
	if b.phase == "groups_scan" {
		err = sink.ApplyGroupsBatch(ctx, b.owner, b.id, groups)
	} else {
		err = sink.ApplyFullBatch(ctx, b.owner, b.id, full)
	}
	if errors.Is(err, errPhaseBusy) {
		// The phase was claimed by work in this process (the run may hold it
		// for a moment after it records "submitted"): the apply never
		// reached the phase, and core retries the job. It is not an apply.
		f.mu.Lock()
		f.applies--
		f.mu.Unlock()
	}
	if err != nil {
		return err
	}
	f.acct.mu.Lock()
	b.applied = true
	f.acct.mu.Unlock()
	return nil
}

func (f *fakeLLM) CancelBatch(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels++
	f.canceledIDs = append(f.canceledIDs, id)
	return nil
}

func (f *fakeLLM) canceled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.canceledIDs...)
}

// FindScanBatch looks a job up by owner among the open ones, as the router's
// OpenBatchJobs does: the job row exists from before the remote call.
func (f *fakeLLM) FindScanBatch(_ context.Context, owner aicall.ScanBatchOwner) (string, bool, error) {
	f.acct.mu.Lock()
	defer f.acct.mu.Unlock()
	for id, b := range f.acct.batches {
		// Open = not settled: running, or finished with output and not yet
		// applied (core's applying state).
		if b.owner == owner && !b.applied && !b.noOutput {
			return id, true, nil
		}
	}
	return "", false, nil
}

func (f *fakeLLM) counts() (discover, create, applies int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.discoverCalls), f.createCalls, f.applies
}

// finderLLM wraps the owner lookup with failure modes. err, when set, is
// returned instead (a failed job read).
type finderLLM struct {
	*fakeLLM
	// err is read by the pipeline goroutine and written by the test, so it
	// is atomic (a plain *error raced under -race in CI, 2026-09-19).
	err *atomic.Pointer[error]
	// hide, while true, makes every job invisible.
	hide *atomic.Bool
	// staleFirst, when set, makes the FIRST lookup see nothing and then wait
	// until the channel is closed before returning it: a resolver holding a
	// stale view while another one acts.
	staleFirst chan struct{}
	lookups    *atomic.Int32
}

func (f finderLLM) FindScanBatch(ctx context.Context, owner aicall.ScanBatchOwner) (string, bool, error) {
	if f.err != nil {
		if e := f.err.Load(); e != nil && *e != nil {
			return "", false, *e
		}
	}
	n := int32(0)
	if f.lookups != nil {
		n = f.lookups.Add(1)
	}
	if f.staleFirst != nil && n == 1 {
		f.entered <- struct{}{}
		<-f.staleFirst
		return "", false, nil
	}
	if f.hide != nil && f.hide.Load() {
		return "", false, nil
	}
	return f.fakeLLM.FindScanBatch(ctx, owner)
}

// --- helpers -----------------------------------------------------------------

func newScanStore(t *testing.T) *database.AIScanStore {
	t.Helper()
	s, err := database.NewAIScanStore(filepath.Join(t.TempDir(), "aiscan.db"))
	require.NoError(t, err)
	// No Close: an abandoned "dead process" manager may still hold goroutines
	// that reference the store. The temp dir is removed after the test.
	return s
}

func waitPhase(t *testing.T, s *database.AIScanStore, scanID int, phase, status string) {
	t.Helper()
	require.Eventually(t, func() bool {
		p, err := s.GetPhase(scanID, phase)
		return err == nil && p != nil && p.Status == status
	}, 5*time.Second, 5*time.Millisecond, "phase %s never reached %s", phase, status)
}

// awaitGroupsSettled waits until an about-to-be-abandoned manager has finished
// everything it does for groups_scan: the phase and its enrichment are
// complete and it holds neither claim. Only then is the manager "dead" the way
// a crashed process is. Waiting on full_scan alone left pm1 still driving
// groups_scan while pm2 resumed the same rows — two live processes the claim
// map (per manager) cannot exclude — so pm2 either found groups_scan still
// pending or ran groups_enrich a second time and doubled the results.
func awaitGroupsSettled(t *testing.T, pm *PipelineManager, s *database.AIScanStore, scanID int) {
	t.Helper()
	waitPhase(t, s, scanID, "groups_scan", "complete")
	waitPhase(t, s, scanID, "groups_enrich", "complete")
	require.Eventually(t, func() bool {
		return !pm.phaseClaimed(scanID, "groups_scan") && !pm.phaseClaimed(scanID, "groups_enrich")
	}, 5*time.Second, 5*time.Millisecond, "the abandoned manager still holds a groups claim")
}

func runAsync(pm *PipelineManager, scanID int) <-chan error {
	out := make(chan error, 1)
	go func() { out <- pm.RunScan(context.Background(), scanID, nil) }()
	return out
}

func awaitRun(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("RunScan never returned")
		return nil
	}
}

// resultKeys is a scan's results reduced to what a user would apply.
func resultKeys(t *testing.T, s *database.AIScanStore, scanID int) []string {
	t.Helper()
	rs, err := s.GetScanResults(scanID)
	require.NoError(t, err)
	keys := make([]string, 0, len(rs))
	for _, r := range rs {
		keys = append(keys, fmt.Sprintf("%s|%s|%s|%v", r.Agreement, r.Suggestion.Action, r.Suggestion.CanonicalName, r.Suggestion.AuthorIDs))
	}
	sort.Strings(keys)
	return keys
}

// pollUntilDone plays the collector (the poller handler / heartbeat) until the
// scan's RunScan returns. Repeated polls are the production shape: a poll that
// lands while the submitting goroutine still holds its phase claim is a no-op
// and the next tick collects.
func pollUntilDone(t *testing.T, pm *PipelineManager, run <-chan error) error {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case err := <-run:
			return err
		case <-deadline:
			t.Fatal("RunScan never returned")
			return nil
		case <-time.After(5 * time.Millisecond):
			pm.PollBatchPhases(context.Background())
		}
	}
}

func withChunkSize(t *testing.T, n int) {
	t.Helper()
	old := fullScanChunkSize
	fullScanChunkSize = n
	t.Cleanup(func() { fullScanChunkSize = old })
}

// --- realtime ----------------------------------------------------------------

// TestRealtimeScanResumesFromLastFinishedChunk: 7 authors in chunks of 2 is 4
// LLM calls. The first process dies inside call 3 (index 2), after chunks 0
// and 1 returned. The resumed run must request ONLY chunks 2 and 3 and end with
// exactly the results a clean run produces. Before the fix the resume was
// resumeImpossible: the scan failed and chunks 0-1 were thrown away.
func TestRealtimeScanResumesFromLastFinishedChunk(t *testing.T) {
	withChunkSize(t, 2)
	main := newFakeMainStore(7)

	// Reference: a clean, uninterrupted run.
	cleanStore := newScanStore(t)
	cleanLLM := newFakeLLM(newFakeAccount())
	cleanPM := newTestPM(cleanStore, main, cleanLLM)
	cleanScan, err := cleanPM.CreateScan("realtime")
	require.NoError(t, err)
	require.NoError(t, awaitRun(t, runAsync(cleanPM, cleanScan.ID)))
	want := resultKeys(t, cleanStore, cleanScan.ID)
	require.Len(t, want, 7)

	// Process 1 dies inside chunk 2.
	store := newScanStore(t)
	llm1 := newFakeLLM(newFakeAccount())
	llm1.blockDiscoverAt = 2
	pm1 := newTestPM(store, main, llm1)
	scan, err := pm1.CreateScan("realtime")
	require.NoError(t, err)
	_ = runAsync(pm1, scan.ID)
	<-llm1.entered
	waitPhase(t, store, scan.ID, "groups_enrich", "complete")

	// Process 2 resumes.
	llm2 := newFakeLLM(newFakeAccount())
	pm2 := newTestPM(store, main, llm2)
	require.NoError(t, awaitRun(t, runAsync(pm2, scan.ID)), "an interrupted realtime scan must resume, not fail")

	llm2.mu.Lock()
	calls := llm2.discoverCalls
	llm2.mu.Unlock()
	require.Equal(t, [][]int{{5, 6}, {7}}, calls, "only the chunks the dead process never finished are re-requested")
	require.Equal(t, want, resultKeys(t, store, scan.ID), "resumed results must equal a clean run's")
}

// --- batch -------------------------------------------------------------------

// TestBatchScanCollectedOnceAcrossRestart: the process that submitted the batch
// dies; a second one re-attaches, and the batch is then collected by several
// pollers at once (the poller's author_dedup handler, the attached op's
// heartbeat, a second completed-batch dispatch). Results must be downloaded and
// applied exactly once.
func TestBatchScanCollectedOnceAcrossRestart(t *testing.T) {
	main := newFakeMainStore(7)
	store := newScanStore(t)
	acct := newFakeAccount()

	pm1 := newTestPM(store, main, newFakeLLM(acct))
	scan, err := pm1.CreateScan("batch")
	require.NoError(t, err)
	_ = runAsync(pm1, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	awaitGroupsSettled(t, pm1, store, scan.ID)
	// pm1 is abandoned here: the "process" is gone.

	llm2 := newFakeLLM(acct)
	pm2 := newTestPM(store, main, llm2)
	run := runAsync(pm2, scan.ID)

	acct.setAllStatus("completed")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			pm2.PollBatchPhases(context.Background())
		})
	}
	wg.Wait()
	require.NoError(t, pollUntilDone(t, pm2, run))
	pm2.PollBatchPhases(context.Background()) // a late re-dispatch after completion

	_, creates, applies := llm2.counts()
	require.Equal(t, 0, creates, "the restarted process must not submit a second batch")
	require.Equal(t, 1, applies, "a completed batch is applied once")
	require.Equal(t, 1, acct.count())
	require.Len(t, resultKeys(t, store, scan.ID), 7, "one result per suggestion, no duplicates")
}

// TestBatchCrashAfterCreateReattaches: the process dies after the provider accepted
// the batch but before the phase row learned its id. The phase must have been
// marked "submitting" BEFORE SubmitBatch, so the resume looks the batch up and
// re-attaches instead of launching (and paying for) a second one.
func TestBatchCrashAfterCreateReattaches(t *testing.T) {
	main := newFakeMainStore(7)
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

	llm2 := newFakeLLM(acct)
	pm2 := newTestPM(store, main, finderLLM{fakeLLM: llm2})
	run := runAsync(pm2, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	p, err := store.GetPhase(scan.ID, "full_scan")
	require.NoError(t, err)
	require.Equal(t, "batch_1", p.BatchID, "re-attached to the batch the provider already holds")

	acct.setAllStatus("completed")
	require.NoError(t, pollUntilDone(t, pm2, run))

	_, creates, applies := llm2.counts()
	require.Equal(t, 0, creates, "no second SubmitBatch")
	require.Equal(t, 1, acct.count())
	require.Equal(t, 1, applies)
	require.Len(t, resultKeys(t, store, scan.ID), 7)
}

// --- enrichment, groups mapping, submit-confirmed-absent ----------------------

// TestCrossValidationUsesEnrichedSuggestions: author 1 comes back "medium" and
// enrichment upgrades it to "high". Cross-validation must run once, AFTER both
// enrichments, so the stored result carries the enriched confidence. Before
// the nextPhases fix the first enrichment to finish treated the other's
// not-yet-created row as done and cross-validated un-enriched suggestions.
func TestCrossValidationUsesEnrichedSuggestions(t *testing.T) {
	for range 20 { // the old race needed only a scheduling window
		store := newScanStore(t)
		llm := newFakeLLM(newFakeAccount())
		llm.uncertainFirst = true
		pm := newTestPM(store, newFakeMainStore(3), llm)
		scan, err := pm.CreateScan("realtime")
		require.NoError(t, err)
		require.NoError(t, awaitRun(t, runAsync(pm, scan.ID)))

		rs, err := store.GetScanResults(scan.ID)
		require.NoError(t, err)
		require.Len(t, rs, 3, "one result per suggestion")
		for _, r := range rs {
			require.Equal(t, "high", r.Suggestion.Confidence, "author %v kept its un-enriched confidence", r.Suggestion.AuthorIDs)
		}
	}
}

// TestGroupsBatchDecodedAgainstSubmittedGrouping: the model names a group only
// by index. Between submit and collection the author table changes so that a
// rebuilt grouping would put a DIFFERENT pair at index 0; the collected
// suggestion must still name the pair the batch was asked about.
func TestGroupsBatchDecodedAgainstSubmittedGrouping(t *testing.T) {
	main := newNamedMainStore("Brandon Sanderson", "Brandon Sandersen", "Isaac Asimov")
	store := newScanStore(t)
	acct := newFakeAccount()
	llm := newFakeLLM(acct)
	pm := newTestPM(store, main, llm)
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	run := runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "groups_scan", "submitted")
	waitPhase(t, store, scan.ID, "full_scan", "submitted")

	main.setAuthors([]database.Author{
		{ID: 10, Name: "Aaron Abernathy"}, {ID: 11, Name: "Aaron Abernathey"},
		{ID: 1, Name: "Brandon Sanderson"}, {ID: 2, Name: "Brandon Sandersen"},
		{ID: 3, Name: "Isaac Asimov"},
	})
	acct.setAllStatus("completed")
	require.NoError(t, pollUntilDone(t, pm, run))

	p, err := store.GetPhase(scan.ID, "groups_scan")
	require.NoError(t, err)
	var got []database.ScanSuggestion
	require.NoError(t, json.Unmarshal(p.Suggestions, &got))
	require.Len(t, got, 1)
	require.ElementsMatch(t, []int{1, 2}, got[0].AuthorIDs)
	_, _, applies := llm.counts()
	require.Equal(t, 2, applies, "each of the two batches applied once")
}

// TestBatchSubmittingWithNoBatchSubmitsOnce: a phase left "submitting" whose
// batch the finder confirms does NOT exist (the process died before
// SubmitBatch reached the provider) is submitted exactly once on resume.
func TestBatchSubmittingWithNoBatchSubmitsOnce(t *testing.T) {
	main := newFakeMainStore(4)
	store := newScanStore(t)
	acct := newFakeAccount()
	pm0 := newTestPM(store, main, newFakeLLM(acct))
	scan, err := pm0.CreateScan("batch")
	require.NoError(t, err)
	require.NoError(t, store.UpdateScanStatus(scan.ID, "scanning"))
	require.NoError(t, store.UpdatePhaseStatus(scan.ID, "full_scan", "submitting", ""))

	llm := newFakeLLM(acct)
	pm := newTestPM(store, main, finderLLM{fakeLLM: llm})
	// The pre-seeded "submitting" row is past the resubmit grace.
	pm.now = func() time.Time { return time.Now().Add(2 * submitGrace) }
	run := runAsync(pm, scan.ID)
	waitPhase(t, store, scan.ID, "full_scan", "submitted")
	_, creates, _ := llm.counts()
	require.Equal(t, 1, creates)
	require.Equal(t, 1, acct.count())

	acct.setAllStatus("completed")
	require.NoError(t, pollUntilDone(t, pm, run))
	require.Len(t, resultKeys(t, store, scan.ID), 4)
}

// TestResumedNeverSubmittedPhaseIsLaunchedNotLookedUp: a batch scan is
// resumed while both source phases are still "pending" and neither ever
// reached SubmitBatch (no last-submit record). Such a phase owns no batch, so
// the resume must launch it, not treat it as a crash inside SubmitBatch, which
// would wait out submitGrace (an hour) before submitting.
// groups_scan here has no duplicate groups: nothing to submit at all.
func TestResumedNeverSubmittedPhaseIsLaunchedNotLookedUp(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client func(*fakeLLM) LLM
	}{
		{"plain", func(f *fakeLLM) LLM { return f }},
		{"finder wrapper", func(f *fakeLLM) LLM { return finderLLM{fakeLLM: f} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			main := newFakeMainStore(7)
			store := newScanStore(t)
			acct := newFakeAccount()
			llm := newFakeLLM(acct)
			pm := newTestPM(store, main, tc.client(llm))
			scan, err := pm.CreateScan("batch")
			require.NoError(t, err)
			// The previous process marked the scan running and died before
			// either source phase got as far as submitBatch.
			require.NoError(t, store.UpdateScanStatus(scan.ID, "scanning"))

			run := runAsync(pm, scan.ID)
			waitPhase(t, store, scan.ID, "full_scan", "submitted")
			acct.setAllStatus("completed")
			require.NoError(t, pollUntilDone(t, pm, run))

			_, creates, _ := llm.counts()
			require.Equal(t, 1, creates, "one batch, for the phase that had work")
			require.Equal(t, "complete", phaseStatus(t, pm, scan.ID, "groups_scan"))
			require.Len(t, resultKeys(t, store, scan.ID), 7)
		})
	}
}

// TestLaunchAfterStaleSnapshotDoesNotResubmit: drive read a source phase as
// "pending" and launched it, but before the launched goroutine took the phase
// claim an earlier run in this process got there first — it marked the phase
// "submitting", recorded last_submit_at, and its SubmitBatch errored after
// the provider accepted the batch. The launch must see that attempt inside the claim
// and leave the phase to resolveSubmitting's lookup, not pay for a second
// batch. The two runFullScanBatch calls are that interleaving, in order.
func TestLaunchAfterStaleSnapshotDoesNotResubmit(t *testing.T) {
	main := newFakeMainStore(3)
	store := newScanStore(t)
	acct := newFakeAccount()
	llm := newFakeLLM(acct)
	llm.createErr, llm.createErrAfterAccept = true, true
	pm := newTestPM(store, main, llm)
	scan, err := pm.CreateScan("batch")
	require.NoError(t, err)
	authors, err := main.GetAllAuthors()
	require.NoError(t, err)

	// The earlier run: an ambiguous SubmitBatch failure.
	pm.runFullScanBatch(context.Background(), scan.ID, authors)
	require.Equal(t, "submitted", phaseStatus(t, pm, scan.ID, "full_scan"), "an unconfirmed submit records the job the router stored")
	require.Equal(t, 1, acct.count(), "the provider accepted the first batch")

	// The launch drive decided on from its stale "pending" snapshot.
	pm.runFullScanBatch(context.Background(), scan.ID, authors)

	_, creates, _ := llm.counts()
	require.Equal(t, 1, creates, "a launch must not resubmit a phase that already attempted SubmitBatch")
	require.Equal(t, 1, acct.count())
	require.Equal(t, "submitted", phaseStatus(t, pm, scan.ID, "full_scan"))
}
