// file: internal/server/handlers/review/handler_test.go
// guid: 8e4a1c72-3d95-4b60-a7f1-9c2e6b0d5f83

// Tests for the universal review-queue handlers. The store is exercised through
// a REAL pebble-backed *database.PebbleStore (which implements the ReviewStore
// interface), matching the dedup handler tests' real-store approach. There is at
// least one test per public endpoint plus the apply-registry and bulk-guard
// paths.

package reviewhandler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/regroup"
	reviewhandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/review"
)

func init() { gin.SetMode(gin.TestMode) }

func newTestStore(t *testing.T) *database.PebbleStore {
	t.Helper()
	s, err := database.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	s.WaitForWarmup()
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// seed writes an OLD-SHAPE hold: payload "{}" with no recommendedAction, exactly
// like the ~356 holds already sitting in prod's queue. Approve treats those as
// insufficient-evidence and refuses them without an explicit action, so tests that
// exercise the approve path use seedAction instead.
func seed(t *testing.T, s *database.PebbleStore, kind, dedupKey string) database.ReviewItem {
	t.Helper()
	return seedPayload(t, s, kind, dedupKey, "{}")
}

// seedAction writes a hold carrying a recommendation, the shape every hold written
// after 2026-08-06 has.
func seedAction(t *testing.T, s *database.PebbleStore, kind, dedupKey, action string) database.ReviewItem {
	t.Helper()
	return seedPayload(t, s, kind, dedupKey,
		`{"folder":"/f/`+dedupKey+`","recommendedAction":"`+action+`","recommendationReason":"test"}`)
}

func seedPayload(t *testing.T, s *database.PebbleStore, kind, dedupKey, payload string) database.ReviewItem {
	t.Helper()
	it, err := s.UpsertReviewItem(database.ReviewItem{
		Kind:      kind,
		DedupKey:  dedupKey,
		FolderRef: "/f/" + dedupKey,
		Summary:   "s",
		Payload:   payload,
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	return it
}

func doReq(t *testing.T, fn gin.HandlerFunc, method, url string, body any, params gin.Params) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, url, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c.Request = req
	c.Params = params
	fn(c)
	return w
}

func decodeBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode body %q: %v", w.Body.String(), err)
	}
	return m
}

