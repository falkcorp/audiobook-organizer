// file: internal/dedup/purge_stale_retired_test.go
// version: 1.0.0
// guid: 6b1d8e2a-4c7f-4f3e-9a51-2d0c7e8b9f14
// last-edited: 2026-12-09

package dedup

import (
	"context"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A pending pair with a retired side (trashed, or merged into another book) is
// a leftover the scanner never emits again, so PurgeStaleCandidates removes it.
// Prod 2026-12-09: 1,720 of 2,304 pending title_leak rows had a retired side.
// The live-live control (different folders, different titles) must survive, so
// a green test cannot mean every row was swept.
func TestPurgeStaleCandidates_RemovesRetiredSide(t *testing.T) {
	eng, store := newRescoreTestEngine(t)
	es := eng.embedStore

	live := mkBookAt(t, store, "Short Victorious War", "/lib/Weber/SVW/a.m4b", nil)
	merged := mkBookAt(t, store, "Short Victorious War", "/lib/Weber/SVW copy/b.m4b", nil)
	trashed := mkBookAt(t, store, "Short Victorious War", "/lib/Other/SVW/c.m4b", nil)
	ctlA := mkBookAt(t, store, "Echoes of Honor", "/lib/Weber/Echoes/a.m4b", nil)
	ctlB := mkBookAt(t, store, "Ashes of Victory", "/lib/Weber/Ashes/b.m4b", nil)

	target := live.ID
	if _, err := store.ModifyBook(merged.ID, func(b *database.Book) error { b.MergedIntoBookID = &target; return nil }); err != nil {
		t.Fatalf("merge: %v", err)
	}
	yes := true
	if _, err := store.ModifyBook(trashed.ID, func(b *database.Book) error { b.MarkedForDeletion = &yes; return nil }); err != nil {
		t.Fatalf("trash: %v", err)
	}

	sim := 0.97
	up := func(a, b string) int64 {
		t.Helper()
		id, _, err := es.UpsertCandidateNew(database.DedupCandidate{EntityType: "book", EntityAID: a, EntityBID: b, Layer: "exact", Similarity: &sim})
		if err != nil {
			t.Fatalf("upsert %s/%s: %v", a, b, err)
		}
		return id
	}
	mergedID := up(live.ID, merged.ID)
	trashedID := up(trashed.ID, live.ID)
	ctlID := up(ctlA.ID, ctlB.ID)

	deleted, err := eng.PurgeStaleCandidates(context.Background())
	if err != nil {
		t.Fatalf("PurgeStaleCandidates: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("deleted = %d, want 2 (the merged and trashed pairs)", deleted)
	}
	if candByID(t, es, mergedID) != nil {
		t.Error("pair with a merged-away side survived")
	}
	if candByID(t, es, trashedID) != nil {
		t.Error("pair with a trashed side survived")
	}
	if got := candByID(t, es, ctlID); got == nil || got.Status != "pending" {
		t.Fatalf("live-live control purged or moved: %+v", got)
	}
}
