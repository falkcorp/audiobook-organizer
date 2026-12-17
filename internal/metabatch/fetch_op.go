// file: internal/metabatch/fetch_op.go
// guid: d4e5f6a7-b8c9-0d1e-2f3a-4b5c6d7e8f9a
//
// FetchOpParams holds the serializable parameters for the
// metadata.candidate-fetch v2 OperationDef. Kept here so the
// server package (which owns the handler and op registration) and
// any future recovery/replay tooling share the same type.

package metabatch

// FetchOpParams is the JSON params for the metadata.candidate-fetch
// v2 OperationDef.
//
// It carried a LegacyOpID until 2026-08-22: the handler minted a v1
// operations row, stamped its id here, and Run keyed OperationResult
// rows on it. The comment justifying that named three readers it kept
// working — and one of the three, handleGetPendingReview, did not
// exist anywhere in the repo. Results now key on the op's own v2 id,
// which every reader already has.
//
// AlreadyDone is gone too. It was the resume path's way of telling Run
// how far a previous attempt got; Run now derives that by reading the
// result rows it already wrote, so the count cannot disagree with the
// data the way a params field could.
type FetchOpParams struct {
	BookIDs    []string `json:"book_ids"`
	TotalBooks int      `json:"total_books"`
	// Force re-queries the providers even for a book whose cached answer is
	// still valid for its current inputs (fresh candidates, or a durable
	// "providers have nothing" verdict). Without it Run serves those books
	// from the candidate cache and spends no provider calls on them.
	Force bool `json:"force,omitempty"`
	// Unfetched, with no BookIDs, has Run select its own books: the ones
	// never fetched, invalidated, or holding an empty answer to questions a
	// search no longer asks (server.unfetchedCandidateBookIDs). The scheduled
	// candidate_fetch task sends it. No omitempty, on purpose: the checkpoint
	// Run writes right after selecting carries "unfetched": false, so a
	// resumed run is handed the selected list and never re-selects (the
	// registry overlays checkpoint keys onto the row's params, and an omitted
	// key would let the original true show through).
	Unfetched bool `json:"unfetched"`
	// Stale selects expired candidates once. Persist false even on an empty tail.
	Stale bool `json:"stale"`
	// Interactive marks a fetch a person started for ONE book ("Search
	// again" on a single selected book): its provider lookups are
	// interactive for the daily quota budgets (dailyquota), so it may use the
	// Google Books quota background work leaves reserved. Owner decision
	// 2026-10-06; a multi-book selection stays background.
	Interactive bool `json:"interactive,omitempty"`
	// GoogleCappedBookIDs are books an Unfetched run selected for the free
	// Open Library step only: Google Books also owes them an answer, but
	// today's background share of its daily budget is allotted to books
	// attempted longer ago (server.unfetchedCandidateBookIDs). Their Google
	// step is put off without being asked or recorded, so a later quota day
	// still selects them first. Carried by every checkpoint.
	GoogleCappedBookIDs []string `json:"google_capped_book_ids,omitempty"`
	// MarkDirtyOnly, with Unfetched, has Run select its books as usual and
	// then only MARK each one in the identification dirty set
	// (ident:dirty:) for the identification.advance driver, logging
	// safety_net_marked=N, instead of fetching them. The scheduled
	// candidate_fetch task sends it while identification_advance_enabled is
	// on: the 6-hour tick is then the safety net behind the writers that mark
	// books themselves, and N counts the books they missed. omitempty, so a
	// tick with the flag off sends exactly the params it always did.
	MarkDirtyOnly bool `json:"mark_dirty_only,omitempty"`
}
