// file: internal/metabatch/fetch_ops_index.go
// guid: 8c1d4f60-2a97-4e35-b8d1-6f0e3a7c95b2

package metabatch

import (
	"context"
	"iter"
	"math"
	"sort"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/mediacore/tasks"
)

// CandidateFetchDefID is the v2 OperationDef id for metadata candidate fetches.
const CandidateFetchDefID = "metadata.candidate-fetch"

// CandidateFetchKind and candidateFetchRetiredKind are the core kinds of
// candidate-fetch runs: today's, and the one imported pre-cutover runs keep.
const (
	CandidateFetchKind        tasks.Kind = "books." + CandidateFetchDefID
	candidateFetchRetiredKind tasks.Kind = "books.retired.metadata-candidate-fetch"
)

// candidateFetchOpType is the `type` string this work is advertised as on the
// wire.
//
// It originated as the v1 operations-row type, but it is no longer a v1
// artifact: ResolveCandidateFetch stamps it onto the v1-SHAPED object the
// results endpoint returns, and the frontend keys off it. The shape is a wire
// contract; the keyspace it came from is gone.
const candidateFetchOpType = "metadata_candidate_fetch"

// CandidateFetchOp identifies one metadata candidate-fetch run.
//
// Status is the v2 vocabulary ("queued", not v1's "pending") as of 2026-09-07,
// when the v1 listing pass was removed — callers no longer need to accept both
// spellings, though doing so is harmless.
type CandidateFetchOp struct {
	ID        string
	Status    string
	CreatedAt time.Time
	// CompletedAt is nil while the run is in flight. Carried through because
	// the Resume Review picker renders it; dropping it here would have blanked
	// the column for every run without anything failing.
	CompletedAt *time.Time
}

// CandidateFetchOpLister is the store slice CandidateFetchOps reads.
type CandidateFetchOpLister interface {
	ListOperationsV2Since(since time.Time, limit int) ([]database.OperationV2Row, error)
}

// RunLister is the read-only part of tasks.Client needed for fetch history.
// A nil client selects only the books store on installations without core.
type RunLister interface {
	Runs(context.Context, tasks.RunQuery) iter.Seq2[tasks.RunView, error]
}

