// file: internal/server/reconcile_ops_index.go
// guid: 2c8f5b91-7a34-4e60-b9d2-1f6e0a83c574

package server

import (
	"sort"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The reconcile routes answer with the v1 Operation shape: the frontend parses
// it out of their response bodies.
const (
	reconcileScanDefIDV2  = "reconcile.scan"
	reconcileApplyDefIDV2 = "reconcile.apply"

	// The `type` strings the responses advertise. A run's KIND did not change
	// when its id did, and the frontend keys off these — they are part of the
	// wire contract, not leftovers of the v1 keyspace.
	reconcileScanLegacyType  = "reconcile_scan"
	reconcileApplyLegacyType = "reconcile"
)

// sortOperationsNewestFirst orders ops by CreatedAt, newest first, keeping the
// order of equal times.
func sortOperationsNewestFirst(ops []*database.Operation) {
	sort.SliceStable(ops, func(i, j int) bool {
		return ops[i].CreatedAt.After(ops[j].CreatedAt)
	})
}
