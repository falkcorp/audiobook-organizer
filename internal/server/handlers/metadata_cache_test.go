// file: internal/server/handlers/metadata_cache_test.go
// guid: 6b1c0a94-2f7d-4c8e-9a15-3d0e7b28c4f1

// Tests for BatchApplyFromCache's DISPATCH behaviour.
//
// This endpoint used to apply the whole batch inline, and the tests here
// asserted the file-side work (ApplyMetadataFileIO / WriteBackMetadataForBook)
// actually ran — because the original defect was that applied metadata never
// reached the audio files and nothing logged a failure.
//
// That work now happens in the metadata.batch-apply-cached op, so those
// assertions moved to internal/server/batch_apply_one_test.go, against the same
// extracted function the op calls. They were NOT deleted; testing them here
// would now only prove that an op was enqueued.
//
// What is left to test here is the dispatch contract, and it still matters:
// the params are the only thing carrying write_back to the op, and a dropped or
// defaulted flag would silently turn "database only" into "rewrite every file".
// So every assertion below is on a CAPTURED argument value, never mock.Anything.

package handlers_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applycap"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger/logtest"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	handlersmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/mocks"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// batchApplyCtx builds a POST gin context carrying the given JSON body.
func batchApplyCtx(body string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/audiobooks/metadata/batch-apply-cached", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	return c, w
}

// capturingEnqueuer records exactly what was enqueued.
type capturingEnqueuer struct {
	tasks.Client
	kind   tasks.Kind
	params json.RawMessage
	calls  int
	opID   tasks.RunID
	err    error
}

func (e *capturingEnqueuer) Start(_ context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	e.calls++
	e.kind = kind
	e.params = req.Params
	if e.err != nil {
		return tasks.RunRef{}, e.err
	}
	if e.opID == "" {
		return tasks.RunRef{ID: "op-123"}, nil
	}
	return tasks.RunRef{ID: e.opID}, nil
}

// paramsMap decodes the captured params, the shape the job will read.
func paramsMap(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func newDispatchHandler(t *testing.T, ops tasks.Client) *handlers.MetadataCacheHandler {
	t.Helper()
	store := handlersmocks.NewMockMetadataCacheBookStore(t)
	store.EXPECT().GetBookAuthors(mock.Anything).Return(nil, nil).Maybe()
	// No owner rejections unless a test says otherwise (applygate.ReasonOwnerRejected).
	store.EXPECT().ScanPrefix(mock.Anything).Return(nil, nil).Maybe()
	store.EXPECT().GetRaw(mock.Anything).Return(nil, nil).Maybe() // authority lists: no known people
	store.EXPECT().GetBookFilesForIDsCore(mock.Anything).Return(map[string][]database.BookFileCore{}, nil).Maybe()
	svc := handlersmocks.NewMockMetadataCacheFetchService(t)
	return handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.New(func() tasks.Client { return ops }), nil)
}

// TestBatchApplyFromCache_EnqueuesOpWithBookIDs pins the core contract: the
// request returns immediately with an op id instead of holding the connection
// open for the whole batch. A 250-book apply measured 2m0s inline; the browser
// gave up first and reported "session expired, nothing was applied" while the
// server kept writing.
func TestBatchApplyFromCache_EnqueuesOpWithBookIDs(t *testing.T) {
	ops := &capturingEnqueuer{opID: "op-abc"}
	h := newDispatchHandler(t, ops)

	c, w := batchApplyCtx(`{"book_ids":["b1","b2","b3"],"dry_run":false}`)
	h.BatchApplyFromCache(c)

	require.Equal(t, http.StatusAccepted, w.Code, "must return 202, not a completed result")
	require.Equal(t, 1, ops.calls)
	assert.Equal(t, tasks.Kind("books.metadata.batch-apply-cached"), ops.kind)

	p := paramsMap(t, ops.params)
	assert.Equal(t, []any{"b1", "b2", "b3"}, p["book_ids"])

	var body struct {
		Data struct {
			OpID      string `json:"op_id"`
			Requested int    `json:"requested"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "op-abc", body.Data.OpID)
	assert.Equal(t, 3, body.Data.Requested)
}

// TestBatchApplyFromCache_WriteBackDefaultsOn pins the default. An absent
// write_back means TRUE, matching the single-book path. Getting this wrong in
// the params silently turns a tag-writing apply into a database-only one.
func TestBatchApplyFromCache_WriteBackDefaultsOn(t *testing.T) {
	ops := &capturingEnqueuer{}
	h := newDispatchHandler(t, ops)

	c, _ := batchApplyCtx(`{"book_ids":["b1"],"dry_run":false}`)
	h.BatchApplyFromCache(c)

	require.Equal(t, 1, ops.calls)
	assert.Equal(t, true, paramsMap(t, ops.params)["write_back"],
		"absent write_back must reach the op as true")
}

// TestBatchApplyFromCache_WriteBackFalseIsForwarded pins the opt-out surviving
// the hop into the op params. The inverse of the test above, and the reason
// both exist: a params bug that hard-coded true would pass the default test.
func TestBatchApplyFromCache_WriteBackFalseIsForwarded(t *testing.T) {
	ops := &capturingEnqueuer{}
	h := newDispatchHandler(t, ops)

	c, _ := batchApplyCtx(`{"book_ids":["b1"],"write_back":false,"dry_run":false}`)
	h.BatchApplyFromCache(c)

	require.Equal(t, 1, ops.calls)
	assert.Equal(t, false, paramsMap(t, ops.params)["write_back"],
		"write_back=false must reach the op as false")
}

// TestBatchApplyFromCache_NoTaskClientIsAnError guards against a silent
// regression to inline applying. There is deliberately no inline fallback: one
// would be a second implementation that only ever ran when the task client was
// absent, so the tested path and the shipped path would diverge.
func TestBatchApplyFromCache_NoTaskClientIsAnError(t *testing.T) {
	h := newDispatchHandler(t, nil)

	c, w := batchApplyCtx(`{"book_ids":["b1"],"dry_run":false}`)
	h.BatchApplyFromCache(c)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

// TestBatchApplyFromCache_EnqueueFailureIsReported keeps a failed enqueue from
// reading as a successful start. Returning 202 here would tell the UI to poll
// an op id that does not exist.
func TestBatchApplyFromCache_EnqueueFailureIsReported(t *testing.T) {
	ops := &capturingEnqueuer{err: errors.New("registry down")}
	h := newDispatchHandler(t, ops)

	c, w := batchApplyCtx(`{"book_ids":["b1"],"dry_run":false}`)
	h.BatchApplyFromCache(c)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotEqual(t, http.StatusAccepted, w.Code)
}

// TestBatchApplyFromCache_RejectsMalformedBody keeps the binding guard.
func TestBatchApplyFromCache_RejectsMalformedBody(t *testing.T) {
	ops := &capturingEnqueuer{}
	h := newDispatchHandler(t, ops)

	c, w := batchApplyCtx(`{"book_ids":`)
	h.BatchApplyFromCache(c)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, 0, ops.calls, "nothing may be enqueued for an unparseable body")
}

// TestBatchApplyFromCache_RefusesOverTheBulkApplyCap is the bogus-value half of
// the fail-safe pair: one more book than bulk_apply_max_items must be answered
// 422 BULK_APPLY_CAP_EXCEEDED with NOTHING enqueued. The op would refuse too,
// but a refusal that only fired after the 202 would look like a success to the
// caller polling the op id.
func TestBatchApplyFromCache_RefusesOverTheBulkApplyCap(t *testing.T) {
	withBulkApplyCap(t, 3)
	ops := &capturingEnqueuer{opID: "op-never"}
	h := newDispatchHandler(t, ops)

	c, w := batchApplyCtx(`{"book_ids":["b1","b2","b3","b4"],"dry_run":false}`)
	h.BatchApplyFromCache(c)

	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Equal(t, 0, ops.calls, "an over-cap request must not enqueue anything")
	var body struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "BULK_APPLY_CAP_EXCEEDED", body.Code)
	assert.Contains(t, body.Error, "4 items")
	assert.Contains(t, body.Error, "cap is 3")
	assert.Contains(t, body.Error, "bulk_apply_max_items", "the refusal must name the config key that lifts it")
}

// TestBatchApplyFromCache_AllowsExactlyTheCap is the known-good twin: a batch of
// exactly the cap is not "over" it and must dispatch normally. Without this a
// gate that refused everything would pass the test above.
func TestBatchApplyFromCache_AllowsExactlyTheCap(t *testing.T) {
	withBulkApplyCap(t, 3)
	ops := &capturingEnqueuer{opID: "op-cap"}
	h := newDispatchHandler(t, ops)

	c, w := batchApplyCtx(`{"book_ids":["b1","b2","b3"],"dry_run":false}`)
	h.BatchApplyFromCache(c)

	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Equal(t, 1, ops.calls)
	assert.Len(t, paramsMap(t, ops.params)["book_ids"], 3)
}

// TestBatchApplyFromCache_ZeroConfigMeansDefaultNotUnlimited pins the one value
// that must never be honoured literally: a zero in config (the shape a
// full-struct save writes for an unset int) falls back to applycap.Default. It
// does NOT disable the cap.
func TestBatchApplyFromCache_ZeroConfigMeansDefaultNotUnlimited(t *testing.T) {
	withBulkApplyCap(t, 0)
	ops := &capturingEnqueuer{}
	h := newDispatchHandler(t, ops)

	ids := make([]string, applycap.Default+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("b%d", i)
	}
	raw, err := json.Marshal(map[string]any{"book_ids": ids, "dry_run": false})
	require.NoError(t, err)
	c, w := batchApplyCtx(string(raw))
	h.BatchApplyFromCache(c)

	require.Equal(t, http.StatusUnprocessableEntity, w.Code, "a zero cap must mean the default, never unlimited")
	assert.Equal(t, 0, ops.calls)
}

// batchSend posts one chunk of a batch as the given user ("" = no user).
func batchSend(h *handlers.MetadataCacheHandler, user, body string) *httptest.ResponseRecorder {
	c, w := batchApplyCtx(body)
	if user != "" {
		c.Set("auth_user", &database.User{ID: user, Username: user})
	}
	h.BatchApplyFromCache(c)
	return w
}

func chunkBody(ids string, id string, index, total int) string {
	return fmt.Sprintf(`{"book_ids":[%s],"dry_run":false,"batch_id":%q,"batch_total":%d,"batch_index":%d}`, ids, id, total, index)
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Code string `json:"code"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out), w.Body.String())
	return out.Code
}

// TestBatchApplyFromCache_ChunksOfOneBatchAreHeldToItsTotal: the lane sends a
// big apply as several requests with one batch id and the batch's total. The
// server holds the batch to the declared total across the chunks, and says a
// mid-batch refusal left earlier chunks queued.
func TestBatchApplyFromCache_ChunksOfOneBatchAreHeldToItsTotal(t *testing.T) {
	withBulkApplyCap(t, 5)
	ops := &capturingEnqueuer{}
	h := newDispatchHandler(t, ops)

	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", chunkBody(`"a","b","c"`, "B", 0, 5)).Code)
	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", chunkBody(`"d","e"`, "B", 1, 5)).Code)
	w := batchSend(h, "u1", chunkBody(`"f"`, "B", 2, 5))
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, "a sixth book of a five-book batch is refused: %s", w.Body.String())
	assert.Equal(t, "BATCH_EXCEEDED", errCode(t, w))
	assert.NotContains(t, w.Body.String(), "nothing was applied")
	assert.Equal(t, 2, ops.calls, "the refused chunk enqueued nothing")

	w = batchSend(h, "u1", chunkBody(`"a"`, "B", 3, 4))
	require.Equal(t, http.StatusUnprocessableEntity, w.Code)
	assert.Equal(t, "BATCH_TOTAL_MISMATCH", errCode(t, w))
}