func TestGetReviewCount(t *testing.T) {
	s := newTestStore(t)
	seed(t, s, "regroup.multidisc", "m1")
	seed(t, s, "regroup.multidisc", "m2")
	seed(t, s, "regroup.anthology", "a1")
	h := reviewhandler.New(s, func() bool { return true }, nil)

	w := doReq(t, h.GetReviewCount, http.MethodGet, "/review/count", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	body := decodeBody(t, w)
	data := body["data"].(map[string]any)
	if data["count"].(float64) != 3 {
		t.Fatalf("expected count 3, got %v", data["count"])
	}
	byKind := data["by_kind"].(map[string]any)
	if byKind["regroup.multidisc"].(float64) != 2 {
		t.Fatalf("expected 2 multidisc, got %v", byKind["regroup.multidisc"])
	}
}

func TestListReviewItems(t *testing.T) {
	s := newTestStore(t)
	seed(t, s, "regroup.multidisc", "m1")
	seed(t, s, "regroup.anthology", "a1")
	h := reviewhandler.New(s, func() bool { return true }, nil)

	// Default (pending) + kind filter.
	w := doReq(t, h.ListReviewItems, http.MethodGet, "/review/items?kind=regroup.multidisc", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	body := decodeBody(t, w)
	if body["count"].(float64) != 1 {
		t.Fatalf("expected count 1 for multidisc, got %v", body["count"])
	}
	items := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}
}

// TestListReviewItems_SearchParam covers `q` reaching the store filter.
//
// The seeded rows share a Summary ("s") and differ in dedup key -- and, because
// seedPayload DERIVES FolderRef from the dedup key, in folder_ref too. So the
// needle reaches the store through two fields, not one: this pins that `q`
// travels from the query string into ReviewFilter.Search at all, and nothing
// about WHICH field matched (the store test owns that). A handler that ignored
// `q` returns every row and fails on the count.
func TestListReviewItems_SearchParam(t *testing.T) {
	s := newTestStore(t)
	seed(t, s, "regroup.multidisc", "alpha")
	seed(t, s, "regroup.multidisc", "beta")
	seed(t, s, "regroup.anthology", "alphabet")
	h := reviewhandler.New(s, func() bool { return true }, nil)

	countFor := func(t *testing.T, url string) (float64, int) {
		t.Helper()
		w := doReq(t, h.ListReviewItems, http.MethodGet, url, nil, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d: %s", url, w.Code, w.Body.String())
		}
		body := decodeBody(t, w)
		return body["count"].(float64), len(body["items"].([]any))
	}

	// "alpha" is a substring of both "alpha" and "alphabet", so this also pins
	// that the match is a substring and not an equality.
	if count, n := countFor(t, "/review/items?q=alpha"); count != 2 || n != 2 {
		t.Fatalf("q=alpha: want 2 matches, got count=%v len=%d", count, n)
	}
	// Composes with kind rather than replacing it.
	if count, n := countFor(t, "/review/items?q=alpha&kind=regroup.anthology"); count != 1 || n != 1 {
		t.Fatalf("q=alpha&kind=anthology: want 1, got count=%v len=%d", count, n)
	}
	// An absent q is the pre-existing behaviour exactly: no narrowing.
	if count, _ := countFor(t, "/review/items"); count != 3 {
		t.Fatalf("no q: want the whole queue (3), got %v", count)
	}
	// A q matching nothing is an empty list, NOT an unfiltered one -- the failure
	// mode where a dropped param silently means "everything".
	if count, n := countFor(t, "/review/items?q=nothingmatchesthis"); count != 0 || n != 0 {
		t.Fatalf("q=miss: want 0, got count=%v len=%d", count, n)
	}
}

// The action filter and the by_action counts read the same suggestion, and an item
// without one is under insufficient-evidence in both.
func TestReviewItems_BySuggestedAction(t *testing.T) {
	s := newTestStore(t)
	seedAction(t, s, "regroup.multidisc", "m1", regroup.ActionCombine)
	seedAction(t, s, "regroup.ambiguous", "v1", regroup.ActionVersionGroup)
	seedAction(t, s, "regroup.ambiguous", "v2", regroup.ActionVersionGroup)
	seed(t, s, "regroup.ambiguous", "old")
	h := reviewhandler.New(s, func() bool { return true }, nil)

	w := doReq(t, h.GetReviewCount, http.MethodGet, "/review/count?by=action", nil, nil)
	byAction := decodeBody(t, w)["data"].(map[string]any)["by_action"].(map[string]any)
	for action, want := range map[string]float64{
		regroup.ActionCombine: 1, regroup.ActionVersionGroup: 2, regroup.ActionInsufficientEvidence: 1,
	} {
		if byAction[action] != want {
			t.Errorf("by_action[%s] = %v, want %v", action, byAction[action], want)
		}
		w := doReq(t, h.ListReviewItems, http.MethodGet, "/review/items?limit=1&action="+action, nil, nil)
		if got := decodeBody(t, w)["total"]; got != want {
			t.Errorf("total for action=%s is %v, want %v (counted before the page is cut)", action, got, want)
		}
	}
	w = doReq(t, h.GetReviewCount, http.MethodGet, "/review/count", nil, nil)
	if _, ok := decodeBody(t, w)["data"].(map[string]any)["by_action"]; ok {
		t.Error("the polled count must not decode every payload")
	}
}

func TestApproveReviewItem_NoHandler_MarksApproved(t *testing.T) {
	s := newTestStore(t)
	it := seedAction(t, s, "regroup.multidisc", "m1", regroup.ActionCombine)
	h := reviewhandler.New(s, func() bool { return true }, nil) // no apply handlers registered (A1 state)

	w := doReq(t, h.ApproveReviewItem, http.MethodPost, "/review/items/"+it.ID+"/approve", nil,
		gin.Params{{Key: "id", Value: it.ID}})
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	body := decodeBody(t, w)
	data := body["data"].(map[string]any)
	if data["note"] == nil {
		t.Fatal("expected a note when no apply handler is registered")
	}
	item := data["item"].(map[string]any)
	if item["status"] != database.ReviewStatusApproved {
		t.Fatalf("expected status approved, got %v", item["status"])
	}
}

func TestApproveReviewItem_WithHandler_MarksApplied(t *testing.T) {
	s := newTestStore(t)
	it := seedAction(t, s, "regroup.multidisc", "m1", regroup.ActionCombine)
	h := reviewhandler.New(s, func() bool { return true }, nil)

	var applied bool
	h.RegisterApplyHandler(regroup.ActionCombine, func(_ context.Context, item database.ReviewItem) error {
		applied = true
		if item.ID != it.ID {
			t.Errorf("apply handler got wrong item: %s", item.ID)
		}
		return nil
	})

	w := doReq(t, h.ApproveReviewItem, http.MethodPost, "/review/items/"+it.ID+"/approve", nil,
		gin.Params{{Key: "id", Value: it.ID}})
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if !applied {
		t.Fatal("expected apply handler to be invoked")
	}
	item := decodeBody(t, w)["data"].(map[string]any)["item"].(map[string]any)
	if item["status"] != database.ReviewStatusApplied {
		t.Fatalf("expected status applied, got %v", item["status"])
	}
}

func TestApproveReviewItem_HandlerError_StaysPending(t *testing.T) {
	s := newTestStore(t)
	it := seedAction(t, s, "regroup.multidisc", "m1", regroup.ActionCombine)
	h := reviewhandler.New(s, func() bool { return true }, nil)
	h.RegisterApplyHandler(regroup.ActionCombine, func(_ context.Context, _ database.ReviewItem) error {
		return database.NothingWritten(context.DeadlineExceeded) // an apply failure before any write
	})

	w := doReq(t, h.ApproveReviewItem, http.MethodPost, "/review/items/"+it.ID+"/approve", nil,
		gin.Params{{Key: "id", Value: it.ID}})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when apply handler fails, got %d: %s", w.Code, w.Body.String())
	}
	// The item must NOT have advanced past pending — approve is not idempotent
	// over a failed apply (B2 relies on this: a failed collapse leaves the hold
	// re-approvable rather than stranded as "applied").
	fetched, _ := s.GetReviewItem(it.ID)
	if fetched.Status != database.ReviewStatusPending {
		t.Fatalf("expected status to stay pending after apply failure, got %q", fetched.Status)
	}
}

