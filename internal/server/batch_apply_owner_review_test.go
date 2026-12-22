// file: internal/server/batch_apply_owner_review_test.go
// guid: 1a8c5e37-6f02-4d94-b7e3-9c4d2a0f5b81
//
// An owner-reviewed apply: the review lane pins the candidate it showed, and
// a matching pin lifts the certainty legs of the gate. A stale pin, no pin,
// and the non-certainty checks all still refuse.

package server

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// A Google Books candidate for book #1 carrying no volume number and no
// runtime: the shape of the owner's 2026-09-13 refusals.
func ownerReviewFixture() (fakeBooks, metafetch.MetadataCandidate) {
	tenHours := 36000
	books := fakeBooks{"b1": {ID: "b1", Title: "Big Cats 1", FilePath: "/lib/A/Big Cats/Big Cats 1.m4b", Duration: &tenHours}}
	cand := metafetch.MetadataCandidate{Title: "Big Cats", Author: "Ann Author", Source: "Google Books", ISBN13: "9780000000001", Score: 0.95}
	return books, cand
}

func TestOwnerReview_NoPinIsHardGated(t *testing.T) {
	books, cand := ownerReviewFixture()
	svc := &fakeApplySvc{candidates: candidateJSON(t, cand)}
	out := applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", false, nil, metafetch.NewApplyPhaseTimings(), nil, nil, "")
	if out.Applied || out.Reason != applySkipGateBlocked || out.OwnerReviewed {
		t.Fatalf("no pin: outcome %+v, want gate_blocked", out)
	}
	if len(svc.appliedIDs) != 0 {
		t.Fatalf("no pin: applied %v", svc.appliedIDs)
	}
}

// rowPin is the pin the review lane's single-row Apply sends.
func rowPin(c metafetch.MetadataCandidate) *metafetch.CandidatePin {
	p := metafetch.PinOf(c)
	p.Origin = metafetch.PinOriginRow
	return &p
}

// A pin with no owner-review origin (a script, an API caller) is checked for
// staleness but earns no override. "bulk" is not the review page's bulk
// origin (metafetch.PinOriginReviewBulk, batch_apply_review_bulk_test.go).
func TestOwnerReview_NonRowPinIsHardGated(t *testing.T) {
	books, cand := ownerReviewFixture()
	svc := &fakeApplySvc{candidates: candidateJSON(t, cand)}
	pin := metafetch.PinOf(cand) // no origin
	out := applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", false, nil, metafetch.NewApplyPhaseTimings(), nil, &pin, "")
	if out.Applied || out.OwnerReviewed || out.Reason != applySkipGateBlocked {
		t.Fatalf("non-row pin: outcome %+v, want gate_blocked", out)
	}
	pin.Origin = "bulk"
	out = applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", false, nil, metafetch.NewApplyPhaseTimings(), nil, &pin, "")
	if out.Applied || out.OwnerReviewed || out.Reason != applySkipGateBlocked {
		t.Fatalf("bulk-origin pin: outcome %+v, want gate_blocked", out)
	}
}

// asin_conflict is a record identity, not a certainty judgement: a row
// review does not lift it.
func TestOwnerReview_ASINConflictStillBlocks(t *testing.T) {
	books, cand := ownerReviewFixture()
	cand.ASIN = "B00NEWASIN"
	b := *books["b1"]
	old := "B00OLDASIN"
	b.ASIN = &old
	books["b1"] = &b
	svc := &fakeApplySvc{candidates: candidateJSON(t, cand)}
	out := applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", false, nil, metafetch.NewApplyPhaseTimings(), nil, rowPin(cand), "")
	if out.Applied || out.OwnerReviewed || out.Reason != applySkipGateBlocked {
		t.Fatalf("asin conflict with a row pin: outcome %+v, want gate_blocked", out)
	}
}

