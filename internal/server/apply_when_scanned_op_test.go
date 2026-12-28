// file: internal/server/apply_when_scanned_op_test.go
// guid: 9e3b6a14-72c5-4f08-b1d9-58a0c3e7f216

package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
	"github.com/falkcorp/mediacore/tasks"
)

// waitingRunner is the queued apply's single-book runner with the real wait
// (metadatahandler.WaitForBook) and a recorded apply in place of the metadata
// core, so the test observes dispatch and the moment the book is taken.
type waitingRunner struct {
	dispatched chan struct{}
	applied    chan struct{}
	// scanRunningAtApply records whether library.scan was still running when
	// the apply took the book: the change must land DURING the scan.
	scanRunningAtApply atomic.Bool
	reg                *opsregistry.Registry
}

func (r *waitingRunner) RunQueuedApply(ctx context.Context, q metadatahandler.QueuedApply, beat func(string)) error {
	return r.RunQueuedOrganize(ctx, q.BookID, beat)
}

// RunQueuedOrganize is the same wait for library.organize-when-scanned.
func (r *waitingRunner) RunQueuedOrganize(ctx context.Context, bookID string, beat func(string)) error {
	close(r.dispatched)
	release, err := metadatahandler.WaitForBook(ctx, bookID, nil, beat)
	if err != nil {
		return err
	}
	defer release()
	r.scanRunningAtApply.Store(r.reg.LibraryScanRunning())
	close(r.applied)
	return nil
}

// The BLOCKING review requirement: a queued apply must really run while a
// library scan is running, not sit behind it. Enqueued while library.scan is
// registered AND running, it must be dispatched at once (no ConcurrencyKey,
// no Writes conflict at Gate 3b, not held by Gate 3.5 or the pickup gate),
// wait only for its book, and take the book the moment the scanner releases
// it -- with the scan still running.
//
// The library.scan def is the REAL one (RegisterLibraryScanOp) with only its
// Run swapped for a body that holds book-1's scan lock the way the scanner
// does, so its ConcurrencyKey, Writes and priority are production's.
func TestApplyWhenScanned_RunsDuringARunningScanAsSoonAsTheBookFrees(t *testing.T) {
	runsDuringScan(t, applyWhenScannedOpID, metadatahandler.QueuedApply{Kind: metadatahandler.QueuedFetch, BookID: "book-1"})
}

// The same property for library.organize-when-scanned, which differs from
// the metadata def in ID and Plugin ("library"): a gate keyed on either must
// not hold the queued organize behind library.scan.
func TestOrganizeWhenScanned_RunsDuringARunningScanAsSoonAsTheBookFrees(t *testing.T) {
	runsDuringScan(t, organizeWhenScannedOpID, metadatahandler.QueuedApply{Kind: metadatahandler.QueuedOrganize, BookID: "book-1"})
}

func runsDuringScan(t *testing.T, opID string, q metadatahandler.QueuedApply) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	store := newOpsFake(t)
	reg := opsregistry.New(store, slog.New(slog.DiscardHandler), 4, nil)

	src := capOpReg(t)
	require.NoError(t, (&Server{}).RegisterLibraryScanOp(src))
	scanDef, ok := src.Def("library.scan")
	require.True(t, ok)
	scanHolding := make(chan struct{})
	releaseBook := make(chan struct{})
	endScan := make(chan struct{})
	scanDef.Run = func(ctx context.Context, _ json.RawMessage, rep opsregistry.Reporter) error {
		hold, err := scanlock.Books.LockSet(ctx, []string{"book-1"})
		if err != nil {
			return err
		}
		close(scanHolding)
		<-releaseBook
		hold.Release()
		// Keep scanning other books until the test is done.
		for {
			select {
			case <-endScan:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(20 * time.Millisecond):
				_ = rep.UpdateProgress(0, 1, "scanning")
			}
		}
	}
	require.NoError(t, reg.RegisterOp(scanDef))

	runner := &waitingRunner{dispatched: make(chan struct{}), applied: make(chan struct{}), reg: reg}
	s := &Server{opRegistry: reg, applyWhenScannedHandler: runner, queuedOrganizeRunner: runner}
	require.NoError(t, s.RegisterApplyWhenScannedOp(reg))
	reg.Start(ctx)
	defer close(endScan)

	_, err := reg.EnqueueOp(ctx, "library.scan", map[string]any{})
	require.NoError(t, err)
	select {
	case <-scanHolding:
	case <-time.After(10 * time.Second):
		t.Fatal("library.scan never started")
	}
	require.True(t, reg.LibraryScanRunning())

	live := false
	_, err = reg.EnqueueOp(ctx, opID, applyWhenScannedParams{QueuedApply: q, DryRun: &live})
	require.NoError(t, err)
	select {
	case <-runner.dispatched:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s was not dispatched while library.scan ran", opID)
	}
	select {
	case <-runner.applied:
		t.Fatal("the queued apply took book-1 while the scanner held it")
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseBook)
	select {
	case <-runner.applied:
	case <-time.After(5 * time.Second):
		t.Fatal("the queued apply did not run after the scanner released book-1")
	}
	require.True(t, runner.scanRunningAtApply.Load(),
		"the apply must land while the scan is still running, not after it")
}