// CandidateFetchOps merges core and pre-cutover runs newest first. Core owns
// the current status and timestamps when an ID appears in both stores.
// A failed listing yields nothing, even if the iterator already yielded rows.
// OnlyUnmatched may then re-fetch a book but won't skip it on stale evidence.
func CandidateFetchOps(ctx context.Context, store CandidateFetchOpLister, client RunLister, limit int) []CandidateFetchOp {
	if limit <= 0 {
		limit = 5000
	}
	var out []CandidateFetchOp
	seen := make(map[string]bool)
	add := func(op CandidateFetchOp) {
		if !seen[op.ID] {
			seen[op.ID] = true
			out = append(out, op)
		}
	}

	if client != nil {
		const retired, kind = candidateFetchRetiredKind, CandidateFetchKind
		// Core caps a page at 1000. Walk by cursor so older queued runs and
		// history beyond page one survive even for a small caller limit.
		q := tasks.RunQuery{Kinds: []tasks.Kind{kind, retired}, RunFilter: tasks.RunFilter{Limit: 1000}}
		for {
			n := 0
			var last tasks.RunID
			for v, err := range client.Runs(ctx, q) {
				if err != nil {
					return nil
				}
				n++
				last = v.ID
				if v.Kind != kind && v.Kind != retired {
					continue
				}
				op := CandidateFetchOp{
					ID: string(v.ID), Status: operations.CoreRunStatus(v.State), CreatedAt: v.Created,
				}
				if !v.Finished.IsZero() {
					finished := v.Finished
					op.CompletedAt = &finished
				}
				add(op)
			}
			if n < q.Limit {
				break
			}
			if last == q.After {
				return nil // no cursor progress, so the listing is incomplete
			}
			q.After = last
			// Core orders by creation time. Once the newest window is full,
			// only older queued runs can still earn a slot. The state index
			// avoids re-scanning the whole history for each remaining page.
			if len(out) >= limit {
				q.States = []tasks.RunState{tasks.StateQueued, tasks.StateWaitingDeps}
			}
		}
	}

	// ListOperationsV2Since sorts StartedAt DESC NULLS LAST before limiting,
	// across all definitions. A queued fetch has no start time and can be
	// buried under unrelated work. The store already sorts the entire window.
	rows, err := store.ListOperationsV2Since(time.Time{}, math.MaxInt)
	if err != nil {
		return nil
	}
	for _, row := range rows {
		if row.DefID == CandidateFetchDefID {
			add(CandidateFetchOp{ID: row.ID, Status: row.Status, CreatedAt: row.QueuedAt, CompletedAt: row.CompletedAt})
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if len(out) <= limit {
		return out
	}
	// Reserve slots for queued runs before taking the newest remaining runs.
	// Only a queue larger than the limit can exceed it. Keep the merged order.
	for _, op := range out {
		if op.Status == "queued" {
			limit--
		}
	}
	kept := out[:0]
	for _, op := range out {
		if op.Status != "queued" {
			if limit <= 0 {
				continue
			}
			limit--
		}
		kept = append(kept, op)
	}
	return kept
}

// CandidateFetchResolver is the store slice ResolveCandidateFetch reads.
type CandidateFetchResolver interface {
	GetOperationByID(id string) (*database.Operation, error)
	GetOperationV2(id string) (*database.OperationV2Row, error)
}

// ResolveCandidateFetch looks one operation up by id in EITHER keyspace and
// returns it in the v1 shape, or nil if neither knows it.
//
// WHY THE V1 SHAPE. The results endpoint embeds this object in its response as
// `operation`, and the review UI reads its fields. Returning a different shape
// for a v2-keyed run would break the client for exactly the runs that are now
// the common case, so the v2 row is mapped onto the shape callers already
// parse rather than the client being asked to handle two.
//
// This is the lookup that made the diagnostics export undownloadable in #2747:
// a handler minted one id, returned another, and the client polled an id that
// resolved at neither endpoint. Checking v2 first and falling back to v1 means
// the id in a client's hand resolves whichever era it came from.
func ResolveCandidateFetch(store CandidateFetchResolver, opID string) *database.Operation {
	// The DefID guard matters: GET /operations/:id/results is a GENERIC route, so
	// any op id reaches here. Without it a library.scan id would resolve to a 200
	// with an empty result set and a fabricated type of "metadata_candidate_fetch"
	// — worse than the 404 it used to get.
	if row, err := store.GetOperationV2(opID); err == nil && row != nil && row.DefID == CandidateFetchDefID {
		op := &database.Operation{
			ID:           row.ID,
			Type:         candidateFetchOpType,
			Status:       row.Status,
			Progress:     row.ProgressCurrent,
			Total:        row.ProgressTotal,
			Message:      row.ProgressMessage,
			CreatedAt:    row.QueuedAt,
			StartedAt:    row.StartedAt,
			CompletedAt:  row.CompletedAt,
			ErrorMessage: row.ErrorMessage,
			ResultData:   row.ResultData,
		}
		if row.ActorUserID != nil {
			op.UserID = *row.ActorUserID
		}
		return op
	}
	// The v1 fallback needs the same guard. The legacy keyspace holds every
	// op type that ever ran, and this route is reached with `library.view`, so
	// without the check any v1 row of any type would be served under the
	// candidate-fetch contract. Nothing leaks through it today (Repairs runs are
	// v2-only), but a generic route must not depend on that staying true.
	if op, err := store.GetOperationByID(opID); err == nil && op != nil && op.Type == candidateFetchOpType {
		return op
	}
	return nil
}

// RemainingBooksToFetch returns the entries of want that have no result row in
// existing, preserving want's order.
//
// This is what makes metadata.candidate-fetch idempotent, and it is load-bearing
// for ResumePolicy=ResumeRestart: the registry re-enters Run from the top with
// the ORIGINAL book list, so without this filter every restart re-fetches every
// book — up to ~10K external API calls for a full-library run.
//
// It is a free function, and pure, so that guarantee can be tested without
// standing up a Server, a registry and a store. It previously lived inline in a
// startup-only helper, where nothing exercised it.
func RemainingBooksToFetch(existing []database.OperationResult, want []string) []string {
	if len(existing) == 0 {
		return want
	}
	fetched := make(map[string]bool, len(existing))
	for _, r := range existing {
		fetched[r.BookID] = true
	}
	remaining := make([]string, 0, len(want))
	for _, id := range want {
		if fetched[id] {
			continue
		}
		remaining = append(remaining, id)
	}
	return remaining
}
