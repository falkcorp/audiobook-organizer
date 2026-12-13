// file: internal/books/aicall/batch_more_test.go
// guid: 09b51eb1-1e68-41b3-b3af-02948615d46a

package aicall

import (
	"context"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
)

// The open-job lookups read the router's job rows by payload: a scan phase's
// job is found by its exact owner and never answers the library-wide author
// dedup's in-flight question, and BatchStatus maps the job's state.
func TestOpenJobLookups(t *testing.T) {
	ctx := context.Background()
	h, _ := batchText(t, harnessOptions{})
	if id, err := h.l.AuthorDedupInFlight(ctx); err != nil || id != "" {
		t.Fatalf("nothing submitted: in flight %q, %v", id, err)
	}

	owner := ScanBatchOwner{ScanID: 7, Phase: "full_scan", Nonce: "n1"}
	scanID, err := h.l.SubmitScanDiscovery(ctx, owner, []aitypes.AuthorDiscoveryInput{{ID: 1, Name: "A"}})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := h.l.AuthorDedupInFlight(ctx); err != nil || id != "" {
		t.Fatalf("a scan's job answered the library in-flight read: %q, %v", id, err)
	}
	if id, found, err := h.l.FindScanBatch(ctx, owner); err != nil || !found || id != scanID {
		t.Fatalf("FindScanBatch = %q %v %v, want %q", id, found, err, scanID)
	}
	other := owner
	other.Nonce = "n2"
	if _, found, err := h.l.FindScanBatch(ctx, other); err != nil || found {
		t.Fatalf("another nonce matched: %v %v", found, err)
	}

	libID, err := h.l.SubmitAuthorDedup(ctx, "run-1", []aitypes.AuthorDiscoveryInput{{ID: 1, Name: "A"}})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := h.l.AuthorDedupInFlight(ctx); err != nil || id != libID {
		t.Fatalf("AuthorDedupInFlight = %q, %v; want %q", id, err, libID)
	}

	if st, err := h.l.BatchStatus(ctx, scanID); err != nil || st != "in_progress" {
		t.Fatalf("BatchStatus = %q, %v", st, err)
	}
	if st, err := h.l.BatchStatus(ctx, "no-such-job"); err != nil || st != "failed" {
		t.Fatalf("an unknown job reads %q, %v; want failed", st, err)
	}
	if err := h.l.CancelBatch(ctx, scanID); err != nil {
		t.Fatal(err)
	}
	if st, _ := h.l.BatchStatus(ctx, scanID); st != "cancelled" {
		t.Fatalf("a canceled job reads %q", st)
	}
	if _, found, _ := h.l.FindScanBatch(ctx, owner); found {
		t.Fatal("a canceled job is still open")
	}
}