func TestOwnerReview_MatchingPinAppliesAndRecordsOverride(t *testing.T) {
	books, cand := ownerReviewFixture()
	svc := &fakeApplySvc{candidates: candidateJSON(t, cand)}
	pin := rowPin(cand)
	out := applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", false, nil, metafetch.NewApplyPhaseTimings(), nil, pin, "")
	if !out.Applied || !out.OwnerReviewed {
		t.Fatalf("matching pin: outcome %+v, want applied as owner-reviewed", out)
	}
	if out.Gate == nil || out.Gate.Allowed {
		t.Fatalf("the gate must still run and report its refusal: %+v", out.Gate)
	}
	// The real verdict refuses on two legs at once (no volume number, no
	// runtime); the history must name both, not just the first.
	if len(svc.applyOpts) != 1 {
		t.Fatalf("applies: %+v", svc.applyOpts)
	}
	// The flag, not a non-empty summary, carries the review into the apply.
	if !svc.applyOpts[0].OwnerReviewed {
		t.Fatalf("owner-reviewed apply sent opts without OwnerReviewed: %+v", svc.applyOpts[0])
	}
	for _, want := range []string{applygate.ReasonSequenceMissingOnCandidate, applygate.ReasonRuntimeUnknownOverwrite} {
		if !strings.Contains(svc.applyOpts[0].GateOverride, want) {
			t.Errorf("override %q does not name %s", svc.applyOpts[0].GateOverride, want)
		}
	}
}

func TestOwnerReview_StalePinRefusesAndWritesNothing(t *testing.T) {
	books, cand := ownerReviewFixture()
	svc := &fakeApplySvc{candidates: candidateJSON(t, cand)}
	shown := *rowPin(cand)
	shown.Title = "Big Cats (a different record)"
	out := applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", true, nil, metafetch.NewApplyPhaseTimings(), nil, &shown, "")
	if out.Applied || out.Reason != applySkipStaleCandidate {
		t.Fatalf("stale pin: outcome %+v, want %s", out, applySkipStaleCandidate)
	}
	if len(svc.appliedIDs)+len(svc.finishCalls)+len(svc.preflightIDs) != 0 {
		t.Fatalf("stale pin touched the book: applied=%v finish=%v preflight=%v",
			svc.appliedIDs, svc.finishCalls, svc.preflightIDs)
	}
}

// identity_stale is not a certainty judgement: the cache row answers a
// question the book no longer asks. A review of the candidate cannot lift it.
func TestOwnerReview_StaleIdentityStillBlocks(t *testing.T) {
	books, cand := ownerReviewFixture()
	svc := &fakeApplySvc{candidates: candidateJSON(t, cand), identityErr: metafetch.ErrStaleMetadataCache}
	out := applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", false, nil, metafetch.NewApplyPhaseTimings(), nil, rowPin(cand), "")
	if out.Applied || out.Reason != applySkipGateBlocked || out.Gate == nil || out.Gate.Reason != applygate.ReasonIdentityStale {
		t.Fatalf("stale identity with a pin: outcome %+v", out)
	}
}

// The rename preflight is enforced for a reviewed apply exactly as for any
// other: the database and the files must not disagree.
func TestOwnerReview_RenamePreflightStillBlocks(t *testing.T) {
	books, cand := ownerReviewFixture()
	svc := &fakeApplySvc{candidates: candidateJSON(t, cand), preflightErr: metafetch.ErrApplyFileWorkWouldFail}
	out := applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", true, nil, metafetch.NewApplyPhaseTimings(), nil, rowPin(cand), "")
	if out.Applied || out.Reason != applySkipFileWorkWouldFail || !out.OwnerReviewed {
		t.Fatalf("preflight with a pin: outcome %+v", out)
	}
	if len(svc.appliedIDs) != 0 {
		t.Fatalf("applied despite a failing preflight: %v", svc.appliedIDs)
	}
}

// The dry run takes no pin: it reports the hard gate, and says what a
// reviewed Apply would do.
func TestOwnerReview_PreviewReportsWouldApply(t *testing.T) {
	books, cand := ownerReviewFixture()
	svc := fakePreviewSvc{&fakeApplySvc{candidates: candidateJSON(t, cand)}}
	plan := planCachedApply(svc, books, "b1", nil, nil)
	row := previewBulkApplyRow(svc, "b1", plan, false, false)
	if row.Verdict != previewVerdictBlocked || !row.OwnerReviewedWouldApply {
		t.Fatalf("preview row: verdict %q reason %q owner_reviewed_would_apply %v", row.Verdict, row.Reason, row.OwnerReviewedWouldApply)
	}
	if row.RowReviewOnly {
		t.Fatalf("a gate-reviewable row is landed by a bulk button too: row_review_only must be false: %+v", row)
	}

	stale := fakePreviewSvc{&fakeApplySvc{candidates: candidateJSON(t, cand), identityErr: metafetch.ErrStaleMetadataCache}}
	row = previewBulkApplyRow(stale, "b1", planCachedApply(stale, books, "b1", nil, nil), false, false)
	if row.OwnerReviewedWouldApply {
		t.Fatalf("identity_stale must not read as reviewable: %+v", row)
	}

	// The op-results path takes no pin, so its dry run never claims it.
	cr := CandidateResult{Status: "matched", Candidate: &cand}
	cr.Book.Title = "Big Cats 1"
	opPlan := planOpResultApply(books, "b1", cr, nil)
	if opPlan.Reason != applySkipGateBlocked {
		t.Fatalf("op-results plan: reason %q, want gate_blocked", opPlan.Reason)
	}
	if row = previewBulkApplyRow(svc, "b1", opPlan, false, false); row.OwnerReviewedWouldApply {
		t.Fatalf("op-results preview claimed an owner review would apply: %+v", row)
	}
}