// A declared total over the cap is refused on the FIRST chunk, so a client
// cannot chunk its way past the cap with a pile of individually small requests.
func TestBatchApplyFromCache_ABatchTotalOverTheCapIsRefusedUpFront(t *testing.T) {
	withBulkApplyCap(t, 5)
	ops := &capturingEnqueuer{}
	h := newDispatchHandler(t, ops)

	w := batchSend(h, "u1", chunkBody(`"a"`, "B", 0, 6))
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Equal(t, "BULK_APPLY_CAP_EXCEEDED", errCode(t, w))
	assert.Equal(t, 0, ops.calls)
}

// A chunk whose enqueue failed gives its count back, so the retry is not
// refused for counting twice.
func TestBatchApplyFromCache_AFailedEnqueueReleasesTheChunk(t *testing.T) {
	withBulkApplyCap(t, 5)
	ops := &capturingEnqueuer{err: errors.New("queue down")}
	h := newDispatchHandler(t, ops)
	body := chunkBody(`"a","b","c","d","e"`, "B", 0, 5)

	require.Equal(t, http.StatusInternalServerError, batchSend(h, "u1", body).Code)
	ops.err = nil
	w := batchSend(h, "u1", body)
	require.Equal(t, http.StatusAccepted, w.Code, "the retry of a chunk that never ran must be admitted: %s", w.Body.String())
}

// A resent chunk (same index, same books) is neither counted nor queued
// twice: it is answered with the op of its first send.
func TestBatchApplyFromCache_AResentChunkIsIdempotent(t *testing.T) {
	withBulkApplyCap(t, 5)
	ops := &capturingEnqueuer{opID: "op-first"}
	h := newDispatchHandler(t, ops)

	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", chunkBody(`"a","b","c"`, "B", 0, 5)).Code)
	require.Equal(t, 1, ops.calls)
	ops.opID = "op-second"
	w := batchSend(h, "u1", chunkBody(`"c","a","b"`, "B", 0, 5)) // same books, other order
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "op-first", "the resend is answered with the first send's op")
	assert.Equal(t, 1, ops.calls, "the resend queued nothing")
	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", chunkBody(`"d","e"`, "B", 1, 5)).Code, "the resend did not use the second chunk's room")
	assert.Equal(t, 2, ops.calls)
}

// The review's probe: a resend whose enqueue would fail never reaches the
// enqueue, so it cannot Release the chunk that was already queued.
func TestBatchApplyFromCache_AResendCannotUncountAQueuedChunk(t *testing.T) {
	withBulkApplyCap(t, 5)
	ops := &capturingEnqueuer{opID: "op-1"}
	h := newDispatchHandler(t, ops)

	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", chunkBody(`"a","b","c"`, "B", 0, 5)).Code)
	ops.err = errors.New("queue down")
	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", chunkBody(`"a","b","c"`, "B", 0, 5)).Code, "answered from the ledger, no enqueue")
	ops.err = nil
	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", chunkBody(`"d","e"`, "B", 1, 5)).Code)
	w := batchSend(h, "u1", chunkBody(`"f","g","h"`, "B", 2, 5))
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, "8 books of a 5-book batch were not queued: %s", w.Body.String())
	assert.Equal(t, 2, ops.calls)
}

// gatedEnqueuer blocks every Start until release is closed, and counts the
// calls: it simulates a first send whose op id is not recorded yet.
type gatedEnqueuer struct {
	tasks.Client
	release chan struct{}
	entered chan struct{}
	calls   atomic.Int32
	fail    bool
}

func (e *gatedEnqueuer) Start(context.Context, tasks.Kind, tasks.StartRequest) (tasks.RunRef, error) {
	e.calls.Add(1)
	e.entered <- struct{}{}
	select {
	case <-e.release:
	case <-time.After(3 * time.Second): // a wrongly enqueued resend must fail the test, not hang it
		return tasks.RunRef{}, errors.New("gate never released")
	}
	if e.fail {
		return tasks.RunRef{}, errors.New("queue down")
	}
	return tasks.RunRef{ID: "op-gated"}, nil
}