// batch-apply-candidates never refuses because a scan is running: a book the
// scanner holds past the bound is handed to metadata.apply-when-scanned and
// listed as queued, and every other book is processed as usual.
func TestBatchApplyCandidates_QueuesTheBookTheScannerHoldsInsteadOf409(t *testing.T) {
	withBulkApplyCapServer(t, 100)
	gin.SetMode(gin.TestMode)
	old := batchBookLockWait
	batchBookLockWait = 30 * time.Millisecond
	defer func() { batchBookLockWait = old }()

	store := newOpsFake(t)
	client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "run-1"}}
	s := &Server{store: store, taskClient: func() tasks.Client { return resultRunClient{Client: client, rec: &resultLog{}} }}

	scan, err := scanlock.Books.LockSet(context.Background(), []string{"b1"})
	require.NoError(t, err)
	defer scan.Release()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/metadata/batch-apply-candidates",
		strings.NewReader(`{"operation_id":"op","book_ids":["b1","b2"],"dry_run":false}`))
	c.Request.Header.Set("Content-Type", "application/json")
	s.handleBatchApplyCandidates(c)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), "SCAN_RUNNING")
	var resp struct {
		Data struct {
			Skipped            int      `json:"skipped"`
			QueuedBookIDs      []string `json:"queued_book_ids"`
			QueuedCount        int      `json:"queued_count"`
			QueuedOperationIDs []string `json:"queued_operation_ids"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	got := resp.Data
	require.Equal(t, 1, got.QueuedCount, w.Body.String())
	require.Equal(t, []string{"b1"}, got.QueuedBookIDs)
	require.Equal(t, []string{"run-1"}, got.QueuedOperationIDs)
	require.Len(t, client.Starts(), 1)
	require.Equal(t, tasks.Kind("books.metadata.apply-when-scanned"), client.Starts()[0].Kind)
	// b2 has no stored candidate: processed (skipped), not held back by b1.
	require.Equal(t, 1, got.Skipped)
}

type sentinelRunner struct{ err error }

func (r sentinelRunner) RunQueuedApply(context.Context, metadatahandler.QueuedApply, func(string)) error {
	return r.err
}

// A queued apply that finds itself already applied (a re-run after a restart)
// completes the op; one refused as stale fails it with the reason.
func TestApplyWhenScanned_AlreadyAppliedCompletesAndStaleFails(t *testing.T) {
	for _, tc := range []struct {
		err     error
		wantErr bool
	}{{metadatahandler.ErrQueuedAlreadyApplied, false}, {metadatahandler.ErrQueuedApplyStale, true}} {
		reg := capOpReg(t)
		s := &Server{applyWhenScannedHandler: sentinelRunner{tc.err}}
		require.NoError(t, s.RegisterApplyWhenScannedOp(reg))
		def, ok := reg.Def(applyWhenScannedOpID)
		require.True(t, ok)
		err := def.Run(context.Background(),
			json.RawMessage(`{"kind":"apply-candidate","book_id":"b9","dry_run":false}`), &sdReporter{id: "op-x"})
		if tc.wantErr {
			require.ErrorIs(t, err, metadatahandler.ErrQueuedApplyStale)
		} else {
			require.NoError(t, err)
		}
	}
}

// failingRunner fails the test if the op reaches the apply at all.
type failingRunner struct{ t *testing.T }

func (r failingRunner) RunQueuedApply(context.Context, metadatahandler.QueuedApply, func(string)) error {
	r.t.Error("a preview run reached the apply")
	return nil
}

// Owner rule 2026-09-25: a writing op whose mode is omitted previews. Params
// without dry_run describe the apply and touch nothing -- not even the book's
// scan lock, which a held book proves (a live run would block on it).
func TestApplyWhenScanned_OmittedModeIsAPreview(t *testing.T) {
	reg := capOpReg(t)
	s := &Server{applyWhenScannedHandler: failingRunner{t}}
	require.NoError(t, s.RegisterApplyWhenScannedOp(reg))
	def, ok := reg.Def(applyWhenScannedOpID)
	require.True(t, ok)

	held, err := scanlock.Books.LockSet(context.Background(), []string{"b1"})
	require.NoError(t, err)
	defer held.Release()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, def.Run(ctx, json.RawMessage(`{"kind":"fetch","book_id":"b1"}`), &sdReporter{id: "op-preview"}))
}

type recordingOrganizeRunner struct{ ids []string }

func (r *recordingOrganizeRunner) RunQueuedOrganize(_ context.Context, id string, _ func(string)) error {
	r.ids = append(r.ids, id)
	return nil
}

// A queued organize runs through its own def, library.organize-when-scanned,
// which carries the organize route's permission, and the organize handler's
// runner.
func TestApplyWhenScanned_OrganizeKindRunsTheOrganizeRunner(t *testing.T) {
	reg := capOpReg(t)
	org := &recordingOrganizeRunner{}
	s := &Server{applyWhenScannedHandler: failingRunner{t}, queuedOrganizeRunner: org}
	require.NoError(t, s.RegisterApplyWhenScannedOp(reg))
	def, ok := reg.Def(organizeWhenScannedOpID)
	require.True(t, ok)
	require.Equal(t, []auth.Permission{auth.PermLibraryOrganize}, def.Permissions)
	require.NoError(t, def.Run(context.Background(),
		json.RawMessage(`{"kind":"organize","book_id":"b9","dry_run":false}`), &sdReporter{id: "op-org"}))
	require.Equal(t, []string{"b9"}, org.ids)
}

// No escalation through POST /operations/v2 (any params, def permission
// only): metadata.apply-when-scanned (library.edit_metadata) refuses the
// organize kind, and library.organize-when-scanned (library.organize) refuses
// every metadata kind. Neither reaches a runner.
func TestApplyWhenScanned_EachDefRefusesTheOthersKinds(t *testing.T) {
	reg := capOpReg(t)
	org := &recordingOrganizeRunner{}
	s := &Server{applyWhenScannedHandler: failingRunner{t}, queuedOrganizeRunner: org}
	require.NoError(t, s.RegisterApplyWhenScannedOp(reg))

	meta, ok := reg.Def(applyWhenScannedOpID)
	require.True(t, ok)
	require.Error(t, meta.Run(context.Background(),
		json.RawMessage(`{"kind":"organize","book_id":"b9","dry_run":false}`), &sdReporter{id: "op-1"}))
	require.Empty(t, org.ids, "metadata.apply-when-scanned organized a book")

	orgDef, ok := reg.Def(organizeWhenScannedOpID)
	require.True(t, ok)
	for _, kind := range []string{"apply-candidate", "write-back", "fetch", "op-result-candidate"} {
		require.Error(t, orgDef.Run(context.Background(),
			json.RawMessage(`{"kind":"`+kind+`","book_id":"b9","dry_run":false}`), &sdReporter{id: "op-2"}), kind)
	}
}

func assertReviewReload(t *testing.T, s *Server, before []database.OperationResult, status string) {
	t.Helper()
	require.Len(t, before, 1)
	id := before[0].OperationID
	after, err := resultsOf(s).GetOperationResults(id)
	require.NoError(t, err)
	require.Equal(t, before, after)
	rows, _, err := s.loadOpResultApplyInputs(context.Background(), id)
	require.NoError(t, err)
	row := rows[before[0].BookID]
	require.Equal(t, status, row.Status)
	var result CandidateResult
	require.NoError(t, json.Unmarshal([]byte(row.ResultJSON), &result))
	require.Equal(t, status, result.Status)
}

func TestApplyWhenScanned_ReviewLeavesFetchIntact(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	store := s.storeForWiring()
	results := resultsOf(s)
	s.metadataFetchService = metafetch.NewService(store)
	s.fileIOPool = nil
	duration := 36000
	book, err := store.CreateBook(&database.Book{Title: "A Title", Format: "m4b", Duration: &duration, FilePath: "/lib/An Author/A Title/A Title.m4b"})
	require.NoError(t, err)
	cr := opResultFixture()
	cr.Book.ID = book.ID
	cr.Candidate.DurationSec = duration
	cr.Candidate.Author = "An Author"
	raw, err := json.Marshal(cr)
	require.NoError(t, err)
	require.NoError(t, results.CreateOperationResult(&database.OperationResult{OperationID: "queued", BookID: book.ID, Status: "matched", ResultJSON: string(raw)}))
	before, err := results.GetOperationResults("queued")
	require.NoError(t, err)
	q := metadatahandler.QueuedApply{OperationID: "queued", BookID: book.ID}
	ctx := auth.WithUser(context.Background(), &database.User{ID: "reviewer"})
	require.NoError(t, s.runQueuedOpResultCandidate(ctx, q, func(string) {}))
	assertReviewReload(t, s, before, "applied")
	decisions, err := store.ReviewDecisions("queued")
	require.NoError(t, err)
	require.Equal(t, "reviewer", decisions[book.ID].Actor)
	require.False(t, decisions[book.ID].At.IsZero())
}

// A queued organize starts its own kind, which carries the organize permission.
func TestEnqueueOrganizeWhenScanned_StartsTheOrganizeKind(t *testing.T) {
	client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "run-1"}}
	s := &Server{taskClient: client.Provider()}
	id, err := s.EnqueueOrganizeWhenScanned(t.Context(), "book-1")
	require.NoError(t, err)
	require.Equal(t, "run-1", id)
	require.Equal(t, []string{`books.library.organize-when-scanned live {"kind":"organize","book_id":"book-1"}`}, client.Lines())
}