type fakePreviewSvc struct{ *fakeApplySvc }

func (f fakePreviewSvc) PreviewMetadataCandidateWithOptions(_ string, _ metafetch.MetadataCandidate, _ bool, opts metafetch.ApplyOptions) (*metafetch.ApplyPreview, error) {
	f.previewOpts = append(f.previewOpts, opts)
	return &metafetch.ApplyPreview{}, nil
}

// Owner decision 2026-09-14: a row the owner approved is hand-picked, so its
// apply AND its rename preflight may overwrite filled fields (FillOnly false),
// with one options value; an unreviewed row stays fill-only.
func TestOwnerReview_ApprovedRowOverwritesUnreviewedFills(t *testing.T) {
	books, cand := ownerReviewFixture()
	svc := &fakeApplySvc{candidates: candidateJSON(t, cand)}
	out := applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", true, nil, metafetch.NewApplyPhaseTimings(), nil, rowPin(cand), "")
	if !out.Applied || !out.OwnerReviewed || len(svc.applyOpts) != 1 || len(svc.preflightOpts) != 1 {
		t.Fatalf("reviewed row: outcome %+v apply %+v preflight %+v", out, svc.applyOpts, svc.preflightOpts)
	}
	if svc.applyOpts[0].FillOnly || svc.preflightOpts[0].FillOnly {
		t.Fatalf("owner-approved row must overwrite: apply %+v preflight %+v", svc.applyOpts[0], svc.preflightOpts[0])
	}
	// DeepEqual, not ==: ApplyOptions carries a func field (Guard), so it is
	// not comparable; both sides leave it nil here.
	if !reflect.DeepEqual(svc.applyOpts[0], svc.preflightOpts[0]) {
		t.Fatalf("apply and preflight options differ: %+v vs %+v", svc.applyOpts[0], svc.preflightOpts[0])
	}

	plain := &fakeApplySvc{candidates: oneCandidate(t)}
	out = applyCachedCandidateForBook(plain, fakeBooks{}, "b1", true, nil)
	if !out.Applied || out.OwnerReviewed || !plain.applyOpts[0].FillOnly || !plain.preflightOpts[0].FillOnly {
		t.Fatalf("unreviewed row must be fill-only: outcome %+v apply %+v preflight %+v", out, plain.applyOpts, plain.preflightOpts)
	}
}