// TestApproveReviewItem_ApplyGateOff_ApprovesNotApplies is the core safety test for
// the global "big switch": with the gate OFF, approving a hold that HAS a registered
// apply handler must record the decision as "approved" WITHOUT executing the handler
// (nothing merges), and stay visible/reviewable.
func TestApproveReviewItem_ApplyGateOff_ApprovesNotApplies(t *testing.T) {
	s := newTestStore(t)
	it := seedAction(t, s, "regroup.multidisc", "m1", regroup.ActionCombine)
	applied := false
	h := reviewhandler.New(s, func() bool { return false }, nil) // switch OFF
	h.RegisterApplyHandler(regroup.ActionCombine, func(_ context.Context, _ database.ReviewItem) error {
		applied = true
		return nil
	})

	w := doReq(t, h.ApproveReviewItem, http.MethodPost, "/review/items/"+it.ID+"/approve", nil,
		gin.Params{{Key: "id", Value: it.ID}})
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if applied {
		t.Fatal("apply handler MUST NOT run while the global apply switch is off")
	}
	fetched, _ := s.GetReviewItem(it.ID)
	if fetched.Status != database.ReviewStatusApproved {
		t.Fatalf("expected status 'approved' (not applied) with switch off, got %q", fetched.Status)
	}
}