// A resend that arrives while the first send is still being queued (its op id
// is not recorded) is a 409: nothing is enqueued and nothing is released, so
// the first send's chunk stays counted whichever way it ends.
func TestBatchApplyFromCache_AResendWhileTheFirstIsInFlightIs409(t *testing.T) {
	withBulkApplyCap(t, 5)
	ops := &gatedEnqueuer{release: make(chan struct{}), entered: make(chan struct{}, 4)}
	h := newDispatchHandler(t, ops)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- batchSend(h, "u1", chunkBody(`"a","b","c"`, "B", 0, 5)) }()
	<-ops.entered // the first send is inside Start, no op recorded

	w := batchSend(h, "u1", chunkBody(`"a","b","c"`, "B", 0, 5))
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "BATCH_CHUNK_IN_FLIGHT", errCode(t, w))
	assert.EqualValues(t, 1, ops.calls.Load(), "the resend enqueued nothing")

	close(ops.release)
	require.Equal(t, http.StatusAccepted, (<-first).Code)
	// Not released: chunk 0 is still counted, so 3 + 2 fits and one more does not.
	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", chunkBody(`"d","e"`, "B", 1, 5)).Code)
	w = batchSend(h, "u1", chunkBody(`"f"`, "B", 2, 5))
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	// And the finished first send's op is now what a resend gets.
	w = batchSend(h, "u1", chunkBody(`"a","b","c"`, "B", 0, 5))
	require.Equal(t, http.StatusAccepted, w.Code)
	assert.Contains(t, w.Body.String(), "op-gated")
}

// If the first send's enqueue FAILS after an in-flight resend got its 409, the
// chunk was released, so the client's next resend is a new first send: it is
// enqueued (calls == 2) and answered 202.
func TestBatchApplyFromCache_ResendAfterAFailedFirstSendIsEnqueuedAgain(t *testing.T) {
	withBulkApplyCap(t, 5)
	ops := &gatedEnqueuer{release: make(chan struct{}), entered: make(chan struct{}, 4), fail: true}
	h := newDispatchHandler(t, ops)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- batchSend(h, "u1", chunkBody(`"a","b","c"`, "B", 0, 5)) }()
	<-ops.entered
	require.Equal(t, http.StatusConflict, batchSend(h, "u1", chunkBody(`"a","b","c"`, "B", 0, 5)).Code)
	close(ops.release)
	require.Equal(t, http.StatusInternalServerError, (<-first).Code)

	ops.fail = false
	w := batchSend(h, "u1", chunkBody(`"a","b","c"`, "B", 0, 5))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "op-gated")
	assert.NotContains(t, w.Body.String(), "resent", "a new first send, not a resend")
	assert.EqualValues(t, 2, ops.calls.Load(), "the retry was enqueued")
}

// A "resend" that changes anything the op would do (mode, write_back, pins) is
// a different request under the same index: refused, not answered with the
// first send's op.
func TestBatchApplyFromCache_AResendWithAnotherPayloadIsRefused(t *testing.T) {
	withBulkApplyCap(t, 5)
	ops := &capturingEnqueuer{opID: "op-1"}
	h := newDispatchHandler(t, ops)
	base := `{"book_ids":["a","b"],"dry_run":false,"batch_id":"B","batch_total":5,"batch_index":0%s}`
	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", fmt.Sprintf(base, "")).Code)
	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", fmt.Sprintf(base, "")).Code, "the identical resend is fine")
	for name, extra := range map[string]string{
		"mode":       `,"mode":"replace"`,
		"write_back": `,"write_back":false`,
		"pins":       `,"pins":{"a":{"origin":"review_bulk"}}`,
	} {
		w := batchSend(h, "u1", fmt.Sprintf(base, extra))
		assert.Equal(t, http.StatusUnprocessableEntity, w.Code, name+": "+w.Body.String())
		assert.Equal(t, "BATCH_CHUNK_MISMATCH", errCode(t, w), name)
	}
	assert.Equal(t, 1, ops.calls)
}

// A batched chunk with a repeated id is refused: it would inflate the count
// and let different bodies share a digest.
func TestBatchApplyFromCache_ADuplicateIDInABatchedChunkIsRefused(t *testing.T) {
	withBulkApplyCap(t, 5)
	ops := &capturingEnqueuer{}
	h := newDispatchHandler(t, ops)
	w := batchSend(h, "u1", chunkBody(`"a","b","a"`, "B", 0, 5))
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Equal(t, 0, ops.calls)
}

// The same index with other books is a different chunk pretending to be a resend.
func TestBatchApplyFromCache_AResentIndexWithOtherBooksIsRefused(t *testing.T) {
	withBulkApplyCap(t, 5)
	ops := &capturingEnqueuer{opID: "op-1"}
	h := newDispatchHandler(t, ops)

	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", chunkBody(`"a","b","c"`, "B", 0, 5)).Code)
	w := batchSend(h, "u1", chunkBody(`"x","y","z"`, "B", 0, 5))
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Equal(t, "BATCH_CHUNK_MISMATCH", errCode(t, w))
	assert.Equal(t, 1, ops.calls)
}

// Another user cannot poison a batch id: the ledger is keyed by user too.
func TestBatchApplyFromCache_OneUsersBatchIDDoesNotCollideWithAnothers(t *testing.T) {
	withBulkApplyCap(t, 5)
	h := newDispatchHandler(t, &capturingEnqueuer{})

	require.Equal(t, http.StatusAccepted, batchSend(h, "userB", chunkBody(`"x"`, "B", 0, 1)).Code)
	require.Equal(t, http.StatusAccepted, batchSend(h, "userA", chunkBody(`"a","b","c"`, "B", 0, 5)).Code)
	require.Equal(t, http.StatusAccepted, batchSend(h, "userA", chunkBody(`"d","e"`, "B", 1, 5)).Code, "A's batch was not touched by B's")
}

// No batch id keeps the pre-ledger rule: one request, checked against the cap.
// batch_id, batch_total and batch_index go together, and a batched request
// carries at least one id.
func TestBatchApplyFromCache_NoBatchIDIsOneRequestAndHalfABatchIsBad(t *testing.T) {
	withBulkApplyCap(t, 3)
	ops := &capturingEnqueuer{}
	h := newDispatchHandler(t, ops)

	require.Equal(t, http.StatusAccepted, batchSend(h, "u1", `{"book_ids":["a","b","c"],"dry_run":false}`).Code)
	require.Equal(t, http.StatusUnprocessableEntity, batchSend(h, "u1", `{"book_ids":["a","b","c","d"],"dry_run":false}`).Code)
	for name, body := range map[string]string{
		"batch_id without a total":    `{"book_ids":["a"],"dry_run":false,"batch_id":"B","batch_index":0}`,
		"batch_total without an id":   `{"book_ids":["a"],"dry_run":false,"batch_total":3,"batch_index":0}`,
		"batch_id without an index":   `{"book_ids":["a"],"dry_run":false,"batch_id":"B","batch_total":3}`,
		"a negative index":            `{"book_ids":["a"],"dry_run":false,"batch_id":"B","batch_total":3,"batch_index":-1}`,
		"an empty batched request":    `{"book_ids":[],"dry_run":false,"batch_id":"B","batch_total":3,"batch_index":0}`,
		"an index without a batch id": `{"book_ids":["a"],"dry_run":false,"batch_index":0}`,
	} {
		assert.Equal(t, http.StatusBadRequest, batchSend(h, "u1", body).Code, name)
	}
}

// withBulkApplyCap sets config.AppConfig.BulkApplyMaxItems for one test and
// restores the previous value on cleanup.
func withBulkApplyCap(t *testing.T, n int) {
	t.Helper()
	prev := config.Get().BulkApplyMaxItems
	config.SetForTest(func(c *config.Config) { c.BulkApplyMaxItems = n })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.BulkApplyMaxItems = prev }) })
}

// ---------------------------------------------------------------------------
// GetCacheReviewResults — the counts must describe the rows actually returned.
// ---------------------------------------------------------------------------

// reviewCtx builds a GET gin context for the cache review listing.
func reviewCtx(query string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	req := handlers.AsOwner(httptest.NewRequest(http.MethodGet, "/audiobooks/metadata/cache/review?"+query, nil))
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	return c, w
}