// The dry run previews each row with the options its apply would use: the
// overwrite for a row only an owner review can land (which is what the
// reviewed apply writes), fill-only for an ordinary row and for the
// op-results path, which takes no pin.
func TestOwnerReview_PreviewUsesTheApplyOptions(t *testing.T) {
	books, cand := ownerReviewFixture()
	rec := &fakeApplySvc{candidates: candidateJSON(t, cand)}
	svc := fakePreviewSvc{rec}
	reviewable := planCachedApply(svc, books, "b1", nil, nil)
	if row := previewBulkApplyRow(svc, "b1", reviewable, true, false); !row.OwnerReviewedWouldApply {
		t.Fatalf("fixture row is not owner-reviewable: %+v", row)
	}
	pinned := planCachedApply(svc, books, "b1", nil, rowPin(cand))
	previewBulkApplyRow(svc, "b1", pinned, true, false)

	plain := fakePreviewSvc{&fakeApplySvc{candidates: oneCandidate(t)}}
	ordinary := planCachedApply(plain, fakeBooks{}, "b1", nil, nil)
	if ordinary.Reason != "" {
		t.Fatalf("ordinary plan refused: %q", ordinary.Reason)
	}
	previewBulkApplyRow(plain, "b1", ordinary, true, false)

	cr := CandidateResult{Status: "matched", Candidate: &cand}
	cr.Book.Title = "Big Cats 1"
	previewBulkApplyRow(plain, "b1", planOpResultApply(books, "b1", cr, nil), true, false)

	if len(rec.previewOpts) != 2 || rec.previewOpts[0].FillOnly || rec.previewOpts[1].FillOnly {
		t.Fatalf("owner-approved previews must overwrite: %+v", rec.previewOpts)
	}
	if got := plain.previewOpts; len(got) != 2 || !got[0].FillOnly || !got[1].FillOnly {
		t.Fatalf("unreviewed previews must be fill-only: %+v", got)
	}
	// The preview of the pinned row and the apply of it use one value.
	apply := &fakeApplySvc{candidates: candidateJSON(t, cand)}
	applyCachedCandidateForBookTimed(context.Background(), apply, books, "b1", true, nil, metafetch.NewApplyPhaseTimings(), nil, rowPin(cand), "")
	if len(apply.applyOpts) != 1 || !reflect.DeepEqual(apply.applyOpts[0], rec.previewOpts[1]) {
		t.Fatalf("preview %+v and apply %+v of the same reviewed row disagree", rec.previewOpts[1], apply.applyOpts)
	}
}

// A queued run that absorbs a second request keeps both requests' pins; a
// dropped pin would silently hard-gate a book the owner reviewed.
func TestOwnerReview_QueuedMergeKeepsPins(t *testing.T) {
	// Review-bulk pins (origin + content hash): two bulk-button requests can
	// merge while a run is queued. Row pins merge too
	// (TestOwnerReview_QueuedMergeJoinsRowPinnedClicks).
	a := *bulkPin(metafetch.MetadataCandidate{Source: "Audible", Title: "A"})
	b1 := *bulkPin(metafetch.MetadataCandidate{Source: "Audible", Title: "B old"})
	b2 := *bulkPin(metafetch.MetadataCandidate{Source: "Audible", Title: "B new"})
	cur, _ := json.Marshal(batchApplyOpParams{BookIDs: []string{"a", "b"}, WriteBack: true, Pins: map[string]metafetch.CandidatePin{"a": a, "b": b1}})
	next, _ := json.Marshal(batchApplyOpParams{BookIDs: []string{"b", "c"}, WriteBack: true, Pins: map[string]metafetch.CandidatePin{"b": b2}})
	raw, ok, err := mergeBatchApplyQueuedParams(cur, next)
	if err != nil || !ok {
		t.Fatalf("merge: ok=%v err=%v", ok, err)
	}
	var got batchApplyOpParams
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Pins["a"], a) || !reflect.DeepEqual(got.Pins["b"], b2) || len(got.Pins) != 2 {
		t.Fatalf("merged pins %+v, want a kept and b from the newer request", got.Pins)
	}
}

// Separate single-book row clicks merge into the queued run, each book keeping
// its own row pin, so one-at-a-time applies from the phone or the review row
// run as one batch instead of one serialized run per tap (2026-12-21). A row
// pin beside a bulk pin merges too: every gate a pin lifts is lifted per book.
func TestOwnerReview_QueuedMergeJoinsRowPinnedClicks(t *testing.T) {
	rowA := *rowPin(metafetch.MetadataCandidate{Source: "Audible", Title: "A"})
	rowC := *rowPin(metafetch.MetadataCandidate{Source: "Audible", Title: "C"})
	bulk := *bulkPin(metafetch.MetadataCandidate{Source: "Audible", Title: "B"})
	withRow, _ := json.Marshal(batchApplyOpParams{BookIDs: []string{"a"}, WriteBack: true, Pins: map[string]metafetch.CandidatePin{"a": rowA}})
	withBulk, _ := json.Marshal(batchApplyOpParams{BookIDs: []string{"b"}, WriteBack: true, Pins: map[string]metafetch.CandidatePin{"b": bulk}})
	otherRow, _ := json.Marshal(batchApplyOpParams{BookIDs: []string{"c"}, WriteBack: true, Pins: map[string]metafetch.CandidatePin{"c": rowC}})

	raw, ok, err := mergeBatchApplyQueuedParams(withRow, otherRow)
	if err != nil || !ok {
		t.Fatalf("two row clicks: ok=%v err=%v, want merged", ok, err)
	}
	var got batchApplyOpParams
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.BookIDs, []string{"a", "c"}) || !reflect.DeepEqual(got.Pins["a"], rowA) || !reflect.DeepEqual(got.Pins["c"], rowC) || len(got.Pins) != 2 {
		t.Fatalf("merged %+v, want books a and c each with its own row pin", got)
	}
	for name, pair := range map[string][2]json.RawMessage{
		"queued run has the row pin": {withRow, withBulk},
		"incoming request has it":    {withBulk, withRow},
	} {
		if _, ok, err := mergeBatchApplyQueuedParams(pair[0], pair[1]); err != nil || !ok {
			t.Errorf("%s: ok=%v err=%v, want merged", name, ok, err)
		}
	}
}