// TestApproveReviewItem_ApplyGateOn_Applies verifies that flipping the switch ON makes
// approve execute the registered handler and mark the item "applied".
func TestApproveReviewItem_ApplyGateOn_Applies(t *testing.T) {
	s := newTestStore(t)
	it := seedAction(t, s, "regroup.multidisc", "m1", regroup.ActionCombine)
	applied := false
	h := reviewhandler.New(s, func() bool { return true }, nil) // switch ON
	h.RegisterApplyHandler(regroup.ActionCombine, func(_ context.Context, _ database.ReviewItem) error {
		applied = true
		return nil
	})

	w := doReq(t, h.ApproveReviewItem, http.MethodPost, "/review/items/"+it.ID+"/approve", nil,
		gin.Params{{Key: "id", Value: it.ID}})
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if !applied {
		t.Fatal("apply handler must run when the global apply switch is on")
	}
	fetched, _ := s.GetReviewItem(it.ID)
	if fetched.Status != database.ReviewStatusApplied {
		t.Fatalf("expected status 'applied' with switch on, got %q", fetched.Status)
	}
}

func TestApproveReviewItem_NotFound(t *testing.T) {
	s := newTestStore(t)
	h := reviewhandler.New(s, func() bool { return true }, nil)
	w := doReq(t, h.ApproveReviewItem, http.MethodPost, "/review/items/missing/approve", nil,
		gin.Params{{Key: "id", Value: "missing"}})
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRejectReviewItem(t *testing.T) {
	s := newTestStore(t)
	it := seed(t, s, "regroup.anthology", "a1")
	h := reviewhandler.New(s, func() bool { return true }, nil)

	w := doReq(t, h.RejectReviewItem, http.MethodPost, "/review/items/"+it.ID+"/reject", nil,
		gin.Params{{Key: "id", Value: it.ID}})
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	fetched, _ := s.GetReviewItem(it.ID)
	if fetched.Status != database.ReviewStatusRejected {
		t.Fatalf("expected persisted rejected status, got %q", fetched.Status)
	}
}

func TestBulkReviewAction_RejectByKind(t *testing.T) {
	s := newTestStore(t)
	seed(t, s, "regroup.multidisc", "m1")
	seed(t, s, "regroup.multidisc", "m2")
	seed(t, s, "regroup.anthology", "a1")
	h := reviewhandler.New(s, func() bool { return true }, nil)

	w := doReq(t, h.BulkReviewAction, http.MethodPost, "/review/bulk",
		map[string]any{"action": "reject", "kind": "regroup.multidisc"}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	data := decodeBody(t, w)["data"].(map[string]any)
	if data["processed"].(float64) != 2 {
		t.Fatalf("expected 2 processed, got %v", data["processed"])
	}
	// The anthology item must be untouched.
	if got, _ := s.CountReviewItems(database.ReviewStatusPending); got != 1 {
		t.Fatalf("expected 1 pending remaining, got %d", got)
	}
	if got, _ := s.CountReviewItems(database.ReviewStatusRejected); got != 2 {
		t.Fatalf("expected 2 rejected, got %d", got)
	}
}

// A kind-scoped bulk action leaves out the items the reviewer skipped for now.
func TestBulkReviewAction_KindScopedHonoursExcludeIDs(t *testing.T) {
	s := newTestStore(t)
	seed(t, s, "regroup.multidisc", "m1")
	skipped := seed(t, s, "regroup.multidisc", "m2")
	h := reviewhandler.New(s, func() bool { return true }, nil)

	w := doReq(t, h.BulkReviewAction, http.MethodPost, "/review/bulk",
		map[string]any{"action": "reject", "kind": "regroup.multidisc", "exclude_ids": []string{skipped.ID}}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if data := decodeBody(t, w)["data"].(map[string]any); data["processed"].(float64) != 1 {
		t.Fatalf("expected 1 processed, got %v", data["processed"])
	}
	if got, _ := s.GetReviewItem(skipped.ID); got.Status != database.ReviewStatusPending {
		t.Fatalf("skipped item status = %q, want pending", got.Status)
	}
}

func TestBulkReviewAction_ByIDs(t *testing.T) {
	s := newTestStore(t)
	a := seedAction(t, s, "regroup.multidisc", "m1", regroup.ActionCombine)
	b := seedAction(t, s, "regroup.multidisc", "m2", regroup.ActionCombine)
	h := reviewhandler.New(s, func() bool { return true }, nil)

	w := doReq(t, h.BulkReviewAction, http.MethodPost, "/review/bulk",
		map[string]any{"action": "approve", "ids": []string{a.ID, b.ID}}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	data := decodeBody(t, w)["data"].(map[string]any)
	if data["processed"].(float64) != 2 {
		t.Fatalf("expected 2 processed, got %v", data["processed"])
	}
}

func TestBulkReviewAction_RejectsUnscoped(t *testing.T) {
	s := newTestStore(t)
	seed(t, s, "regroup.multidisc", "m1")
	h := reviewhandler.New(s, func() bool { return true }, nil)

	// Neither kind nor ids → must be refused, and nothing changed.
	w := doReq(t, h.BulkReviewAction, http.MethodPost, "/review/bulk",
		map[string]any{"action": "reject"}, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unscoped bulk, got %d: %s", w.Code, w.Body.String())
	}
	if got, _ := s.CountReviewItems(database.ReviewStatusPending); got != 1 {
		t.Fatalf("unscoped bulk must not mutate; expected 1 pending, got %d", got)
	}
}

func TestBulkReviewAction_InvalidAction(t *testing.T) {
	s := newTestStore(t)
	h := reviewhandler.New(s, func() bool { return true }, nil)
	w := doReq(t, h.BulkReviewAction, http.MethodPost, "/review/bulk",
		map[string]any{"action": "delete", "kind": "regroup.multidisc"}, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid action, got %d", w.Code)
	}
}

// GET /review/items?limit= is refused, not reinterpreted, when it is not a page
// size the store will honour. The store treats limit<=0 as a default page of 50,
// so a client sending 0 for "everything" would get 50 rows and a total that
// disagrees — the exact silent truncation the replay handler shipped with.
func TestListReviewItems_RefusesUnboundedOrOversizedLimit(t *testing.T) {
	s := newTestStore(t)
	seed(t, s, "regroup.multidisc", "m1")
	h := reviewhandler.New(s, func() bool { return true }, nil)

	for _, limit := range []string{"0", "-1", "1001", "99999", "all", "1e3"} {
		t.Run("limit="+limit, func(t *testing.T) {
			w := doReq(t, h.ListReviewItems, http.MethodGet, "/review/items?limit="+limit, nil, nil)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("limit=%s: code %d, want 400; body %s", limit, w.Code, w.Body.String())
			}
			body := decodeBody(t, w)
			if body["code"] != "REVIEW_LIST_LIMIT_INVALID" {
				t.Fatalf("limit=%s: code field = %v, want REVIEW_LIST_LIMIT_INVALID", limit, body["code"])
			}
		})
	}

	// The boundaries themselves are accepted, and an absent limit still defaults.
	for _, q := range []string{"?limit=1", "?limit=1000", ""} {
		w := doReq(t, h.ListReviewItems, http.MethodGet, "/review/items"+q, nil, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%q: code %d, want 200; body %s", q, w.Code, w.Body.String())
		}
	}
	w := doReq(t, h.ListReviewItems, http.MethodGet, "/review/items", nil, nil)
	if got := decodeBody(t, w)["limit"]; got != float64(50) {
		t.Fatalf("default limit echoed as %v, want 50", got)
	}
}

// offset gets the same treatment as limit: the store used to clamp a negative
// offset to 0 and the handler used to turn a non-integer into 0, both silently,
// so a paging client that trusted the echoed offset could walk page one forever.
func TestListReviewItems_RefusesInvalidOffset(t *testing.T) {
	s := newTestStore(t)
	seed(t, s, "regroup.multidisc", "m1")
	seed(t, s, "regroup.multidisc", "m2")
	h := reviewhandler.New(s, func() bool { return true }, nil)

	for _, offset := range []string{"-1", "-50", "abc", "1.5", "1e3", " 1"} {
		t.Run("offset="+offset, func(t *testing.T) {
			w := doReq(t, h.ListReviewItems, http.MethodGet, "/review/items?offset="+url.QueryEscape(offset), nil, nil)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("offset=%q: code %d, want 400; body %s", offset, w.Code, w.Body.String())
			}
			body := decodeBody(t, w)
			if body["code"] != "REVIEW_LIST_OFFSET_INVALID" {
				t.Fatalf("offset=%q: code field = %v, want REVIEW_LIST_OFFSET_INVALID", offset, body["code"])
			}
		})
	}

	// 0, a positive offset, one past the end, and an absent offset are all fine,
	// and the value is CONSUMED, not just parsed: offset=1 over two items yields
	// one item and echoes 1.
	for _, q := range []string{"?offset=0", "?offset=1", "?offset=2", "?offset=99", ""} {
		w := doReq(t, h.ListReviewItems, http.MethodGet, "/review/items"+q, nil, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%q: code %d, want 200; body %s", q, w.Code, w.Body.String())
		}
	}
	w := doReq(t, h.ListReviewItems, http.MethodGet, "/review/items?offset=1", nil, nil)
	body := decodeBody(t, w)
	if body["offset"] != float64(1) {
		t.Fatalf("offset echoed as %v, want 1", body["offset"])
	}
	if got := len(body["items"].([]any)); got != 1 {
		t.Fatalf("offset=1 over 2 items returned %d items, want 1", got)
	}
	if body["total"] != float64(2) {
		t.Fatalf("total = %v, want 2 (offset must not shrink the total)", body["total"])
	}
}

// A refused chapter list is a record, not a decision: the queue's own list and
// counts leave it out, naming the kind still lists it, and it can only be rejected.
func TestReviewItems_RefusedChaptersAreNotWaiting(t *testing.T) {
	s := newTestStore(t)
	seedAction(t, s, "regroup.multidisc", "k1", "combine")
	refused, err := s.RaiseChapterRefusal(database.ChapterRefusalPayload{
		BookID: "b1", AttemptedSource: "provider:audible", Reason: "boundary_match_below_threshold"})
	if err != nil {
		t.Fatal(err)
	}
	h := reviewhandler.New(s, func() bool { return true }, nil)

	data := func(w *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		body := decodeBody(t, w)
		if d, ok := body["data"].(map[string]any); ok {
			return d
		}
		return body
	}
	total := func(query string) float64 {
		n, _ := data(doReq(t, h.ListReviewItems, http.MethodGet, "/review/items"+query, nil, nil))["total"].(float64)
		return n
	}
	for query, want := range map[string]float64{
		"": 1, "?status=all": 1, "?action=insufficient-evidence": 0, "?kind=chapters.refused": 1} {
		if got := total(query); got != want {
			t.Errorf("items%s total = %v, want %v", query, got, want)
		}
	}

	count := data(doReq(t, h.GetReviewCount, http.MethodGet, "/review/count?by=action", nil, nil))
	if count["count"] != 1.0 {
		t.Errorf("count = %v, want 1", count["count"])
	}
	if by := count["by_kind"].(map[string]any); len(by) != 1 || by["regroup.multidisc"] != 1.0 {
		t.Errorf("by_kind = %v", by)
	}
	if by := count["by_action"].(map[string]any); len(by) != 1 || by["combine"] != 1.0 {
		t.Errorf("by_action = %v", by)
	}

	id := gin.Params{{Key: "id", Value: refused.ID}}
	w := doReq(t, h.ApproveReviewItem, http.MethodPost, "/review/items/x/approve", map[string]any{"action": "combine"}, id)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "REVIEW_KIND_NOT_APPROVABLE") {
		t.Errorf("approve: %d %s", w.Code, w.Body)
	}
	if w := doReq(t, h.RejectReviewItem, http.MethodPost, "/review/items/x/reject", nil, id); w.Code != http.StatusOK {
		t.Errorf("reject: %d %s", w.Code, w.Body)
	}
}