// TestGetCacheReviewResults_CountsOnlyReviewableRows pins the fix for a real
// production reporting bug.
//
// The counts were tallied over every row whose BOOK resolved, while the results
// list additionally dropped rows with no cached candidate. On the live server
// that was 10,952 counted against 5,774 returned, so the review rail advertised
// "10730 matched" over a list that could never hold more than 5,774 rows — and
// `errors` was hardcoded 0, so nothing in the payload hinted at the gap.
//
// The fixture reproduces that shape in miniature: four cache summaries, one
// whose book is gone and one with no stored candidate, leaving two reviewable.
func TestGetCacheReviewResults_CountsOnlyReviewableRows(t *testing.T) {
	store := handlersmocks.NewMockMetadataCacheBookStore(t)
	store.EXPECT().GetBookAuthors(mock.Anything).Return(nil, nil).Maybe()
	// No owner rejections unless a test says otherwise (applygate.ReasonOwnerRejected).
	store.EXPECT().ScanPrefix(mock.Anything).Return(nil, nil).Maybe()
	store.EXPECT().GetRaw(mock.Anything).Return(nil, nil).Maybe() // authority lists: no known people
	store.EXPECT().GetBookFilesForIDsCore(mock.Anything).Return(map[string][]database.BookFileCore{}, nil).Maybe()
	svc := handlersmocks.NewMockMetadataCacheFetchService(t)

	ids := []string{"b1", "b2", "b3", "gone"}
	summaries := make([]metafetch.MetadataCacheSummary, 0, len(ids))
	for _, id := range ids {
		summaries = append(summaries, metafetch.MetadataCacheSummary{BookID: id})
	}
	svc.EXPECT().ListCachedSummaries(mock.Anything).Return(summaries, nil)

	// "gone" is a cache entry whose book no longer exists — the class that made
	// total_count overstate by thousands.
	books := []database.Book{{ID: "b1"}, {ID: "b2"}, {ID: "b3"}}
	store.EXPECT().GetBooksByIDs(mock.Anything).Return(books, nil)
	store.EXPECT().GetBookByID("gone").Return(nil, nil).Maybe()
	store.EXPECT().GetBookFiles(mock.Anything).Return(nil, nil).Maybe()

	raw, err := json.Marshal(map[string]any{"title": "T"})
	require.NoError(t, err)
	withCandidate := &metafetch.MetadataCandidateCache{Candidates: []json.RawMessage{raw}}

	svc.EXPECT().GetCachedCandidates("b1").Return(withCandidate, true, nil)
	svc.EXPECT().GetCachedCandidates("b2").Return(withCandidate, true, nil)
	// b3 is cached but holds no candidate: nothing to review, and it must not be
	// counted as though there were.
	svc.EXPECT().GetCachedCandidates("b3").Return(&metafetch.MetadataCandidateCache{}, true, nil)

	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	c, w := reviewCtx("limit=0&offset=0")
	h.GetCacheReviewResults(c)

	require.Equal(t, http.StatusOK, w.Code)
	var body struct {
		Data struct {
			Results      []map[string]any `json:"results"`
			TotalCount   int              `json:"total_count"`
			Matched      int              `json:"matched"`
			NoMatch      int              `json:"no_match"`
			Errors       int              `json:"errors"`
			Unreviewable int              `json:"unreviewable"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))

	// The load-bearing assertion: the advertised total is the number of rows the
	// caller was actually given, not the number of cache entries that exist.
	assert.Len(t, body.Data.Results, 2, "b1 and b2 are the only reviewable rows")
	assert.Equal(t, 2, body.Data.TotalCount, "total_count must not count rows it cannot return")
	assert.Equal(t, 2, body.Data.Matched, "matched must not count the bookless or candidateless rows")
	assert.Equal(t, 0, body.Data.Errors)
	// 4 summaries, 2 reviewable — the gap is reported rather than left to be
	// discovered by subtracting two numbers that never agreed.
	assert.Equal(t, 2, body.Data.Unreviewable)
}

// TestGetCacheReviewResults_UnreviewableSplitByCause pins the breakdown that
// replaced a bare subtraction.
//
// `unreviewable` used to be `total - len(reviewable)`. The number was right and
// useless: on production it read 8,532 with nothing to say about what caused it,
// even though each of the three `continue` statements that drops a row knows
// exactly why it fired. The causes call for opposite remedies — an orphaned row
// can only be reaped, a candidateless one can be refetched — so collapsing them
// into one integer threw away the part an operator needs.
//
// The fixture puts one row in each cause and one reviewable row beside them.
func TestGetCacheReviewResults_UnreviewableSplitByCause(t *testing.T) {
	store := handlersmocks.NewMockMetadataCacheBookStore(t)
	store.EXPECT().GetBookAuthors(mock.Anything).Return(nil, nil).Maybe()
	// No owner rejections unless a test says otherwise (applygate.ReasonOwnerRejected).
	store.EXPECT().ScanPrefix(mock.Anything).Return(nil, nil).Maybe()
	store.EXPECT().GetRaw(mock.Anything).Return(nil, nil).Maybe() // authority lists: no known people
	store.EXPECT().GetBookFilesForIDsCore(mock.Anything).Return(map[string][]database.BookFileCore{}, nil).Maybe()
	svc := handlersmocks.NewMockMetadataCacheFetchService(t)

	ids := []string{"ok", "gone", "empty", "bad"}
	summaries := make([]metafetch.MetadataCacheSummary, 0, len(ids))
	for _, id := range ids {
		summaries = append(summaries, metafetch.MetadataCacheSummary{BookID: id})
	}
	svc.EXPECT().ListCachedSummaries(mock.Anything).Return(summaries, nil)

	// "gone" resolves to no book at all — the orphan cause.
	books := []database.Book{{ID: "ok"}, {ID: "empty"}, {ID: "bad"}}
	store.EXPECT().GetBooksByIDs(mock.Anything).Return(books, nil)
	store.EXPECT().GetBookByID("gone").Return(nil, nil).Maybe()
	store.EXPECT().GetBookFiles(mock.Anything).Return(nil, nil).Maybe()

	raw, err := json.Marshal(map[string]any{"title": "T"})
	require.NoError(t, err)

	svc.EXPECT().GetCachedCandidates("ok").
		Return(&metafetch.MetadataCandidateCache{Candidates: []json.RawMessage{raw}}, true, nil)
	// Cached, but holding nothing — the refetchable cause.
	svc.EXPECT().GetCachedCandidates("empty").
		Return(&metafetch.MetadataCandidateCache{}, true, nil)
	// Cached and non-empty, but the payload will not decode — the repair cause.
	svc.EXPECT().GetCachedCandidates("bad").
		Return(&metafetch.MetadataCandidateCache{
			Candidates: []json.RawMessage{json.RawMessage(`{"title":`)},
		}, true, nil)

	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	c, w := reviewCtx("limit=0&offset=0")
	h.GetCacheReviewResults(c)

	require.Equal(t, http.StatusOK, w.Code)
	var body struct {
		Data struct {
			Results      []map[string]any `json:"results"`
			TotalCount   int              `json:"total_count"`
			Errors       int              `json:"errors"`
			Unreviewable int              `json:"unreviewable"`
			ByCause      struct {
				Orphaned     int `json:"orphaned"`
				NoCandidates int `json:"no_candidates"`
				DecodeErrors int `json:"decode_errors"`
			} `json:"unreviewable_by_cause"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))

	require.Len(t, body.Data.Results, 1, "only \"ok\" is reviewable")
	assert.Equal(t, 1, body.Data.TotalCount)

	// Each cause is attributed to the row that actually caused it.
	assert.Equal(t, 1, body.Data.ByCause.Orphaned, "\"gone\" has no book")
	assert.Equal(t, 1, body.Data.ByCause.NoCandidates, "\"empty\" has no stored candidate")
	assert.Equal(t, 1, body.Data.ByCause.DecodeErrors, "\"bad\" will not unmarshal")
	assert.Equal(t, 1, body.Data.Errors, "decode failures are still reported on their own")

	// The identity that makes the breakdown trustworthy: every dropped row is
	// counted once and only once, so the causes sum to the total, and the total
	// still equals what the old subtraction produced.
	byCause := body.Data.ByCause.Orphaned + body.Data.ByCause.NoCandidates + body.Data.ByCause.DecodeErrors
	assert.Equal(t, body.Data.Unreviewable, byCause, "causes must account for every unreviewable row")
	assert.Equal(t, len(summaries)-body.Data.TotalCount, body.Data.Unreviewable,
		"unreviewable must still equal total minus reviewable")
}

// TestGetCacheReviewResults_FlagsStaleRows pins that the review listing carries
// the age of what it is showing.
//
// MetadataCacheTTL's contract is explicit: entries past it stay readable and
// "the UI flags them and offers a Refresh". This endpoint sent no age at all,
// so the review surface had nothing to flag with. On the live library 5,771 of
// 5,774 reviewable rows were past the TTL -- some of them three months old --
// and every one was presented as though freshly fetched.
func TestGetCacheReviewResults_FlagsStaleRows(t *testing.T) {
	store := handlersmocks.NewMockMetadataCacheBookStore(t)
	store.EXPECT().GetBookAuthors(mock.Anything).Return(nil, nil).Maybe()
	// No owner rejections unless a test says otherwise (applygate.ReasonOwnerRejected).
	store.EXPECT().ScanPrefix(mock.Anything).Return(nil, nil).Maybe()
	store.EXPECT().GetRaw(mock.Anything).Return(nil, nil).Maybe() // authority lists: no known people
	store.EXPECT().GetBookFilesForIDsCore(mock.Anything).Return(map[string][]database.BookFileCore{}, nil).Maybe()
	svc := handlersmocks.NewMockMetadataCacheFetchService(t)

	now := time.Now()
	summaries := []metafetch.MetadataCacheSummary{
		{BookID: "fresh", FetchedAt: now.Add(-24 * time.Hour)},
		{BookID: "stale", FetchedAt: now.Add(-database.MetadataCacheTTL - 24*time.Hour)},
	}
	svc.EXPECT().ListCachedSummaries(mock.Anything).Return(summaries, nil)

	store.EXPECT().GetBooksByIDs(mock.Anything).
		// Real titles: a book with no usable search title is never refetched,
		// so it is not counted stale (cacheRowStale).
		Return([]database.Book{{ID: "fresh", Title: "Fresh Book"}, {ID: "stale", Title: "Stale Book"}}, nil)
	store.EXPECT().GetBookFiles(mock.Anything).Return(nil, nil).Maybe()

	raw, err := json.Marshal(map[string]any{"title": "T"})
	require.NoError(t, err)
	withCandidate := &metafetch.MetadataCandidateCache{Candidates: []json.RawMessage{raw}}
	svc.EXPECT().GetCachedCandidates("fresh").Return(withCandidate, true, nil)
	svc.EXPECT().GetCachedCandidates("stale").Return(withCandidate, true, nil)

	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	c, w := reviewCtx("limit=0&offset=0")
	h.GetCacheReviewResults(c)

	require.Equal(t, http.StatusOK, w.Code)
	var body struct {
		Data struct {
			Results []struct {
				Book struct {
					ID string `json:"id"`
				} `json:"book"`
				FetchedAt *time.Time `json:"fetched_at"`
				IsFresh   *bool      `json:"is_fresh"`
			} `json:"results"`
			TotalCount int `json:"total_count"`
			Stale      int `json:"stale"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))

	require.Len(t, body.Data.Results, 2)
	assert.Equal(t, 2, body.Data.TotalCount, "stale rows are still reviewable, not dropped")

	byID := map[string]*bool{}
	for _, r := range body.Data.Results {
		require.NotNil(t, r.FetchedAt, "every row must carry when it was fetched")
		require.NotNil(t, r.IsFresh, "absent freshness is a different claim from stale")
		byID[r.Book.ID] = r.IsFresh
	}
	assert.True(t, *byID["fresh"], "a one-day-old row is inside the TTL")
	assert.False(t, *byID["stale"], "a row past the TTL must say so")

	// The rail states the size of the problem, so the count covers every
	// reviewable row rather than whatever fraction is on the current page.
	assert.Equal(t, 1, body.Data.Stale)
}

// ---------------------------------------------------------------------------
// ListCachedCandidates — limit/offset, and filtering BEFORE paginating.
//
// This endpoint had no test at all until 2026-09-09, which is how it went on
// accepting `limit` and ignoring it. Production served `?limit=5` as all 40,485
// rows in a 7.35 MB body; the parameter looked supported from the outside, so
// nothing pointed at it.
// ---------------------------------------------------------------------------

// cachedCtx builds a GET gin context for the cached-candidates listing.
func cachedCtx(query string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	req := handlers.AsOwner(httptest.NewRequest(http.MethodGet, "/audiobooks/metadata/cached?"+query, nil))
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	return c, w
}

// cachedBody is the decoded shape of the listing response.
type cachedBody struct {
	Data struct {
		Entries []struct {
			BookID       string `json:"book_id"`
			Title        string `json:"title"`
			ReviewStatus string `json:"review_status"`
		} `json:"entries"`
		Total int `json:"total"`
	} `json:"data"`
}

func decodeCachedBody(t *testing.T, w *httptest.ResponseRecorder) cachedBody {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	var body cachedBody
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	return body
}

// cachedFixture wires n books, all resolvable, with the given review statuses.
// A nil status means the column is unset, which is the "pending" default.
func cachedFixture(t *testing.T, statuses []*string) (*handlersmocks.MockMetadataCacheBookStore, *handlersmocks.MockMetadataCacheFetchService) {
	t.Helper()
	store := handlersmocks.NewMockMetadataCacheBookStore(t)
	store.EXPECT().GetBookAuthors(mock.Anything).Return(nil, nil).Maybe()
	// No owner rejections unless a test says otherwise (applygate.ReasonOwnerRejected).
	store.EXPECT().ScanPrefix(mock.Anything).Return(nil, nil).Maybe()
	store.EXPECT().GetRaw(mock.Anything).Return(nil, nil).Maybe() // authority lists: no known people
	store.EXPECT().GetBookFilesForIDsCore(mock.Anything).Return(map[string][]database.BookFileCore{}, nil).Maybe()
	svc := handlersmocks.NewMockMetadataCacheFetchService(t)

	summaries := make([]metafetch.MetadataCacheSummary, 0, len(statuses))
	books := make([]database.Book, 0, len(statuses))
	for i, st := range statuses {
		id := fmt.Sprintf("b%d", i)
		summaries = append(summaries, metafetch.MetadataCacheSummary{
			BookID:    id,
			FetchedAt: time.Now(),
		})
		books = append(books, database.Book{ID: id, Title: "Title " + id, MetadataReviewStatus: st})
	}
	svc.EXPECT().ListCachedSummaries(mock.Anything).Return(summaries, nil)
	// .Once() is the assertion that the per-book reads are batched: if the
	// handler regressed to a GetBookByID per summary, GetBookByID is not
	// expected on this mock and the test fails on the first call.
	store.EXPECT().GetBooksByIDs(mock.Anything).Return(books, nil).Once()
	return store, svc
}

func TestListCachedCandidates_LimitAndOffsetPageTheResults(t *testing.T) {
	store, svc := cachedFixture(t, make([]*string, 5))
	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)

	c, w := cachedCtx("limit=2")
	h.ListCachedCandidates(c)

	body := decodeCachedBody(t, w)
	require.Len(t, body.Data.Entries, 2, "limit=2 must return two rows")
	assert.Equal(t, "b0", body.Data.Entries[0].BookID)
	assert.Equal(t, "b1", body.Data.Entries[1].BookID)
	// total describes the whole filtered set, not the page: a caller rendering
	// "showing 2 of N" needs N to be what it could page through.
	assert.Equal(t, 5, body.Data.Total)
}

func TestListCachedCandidates_OffsetSkipsIntoTheSet(t *testing.T) {
	store, svc := cachedFixture(t, make([]*string, 5))
	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)

	c, w := cachedCtx("limit=2&offset=2")
	h.ListCachedCandidates(c)

	body := decodeCachedBody(t, w)
	require.Len(t, body.Data.Entries, 2)
	assert.Equal(t, "b2", body.Data.Entries[0].BookID)
	assert.Equal(t, "b3", body.Data.Entries[1].BookID)
	assert.Equal(t, 5, body.Data.Total)
}

// An offset past the end is an empty page, not an error and not a panic on a
// slice bound.
func TestListCachedCandidates_OffsetPastEndIsEmpty(t *testing.T) {
	store, svc := cachedFixture(t, make([]*string, 3))
	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)

	c, w := cachedCtx("offset=99")
	h.ListCachedCandidates(c)

	body := decodeCachedBody(t, w)
	assert.Empty(t, body.Data.Entries)
	assert.Equal(t, 3, body.Data.Total)
}

// The guard on the fix itself: the default must stay "everything", so that
// adding paging did not change what an existing unpaged client receives. Do
// not re-justify this by counting callers — the in-tree caller now sends
// limit=1, and if that were the reason, this test would look obsolete rather
// than load-bearing. It guards the wire contract, which outlives the caller.
func TestListCachedCandidates_NoLimitReturnsEveryRow(t *testing.T) {
	store, svc := cachedFixture(t, make([]*string, 5))
	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)

	c, w := cachedCtx("")
	h.ListCachedCandidates(c)

	body := decodeCachedBody(t, w)
	assert.Len(t, body.Data.Entries, 5)
	assert.Equal(t, 5, body.Data.Total)
}

// Filter first, THEN paginate. Limiting before filtering would take the first
// five rows and then drop the non-pending ones, so `status=pending&limit=5`
// could come back with two rows while thousands of pending books waited.
func TestListCachedCandidates_FiltersBeforePaginating(t *testing.T) {
	matched := "matched"
	// Interleaved on purpose: the pending rows are not the leading ones, so a
	// paginate-then-filter implementation returns fewer rows than asked for.
	store, svc := cachedFixture(t, []*string{&matched, nil, &matched, nil, &matched, nil})
	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)

	c, w := cachedCtx("status=pending&limit=2")
	h.ListCachedCandidates(c)

	body := decodeCachedBody(t, w)
	require.Len(t, body.Data.Entries, 2, "must return two PENDING rows, not two rows that happen to be pending")
	assert.Equal(t, "b1", body.Data.Entries[0].BookID)
	assert.Equal(t, "b3", body.Data.Entries[1].BookID)
	// Three books are pending overall; total reports the filtered set.
	assert.Equal(t, 3, body.Data.Total)
}

func TestListCachedCandidates_StatusMatchedFilters(t *testing.T) {
	matched := "matched"
	store, svc := cachedFixture(t, []*string{&matched, nil, &matched})
	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)

	c, w := cachedCtx("status=matched")
	h.ListCachedCandidates(c)

	body := decodeCachedBody(t, w)
	require.Len(t, body.Data.Entries, 2)
	assert.Equal(t, 2, body.Data.Total)
	for _, e := range body.Data.Entries {
		assert.Equal(t, "matched", e.ReviewStatus)
	}
}

// A cache row whose book is gone is dropped, and the point-read fallback covers
// the batch missing it — the batch returning fewer books than asked for must not
// drop rows that do still exist.
func TestListCachedCandidates_OrphanedRowDroppedViaFallback(t *testing.T) {
	store := handlersmocks.NewMockMetadataCacheBookStore(t)
	store.EXPECT().GetBookAuthors(mock.Anything).Return(nil, nil).Maybe()
	// No owner rejections unless a test says otherwise (applygate.ReasonOwnerRejected).
	store.EXPECT().ScanPrefix(mock.Anything).Return(nil, nil).Maybe()
	store.EXPECT().GetRaw(mock.Anything).Return(nil, nil).Maybe() // authority lists: no known people
	store.EXPECT().GetBookFilesForIDsCore(mock.Anything).Return(map[string][]database.BookFileCore{}, nil).Maybe()
	svc := handlersmocks.NewMockMetadataCacheFetchService(t)

	svc.EXPECT().ListCachedSummaries(mock.Anything).Return([]metafetch.MetadataCacheSummary{
		{BookID: "b1"}, {BookID: "gone"}, {BookID: "b2"},
	}, nil)
	// The batch answers for two of the three.
	store.EXPECT().GetBooksByIDs(mock.Anything).Return([]database.Book{
		{ID: "b1", Title: "One"}, {ID: "b2", Title: "Two"},
	}, nil).Once()
	store.EXPECT().GetBookByID("gone").Return(nil, nil).Once()

	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	c, w := cachedCtx("")
	h.ListCachedCandidates(c)

	body := decodeCachedBody(t, w)
	require.Len(t, body.Data.Entries, 2)
	assert.Equal(t, 2, body.Data.Total)
}

// A failed batch read must not empty the listing: every row falls back to a
// point read. This is the path that turns a transient store error into "you
// have no cached metadata" if it is not handled.
func TestListCachedCandidates_BatchFailureFallsBackToPointReads(t *testing.T) {
	store := handlersmocks.NewMockMetadataCacheBookStore(t)
	store.EXPECT().GetBookAuthors(mock.Anything).Return(nil, nil).Maybe()
	// No owner rejections unless a test says otherwise (applygate.ReasonOwnerRejected).
	store.EXPECT().ScanPrefix(mock.Anything).Return(nil, nil).Maybe()
	store.EXPECT().GetRaw(mock.Anything).Return(nil, nil).Maybe() // authority lists: no known people
	store.EXPECT().GetBookFilesForIDsCore(mock.Anything).Return(map[string][]database.BookFileCore{}, nil).Maybe()
	svc := handlersmocks.NewMockMetadataCacheFetchService(t)

	svc.EXPECT().ListCachedSummaries(mock.Anything).Return([]metafetch.MetadataCacheSummary{
		{BookID: "b1"}, {BookID: "b2"},
	}, nil)
	store.EXPECT().GetBooksByIDs(mock.Anything).Return(nil, errors.New("store down")).Once()
	store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", Title: "One"}, nil).Once()
	store.EXPECT().GetBookByID("b2").Return(&database.Book{ID: "b2", Title: "Two"}, nil).Once()

	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	c, w := cachedCtx("")
	h.ListCachedCandidates(c)

	body := decodeCachedBody(t, w)
	require.Len(t, body.Data.Entries, 2)
	assert.Equal(t, 2, body.Data.Total)
}

// ---------------------------------------------------------------------------
// GetCacheReviewResults — default page size, all=true, and truncation.
// ---------------------------------------------------------------------------

// pagedReviewHandler builds a handler over n reviewable rows (every book
// resolves and every cache entry holds one decodable candidate), so the only
// thing deciding how many rows come back is limit/offset/all.
func pagedReviewHandler(t *testing.T, n int) *handlers.MetadataCacheHandler {
	t.Helper()
	store := handlersmocks.NewMockMetadataCacheBookStore(t)
	store.EXPECT().GetBookAuthors(mock.Anything).Return(nil, nil).Maybe()
	// No owner rejections unless a test says otherwise (applygate.ReasonOwnerRejected).
	store.EXPECT().ScanPrefix(mock.Anything).Return(nil, nil).Maybe()
	store.EXPECT().GetRaw(mock.Anything).Return(nil, nil).Maybe() // authority lists: no known people
	store.EXPECT().GetBookFilesForIDsCore(mock.Anything).Return(map[string][]database.BookFileCore{}, nil).Maybe()
	svc := handlersmocks.NewMockMetadataCacheFetchService(t)

	summaries := make([]metafetch.MetadataCacheSummary, 0, n)
	books := make([]database.Book, 0, n)
	for i := range n {
		id := fmt.Sprintf("b%04d", i)
		summaries = append(summaries, metafetch.MetadataCacheSummary{BookID: id})
		books = append(books, database.Book{ID: id})
	}
	svc.EXPECT().ListCachedSummaries(mock.Anything).Return(summaries, nil)
	store.EXPECT().GetBooksByIDs(mock.Anything).Return(books, nil)
	store.EXPECT().GetBookFiles(mock.Anything).Return(nil, nil).Maybe()

	raw, err := json.Marshal(map[string]any{"title": "T"})
	require.NoError(t, err)
	withCandidate := &metafetch.MetadataCandidateCache{Candidates: []json.RawMessage{raw}}
	svc.EXPECT().GetCachedCandidates(mock.Anything).Return(withCandidate, true, nil)

	return handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
}

type pagedReviewBody struct {
	Data struct {
		Results    []map[string]any `json:"results"`
		TotalCount int              `json:"total_count"`
		Truncated  *bool            `json:"truncated"`
		Limit      *int             `json:"limit"`
	} `json:"data"`
}

func getPagedReview(t *testing.T, n int, query string) pagedReviewBody {
	t.Helper()
	h := pagedReviewHandler(t, n)
	c, w := reviewCtx(query)
	h.GetCacheReviewResults(c)
	require.Equal(t, http.StatusOK, w.Code)
	var body pagedReviewBody
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.NotNil(t, body.Data.Truncated, "truncated must always be present, never omitted")
	require.NotNil(t, body.Data.Limit, "limit must always be present, never omitted")
	return body
}

// TestGetCacheReviewResults_PageSizeAndTruncation pins the cap, the escape hatch
// and the truncation flag together, including the boundary rows on both sides
// of the default page size and of an explicit limit.
func TestGetCacheReviewResults_PageSizeAndTruncation(t *testing.T) {
	cases := []struct {
		name          string
		rows          int
		query         string
		wantReturned  int
		wantTruncated bool
		wantLimit     int
	}{
		// The default cap, with no query at all (the "absent" branch) and with a
		// literal limit=0 (which used to mean "everything").
		{"absent limit is capped", 205, "", 200, true, 200},
		{"limit=0 without all is capped", 205, "limit=0&offset=0", 200, true, 200},
		// Exactly at the default page size the whole set fits: not truncated.
		{"default cap at exactly the page size", 200, "", 200, false, 200},
		{"default cap at page size + 1", 201, "", 200, true, 200},
		// all=true is the escape hatch and must be literally everything, not a
		// larger cap.
		{"all=true returns everything", 205, "all=true", 205, false, 0},
		{"limit=0&all=true returns everything", 205, "limit=0&offset=0&all=true", 205, false, 0},
		{"all=1 is accepted", 205, "all=1", 205, false, 0},
		{"all=false is capped", 205, "all=false", 200, true, 200},
		// An explicit positive limit is honoured exactly; all does not widen it.
		{"explicit limit honoured", 205, "limit=50", 50, true, 50},
		{"explicit limit wins over all=true", 205, "limit=50&all=true", 50, true, 50},
		{"explicit limit at exactly the set size", 50, "limit=50", 50, false, 50},
		{"explicit limit at set size + 1", 51, "limit=50", 50, true, 50},
		// A last page still reports truncated: rows exist before the offset, so
		// the response is not the whole set (GET /operations/timeline's meaning).
		{"last page after an offset", 205, "limit=50&offset=200", 5, true, 50},
		{"offset past the end", 205, "limit=50&offset=500", 0, true, 50},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := getPagedReview(t, tc.rows, tc.query)
			assert.Len(t, body.Data.Results, tc.wantReturned)
			assert.Equal(t, tc.rows, body.Data.TotalCount, "total_count is the whole set, never the page")
			assert.Equal(t, tc.wantTruncated, *body.Data.Truncated)
			assert.Equal(t, tc.wantLimit, *body.Data.Limit)
		})
	}
}

// captureSlog redirects the default logger into a mutex-guarded buffer for the
// test; logtest refuses to run under t.Parallel (the swap is process-global).
func captureSlog(t *testing.T) *logtest.Buffer {
	t.Helper()
	return logtest.Capture(t, slog.LevelDebug)
}

const defaultCapLogLine = "GetCacheReviewResults capped an unpaged request to the default page size"

// TestGetCacheReviewResults_LogsWhenDefaultCapTruncates pins the log half of
// the cap: a truncation the DEFAULT caused is logged (a caller relying on the
// old "everything" behaviour is otherwise invisible), while a truncation the
// caller asked for, and a capped request that happened to fit, are not.
func TestGetCacheReviewResults_LogsWhenDefaultCapTruncates(t *testing.T) {
	t.Run("default cap truncates: logged", func(t *testing.T) {
		buf := captureSlog(t)
		getPagedReview(t, 201, "")
		assert.Contains(t, buf.String(), defaultCapLogLine)
		assert.Contains(t, buf.String(), "total_reviewable=201")
	})
	t.Run("default cap fits: not logged", func(t *testing.T) {
		buf := captureSlog(t)
		getPagedReview(t, 200, "")
		assert.NotContains(t, buf.String(), defaultCapLogLine)
	})
	t.Run("explicit limit truncates: not logged", func(t *testing.T) {
		buf := captureSlog(t)
		getPagedReview(t, 205, "limit=50")
		assert.NotContains(t, buf.String(), defaultCapLogLine)
	})
	t.Run("all=true: not logged", func(t *testing.T) {
		buf := captureSlog(t)
		getPagedReview(t, 205, "all=true")
		assert.NotContains(t, buf.String(), defaultCapLogLine)
	})
}

// activeOps returns an ActiveOpsLister that yields rows/err, standing in for
// database.Store.ListActiveOperationsV2 the way the wiring closure does.
func activeOps(rows []database.OperationV2Row, err error) handlers.ActiveOpsLister {
	return func() ([]database.OperationV2Row, error) { return rows, err }
}

func TestLibraryScanActive_DetectsRunningScan(t *testing.T) {
	assert.True(t, handlers.LibraryScanActive(activeOps([]database.OperationV2Row{
		{DefID: "metadata.batch-apply-cached", Status: "running"},
		{DefID: "library.scan", Status: "running"},
	}, nil)))
}

func TestLibraryScanActive_FalseWhenNoneActive(t *testing.T) {
	assert.False(t, handlers.LibraryScanActive(activeOps(nil, nil)))
}

func TestLibraryScanActive_OtherOpsOnlyIsFalse(t *testing.T) {
	assert.False(t, handlers.LibraryScanActive(activeOps([]database.OperationV2Row{
		{DefID: "metadata.batch-apply-cached", Status: "running"},
	}, nil)))
}

// A lookup error is diagnostic noise, not a reason to fail the request: it
// reads as "not scanning".
func TestLibraryScanActive_StoreErrorIsFalse(t *testing.T) {
	assert.False(t, handlers.LibraryScanActive(activeOps(nil, errors.New("store unavailable"))))
}

func TestLibraryScanActive_NilListerIsFalse(t *testing.T) {
	assert.False(t, handlers.LibraryScanActive(nil))
}

// The slow-request WARN's scan attribute is injected. A handler wired without
// it must omit the key (not report a false "not scanning") and must not panic.
func TestScanActiveLogAttrs(t *testing.T) {
	t.Run("nil func omits the attribute", func(t *testing.T) {
		assert.Nil(t, handlers.ScanActiveLogAttrs(nil))
	})
	t.Run("scanning", func(t *testing.T) {
		assert.Equal(t, []any{"library_scan_active", true}, handlers.ScanActiveLogAttrs(func() bool { return true }))
	})
	t.Run("not scanning", func(t *testing.T) {
		assert.Equal(t, []any{"library_scan_active", false}, handlers.ScanActiveLogAttrs(func() bool { return false }))
	})
}

// TestBatchApplyFromCache_DryRunNeverForwardsOwnerPins pins that the preview
// cannot be made owner-reviewed: a dry-run request carrying a row pin and the
// hashless review_bulk owner marker enqueues the preview op WITHOUT them, so
// every preview row is judged by the hard gate. The real apply forwards both.
func TestBatchApplyFromCache_DryRunNeverForwardsOwnerPins(t *testing.T) {
	// A row pin only travels with a single-book request on the apply path (see
	// TestBatchApplyFromCache_RowPinNeedsASingleBook); the preview ignores it
	// whatever the book count.
	body := `{"book_ids":["b1","b2"],%s"pins":{"b1":{"origin":"%s","content_hash":"h1","source":"Audible","title":"T"},"b2":{"origin":"review_bulk"}}}`

	ops := &capturingEnqueuer{}
	c, _ := batchApplyCtx(fmt.Sprintf(body, `"dry_run":true,`, "row"))
	newDispatchHandler(t, ops).BatchApplyFromCache(c)
	require.Equal(t, 1, ops.calls)
	assert.Equal(t, tasks.Kind("books.metadata.bulk-apply-preview"), ops.kind)
	assert.NotContains(t, paramsMap(t, ops.params), "pins", "the preview must never receive owner pins")

	ops = &capturingEnqueuer{}
	c, _ = batchApplyCtx(fmt.Sprintf(body, `"dry_run":false,`, "review_bulk"))
	newDispatchHandler(t, ops).BatchApplyFromCache(c)
	require.Equal(t, 1, ops.calls)
	assert.Equal(t, tasks.Kind("books.metadata.batch-apply-cached"), ops.kind)
	pins, ok := paramsMap(t, ops.params)["pins"].(map[string]any)
	require.True(t, ok, "the apply must forward the pins")
	assert.Equal(t, map[string]any{"origin": "review_bulk", "source": "", "title": ""}, pins["b2"],
		"the hashless owner marker reaches the op as sent")
}

// A "row" pin is the single-row Apply's: one reviewer, one book. The apply
// lifts gates on the strength of that one look (a folder-derived search's
// identity_stale among them), so a request that pairs a row pin with other
// books is a 400 and enqueues nothing; the same pin on a one-book request is
// accepted and forwarded.
func TestBatchApplyFromCache_RowPinNeedsASingleBook(t *testing.T) {
	rowPin := `{"origin":"row","content_hash":"h1","source":"Audible","title":"T"}`

	t.Run("row pin with several books is refused", func(t *testing.T) {
		ops := &capturingEnqueuer{}
		c, w := batchApplyCtx(`{"book_ids":["b1","b2"],"dry_run":false,"pins":{"b1":` + rowPin + `}}`)
		newDispatchHandler(t, ops).BatchApplyFromCache(c)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Zero(t, ops.calls, "nothing may be enqueued")
		assert.Contains(t, w.Body.String(), "single-book")
	})
	t.Run("row pin on a book that is not the only one is still refused", func(t *testing.T) {
		ops := &capturingEnqueuer{}
		c, w := batchApplyCtx(`{"book_ids":["b1","b2"],"dry_run":false,"pins":{"b1":{"origin":"review_bulk"},"b2":` + rowPin + `}}`)
		newDispatchHandler(t, ops).BatchApplyFromCache(c)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Zero(t, ops.calls)
	})
	t.Run("row pin with one book is forwarded", func(t *testing.T) {
		ops := &capturingEnqueuer{}
		c, w := batchApplyCtx(`{"book_ids":["b1"],"dry_run":false,"pins":{"b1":` + rowPin + `}}`)
		newDispatchHandler(t, ops).BatchApplyFromCache(c)
		require.Equal(t, http.StatusAccepted, w.Code)
		require.Equal(t, 1, ops.calls)
		assert.Contains(t, paramsMap(t, ops.params), "pins")
	})
	t.Run("bulk pins with several books are untouched", func(t *testing.T) {
		ops := &capturingEnqueuer{}
		c, w := batchApplyCtx(`{"book_ids":["b1","b2"],"dry_run":false,"pins":{"b1":{"origin":"review_bulk"},"b2":{"origin":"review_bulk"}}}`)
		newDispatchHandler(t, ops).BatchApplyFromCache(c)
		assert.Equal(t, http.StatusAccepted, w.Code)
		assert.Equal(t, 1, ops.calls)
	})
}

// The review page's bulk toggle (owner ruling 2026-09-27): only "replace" is
// forwarded to the op; "fill" and an absent mode enqueue identical params (so
// a fill request still merges with a queued run from before the toggle); the
// dry run never forwards a mode; any other value is a 400 and enqueues nothing.
func TestBatchApplyFromCache_BulkMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		wantMode any // nil = no "mode" key in the enqueued params
	}{
		{"absent", `{"book_ids":["b1"],"dry_run":false}`, nil},
		{"fill", `{"book_ids":["b1"],"dry_run":false,"mode":"fill"}`, nil},
		{"replace", `{"book_ids":["b1"],"dry_run":false,"mode":"replace"}`, "replace"},
		{"dry run replace", `{"book_ids":["b1"],"dry_run":true,"mode":"replace"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := &capturingEnqueuer{}
			c, w := batchApplyCtx(tc.body)
			newDispatchHandler(t, ops).BatchApplyFromCache(c)
			require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
			require.Equal(t, 1, ops.calls)
			p := paramsMap(t, ops.params)
			mode, has := p["mode"]
			if tc.wantMode == nil {
				assert.False(t, has, "params %v must carry no mode", p)
			} else {
				assert.Equal(t, tc.wantMode, mode)
			}
		})
	}

	ops := &capturingEnqueuer{}
	c, w := batchApplyCtx(`{"book_ids":["b1"],"dry_run":false,"mode":"overwrite"}`)
	newDispatchHandler(t, ops).BatchApplyFromCache(c)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Zero(t, ops.calls, "an invalid mode enqueues nothing")
}

// listingFieldsStore is the mock store plus database.BookListingFieldsReader,
// the capability the production store (memdb-backed) has.
type listingFieldsStore struct {
	*handlersmocks.MockMetadataCacheBookStore
	fields map[string]database.BookListingFields
	asked  int
}

func (s *listingFieldsStore) GetBookListingFields(ids []string) (map[string]database.BookListingFields, error) {
	s.asked = len(ids)
	out := map[string]database.BookListingFields{}
	for _, id := range ids {
		if f, ok := s.fields[id]; ok {
			out[id] = f
		}
	}
	return out, nil
}

// With the listing-fields capability, the handler reads title and review
// status from it and makes NO full book read: GetBooksByIDs and GetBookByID
// have no expectation on the mock, so a call to either fails the test. That
// full read (two Pebble point reads and a JSON decode per cached book) was
// seconds of every request on production.
func TestListCachedCandidates_UsesListingFieldsNotFullBookReads(t *testing.T) {
	mockStore := handlersmocks.NewMockMetadataCacheBookStore(t)
	mockStore.EXPECT().GetBookAuthors(mock.Anything).Return(nil, nil).Maybe()
	// No owner rejections unless a test says otherwise (applygate.ReasonOwnerRejected).
	mockStore.EXPECT().ScanPrefix(mock.Anything).Return(nil, nil).Maybe()
	mockStore.EXPECT().GetRaw(mock.Anything).Return(nil, nil).Maybe()
	mockStore.EXPECT().GetBookFilesForIDsCore(mock.Anything).Return(map[string][]database.BookFileCore{}, nil).Maybe()
	store := &listingFieldsStore{MockMetadataCacheBookStore: mockStore, fields: map[string]database.BookListingFields{
		"b0": {Title: "Zero", MetadataReviewStatus: "matched"},
		"b1": {Title: "One"},
		"b3": {Title: "Three", MetadataReviewStatus: "pending"},
	}}
	svc := handlersmocks.NewMockMetadataCacheFetchService(t)
	svc.EXPECT().ListCachedSummaries(mock.Anything).Return([]metafetch.MetadataCacheSummary{
		{BookID: "b0"}, {BookID: "b1"}, {BookID: "gone"}, {BookID: "b3"},
	}, nil)

	h := handlers.NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	c, w := cachedCtx("status=pending&limit=1")
	h.ListCachedCandidates(c)

	body := decodeCachedBody(t, w)
	require.Len(t, body.Data.Entries, 1)
	assert.Equal(t, "b1", body.Data.Entries[0].BookID)
	assert.Equal(t, "One", body.Data.Entries[0].Title)
	assert.Equal(t, 2, body.Data.Total, "b1 and b3 are pending; b0 is matched; gone is an orphan")
	assert.Equal(t, 4, store.asked)
}