// A merged run of row clicks holds several row-pinned books, so Run takes that
// shape past the old refusal (the start routes refuse one request carrying it:
// opaccess.RowPinnedBulkRefusal).
func TestOwnerReview_RunTakesMergedRowPins(t *testing.T) {
	row := *rowPin(metafetch.MetadataCandidate{Source: "Audible", Title: "A"})
	err := capRunOp(t, "metadata.batch-apply-cached", (*Server).RegisterBatchApplyFromCacheOp,
		batchApplyOpParams{BookIDs: []string{"a", "b"}, Pins: map[string]metafetch.CandidatePin{"a": row, "b": row}})
	if err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("Run with row pins on two books: err = %v, want to reach the dependency check", err)
	}

	err = capRunOp(t, "metadata.batch-apply-cached", (*Server).RegisterBatchApplyFromCacheOp,
		batchApplyOpParams{BookIDs: []string{"a"}, Pins: map[string]metafetch.CandidatePin{"a": row}})
	if err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("Run with a row pin on one book: err = %v, want to reach the dependency check", err)
	}

	bulk := *bulkPin(metafetch.MetadataCandidate{Source: "Audible", Title: "A"})
	err = capRunOp(t, "metadata.batch-apply-cached", (*Server).RegisterBatchApplyFromCacheOp,
		batchApplyOpParams{BookIDs: []string{"a", "b"}, Pins: map[string]metafetch.CandidatePin{"a": bulk}})
	if err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("Run with a bulk pin on two books: err = %v, want to reach the dependency check", err)
	}
}

// A newer request that names a book WITHOUT pinning it (a bulk button pressed
// after a row review) drops that book's older pin: unpinned wins, so the book
// gets the hard gate the latest request asked for.
func TestOwnerReview_QueuedMergeUnpinnedDropsPin(t *testing.T) {
	a := metafetch.CandidatePin{Origin: metafetch.PinOriginReviewBulk, Source: "Audible", Title: "A"}
	b := metafetch.CandidatePin{Origin: metafetch.PinOriginReviewBulk, Source: "Audible", Title: "B"}
	cur, _ := json.Marshal(batchApplyOpParams{BookIDs: []string{"a", "b"}, WriteBack: true, Pins: map[string]metafetch.CandidatePin{"a": a, "b": b}})
	next, _ := json.Marshal(batchApplyOpParams{BookIDs: []string{"b", "c"}, WriteBack: true})
	raw, ok, err := mergeBatchApplyQueuedParams(cur, next)
	if err != nil || !ok {
		t.Fatalf("merge: ok=%v err=%v", ok, err)
	}
	var got batchApplyOpParams
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Pins) != 1 || !reflect.DeepEqual(got.Pins["a"], a) {
		t.Fatalf("merged pins %+v, want only a (b was re-requested unpinned)", got.Pins)
	}
	if got.pinOf("b") != nil || got.pinOf("c") != nil {
		t.Fatalf("pinOf: b=%v c=%v, want both nil", got.pinOf("b"), got.pinOf("c"))
	}

	// All pins dropped: the field goes away rather than serialising {}.
	onlyB, _ := json.Marshal(batchApplyOpParams{BookIDs: []string{"b"}, WriteBack: true, Pins: map[string]metafetch.CandidatePin{"b": b}})
	raw, _, _ = mergeBatchApplyQueuedParams(onlyB, next)
	got = batchApplyOpParams{}
	_ = json.Unmarshal(raw, &got)
	if got.Pins != nil {
		t.Fatalf("pins %+v, want nil", got.Pins)
	}
}

// The checkpoint carries the pins of the books still owed, so a resumed run
// is still owner-reviewed.
func TestOwnerReview_CheckpointCarriesPins(t *testing.T) {
	pins := map[string]metafetch.CandidatePin{"a": {Title: "A"}, "c": {Title: "C"}}
	st := batchApplyCheckpointState([]string{"a", "b", "c"}, true, 3, 1, nil, pins, "", nil)
	raw, _ := json.Marshal(st)
	var back batchApplyOpParams
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Pins) != 1 || back.Pins["c"].Title != "C" {
		t.Fatalf("checkpoint pins %+v, want only c (a is done)", back.Pins)
	}
	if back.pinOf("c") == nil || back.pinOf("b") != nil {
		t.Fatalf("pinOf: c=%v b=%v", back.pinOf("c"), back.pinOf("b"))
	}
}

// PinOf/Matches: every identity field must match.
func TestCandidatePin_Matches(t *testing.T) {
	c := metafetch.MetadataCandidate{Source: "Audible", Title: "T", Author: "A", ASIN: "B00X"}
	if !metafetch.PinOf(c).Matches(c) {
		t.Fatal("a pin must match the candidate it was taken from")
	}
	other := c
	other.ASIN = "B00Y"
	if metafetch.PinOf(c).Matches(other) {
		t.Fatal("a different ASIN is a different record")
	}

	// Two ID-less records from one source with one title: only the content
	// hash tells them apart.
	x := metafetch.MetadataCandidate{Source: "Google Books", Title: "Big Cats", Author: "Ann Author", Description: "Book one."}
	y := x
	y.Description = "The omnibus."
	if metafetch.PinOf(x).Matches(y) {
		t.Fatal("two ID-less records with the same source/title satisfied each other's pin")
	}
	noHash := metafetch.PinOf(x)
	noHash.ContentHash = ""
	if noHash.Matches(x) {
		t.Fatal("a pin without a content hash must never match")
	}
}

// gatePassingRow is a row the certainty gate passes on its own, with the
// candidate it carries.
func gatePassingRow(t *testing.T) ([]json.RawMessage, metafetch.MetadataCandidate) {
	t.Helper()
	raw := oneCandidate(t)
	var cand metafetch.MetadataCandidate
	if err := json.Unmarshal(raw[0], &cand); err != nil {
		t.Fatal(err)
	}
	return raw, cand
}

// Owner ruling 2026-09-14, "any row I approve overwrites": a row approved in
// the review lane overwrites filled fields even when the gate passes it on
// its own, and that approval is not recorded as a gate override. The same
// row unpinned, or pinned from anywhere but a review row, stays fill-only.
func TestReviewApproved_GatePassedRowOverwrites(t *testing.T) {
	raw, cand := gatePassingRow(t)
	svc := &fakeApplySvc{candidates: raw}
	out := applyCachedCandidateForBookTimed(context.Background(), svc, fakeBooks{}, "b1", true, nil, metafetch.NewApplyPhaseTimings(), nil, rowPin(cand), "")
	if !out.Applied || out.OwnerReviewed || len(svc.applyOpts) != 1 || len(svc.preflightOpts) != 1 {
		t.Fatalf("approved gate-passed row: outcome %+v apply %+v preflight %+v", out, svc.applyOpts, svc.preflightOpts)
	}
	if svc.applyOpts[0].FillOnly || svc.preflightOpts[0].FillOnly {
		t.Fatalf("an approved row must overwrite: apply %+v preflight %+v", svc.applyOpts[0], svc.preflightOpts[0])
	}
	if svc.applyOpts[0].OwnerReviewed || svc.applyOpts[0].GateOverride != "" {
		t.Fatalf("the gate passed: no override may be recorded, got %+v", svc.applyOpts[0])
	}

	plain := &fakeApplySvc{candidates: oneCandidate(t)}
	out = applyCachedCandidateForBookTimed(context.Background(), plain, fakeBooks{}, "b1", true, nil, metafetch.NewApplyPhaseTimings(), nil, nil, "")
	if !out.Applied || len(plain.applyOpts) != 1 || !plain.applyOpts[0].FillOnly || !plain.preflightOpts[0].FillOnly {
		t.Fatalf("an unpinned row must stay fill-only: outcome %+v apply %+v", out, plain.applyOpts)
	}

	other := &fakeApplySvc{candidates: oneCandidate(t)}
	pin := metafetch.PinOf(cand) // no origin: not a review-lane approval
	out = applyCachedCandidateForBookTimed(context.Background(), other, fakeBooks{}, "b1", true, nil, metafetch.NewApplyPhaseTimings(), nil, &pin, "")
	if !out.Applied || len(other.applyOpts) != 1 || !other.applyOpts[0].FillOnly {
		t.Fatalf("a non-row pin must stay fill-only: outcome %+v apply %+v", out, other.applyOpts)
	}
}

// A stale review-lane pin on a row the gate would pass still refuses with
// stale_candidate and writes nothing: the approval covered another record.
func TestReviewApproved_StalePinOnGatePassedRowWritesNothing(t *testing.T) {
	raw, cand := gatePassingRow(t)
	svc := &fakeApplySvc{candidates: raw}
	shown := *rowPin(cand)
	shown.Title = "A Title (a different record)"
	out := applyCachedCandidateForBookTimed(context.Background(), svc, fakeBooks{}, "b1", true, nil, metafetch.NewApplyPhaseTimings(), nil, &shown, "")
	if out.Applied || out.Reason != applySkipStaleCandidate {
		t.Fatalf("stale pin: outcome %+v, want %s", out, applySkipStaleCandidate)
	}
	if len(svc.appliedIDs)+len(svc.finishCalls)+len(svc.preflightIDs) != 0 {
		t.Fatalf("stale pin touched the book: applied=%v preflight=%v", svc.appliedIDs, svc.preflightIDs)
	}
}

// The pinless dry run previews each of its rows with the options the apply
// of that row would use: a gate-passed row with the pinless bulk apply's
// (fill-only), a row only a review can land with the review-lane apply's.
func TestReviewApproved_PreviewOptionsEqualApplyOptions(t *testing.T) {
	prev := fakePreviewSvc{&fakeApplySvc{candidates: oneCandidate(t)}}
	previewBulkApplyRow(prev, "b1", planCachedApply(prev, fakeBooks{}, "b1", nil, nil), true, false)
	bulk := &fakeApplySvc{candidates: oneCandidate(t)}
	applyCachedCandidateForBookTimed(context.Background(), bulk, fakeBooks{}, "b1", true, nil, metafetch.NewApplyPhaseTimings(), nil, nil, "")
	if len(prev.previewOpts) != 1 || len(bulk.applyOpts) != 1 || !reflect.DeepEqual(prev.previewOpts[0], bulk.applyOpts[0]) {
		t.Fatalf("gate-passed row: preview %+v, pinless apply %+v", prev.previewOpts, bulk.applyOpts)
	}

	books, cand := ownerReviewFixture()
	rprev := fakePreviewSvc{&fakeApplySvc{candidates: candidateJSON(t, cand)}}
	previewBulkApplyRow(rprev, "b1", planCachedApply(rprev, books, "b1", nil, nil), true, false)
	reviewed := &fakeApplySvc{candidates: candidateJSON(t, cand)}
	applyCachedCandidateForBookTimed(context.Background(), reviewed, books, "b1", true, nil, metafetch.NewApplyPhaseTimings(), nil, rowPin(cand), "")
	if len(rprev.previewOpts) != 1 || len(reviewed.applyOpts) != 1 {
		t.Fatalf("review-only row: preview %+v, review-lane apply %+v", rprev.previewOpts, reviewed.applyOpts)
	}
	// AllowRetired is the one option that follows the PIN's origin, not the row
	// (metafetch.PinAllowsRetired: only a single review row may write a retired
	// book), and a dry run is pinless by construction. It cannot differ here
	// for any reason but the pin: a pinless preview of a retired book is refused
	// at the plan (refuseRetired), and for a live book the flag changes nothing
	// the apply writes. So it is compared apart, and pinned both ways.
	if rprev.previewOpts[0].AllowRetired {
		t.Fatalf("a pinless preview must not carry AllowRetired: %+v", rprev.previewOpts[0])
	}
	if !reviewed.applyOpts[0].AllowRetired {
		t.Fatalf("a single review row's apply must carry AllowRetired: %+v", reviewed.applyOpts[0])
	}
	reviewedOpts := reviewed.applyOpts[0]
	reviewedOpts.AllowRetired = false
	if !reflect.DeepEqual(rprev.previewOpts[0], reviewedOpts) {
		t.Fatalf("review-only row: preview %+v, review-lane apply %+v", rprev.previewOpts[0], reviewed.applyOpts[0])
	}
}

// applyOptions must not dereference a nil Gate, whatever the other fields say.
func TestReviewApproved_ApplyOptionsNilGate(t *testing.T) {
	for _, p := range []cachedApplyPlan{
		{Pinnable: true, Reason: applySkipGateBlocked},
		{OwnerReviewed: true},
	} {
		_ = p.applyOptions()
	}
}

func TestSeriesPickWithoutCachedCandidate(t *testing.T) {
	books, cand := ownerReviewFixture()
	cand.Series = "Big Cats"
	pin := metafetch.PinOf(cand)
	pin.Origin = "series"
	pin.BookTitle = books["b1"].Title
	pin.SeriesPick = &cand
	svc := &fakeApplySvc{}
	plan := planCachedApplyForRun(svc, books, "b1", nil, &pin, true)
	if plan.Reason != "" || !plan.applyOptions().OwnerReviewed || plan.applyOptions().FillOnly || plan.Candidate.Title != cand.Title {
		t.Fatalf("series pick: %+v", plan)
	}
	asin := "OTHER"
	books["b1"].ASIN = &asin
	cand.ASIN = "PICK"
	pin.ASIN = cand.ASIN
	pin.ContentHash = metafetch.CandidateHash(cand)
	if got := planCachedApplyForRun(svc, books, "b1", nil, &pin, true); got.Reason != applySkipGateBlocked {
		t.Fatalf("ASIN conflict: %+v", got)
	}
	pin.BookTitle = "old"
	if got := planCachedApplyForRun(svc, books, "b1", nil, &pin, true); got.Reason != applySkipStaleCandidate {
		t.Fatalf("changed book: %+v", got)
	}
}

func TestSeriesPicksBatchOutcomes(t *testing.T) {
	books := fakeBooks{}
	params := batchApplyOpParams{Pins: map[string]metafetch.CandidatePin{}}
	for _, id := range []string{"1", "2", "3", "4", "5", "6", "7", "8"} {
		fixture, cand := ownerReviewFixture()
		book := fixture["b1"]
		book.ID = id
		book.Title = "Shadow Slave Volume " + id
		books[id] = book
		cand.Title = "Volume " + id
		cand.Series = "Shadow Slave"
		cand.SeriesPosition = id
		cand.ISBN13 = ""
		cand.ASIN = "B00000000" + id
		pin := metafetch.PinOf(cand)
		pin.Origin = "series"
		pin.BookTitle = book.Title
		pin.SeriesPick = &cand
		params.BookIDs = append(params.BookIDs, id)
		params.Pins[id] = pin
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	var queued batchApplyOpParams
	if err := json.Unmarshal(raw, &queued); err != nil {
		t.Fatal(err)
	}
	svc := &fakeApplySvc{}
	for _, id := range queued.BookIDs {
		out := applyCachedCandidateForBookTimed(context.Background(), svc, books, id, false, nil, metafetch.NewApplyPhaseTimings(), nil, queued.pinOf(id), "")
		if !out.Applied || !out.OwnerReviewed {
			t.Fatalf("volume %s: %+v", id, out)
		}
	}
	if !reflect.DeepEqual(svc.appliedIDs, params.BookIDs) {
		t.Fatalf("applied %v", svc.appliedIDs)
	}
}

// Only a single reviewed row may replace the authors the owner picked.
func TestDropAuthors_RowPinOnly(t *testing.T) {
	books, cand := ownerReviewFixture()
	svc := &fakeApplySvc{candidates: candidateJSON(t, cand)}
	for origin, want := range map[string][]int{metafetch.PinOriginRow: {7}, metafetch.PinOriginReviewBulk: nil, "": nil} {
		pin := metafetch.PinOf(cand)
		pin.Origin, pin.DropAuthorIDs = origin, []int{7}
		if got := planCachedApply(svc, books, "b1", nil, &pin).applyOptions().DropAuthors; !reflect.DeepEqual(got, want) {
			t.Errorf("origin %q: DropAuthors = %v, want %v", origin, got, want)
		}
	}
}
